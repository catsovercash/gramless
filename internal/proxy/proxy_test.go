package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProxyForwardsRangeWithoutBrowserIdentity(t *testing.T) {
	h := newHandler(transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://video.fbcdn.net/media.mp4?sig=1" || r.Header.Get("Range") != "bytes=2-4" {
			t.Fatalf("unexpected upstream request %s %v", r.URL, r.Header)
		}
		for _, h := range []string{"Cookie", "Referer", "Authorization", "X-Forwarded-For", "If-None-Match"} {
			if r.Header.Get(h) != "" {
				t.Fatalf("forwarded %s", h)
			}
		}
		return &http.Response{
			StatusCode: http.StatusPartialContent,
			Header: http.Header{
				"Content-Type": {"video/mp4"}, "Content-Length": {"3"}, "Content-Range": {"bytes 2-4/10"},
				"Accept-Ranges": {"bytes"}, "Set-Cookie": {"track=1"},
			},
			Body: io.NopCloser(strings.NewReader("234")),
		}, nil
	}))
	r := httptest.NewRequest("GET", "/proxy?url="+url.QueryEscape("https://video.fbcdn.net/media.mp4?sig=1"), nil)
	r.Header.Set("Range", "bytes=2-4")
	for _, h := range []string{"Cookie", "Referer", "Authorization", "X-Forwarded-For", "If-None-Match"} {
		r.Header.Set(h, "private")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 206 || w.Body.String() != "234" || w.Header().Get("Content-Type") != "video/mp4" ||
		w.Header().Get("Content-Length") != "3" || w.Header().Get("Content-Range") != "bytes 2-4/10" ||
		w.Header().Get("Accept-Ranges") != "bytes" || w.Header().Get("Set-Cookie") != "" {
		t.Fatalf("response %d %v %q", w.Code, w.Header(), w.Body.String())
	}
}

func TestProxyValidatesTargetsAndRedirects(t *testing.T) {
	calls := 0
	h := newHandler(transportFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{
			StatusCode: 302, Header: http.Header{"Location": {"https://example.test/media"}},
			Body: http.NoBody,
		}, nil
	}))
	for _, target := range []string{"http://a.fbcdn.net/p", "https://notfbcdn.net/p", "https://fbcdn.net.example.test/p",
		"https://a.fbcdn.net:444/p", "https://name@a.fbcdn.net/p", "https://127.0.0.1/p"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/proxy?url="+url.QueryEscape(target), nil))
		if w.Code != 400 || calls != 0 {
			t.Errorf("target %q: status %d, upstream calls %d", target, w.Code, calls)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/proxy?url=https://a.fbcdn.net/p", nil))
	if w.Code != 502 || calls != 1 || w.Header().Get("Location") != "" {
		t.Fatalf("redirect: status %d, upstream calls %d, headers %v", w.Code, calls, w.Header())
	}
}

func TestProxyRejectsMalformedPartialContent(t *testing.T) {
	h := newHandler(transportFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 206, Header: http.Header{"Content-Type": {"video/mp4"}},
			Body: io.NopCloser(strings.NewReader("234")),
		}, nil
	}))
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/proxy?url=https://video.fbcdn.net/media.mp4", nil)
	r.Header.Set("Range", "bytes=2-4")
	h.ServeHTTP(w, r)
	if w.Code != 502 {
		t.Fatalf("partial response lacking Content-Range: status %d", w.Code)
	}
}
