package instagram

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"gramless/internal/proxy"
)

func TestLiveInstagram(t *testing.T) {
	username := os.Getenv("GRAMLESS_LIVE_PROFILE")
	if username == "" {
		t.Skip("set GRAMLESS_LIVE_PROFILE to check Instagram from this network")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	defer transport.CloseIdleConnections()
	provider := NewHTTPProvider(&http.Client{Transport: transport}, "")

	shortcode := os.Getenv("GRAMLESS_LIVE_POST")
	t.Run("profile", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		profile, err := provider.GetProfile(ctx, username)
		if err != nil {
			t.Fatalf("anonymous profile lookup: %v", err)
		}
		if shortcode == "" && len(profile.Posts) > 0 {
			shortcode = profile.Posts[0].Shortcode
		}
		t.Run("media", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			target := profile.AvatarURL
			for _, post := range profile.Posts {
				if proxy.IsAllowedURL(post.ThumbnailURL) {
					target = post.ThumbnailURL
					break
				}
			}
			media := proxy.NewWithLimits(proxy.Limits{MaxTransferBytes: 2 << 20})
			path := media.Reference(target, true)
			if path == "" {
				t.Fatal("no proxyable profile preview")
			}
			server := httptest.NewServer(media)
			defer server.Close()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+path, nil)
			if err != nil {
				t.Fatal("could not construct preview request")
			}
			resp, err := server.Client().Do(req)
			if err != nil {
				t.Fatal("could not fetch media preview from Gramless")
			}
			defer resp.Body.Close()
			n, err := io.Copy(io.Discard, resp.Body)
			if err != nil || resp.StatusCode != http.StatusOK || n == 0 {
				t.Fatalf("media preview returned HTTP %d with %d bytes, read error: %v", resp.StatusCode, n, err)
			}
		})
	})

	if shortcode != "" {
		t.Run("post", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if _, err := provider.GetPost(ctx, shortcode); err != nil {
				t.Fatalf("anonymous post lookup: %v", err)
			}
		})
	}
}
