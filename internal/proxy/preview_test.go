package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const previewTarget = "https://a.fbcdn.net/thumb?sig=1"

func TestPreviewSharesConcurrentVisitors(t *testing.T) {
	const body = "thumb"
	started := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var upstream atomic.Int32
	h := newHandler(transportFunc(func(r *http.Request) (*http.Response, error) {
		if upstream.Add(1) == 1 {
			close(started)
			<-release
		}
		return previewResponse(http.StatusOK, "image/jpeg", body), nil
	}))
	get := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, h.Reference(previewTarget, true), nil)
		r.Header.Set("Cookie", "browser_identity=private")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	first, second := make(chan *httptest.ResponseRecorder, 1), make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- get() }()
	<-started
	go func() { second <- get() }()
	waitForPreviewFollowers(t, h, second, 1)
	unblock()
	for _, w := range []*httptest.ResponseRecorder{<-first, <-second, get()} {
		if w.Code != http.StatusOK || w.Body.String() != body || w.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("response %d %q with headers %v", w.Code, w.Body.String(), w.Header())
		}
	}
	if got := upstream.Load(); got != 1 {
		t.Fatalf("got %d CDN requests for three visits, want 1", got)
	}
	stats := h.Stats()
	if stats.Requests != 3 || stats.UpstreamRequests != 1 || stats.UpstreamRateLimited != 0 ||
		stats.Cache.Loads != 1 || stats.Cache.Shared != 1 || stats.Cache.Hits != 1 || stats.BytesServed != 15 {
		t.Fatalf("unexpected proxy stats %+v", stats)
	}
}

func TestPreviewSharesRateLimitOnlyWithCurrentWaiters(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var upstream atomic.Int32
	h := newHandler(transportFunc(func(r *http.Request) (*http.Response, error) {
		if upstream.Add(1) == 1 {
			close(started)
			<-release
			return previewResponse(http.StatusTooManyRequests, "text/plain", "upstream detail"), nil
		}
		return previewResponse(http.StatusOK, "image/jpeg", "thumb"), nil
	}))
	get := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, h.Reference(previewTarget, true), nil))
		return w
	}
	first, second := make(chan *httptest.ResponseRecorder, 1), make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- get() }()
	<-started
	go func() { second <- get() }()
	waitForPreviewFollowers(t, h, second, 1)
	unblock()
	for _, w := range []*httptest.ResponseRecorder{<-first, <-second} {
		if w.Code != http.StatusTooManyRequests || strings.Contains(w.Body.String(), "upstream detail") {
			t.Fatalf("response %d %q", w.Code, w.Body.String())
		}
	}
	if w := get(); w.Code != http.StatusOK || w.Body.String() != "thumb" {
		t.Fatalf("later response %d %q", w.Code, w.Body.String())
	}
	if got := h.Stats(); got.UpstreamRequests != 2 || got.UpstreamRateLimited != 1 {
		t.Fatalf("unexpected proxy stats %+v", got)
	}
}

func waitForPreviewFollowers(t *testing.T, h *Handler, response <-chan *httptest.ResponseRecorder, want uint64) {
	t.Helper()
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for h.Stats().Cache.Shared < want {
		select {
		case <-response:
			t.Fatal("second visitor finished before the first CDN request")
		case <-timer.C:
			t.Fatal("second visitor did not wait for the first CDN request")
		case <-ticker.C:
		}
	}
}

func TestCanceledPreviewLeaderHasOneReplacement(t *testing.T) {
	started := make(chan struct{})
	var upstream atomic.Int32
	h := newHandler(transportFunc(func(r *http.Request) (*http.Response, error) {
		if upstream.Add(1) == 1 {
			close(started)
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		return previewResponse(http.StatusOK, "image/jpeg", "thumb"), nil
	}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	get := func(ctx context.Context, done chan<- *httptest.ResponseRecorder) {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, h.Reference(previewTarget, true), nil).WithContext(ctx))
		done <- w
	}
	leader := make(chan *httptest.ResponseRecorder, 1)
	followers := make(chan *httptest.ResponseRecorder, 2)
	go get(ctx, leader)
	<-started
	go get(context.Background(), followers)
	go get(context.Background(), followers)
	waitForPreviewFollowers(t, h, followers, 2)
	cancel()
	<-leader
	for range 2 {
		if w := <-followers; w.Code != 200 || w.Body.String() != "thumb" {
			t.Fatalf("surviving visitor got %d %q", w.Code, w.Body.String())
		}
	}
	if got := upstream.Load(); got != 2 {
		t.Fatalf("expected one canceled fetch and one replacement, got %d fetches", got)
	}
}

func TestPreviewStreamsRedirectedMediaWithoutRetainingMapping(t *testing.T) {
	var upstream int
	h := newHandler(transportFunc(func(r *http.Request) (*http.Response, error) {
		upstream++
		if r.URL.Path == "/thumb" {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header: http.Header{
					"Location": {"/redirected.jpg"}, "Cache-Control": {"no-store"},
				},
				Body: http.NoBody,
			}, nil
		}
		resp := previewResponse(http.StatusOK, "image/jpeg", "thumb")
		resp.Request = r
		return resp, nil
	}))
	for range 2 {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, h.Reference(previewTarget, true), nil))
		if w.Code != 200 || w.Body.String() != "thumb" {
			t.Fatalf("redirected media got %d %q", w.Code, w.Body.String())
		}
	}
	if upstream != 4 || h.Stats().Cache.Hits != 0 {
		t.Fatalf("redirect was cached: %d upstream requests and %+v stats", upstream, h.Stats())
	}
}

func TestPreviewRangeBypassesStoredImage(t *testing.T) {
	var upstream int
	h := newHandler(transportFunc(func(r *http.Request) (*http.Response, error) {
		upstream++
		if r.Header.Get("Range") == "bytes=1-2" {
			resp := previewResponse(http.StatusPartialContent, "image/jpeg", "hu")
			resp.Header.Set("Content-Range", "bytes 1-2/5")
			return resp, nil
		}
		return previewResponse(http.StatusOK, "image/jpeg", "thumb"), nil
	}))
	for _, byteRange := range []string{"", "bytes=1-2", ""} {
		r := httptest.NewRequest(http.MethodGet, h.Reference(previewTarget, true), nil)
		if byteRange != "" {
			r.Header.Set("Range", byteRange)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if byteRange != "" {
			if w.Code != http.StatusPartialContent || w.Body.String() != "hu" || w.Header().Get("Content-Range") != "bytes 1-2/5" {
				t.Fatalf("range response %d %q with headers %v", w.Code, w.Body.String(), w.Header())
			}
		} else if w.Code != http.StatusOK || w.Body.String() != "thumb" {
			t.Fatalf("full response %d %q", w.Code, w.Body.String())
		}
	}
	if upstream != 2 {
		t.Fatalf("got %d CDN requests for two full and one range request, want 2", upstream)
	}
}

func TestPreviewStreamsIneligibleMedia(t *testing.T) {
	for _, tc := range []struct {
		name, contentType, control, age, expires, vary, cookie, body string
	}{
		{name: "private image", contentType: "image/jpeg", control: "public, PRIVATE", body: "private"},
		{name: "no-store image", contentType: "image/jpeg", control: "no-store", body: "no-store"},
		{name: "no-cache image", contentType: "image/jpeg", control: `no-cache="Content-Type"`, body: "no-cache"},
		{name: "stale image", contentType: "image/jpeg", control: "max-age=60", age: "60", body: "stale"},
		{name: "shared freshness", contentType: "image/jpeg", control: "max-age=60, s-maxage=0", body: "stale"},
		{name: "expired image", contentType: "image/jpeg", expires: "Mon, 02 Jan 2006 15:04:05 GMT", body: "expired"},
		{name: "CDN cookie", contentType: "image/jpeg", cookie: "test=1", body: "cookie"},
		{name: "vary star", contentType: "image/jpeg", vary: "*", body: "vary star"},
		{name: "oversized image", contentType: "image/jpeg", body: strings.Repeat("x", 1024*1024)},
		{name: "video", contentType: "video/mp4", body: "video"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var upstream int
			h := newHandler(transportFunc(func(r *http.Request) (*http.Response, error) {
				upstream++
				resp := previewResponse(http.StatusOK, tc.contentType, tc.body)
				for name, value := range map[string]string{
					"Cache-Control": tc.control, "Age": tc.age, "Expires": tc.expires,
					"Vary": tc.vary, "Set-Cookie": tc.cookie,
				} {
					if value != "" {
						resp.Header.Set(name, value)
					}
				}
				return resp, nil
			}))
			for range 2 {
				w := httptest.NewRecorder()
				h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, h.Reference(previewTarget, true), nil))
				if w.Code != http.StatusOK || w.Body.String() != tc.body || w.Header().Get("Content-Type") != tc.contentType ||
					w.Header().Get("Set-Cookie") != "" {
					t.Fatalf("response %d with %d body bytes and headers %v", w.Code, w.Body.Len(), w.Header())
				}
			}
			if upstream != 2 {
				t.Fatalf("got %d CDN requests for two visits, want 2", upstream)
			}
		})
	}
}

func previewResponse(status int, contentType, body string) *http.Response {
	return &http.Response{
		StatusCode:    status,
		Header:        http.Header{"Content-Type": {contentType}},
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
	}
}
