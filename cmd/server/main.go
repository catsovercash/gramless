package main

import (
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"gramless/internal/instagram"
	"gramless/internal/proxy"
	"gramless/internal/web"
)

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
	profile, grid, post := 4*time.Minute, 5*time.Minute, 8*time.Minute
	if legacy := durationEnv("CACHE_TTL", 0, time.Nanosecond); legacy > 0 {
		profile, grid, post = legacy, legacy, legacy
	}
	return web.CachePolicy{
		ProfileTTL: durationEnv("CACHE_PROFILE_TTL", profile, time.Nanosecond),
		GridTTL:    durationEnv("CACHE_GRID_TTL", grid, time.Nanosecond),
		PostTTL:    durationEnv("CACHE_POST_TTL", post, time.Nanosecond),
		StaleTTL:   durationEnv("CACHE_STALE_TTL", 2*time.Minute, 0),
	}
}

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		log.Fatal("PORT must be a TCP port between 1 and 65535")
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
	provider := instagram.NewHTTPProviderWithThrottle(&http.Client{Transport: transport}, os.Getenv("USER_AGENT"), instagram.ThrottleConfig{
		Budget: int(positiveIntEnv("INSTAGRAM_REQUEST_BUDGET", strconv.IntSize)),
		Window: durationEnv("INSTAGRAM_BUDGET_WINDOW", 15*time.Minute, time.Millisecond),
	})
	media := proxy.NewWithLimits(proxy.Limits{
		ConcurrentStreams: int(positiveIntEnv("MEDIA_MAX_STREAMS", strconv.IntSize)),
		MaxTransferBytes:  positiveIntEnv("MEDIA_MAX_TRANSFER_BYTES", 64),
	})
	server := &http.Server{
		Addr:              ":" + port,
		Handler:           web.New(provider, media, cachePolicy),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      100 * time.Second,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    32 << 10,
	}
	log.Printf("starting gramless on http://localhost:%s", port)
	log.Fatal(server.ListenAndServe())
}
