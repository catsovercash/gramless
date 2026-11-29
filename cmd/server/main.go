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

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		log.Fatal("PORT must be a TCP port between 1 and 65535")
	}

	ttl := 7 * time.Minute
	if value := os.Getenv("CACHE_TTL"); value != "" {
		var err error
		ttl, err = time.ParseDuration(value)
		if err != nil || ttl <= 0 {
			log.Fatal("CACHE_TTL must be a positive Go duration, such as 7m")
		}
	}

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
	provider := instagram.NewHTTPProvider(&http.Client{Transport: transport}, os.Getenv("USER_AGENT"))
	server := &http.Server{
		Addr:              ":" + port,
		Handler:           web.New(provider, proxy.New(), ttl),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      100 * time.Second,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    32 << 10,
	}
	log.Printf("Starting Gramless on http://localhost:%s", port)
	log.Fatal(server.ListenAndServe())
}
