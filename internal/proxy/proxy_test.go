package proxy

import (
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"gramless/internal/telemetry"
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
			StatusCode:    http.StatusPartialContent,
			ContentLength: 3,
			Header: http.Header{
				"Content-Type": {"video/mp4"}, "Content-Length": {"3"}, "Content-Range": {"bytes 2-4/10"},
				"Accept-Ranges": {"bytes"}, "Set-Cookie": {"track=1"},
			},
			Body: io.NopCloser(strings.NewReader("234")),
		}, nil
	}))
	r := httptest.NewRequest("GET", h.Reference("https://video.fbcdn.net/media.mp4?sig=1", false), nil)
	r.Header.Set("Range", "bytes=2-4")
	for _, h := range []string{"Cookie", "Referer", "Authorization", "X-Forwarded-For", "If-None-Match"} {
		r.Header.Set(h, "private")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 206 || w.Body.String() != "234" || w.Header().Get("Content-Type") != "video/mp4" ||
		w.Header().Get("Content-Length") != "3" || w.Header().Get("Content-Range") != "bytes 2-4/10" ||
		w.Header().Get("Accept-Ranges") != "bytes" || w.Header().Get("Set-Cookie") != "" ||
		w.Header().Get("Content-Disposition") != "" {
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
		if ref := h.Reference(target, false); ref != "" {
			t.Errorf("invalid target issued a reference")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/proxy?url="+url.QueryEscape(target), nil))
		if w.Code != 400 || calls != 0 {
			t.Errorf("target %q: status %d, upstream calls %d", target, w.Code, calls)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", h.Reference("https://a.fbcdn.net/p", false), nil))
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
	r := httptest.NewRequest("GET", h.Reference("https://video.fbcdn.net/media.mp4", false), nil)
	r.Header.Set("Range", "bytes=2-4")
	h.ServeHTTP(w, r)
	if w.Code != 502 {
		t.Fatalf("partial response lacking Content-Range: status %d", w.Code)
	}
}

func TestMediaBudget(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	h := newHandlerWithLimits(transportFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/slow.jpg":
			close(entered)
			<-release
		case "/video.mp4":
			if got := r.Header.Get("Range"); got != "bytes=2-5" {
				t.Errorf("upstream range = %q, want bytes=2-5", got)
			}
			return &http.Response{StatusCode: 206, Header: http.Header{
				"Content-Type": {"video/mp4"}, "Content-Range": {"bytes 2-5/20"}, "Content-Length": {"4"},
			}, ContentLength: 4, Body: io.NopCloser(strings.NewReader("2345"))}, nil
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"image/jpeg"}},
			ContentLength: 5, Body: io.NopCloser(strings.NewReader("12345"))}, nil
	}), Limits{ConcurrentStreams: 1, MaxTransferBytes: 4})
	request := func(path string) *http.Request {
		return httptest.NewRequest("GET", h.Reference("https://a.fbcdn.net/"+strings.TrimSuffix(path, "&preview=1"), strings.HasSuffix(path, "&preview=1")), nil)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(httptest.NewRecorder(), request("slow.jpg&preview=1"))
	}()
	<-entered
	busy := httptest.NewRecorder()
	h.ServeHTTP(busy, request("next.jpg"))
	if stats := h.Stats(); stats.ActiveStreams != 1 || stats.StreamLimitRejections != 1 {
		t.Errorf("saturated proxy metrics: %+v", stats)
	}
	close(release)
	<-done
	if busy.Code != 503 || busy.Header().Get("Retry-After") == "" {
		t.Errorf("saturated proxy returned %d with headers %v", busy.Code, busy.Header())
	}
	for _, path := range []string{"large.jpg", "large.jpg&preview=1"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, request(path))
		if w.Code != 502 || strings.Contains(w.Body.String(), "12345") {
			t.Errorf("oversized media returned %d %q", w.Code, w.Body.String())
		}
	}
	seek := request("video.mp4")
	seek.Header.Set("Range", "bytes=2-")
	partial := httptest.NewRecorder()
	h.ServeHTTP(partial, seek)
	if partial.Code != 206 || partial.Header().Get("Content-Range") != "bytes 2-5/20" || partial.Body.String() != "2345" {
		t.Errorf("video seek returned %d %v %q", partial.Code, partial.Header(), partial.Body.String())
	}
	if stats := h.Stats(); stats.ActiveStreams != 0 || stats.BytesServed != 4 {
		t.Errorf("proxy metrics after serving a range: %+v", stats)
	}
}

func TestUnknownMediaSizeAbortsAtBudget(t *testing.T) {
	h := newHandlerWithLimits(transportFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"image/jpeg"}},
			ContentLength: -1, Body: io.NopCloser(strings.NewReader("12345"))}, nil
	}), Limits{ConcurrentStreams: 1, MaxTransferBytes: 4})
	w := httptest.NewRecorder()
	defer func() {
		if aborted := recover(); aborted != http.ErrAbortHandler || w.Body.String() != "1234" {
			t.Errorf("oversized stream wrote %q and aborted with %v", w.Body.String(), aborted)
		}
	}()
	h.ServeHTTP(w, httptest.NewRequest("GET", h.Reference("https://a.fbcdn.net/image.jpg", false), nil))
}

func TestProxyRejectsInconsistentPartialResponses(t *testing.T) {
	for _, tc := range []struct {
		name, contentRange, body string
		length                   int64
		wantStatus               int
		wantAbort                bool
	}{
		{name: "disjoint", contentRange: "bytes 6-8/10", body: "678", length: 3, wantStatus: 502},
		{name: "contradictory length", contentRange: "bytes 2-4/10", body: "23", length: 2, wantStatus: 502},
		{name: "truncated chunked", contentRange: "bytes 2-4/10", body: "23", length: -1, wantStatus: 206, wantAbort: true},
		{name: "valid subset", contentRange: "bytes 3-4/10", body: "34", length: -1, wantStatus: 206},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHandler(transportFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 206, Header: http.Header{
					"Content-Type": {"video/mp4"}, "Content-Range": {tc.contentRange},
				}, ContentLength: tc.length, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			}))
			r := httptest.NewRequest("GET", h.Reference("https://a.fbcdn.net/video.mp4", false), nil)
			r.Header.Set("Range", "bytes=2-4")
			w := httptest.NewRecorder()
			defer func() {
				aborted := recover()
				if (tc.wantAbort && aborted != http.ErrAbortHandler) || (!tc.wantAbort && aborted != nil) {
					t.Errorf("stream abort = %v, want abort %v", aborted, tc.wantAbort)
				}
				if w.Code != tc.wantStatus {
					t.Errorf("response status = %d, want %d", w.Code, tc.wantStatus)
				}
			}()
			h.ServeHTTP(w, r)
		})
	}
}

func TestMediaRedirectDrainRespectsTransferBudget(t *testing.T) {
	redirectBody := strings.NewReader("12345678")
	h := newHandlerWithLimits(transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/redirect" {
			return &http.Response{StatusCode: 302, Header: http.Header{"Location": {"/image.jpg"}},
				ContentLength: 8, Body: io.NopCloser(redirectBody)}, nil
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"image/jpeg"}},
			ContentLength: 4, Body: io.NopCloser(strings.NewReader("1234"))}, nil
	}), Limits{ConcurrentStreams: 1, MaxTransferBytes: 4})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", h.Reference("https://a.fbcdn.net/redirect", false), nil))
	if w.Code != 200 || w.Body.String() != "1234" || redirectBody.Len() < 4 {
		t.Fatalf("status %d, response %q, consumed %d redirect bytes", w.Code, w.Body.String(), 8-redirectBody.Len())
	}
}

func TestRawCDNURLDoesNotReachTransport(t *testing.T) {
	h := newHandler(transportFunc(func(*http.Request) (*http.Response, error) {
		t.Error("unissued URL reached upstream")
		return &http.Response{StatusCode: 404, Body: http.NoBody}, nil
	}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/proxy?url=https://a.fbcdn.net/unissued.jpg", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("raw URL returned %d", w.Code)
	}
}

func TestMediaReferenceIsOpaqueAndExpires(t *testing.T) {
	now := time.Unix(2000000000, 0)
	h := newHandler(transportFunc(func(*http.Request) (*http.Response, error) {
		t.Error("invalid reference reached upstream")
		return &http.Response{StatusCode: 404, Body: http.NoBody}, nil
	}))
	h.now = func() time.Time { return now }
	const target = "https://a.fbcdn.net/image.jpg?sig=private"
	path := h.Reference(target, true)
	if !strings.HasPrefix(path, "/proxy?ref=") || strings.Contains(path, "private") || strings.Contains(path, "fbcdn") {
		t.Fatal("media reference was missing or contained the destination")
	}
	ref := strings.TrimPrefix(path, "/proxy?ref=")
	if got := h.openReference(ref); got.target == nil || got.target.String() != target || !got.preview {
		t.Fatal("issued reference did not round-trip")
	}
	replacement := "A"
	if ref[0] == 'A' {
		replacement = "B"
	}
	for _, r := range []string{"/proxy?ref=" + replacement + ref[1:], path + "&preview=0"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", r, nil))
		if w.Code != http.StatusNotFound && w.Code != http.StatusBadRequest {
			t.Errorf("invalid reference returned %d", w.Code)
		}
	}
	now = now.Add(20 * time.Minute)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	if w.Code != http.StatusNotFound {
		t.Errorf("expired reference returned %d", w.Code)
	}
}

func TestMediaDownloadStreamsAsAttachment(t *testing.T) {
	const target = "https://a.fbcdn.net/object?sig=private"
	for _, tc := range []struct {
		name, kind, body, byteRange, contentRange, filename string
		status, want                                        int
	}{
		{name: "photo", kind: "image/jpeg", body: "photo", status: 200, want: 200, filename: "gramless-ABC123-02.jpg"},
		{name: "video resume", kind: "video/mp4", body: "234", byteRange: "bytes=2-4",
			contentRange: "bytes 2-4/9", status: 206, want: 206, filename: "gramless-ABC123-02.mp4"},
		{name: "unsupported", kind: "text/html", body: "<p>", status: 200, want: 502},
		{name: "oversized", kind: "video/mp4", body: "too many bytes", status: 200, want: 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHandlerWithLimits(transportFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() != target || r.Header.Get("Range") != tc.byteRange {
					t.Error("download changed the upstream media destination or range")
				}
				return &http.Response{
					StatusCode: tc.status, ContentLength: int64(len(tc.body)), Body: io.NopCloser(strings.NewReader(tc.body)),
					Header: http.Header{
						"Content-Type": {tc.kind}, "Content-Range": {tc.contentRange},
						"Content-Disposition": {`attachment; filename="upstream-name.bin"`},
					},
				}, nil
			}), Limits{MaxTransferBytes: 6})
			path := h.DownloadReference(target, "gramless-ABC123-02")
			if path == "" || strings.Contains(path, "private") || strings.Contains(path, "ABC123") {
				t.Fatal("expected an opaque download reference")
			}
			r := httptest.NewRequest("GET", path, nil)
			if tc.byteRange != "" {
				r.Header.Set("Range", tc.byteRange)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("download returned %d, want %d", w.Code, tc.want)
			}
			disposition := w.Header().Get("Content-Disposition")
			if tc.filename == "" {
				if disposition != "" {
					t.Errorf("error used attachment header %q", disposition)
				}
				return
			}
			kind, params, err := mime.ParseMediaType(disposition)
			if err != nil || kind != "attachment" || params["filename"] != tc.filename ||
				w.Body.String() != tc.body || w.Header().Get("Content-Range") != tc.contentRange {
				t.Fatalf("download headers %v, body %q", w.Header(), w.Body.String())
			}
		})
	}
}

func TestDownloadReferenceRejectsUnsafeFilename(t *testing.T) {
	if got := New().DownloadReference("https://a.fbcdn.net/image.jpg", "../name"); got != "" {
		t.Fatalf("issued a download reference for an unsafe filename")
	}
}

func TestPlaybackReferenceExpiresAtEarlierDeadline(t *testing.T) {
	now := time.Unix(2000000000, 0)
	h := newHandler(transportFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("expired playback reference reached upstream")
		return nil, nil
	}))
	h.now = func() time.Time { return now }
	path := h.ReferenceUntil("https://a.fbcdn.net/story.mp4", now.Add(time.Minute))
	now = now.Add(time.Minute)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("expired story media returned HTTP %d", w.Code)
	}
}

func TestFirstCDNRetryAfterPausesNewMediaFetches(t *testing.T) {
	now := time.Unix(1000, 0)
	calls := 0
	h := newHandler(transportFunc(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return &http.Response{StatusCode: http.StatusTooManyRequests, Body: http.NoBody,
				Header: http.Header{"Retry-After": {"90"}}}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, ContentLength: 3,
			Header: http.Header{"Content-Type": {"image/jpeg"}}, Body: io.NopCloser(strings.NewReader("img"))}, nil
	}))
	h.now = func() time.Time { return now }
	serve := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, h.Reference("https://a.fbcdn.net/media.jpg", false), nil))
		return w
	}
	{
		if w := serve(); w.Code != http.StatusTooManyRequests {
			t.Fatalf("upstream rate limit returned %d", w.Code)
		}
	}
	now = now.Add(10 * time.Second)
	if !h.Stats().MediaCooldownActive {
		t.Fatal("expected active CDN cooldown")
	}
	if w := serve(); w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), "instagram is temporarily limiting media requests from this gramless instance") || w.Header().Get("Retry-After") != "80" || calls != 1 {
		t.Fatalf("cooldown response = %d %v after %d upstream calls", w.Code, w.Header(), calls)
	}
	now = now.Add(80 * time.Second)
	if h.Stats().MediaCooldownActive {
		t.Fatal("expected expired CDN cooldown")
	}
	if w := serve(); w.Code != http.StatusOK || calls != 2 {
		t.Fatalf("expired cooldown response = %d after %d upstream calls", w.Code, calls)
	}
}
func TestRepeatedCDNRateLimitsPauseNewMediaFetches(t *testing.T) {
	now := time.Unix(1000, 0)
	calls := 0
	h := newHandler(transportFunc(func(*http.Request) (*http.Response, error) {
		calls++
		if calls <= 2 {
			return &http.Response{StatusCode: http.StatusTooManyRequests, Body: http.NoBody}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, ContentLength: 3,
			Header: http.Header{"Content-Type": {"image/jpeg"}}, Body: io.NopCloser(strings.NewReader("img"))}, nil
	}))
	h.now = func() time.Time { return now }
	serve := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, h.Reference("https://a.fbcdn.net/media.jpg", false), nil))
		return w
	}
	for i := 0; i < 2; i++ {
		if w := serve(); w.Code != http.StatusTooManyRequests {
			t.Fatalf("upstream rate limit returned %d", w.Code)
		}
	}
	now = now.Add(10 * time.Second)
	if !h.Stats().MediaCooldownActive {
		t.Fatal("expected active CDN cooldown")
	}
	if w := serve(); w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), "instagram is temporarily limiting media requests from this gramless instance") || w.Header().Get("Retry-After") != "51" && w.Header().Get("Retry-After") != "52" || calls != 2 {
		t.Fatalf("cooldown response = %d %v after %d upstream calls", w.Code, w.Header(), calls)
	}
	now = now.Add(62 * time.Second)
	if h.Stats().MediaCooldownActive {
		t.Fatal("expected expired CDN cooldown")
	}
	if w := serve(); w.Code != http.StatusOK || calls != 3 {
		t.Fatalf("expired cooldown response = %d after %d upstream calls", w.Code, calls)
	}
}

func TestUnavailableCDNMediaReturnsRefreshGuidance(t *testing.T) {
	for _, status := range []int{403, 404, 410} {
		h := newHandler(transportFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("upstream details"))}, nil
		}))
		w := httptest.NewRecorder()
		loadedAt := time.Now().Add(-time.Second)
		h.ServeHTTP(w, httptest.NewRequest("GET", h.Reference("https://a.fbcdn.net/expired.jpg", false), nil))
		if !h.MediaUnavailableSince("https://a.fbcdn.net/expired.jpg", loadedAt) ||
			h.MediaUnavailableSince("https://a.fbcdn.net/other.jpg", loadedAt) ||
			h.MediaUnavailableSince("https://a.fbcdn.net/expired.jpg", time.Now()) {
			t.Fatal("CDN rejection should mark only older metadata for the affected URL")
		}
		if w.Code != 410 || !strings.Contains(w.Body.String(), "fresh link") || strings.Contains(w.Body.String(), "upstream details") {
			t.Fatalf("CDN %d: got %d %q", status, w.Code, w.Body.String())
		}
	}
}

func TestMediaRejectionMetricsKeepReasonsSeparate(t *testing.T) {
	h := newHandler(transportFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {"https://example.test/private"}}, Body: http.NoBody}, nil
	}))
	if link := h.Reference("https://example.test/media", false); link != "" {
		t.Fatal("invalid CDN target got a reference")
	}
	for _, path := range []string{"/proxy?ref=broken", h.Reference("https://a.fbcdn.net/image.jpg", false)} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
	}
	data, err := json.Marshal(h.Stats())
	var stats map[string]any
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &stats); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"rejected_cdn_targets", "rejected_cdn_redirects", "rejected_media_references"} {
		if stats[key] != float64(1) {
			t.Errorf("%s = %v, want 1", key, stats[key])
		}
	}
}

func TestMediaAvailabilityDistinguishesCooldownAndCallerDeadline(t *testing.T) {
	h := newHandler(transportFunc(func(r *http.Request) (*http.Response, error) {
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"1"}}, Body: http.NoBody}, nil
	}))
	now := time.Unix(1000, 0)
	h.now = func() time.Time { return now }
	deadline, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	req, err := http.NewRequest(http.MethodGet, "https://a.fbcdn.net/image.jpg", nil)
	if err != nil {
		t.Fatal(err)
	}
	h.fetchMedia(req.WithContext(deadline))
	if state := h.Availability(); state != telemetry.Unknown {
		t.Errorf("caller deadline changed availability to %q", state)
	}
	h.fetchMedia(req)
	if state := h.Availability(); state != telemetry.Limited {
		t.Errorf("active cooldown state = %q", state)
	}
	now = now.Add(time.Second)
	if state := h.Availability(); state != telemetry.RateLimitObserved {
		t.Errorf("expired cooldown should show a historical limit, got %q", state)
	}
}
