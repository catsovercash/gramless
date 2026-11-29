package proxy

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"time"
)

var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

var globalIPv6 = netip.MustParsePrefix("2000::/3")

func publicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || (ip.Is6() && !globalIPv6.Contains(ip)) {
		return false
	}
	for _, prefix := range nonPublic {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

type publicDialer struct {
	lookup  func(context.Context, string, string) ([]netip.Addr, error)
	connect func(context.Context, string, string) (net.Conn, error)
}

func newPublicDialer() publicDialer {
	dialer := &net.Dialer{KeepAlive: 30 * time.Second}
	return publicDialer{lookup: net.DefaultResolver.LookupNetIP, connect: dialer.DialContext}
}

// Resolve and dial the checked address directly to avoid a second DNS lookup.
// The HTTP transport still uses the original hostname for TLS verification.
func (d publicDialer) dial(ctx context.Context, network, address string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	addresses, err := d.lookup(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	lastErr := errors.New("CDN host did not resolve to a public IP address")
	for _, ip := range addresses {
		if !publicIP(ip) {
			continue
		}
		// Bound each attempt so an unreachable address leaves time for others.
		attempt, cancel := context.WithTimeout(ctx, 2*time.Second)
		conn, err := d.connect(attempt, network, net.JoinHostPort(ip.Unmap().String(), port))
		cancel()
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}
