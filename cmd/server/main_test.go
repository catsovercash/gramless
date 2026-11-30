package main

import (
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
