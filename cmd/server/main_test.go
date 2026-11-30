package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestMetadataCacheDefaultsAndOverrides(t *testing.T) {
	for _, name := range []string{"CACHE_TTL", "CACHE_PROFILE_TTL", "CACHE_LATEST_TTL", "CACHE_GRID_TTL", "CACHE_POST_TTL", "CACHE_STALE_TTL", "TRUSTED_PROXY_CIDRS"} {
		t.Setenv(name, "")
	}
	policy := metadataCachePolicy()
	if policy.ProfileTTL != 15*time.Minute || policy.LatestTTL != 5*time.Minute ||
		policy.GridTTL != 30*time.Minute || policy.PostTTL != 30*time.Minute || policy.StaleTTL != 5*time.Minute {
		t.Fatalf("unexpected default cache policy: %+v", policy)
	}

	t.Setenv("CACHE_TTL", "7m")
	t.Setenv("CACHE_LATEST_TTL", "9m")
	t.Setenv("CACHE_STALE_TTL", "0s")
	policy = metadataCachePolicy()
	if policy.ProfileTTL != 7*time.Minute || policy.LatestTTL != 9*time.Minute ||
		policy.GridTTL != 7*time.Minute || policy.PostTTL != 7*time.Minute || policy.StaleTTL != 0 {
		t.Fatalf("unexpected overridden cache policy: %+v", policy)
	}
}

func TestParseTrustedProxies(t *testing.T) {
	got, err := parseTrustedProxies("127.0.0.1, ::1, 192.0.2.9/29")
	if err != nil || len(got) != 3 || got[0].String() != "127.0.0.1/32" || got[1].String() != "::1/128" || got[2].String() != "192.0.2.8/29" {
		t.Fatalf("trusted proxies = %v, %v", got, err)
	}
	for _, value := range []string{"0.0.0.0/0", "::/0", "fe80::1%eth0", "127.0.0.1,"} {
		if _, err := parseTrustedProxies(value); err == nil {
			t.Errorf("accepted %q", value)
		}
	}
}

func TestBindAddress(t *testing.T) {
	for bind, want := range map[string]string{"": ":8080", "127.0.0.1": "127.0.0.1:8080", "::1": "[::1]:8080"} {
		got, err := serverAddress(bind, "8080")
		if err != nil || got != want {
			t.Errorf("bind %q = %q, %v; want %q", bind, got, err, want)
		}
	}
	for _, bind := range []string{"https://localhost", "127.0.0.1:80", "hostname", "10.1.2.999"} {
		if _, err := serverAddress(bind, "8080"); err == nil {
			t.Errorf("invalid bind %q accepted", bind)
		}
	}
}

func TestServerDrainsActiveRequestOnShutdown(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	active, draining, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(active)
		select {
		case <-release:
			_, _ = io.WriteString(w, "complete")
		case <-r.Context().Done():
		}
	})}
	defer server.Close()
	server.RegisterOnShutdown(func() { close(draining) })
	stopped := make(chan error, 1)
	go func() { stopped <- serveUntilShutdown(ctx, server, listener, time.Second) }()
	result := make(chan string, 1)
	go func() {
		client := &http.Client{Timeout: 3 * time.Second}
		resp, err := client.Get("http://" + listener.Addr().String())
		if err != nil {
			result <- err.Error()
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			result <- err.Error()
			return
		}
		result <- string(body)
	}()
	select {
	case <-active:
	case <-time.After(2 * time.Second):
		t.Fatal("request did not start")
	}
	cancel()
	select {
	case <-draining:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown did not begin")
	}
	close(release)
	if body := <-result; body != "complete" {
		t.Fatalf("request did not drain: %q", body)
	}
	if err := <-stopped; err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}
