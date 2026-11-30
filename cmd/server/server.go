package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"time"
)

func serverAddress(bind, port string) (string, error) {
	number, err := strconv.Atoi(port)
	if err != nil || number < 1 || number > 65535 {
		return "", errors.New("PORT must be a TCP port between 1 and 65535")
	}
	if bind != "" {
		address, err := netip.ParseAddr(bind)
		if err != nil {
			return "", errors.New("BIND_ADDR must be an IPv4 or unbracketed IPv6 address")
		}
		bind = address.String()
	}
	return net.JoinHostPort(bind, strconv.Itoa(number)), nil
}

func serveUntilShutdown(ctx context.Context, server *http.Server, listener net.Listener, grace time.Duration) error {
	result := make(chan error, 1)
	go func() { result <- server.Serve(listener) }()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
	}
	drain, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	if err := server.Shutdown(drain); err != nil {
		_ = server.Close()
		return fmt.Errorf("server shutdown: %w", err)
	}
	if err := <-result; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
