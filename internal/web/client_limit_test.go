package web

import (
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"
)

func TestClientLimitSeparatesVisitorsAndIgnoresUntrustedForwarding(t *testing.T) {
	l := clientLimiter{clients: make(map[netip.Addr]*clientState), trusted: []netip.Prefix{netip.MustParsePrefix("10.0.0.1/32")}}
	req := httptest.NewRequest("GET", "/sample", nil)
	req.RemoteAddr = "192.0.2.10:80"
	req.Header.Set("X-Forwarded-For", "192.0.2.50, 192.0.2.20")
	first := l.address(req)
	if first.String() != "192.0.2.10" {
		t.Fatalf("untrusted forwarding yielded %s", first)
	}
	req.RemoteAddr = "10.0.0.1:80"
	second := l.address(req)
	if second.String() != "192.0.2.20" {
		t.Fatalf("trusted forwarding yielded %s", second)
	}
	now := time.Now()
	a, _ := l.acquire(first, now)
	b, _ := l.acquire(first, now)
	if a == nil || b == nil {
		t.Fatal("initial requests rejected")
	}
	if release, retry := l.acquire(first, now); release != nil || retry != time.Second {
		t.Fatal("client exceeded concurrent slots")
	}
	other, _ := l.acquire(second, now)
	if other == nil {
		t.Fatal("another client was blocked")
	}
	other()
	a()
	b()
	for i := 2; i < clientRequests; i++ {
		release, _ := l.acquire(first, now)
		if release == nil {
			t.Fatalf("client rejected early at request %d", i+1)
		}
		release()
	}
	if release, _ := l.acquire(first, now); release != nil {
		t.Fatal("client exceeded request budget")
	}
	if release, _ := l.acquire(first, now.Add(clientWindow)); release == nil {
		t.Fatal("client remained blocked after window expiry")
	} else {
		release()
	}
}

func TestConfiguredClientLimits(t *testing.T) {
	l := clientLimiter{clients: make(map[netip.Addr]*clientState), limits: ClientLimits{Requests: 2, Concurrency: 1}}
	ip := netip.MustParseAddr("192.0.2.10")
	now := time.Now()
	first, _ := l.acquire(ip, now)
	if first == nil {
		t.Fatal("first request blocked")
	}
	if again, _ := l.acquire(ip, now); again != nil {
		t.Fatal("configured concurrency exceeded")
	}
	first()
	second, _ := l.acquire(ip, now)
	if second == nil {
		t.Fatal("second request blocked")
	}
	second()
	if again, _ := l.acquire(ip, now); again != nil {
		t.Fatal("configured request budget exceeded")
	}
}
