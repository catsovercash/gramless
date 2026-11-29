package proxy

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"
)

func TestPublicIPClassification(t *testing.T) {
	cases := []struct {
		addr string
		want bool
	}{
		{"8.8.8.8", true},
		{"2606:4700::1", true},
		{"127.0.0.1", false},
		{"10.0.0.1", false},
		{"169.254.169.254", false},
		{"100.64.0.1", false},
		{"192.88.99.2", false},
		{"::1", false},
		{"::ffff:127.0.0.1", false},
		{"fd00::1", false},
		{"fe80::1", false},
		{"2001:db8::1", false},
	}
	for _, tc := range cases {
		t.Run(tc.addr, func(t *testing.T) {
			if got := publicIP(netip.MustParseAddr(tc.addr)); got != tc.want {
				t.Errorf("publicIP(%s) = %v, want %v", tc.addr, got, tc.want)
			}
		})
	}
}

func TestCDNDialUsesOnlyCheckedAddress(t *testing.T) {
	var lookups, attempts int
	local, peer := net.Pipe()
	defer peer.Close()
	defer local.Close()
	d := publicDialer{
		lookup: func(_ context.Context, network, host string) ([]netip.Addr, error) {
			lookups++
			if network != "ip" || host != "a.fbcdn.net" {
				t.Errorf("lookup(%q, %q)", network, host)
			}
			return []netip.Addr{
				netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("::ffff:127.0.0.1"),
				netip.MustParseAddr("::ffff:8.8.8.8"),
			}, nil
		},
		connect: func(ctx context.Context, network, addr string) (net.Conn, error) {
			attempts++
			if network != "tcp" || addr != "8.8.8.8:443" {
				t.Errorf("dial(%q, %q)", network, addr)
			}
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 2*time.Second {
				t.Error("connection attempt lacked its deadline")
			}
			return local, nil
		},
	}
	conn, err := d.dial(context.Background(), "tcp", "a.fbcdn.net:443")
	if err != nil || conn != local || lookups != 1 || attempts != 1 {
		t.Fatalf("conn %v, error %v, lookups %d, attempts %d", conn, err, lookups, attempts)
	}
}

func TestCDNDialRejectsPrivateOnlyAnswers(t *testing.T) {
	d := publicDialer{
		lookup: func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("169.254.169.254"), netip.MustParseAddr("fd00::1")}, nil
		},
		connect: func(context.Context, string, string) (net.Conn, error) {
			t.Fatal("private address reached the dialer")
			return nil, nil
		},
	}
	if conn, err := d.dial(context.Background(), "tcp", "a.fbcdn.net:443"); err == nil || conn != nil {
		t.Fatalf("private answers yielded connection %v and error %v", conn, err)
	}
}
