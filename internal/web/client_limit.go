package web

import (
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	clientWindow      = time.Minute
	clientRequests    = 30
	clientConcurrency = 2
	maxTrackedClients = 4096
)

// ClientLimits controls admission to metadata routes, per client IP.
type ClientLimits struct {
	Requests    int
	Concurrency int
}

type clientState struct {
	active  int
	count   int
	expires time.Time
}

type clientLimiter struct {
	mu        sync.Mutex
	clients   map[netip.Addr]*clientState
	lastSweep time.Time
	trusted   []netip.Prefix
	limits    ClientLimits
}

func (s *site) limitClient(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.metadataIncoming.Add(1)
		client := s.clients.address(r)
		release, retry := s.clients.acquire(client, time.Now())
		if release == nil {
			w.Header().Set("Retry-After", strconv.Itoa(int((retry+time.Second-1)/time.Second)))
			s.limited.Add(1)
			s.clientLimitRejections.Add(1)
			s.render(w, http.StatusTooManyRequests, pageData{Title: "your connection has been rate limited", Message: "gramless is temporarily limiting page requests from your connection. wait a moment, then reload this page."})
			return
		}
		defer release()
		s.requests.Add(1)
		next(w, r)
	}
}

func (l *clientLimiter) acquire(address netip.Addr, now time.Time) (func(), time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if now.Sub(l.lastSweep) >= clientWindow {
		for address, state := range l.clients {
			if state.active == 0 && !now.Before(state.expires) {
				delete(l.clients, address)
			}
		}
		l.lastSweep = now
	}
	state := l.clients[address]
	if state == nil {
		if len(l.clients) >= maxTrackedClients {
			return nil, clientWindow
		}
		state = &clientState{}
		l.clients[address] = state
	}
	concurrency := l.limits.Concurrency
	if concurrency <= 0 {
		concurrency = clientConcurrency
	}
	if state.active >= concurrency {
		return nil, time.Second
	}
	if !now.Before(state.expires) {
		state.count = 0
		state.expires = now.Add(clientWindow)
	}
	requests := l.limits.Requests
	if requests <= 0 {
		requests = clientRequests
	}
	if state.count >= requests {
		return nil, state.expires.Sub(now)
	}
	state.count++
	state.active++
	return func() {
		l.mu.Lock()
		state.active--
		l.mu.Unlock()
	}, 0
}

func (l *clientLimiter) address(r *http.Request) netip.Addr {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	var addr netip.Addr
	if err == nil {
		addr = peer.Addr().Unmap()
	} else {
		addr, _ = netip.ParseAddr(r.RemoteAddr)
		addr = addr.Unmap()
	}
	original := addr
	headers := r.Header.Values("X-Forwarded-For")
	for i := len(headers) - 1; i >= 0; i-- {
		header := headers[i]
		for {
			if !l.isTrusted(addr) {
				return addr
			}
			index := strings.LastIndexByte(header, ',')
			next, err := netip.ParseAddr(strings.TrimSpace(header[index+1:]))
			if err != nil || next.Zone() != "" {
				return original
			}
			addr = next.Unmap()
			if index < 0 {
				break
			}
			header = header[:index]
		}
	}
	return addr
}

func (l *clientLimiter) isTrusted(address netip.Addr) bool {
	for _, prefix := range l.trusted {
		if prefix.Contains(address) {
			return true
		}
	}
	return false
}
