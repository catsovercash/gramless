package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gramless/internal/instagram"
	"gramless/internal/proxy"
	"gramless/internal/web"
)

// buildRevision can be set by the Docker build when VCS files are unavailable.
var buildRevision string

func deployedRevision() string {
	if buildRevision != "" {
		return buildRevision
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" {
				return setting.Value
			}
		}
		if info.Main.Version != "(devel)" {
			return info.Main.Version
		}
	}
	return ""
}

func positiveIntEnv(name string, bits int) int64 {
	value := os.Getenv(name)
	if value == "" {
		return 0
	}
	number, err := strconv.ParseInt(value, 10, bits)
	if err != nil || number <= 0 {
		log.Fatalf("%s must be a positive integer", name)
	}
	return number
}

func durationEnv(name string, fallback, minimum time.Duration) time.Duration {
	value := os.Getenv(name)
	if value == "" {
		return fallback
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration < minimum {
		log.Fatalf("%s must be a Go duration of at least %s", name, minimum)
	}
	return duration
}

func metadataCachePolicy() web.CachePolicy {
	profile, latest, grid, post := 15*time.Minute, 5*time.Minute, 30*time.Minute, 30*time.Minute
	if legacy := durationEnv("CACHE_TTL", 0, time.Nanosecond); legacy > 0 {
		profile, latest, grid, post = legacy, legacy, legacy, legacy
	}
	return web.CachePolicy{
		BuildRevision:  deployedRevision(),
		MetricsToken:   os.Getenv("METRICS_TOKEN"),
		TrustedProxies: trustedProxies(),
		ClientLimits:   web.ClientLimits{Requests: int(positiveIntEnv("CLIENT_REQUESTS_PER_MINUTE", strconv.IntSize)), Concurrency: int(positiveIntEnv("CLIENT_MAX_CONCURRENT_REQUESTS", strconv.IntSize))},
		ProfileTTL:     durationEnv("CACHE_PROFILE_TTL", profile, time.Nanosecond),
		LatestTTL:      durationEnv("CACHE_LATEST_TTL", latest, time.Nanosecond),
		GridTTL:        durationEnv("CACHE_GRID_TTL", grid, time.Nanosecond),
		PostTTL:        durationEnv("CACHE_POST_TTL", post, time.Nanosecond),
		StaleTTL:       durationEnv("CACHE_STALE_TTL", 5*time.Minute, 0),
	}
}

func trustedProxies() []netip.Prefix {
	prefixes, err := parseTrustedProxies(os.Getenv("TRUSTED_PROXY_CIDRS"))
	if err != nil {
		log.Fatal(err)
	}
	return prefixes
}

func parseTrustedProxies(value string) ([]netip.Prefix, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	var prefixes []netip.Prefix
	for _, part := range strings.Split(value, ",") {
		part = strings.TrimSpace(part)
		if addr, err := netip.ParseAddr(part); err == nil && addr.Zone() == "" && !addr.IsUnspecified() {
			addr = addr.Unmap()
			prefixes = append(prefixes, netip.PrefixFrom(addr, addr.BitLen()))
			continue
		}
		prefix, err := netip.ParsePrefix(part)
		if err != nil || prefix.Bits() == 0 || prefix.Addr().Is4In6() {
			return nil, errors.New("TRUSTED_PROXY_CIDRS must contain specific IPv4 or IPv6 addresses or CIDRs")
		}
		prefixes = append(prefixes, prefix.Masked())
	}
	return prefixes, nil
}

func metadataThrottleConfig() instagram.ThrottleConfig {
	config := instagram.DefaultThrottleConfig()
	if value := positiveIntEnv("INSTAGRAM_REQUEST_BUDGET", strconv.IntSize); value != 0 {
		config.Budget = int(value)
	}
	if value := positiveIntEnv("INSTAGRAM_QUEUE_CAPACITY", strconv.IntSize); value != 0 {
		if value > instagram.MaxQueueCapacity {
			log.Fatalf("INSTAGRAM_QUEUE_CAPACITY must be at most %d", instagram.MaxQueueCapacity)
		}
		config.QueueCapacity = int(value)
	}
	config.Window = durationEnv("INSTAGRAM_BUDGET_WINDOW", config.Window, time.Millisecond)
	config.Interval = durationEnv("INSTAGRAM_REQUEST_INTERVAL", config.Interval, time.Millisecond)
	config.BaseCooldown = durationEnv("INSTAGRAM_COOLDOWN_BASE", config.BaseCooldown, time.Millisecond)
	config.MaxCooldown = durationEnv("INSTAGRAM_COOLDOWN_MAX", config.MaxCooldown, config.BaseCooldown)
	if config.MaxCooldown < config.BaseCooldown {
		log.Fatal("INSTAGRAM_COOLDOWN_MAX must be at least INSTAGRAM_COOLDOWN_BASE")
	}
	return config
}

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	address, err := serverAddress(os.Getenv("BIND_ADDR"), port)
	if err != nil {
		log.Fatal(err)
	}

	cachePolicy := metadataCachePolicy()

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.ResponseHeaderTimeout = 8 * time.Second
	if value := os.Getenv("HTTP_PROXY"); value != "" {
		endpoint, err := url.Parse(value)
		if err != nil || endpoint.Hostname() == "" || (endpoint.Scheme != "http" && endpoint.Scheme != "https") {
			log.Fatal("HTTP_PROXY must be an HTTP or HTTPS proxy URL")
		}
		transport.Proxy = http.ProxyURL(endpoint)
	}
	provider := instagram.NewHTTPProviderWithThrottle(&http.Client{Transport: transport}, os.Getenv("USER_AGENT"), metadataThrottleConfig())
	media := proxy.NewWithLimits(proxy.Limits{
		ConcurrentStreams: int(positiveIntEnv("MEDIA_MAX_STREAMS", strconv.IntSize)),
		MaxTransferBytes:  positiveIntEnv("MEDIA_MAX_TRANSFER_BYTES", 64),
	})
	server := &http.Server{
		Addr:              address,
		Handler:           web.New(provider, media, cachePolicy),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      100 * time.Second,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    32 << 10,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	listener, err := net.Listen("tcp", server.Addr)
	if err != nil {
		log.Fatalf("listen: %v", err)
	}
	log.Printf("gramless listening on %s", listener.Addr())
	if err := serveUntilShutdown(ctx, server, listener, 10*time.Second); err != nil {
		log.Fatal(err)
	}
}
