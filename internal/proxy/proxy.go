// Package proxy streams approved Instagram CDN media through the same origin.
package proxy

import (
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"gramless/internal/cache"
)

var (
	dnsLabel         = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	byteRange        = regexp.MustCompile(`^bytes=(?:[0-9]{1,20}-[0-9]{0,20}|-[0-9]{1,20})$`)
	partialRange     = regexp.MustCompile(`^bytes ([0-9]{1,19})-([0-9]{1,19})/([0-9]{1,19}|\*)$`)
	unsatisfiedRange = regexp.MustCompile(`^bytes \*/[0-9]{1,19}$`)
)

type Handler struct {
	client              *http.Client
	previews            *previewCache
	requests            atomic.Uint64
	upstreamRequests    atomic.Uint64
	upstreamRateLimited atomic.Uint64
}

// Stats contains aggregate media proxy activity.
type Stats struct {
	Requests            uint64      `json:"requests"`
	UpstreamRequests    uint64      `json:"upstream_requests"`
	UpstreamRateLimited uint64      `json:"upstream_429"`
	Cache               cache.Stats `json:"cache"`
}

func (h *Handler) Stats() Stats {
	return Stats{
		Requests:            h.requests.Load(),
		UpstreamRequests:    h.upstreamRequests.Load(),
		UpstreamRateLimited: h.upstreamRateLimited.Load(),
		Cache:               h.previews.stats(),
	}
}

func New() *Handler {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = dialPublic
	transport.DisableCompression = true
	transport.ResponseHeaderTimeout = 10 * time.Second
	return newHandler(transport)
}

func newHandler(transport http.RoundTripper) *Handler {
	h := &Handler{previews: newPreviewCache()}
	h.client = &http.Client{
		Transport: countedTransport{transport: transport, handler: h},
		Timeout:   90 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 || !allowed(req.URL) {
				return http.ErrUseLastResponse
			}
			req.Header.Del("Referer")
			return nil
		},
	}
	return h
}

type countedTransport struct {
	transport http.RoundTripper
	handler   *Handler
}

func (t countedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.handler.upstreamRequests.Add(1)
	resp, err := t.transport.RoundTrip(req)
	if resp != nil && resp.StatusCode == http.StatusTooManyRequests {
		t.handler.upstreamRateLimited.Add(1)
	}
	return resp, err
}

// URL converts an approved origin URL to a relative media proxy URL.
func URL(raw string) string {
	if IsAllowedURL(raw) {
		return "/proxy?url=" + url.QueryEscape(raw)
	}
	return ""
}

// PreviewURL marks an avatar or grid thumbnail as eligible for server-side caching.
func PreviewURL(raw string) string {
	if proxyURL := URL(raw); proxyURL != "" {
		return proxyURL + "&preview=1"
	}
	return ""
}

// IsAllowedURL reports whether a target is eligible for media proxying.
func IsAllowedURL(raw string) bool {
	target, err := url.Parse(raw)
	return err == nil && allowed(target)
}

func allowed(u *url.URL) bool {
	if u.Scheme != "https" || u.Opaque != "" || u.User != nil || u.Fragment != "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if len(host) > 253 || (!strings.EqualFold(u.Host, host) && !strings.EqualFold(u.Host, host+":443")) {
		return false
	}
	if !(host == "cdninstagram.com" || strings.HasSuffix(host, ".cdninstagram.com") ||
		host == "fbcdn.net" || strings.HasSuffix(host, ".fbcdn.net")) {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if !dnsLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.requests.Add(1)
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox; frame-ancestors 'none'")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "private, no-store")

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method not allowed.", http.StatusMethodNotAllowed)
		return
	}
	query := r.URL.Query()
	target, err := url.Parse(query.Get("url"))
	if err != nil || !allowed(target) {
		http.Error(w, "Invalid media URL.", http.StatusBadRequest)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target.String(), nil)
	if err != nil {
		http.Error(w, "Invalid media URL.", http.StatusBadRequest)
		return
	}
	req.Header.Set("User-Agent", "Gramless/1.0")
	req.Header.Set("Accept-Encoding", "identity")
	if r.Method == http.MethodGet && r.Header.Get("Range") != "" {
		if ranges := r.Header.Values("Range"); len(ranges) == 1 && byteRange.MatchString(ranges[0]) {
			req.Header.Set("Range", ranges[0])
		} else {
			http.Error(w, "Invalid byte range.", http.StatusBadRequest)
			return
		}
	}

	if r.Method == http.MethodGet && len(r.Header.Values("Range")) == 0 && query.Get("preview") == "1" {
		h.servePreview(w, req)
		return
	}
	h.serveMedia(w, req)
}

type mediaFailure struct {
	status       int
	message      string
	contentRange string
}

func (f mediaFailure) serve(w http.ResponseWriter) {
	if f.contentRange != "" {
		w.Header().Set("Content-Range", f.contentRange)
	}
	http.Error(w, f.message, f.status)
}

func (h *Handler) serveMedia(w http.ResponseWriter, req *http.Request) {
	resp, failure := h.fetchMedia(req)
	if failure.status != 0 {
		failure.serve(w)
		return
	}
	defer resp.Body.Close()
	streamMedia(w, req, resp)
}

func (h *Handler) fetchMedia(req *http.Request) (*http.Response, mediaFailure) {
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, mediaFailure{status: http.StatusBadGateway, message: "Media unavailable."}
	}
	if failure := validateMedia(req, resp); failure.status != 0 {
		resp.Body.Close()
		return nil, failure
	}
	return resp, mediaFailure{}
}

func validateMedia(req *http.Request, resp *http.Response) mediaFailure {
	contentRange := resp.Header.Get("Content-Range")
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusPartialContent:
		if req.Header.Get("Range") == "" || !validPartialRange(contentRange) {
			return mediaFailure{status: http.StatusBadGateway, message: "Invalid upstream byte range."}
		}
	case http.StatusRequestedRangeNotSatisfiable:
		if !unsatisfiedRange.MatchString(contentRange) {
			contentRange = ""
		}
		return mediaFailure{status: resp.StatusCode, message: "Range unavailable.", contentRange: contentRange}
	case http.StatusNotFound, http.StatusGone, http.StatusTooManyRequests:
		return mediaFailure{status: resp.StatusCode, message: "Media unavailable."}
	default:
		return mediaFailure{status: http.StatusBadGateway, message: "Media unavailable."}
	}
	contentType := resp.Header.Get("Content-Type")
	encoding := resp.Header.Get("Content-Encoding")
	if !mediaTypeAllowed(contentType) || (encoding != "" && !strings.EqualFold(encoding, "identity")) {
		failure := mediaFailure{status: http.StatusBadGateway, message: "Unsupported media response."}
		if resp.StatusCode == http.StatusPartialContent {
			failure.contentRange = contentRange
		}
		return failure
	}
	return mediaFailure{}
}

func streamMedia(w http.ResponseWriter, req *http.Request, resp *http.Response) {
	if resp.StatusCode == http.StatusPartialContent {
		copyHeader(w.Header(), resp.Header, "Content-Range")
	}
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	for _, name := range []string{"Content-Length", "Accept-Ranges"} {
		copyHeader(w.Header(), resp.Header, name)
	}
	w.WriteHeader(resp.StatusCode)
	if req.Method == http.MethodGet {
		if _, err := io.Copy(w, resp.Body); err != nil {
			// Abort a partial stream so an incomplete body is never marked complete.
			panic(http.ErrAbortHandler)
		}
	}
}

func validPartialRange(value string) bool {
	parts := partialRange.FindStringSubmatch(value)
	if parts == nil {
		return false
	}
	start, startErr := strconv.ParseInt(parts[1], 10, 64)
	end, endErr := strconv.ParseInt(parts[2], 10, 64)
	if startErr != nil || endErr != nil || start > end {
		return false
	}
	if parts[3] == "*" {
		return true
	}
	length, err := strconv.ParseInt(parts[3], 10, 64)
	return err == nil && end < length
}

func copyHeader(dst, src http.Header, name string) {
	if value := src.Get(name); value != "" {
		dst.Set(name, value)
	}
}

func mediaTypeAllowed(raw string) bool {
	kind, _, err := mime.ParseMediaType(raw)
	if err != nil {
		return false
	}
	switch kind {
	case "image/jpeg", "image/png", "image/gif", "image/webp", "image/avif", "image/heic",
		"image/heif", "video/mp4", "video/webm", "video/quicktime", "video/ogg":
		return true
	default:
		return false
	}
}
