// Package proxy streams approved Instagram CDN media through the same origin.
package proxy

import (
	"context"
	"crypto/cipher"
	"crypto/sha256"
	"errors"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gramless/internal/cache"
	"gramless/internal/retry"
	"gramless/internal/telemetry"
)

var (
	dnsLabel         = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	byteRange        = regexp.MustCompile(`^bytes=([0-9]{1,19})-([0-9]{0,19})$|^bytes=-([0-9]{1,19})$`)
	partialRange     = regexp.MustCompile(`^bytes ([0-9]{1,19})-([0-9]{1,19})/([0-9]{1,19}|\*)$`)
	unsatisfiedRange = regexp.MustCompile(`^bytes \*/[0-9]{1,19}$`)
)

const mediaCooldown = time.Minute

type Handler struct {
	observations          telemetry.Observations
	rejectedCDNTargets    atomic.Uint64
	rejectedCDNRedirects  atomic.Uint64
	rejectedReferences    atomic.Uint64
	cdnMu                 sync.Mutex
	cdnPreviousLimit      bool
	cdnResumeAt           time.Time
	client                *http.Client
	references            cipher.AEAD
	now                   func() time.Time
	streams               chan struct{}
	maxTransferBytes      int64
	previews              *previewCache
	unavailableMu         sync.Mutex
	unavailable           *cache.Cache[time.Time]
	requests              atomic.Uint64
	upstreamRequests      atomic.Uint64
	admittedFetches       atomic.Uint64
	cooldownRejections    atomic.Uint64
	upstreamRateLimited   atomic.Uint64
	bytesServed           atomic.Uint64
	streamLimitRejections atomic.Uint64
	latency               telemetry.Latency
}

// Stats contains aggregate media proxy activity.
type Stats struct {
	RejectedCDNTargets      uint64 `json:"rejected_cdn_targets"`
	RejectedCDNRedirects    uint64 `json:"rejected_cdn_redirects"`
	RejectedReferences      uint64 `json:"rejected_media_references"`
	IncomingRequests        uint64 `json:"incoming_requests"`
	AdmittedUpstreamFetches uint64 `json:"admitted_upstream_fetches"`
	RejectedUpstreamFetches uint64 `json:"rejected_upstream_fetches"`
	MediaCooldownActive     bool   `json:"media_cooldown_active"`
	telemetry.ResponseTiming
	Requests              uint64      `json:"requests"`
	UpstreamRequests      uint64      `json:"upstream_requests"`
	UpstreamRateLimited   uint64      `json:"upstream_429"`
	BytesServed           uint64      `json:"bytes_served"`
	ActiveStreams         int         `json:"active_streams"`
	StreamLimitRejections uint64      `json:"stream_limit_rejections"`
	Cache                 cache.Stats `json:"cache"`
}

func (h *Handler) Stats() Stats {
	requests := h.requests.Load()
	streamRejections := h.streamLimitRejections.Load()
	return Stats{
		RejectedCDNTargets:      h.rejectedCDNTargets.Load(),
		RejectedCDNRedirects:    h.rejectedCDNRedirects.Load(),
		RejectedReferences:      h.rejectedReferences.Load(),
		IncomingRequests:        requests,
		AdmittedUpstreamFetches: h.admittedFetches.Load(),
		RejectedUpstreamFetches: streamRejections + h.cooldownRejections.Load(),
		MediaCooldownActive:     h.mediaCooldownFailure().status != 0,
		ResponseTiming:          h.latency.Snapshot(),
		Requests:                requests,
		UpstreamRequests:        h.upstreamRequests.Load(),
		UpstreamRateLimited:     h.upstreamRateLimited.Load(),
		BytesServed:             h.bytesServed.Load(),
		ActiveStreams:           len(h.streams),
		StreamLimitRejections:   streamRejections,
		Cache:                   h.previews.stats(),
	}
}

const (
	DefaultConcurrentStreams = 16
	DefaultMaxTransferBytes  = 64 << 20
)

// Limits applies per instance and per upstream GET response, respectively.
type Limits struct {
	ConcurrentStreams int
	MaxTransferBytes  int64
}

func New() *Handler {
	return NewWithLimits(Limits{})
}

// NewWithLimits creates a proxy. Nonpositive fields use the defaults.
func NewWithLimits(limits Limits) *Handler {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = newPublicDialer().dial
	transport.DisableCompression = true
	transport.ResponseHeaderTimeout = 10 * time.Second
	return newHandlerWithLimits(transport, limits)
}

func newHandler(transport http.RoundTripper) *Handler {
	return newHandlerWithLimits(transport, Limits{})
}

func newHandlerWithLimits(transport http.RoundTripper, limits Limits) *Handler {
	if limits.ConcurrentStreams <= 0 {
		limits.ConcurrentStreams = DefaultConcurrentStreams
	}
	if limits.MaxTransferBytes <= 0 {
		limits.MaxTransferBytes = DefaultMaxTransferBytes
	}
	h := &Handler{
		previews: newPreviewCache(), streams: make(chan struct{}, limits.ConcurrentStreams),
		unavailable:      cache.New[time.Time](referenceTTL, 4096),
		maxTransferBytes: limits.MaxTransferBytes, references: newReferenceCipher(), now: time.Now,
	}
	h.client = &http.Client{
		Transport: countedTransport{transport: transport, handler: h},
		Timeout:   90 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 || !allowed(req.URL) {
				h.rejectedCDNRedirects.Add(1)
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
	started := time.Now()
	resp, err := t.transport.RoundTrip(req)
	if err == nil && resp != nil {
		t.handler.latency.Observe(time.Since(started))
	}
	if resp != nil && resp.StatusCode == http.StatusTooManyRequests {
		t.handler.upstreamRateLimited.Add(1)
	}
	if err == nil && resp != nil && resp.Body != nil && resp.StatusCode >= 300 && resp.StatusCode < 400 {
		// net/http can read redirect bodies while following a Location.
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.LimitReader(resp.Body, t.handler.maxTransferBytes), resp.Body}
	}
	return resp, err
}

// IsAllowedURL reports whether a target is eligible for media proxying.
func IsAllowedURL(raw string) bool {
	if len(raw) > maxMediaURLBytes {
		return false
	}
	target, err := url.Parse(raw)
	return err == nil && allowed(target)
}

// AcceptTarget validates a provider-supplied URL and counts rejected nonempty targets.
func (h *Handler) AcceptTarget(raw string) bool {
	if IsAllowedURL(raw) {
		return true
	}
	if raw != "" {
		h.rejectedCDNTargets.Add(1)
	}
	return false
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
		http.Error(w, "method not allowed.", http.StatusMethodNotAllowed)
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(query) != 1 || len(query["ref"]) != 1 {
		http.Error(w, "open the post or highlight to get a media link.", http.StatusBadRequest)
		return
	}
	ref := h.openReference(query.Get("ref"))
	if ref.target == nil {
		h.rejectedReferences.Add(1)
		http.Error(w, "this media link is invalid or expired. reopen the post or highlight to get a new link.", http.StatusNotFound)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, ref.target.String(), nil)
	if err != nil {
		http.Error(w, "gramless could not use this media link. reopen the post or highlight.", http.StatusBadRequest)
		return
	}
	req.Header.Set("User-Agent", "Gramless/1.0")
	req.Header.Set("Accept-Encoding", "identity")
	if ranges := r.Header.Values("Range"); r.Method == http.MethodGet && len(ranges) > 0 {
		if len(ranges) != 1 {
			http.Error(w, "the requested part of the media is invalid. reopen the post and try again.", http.StatusBadRequest)
			return
		}
		value := boundedRange(ranges[0], h.maxTransferBytes)
		if value == "" {
			http.Error(w, "the requested part of the media is invalid. reopen the post and try again.", http.StatusBadRequest)
			return
		}
		req.Header.Set("Range", value)
	}

	if r.Method == http.MethodGet && len(r.Header.Values("Range")) == 0 && ref.preview {
		h.servePreview(w, req)
		return
	}
	h.serveMedia(w, req, ref.downloadName)
}

type mediaFailure struct {
	status       int
	message      string
	contentRange string
	retryAfter   string
}

func (f mediaFailure) serve(w http.ResponseWriter) {
	if f.status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "2")
	}
	if f.retryAfter != "" {
		w.Header().Set("Retry-After", f.retryAfter)
	}
	if f.contentRange != "" {
		w.Header().Set("Content-Range", f.contentRange)
	}
	http.Error(w, f.message, f.status)
}

func (h *Handler) serveMedia(w http.ResponseWriter, req *http.Request, downloadName string) {
	resp, failure := h.fetchMedia(req)
	if failure.status != 0 {
		failure.serve(w)
		return
	}
	defer resp.Body.Close()
	if downloadName != "" {
		filename := downloadName + mediaExtension(resp.Header.Get("Content-Type"))
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	}
	h.streamMedia(w, req, resp)
}

type mediaBody struct {
	io.ReadCloser
	release func()
}

func (b mediaBody) Close() error {
	defer b.release()
	return b.ReadCloser.Close()
}

// Availability describes recent CDN responses without fetching from the CDN.
func (h *Handler) Availability() telemetry.Availability {
	if h.mediaCooldownFailure().status != 0 {
		return telemetry.Limited
	}
	return h.observations.Recent(h.now())
}

func (h *Handler) mediaCooldownFailure() mediaFailure {
	h.cdnMu.Lock()
	defer h.cdnMu.Unlock()
	return mediaCooldownResponse(h.cdnResumeAt.Sub(h.now()))
}

func mediaCooldownResponse(remaining time.Duration) mediaFailure {
	if remaining <= 0 {
		return mediaFailure{}
	}
	seconds := remaining / time.Second
	if remaining%time.Second != 0 {
		seconds++
	}
	return mediaFailure{status: http.StatusTooManyRequests, message: "instagram is temporarily limiting media requests from this gramless instance. try again shortly.",
		retryAfter: strconv.FormatInt(int64(seconds), 10)}
}

func (h *Handler) observeCDNResponse(resp *http.Response) mediaFailure {
	h.cdnMu.Lock()
	defer h.cdnMu.Unlock()
	if resp.StatusCode != http.StatusTooManyRequests {
		h.cdnPreviousLimit = false
		return mediaFailure{}
	}
	now := h.now()
	deadline, valid := retry.AfterDeadline(now, resp.Header.Get("Retry-After"))
	if !valid && h.cdnPreviousLimit {
		deadline = now.Add(retry.WithJitter(mediaCooldown, mediaCooldown+2*time.Second))
	}
	if deadline.After(h.cdnResumeAt) {
		h.cdnResumeAt = deadline
	}
	h.cdnPreviousLimit = true
	if h.cdnResumeAt.After(deadline) {
		deadline = h.cdnResumeAt
	}
	return mediaCooldownResponse(deadline.Sub(now))
}

func (h *Handler) fetchMedia(req *http.Request) (*http.Response, mediaFailure) {
	if failure := h.mediaCooldownFailure(); failure.status != 0 {
		h.cooldownRejections.Add(1)
		return nil, failure
	}
	select {
	case h.streams <- struct{}{}:
	default:
		h.streamLimitRejections.Add(1)
		return nil, mediaFailure{status: http.StatusServiceUnavailable, message: "this gramless instance is handling too many media requests at once. try again shortly."}
	}
	h.admittedFetches.Add(1)
	release := func() { <-h.streams }
	resp, err := h.client.Do(req)
	if err != nil {
		if !errors.Is(req.Context().Err(), context.Canceled) {
			h.observations.Record(h.now(), telemetry.Failed)
		}
		release()
		return nil, mediaFailure{status: http.StatusBadGateway, message: "gramless could not load this media from instagram. try again later."}
	}
	resp.Body = mediaBody{ReadCloser: resp.Body, release: release}
	if resp.StatusCode == http.StatusTooManyRequests {
		h.observations.Record(h.now(), telemetry.Limited)
	} else if resp.StatusCode >= 500 {
		h.observations.Record(h.now(), telemetry.Failed)
	}
	if failure := h.observeCDNResponse(resp); failure.status != 0 {
		resp.Body.Close()
		return nil, failure
	}
	if failure := h.validateMedia(req, resp); failure.status != 0 {
		resp.Body.Close()
		return nil, failure
	}
	h.observations.Record(h.now(), telemetry.Responding)
	return resp, mediaFailure{}
}

// MediaUnavailableSince reports a recent CDN rejection of a provider-supplied URL.
func (h *Handler) MediaUnavailableSince(raw string, loadedAt time.Time) bool {
	if raw == "" {
		return false
	}
	digest := sha256.Sum256([]byte(raw))
	when, ok := h.unavailable.Get(string(digest[:]))
	return ok && when.After(loadedAt)
}

func (h *Handler) recordUnavailableMedia(raw string) {
	digest := sha256.Sum256([]byte(raw))
	key := string(digest[:])
	h.unavailableMu.Lock()
	defer h.unavailableMu.Unlock()
	if _, exists := h.unavailable.Get(key); !exists {
		h.unavailable.Set(key, h.now())
	}
}

func (h *Handler) validateMedia(req *http.Request, resp *http.Response) mediaFailure {
	contentRange := resp.Header.Get("Content-Range")
	size := resp.ContentLength
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusPartialContent:
		span, ok := partialRangeSize(contentRange, req.Header.Get("Range"))
		if !ok || (size >= 0 && size != span) {
			return mediaFailure{status: http.StatusBadGateway, message: "instagram returned an unexpected part of the media. reopen the post and try again."}
		}
		size = span
		resp.ContentLength = span
	case http.StatusRequestedRangeNotSatisfiable:
		if !unsatisfiedRange.MatchString(contentRange) {
			contentRange = ""
		}
		return mediaFailure{status: resp.StatusCode, message: "that part of the media is unavailable. reload the post before seeking again.", contentRange: contentRange}
	case http.StatusForbidden, http.StatusNotFound, http.StatusGone:
		h.recordUnavailableMedia(req.URL.String())
		return mediaFailure{status: http.StatusGone, message: "instagram rejected this media link. reopen the post or highlight so gramless can check for a fresh link."}
	case http.StatusTooManyRequests:
		return mediaFailure{status: resp.StatusCode, message: "instagram is temporarily limiting media requests from this gramless instance. try again shortly."}
	default:
		return mediaFailure{status: http.StatusBadGateway, message: "gramless could not load this media from instagram. try again later."}
	}
	if req.Method == http.MethodGet && size > h.maxTransferBytes {
		return mediaFailure{status: http.StatusBadGateway, message: "this file is larger than this gramless instance allows."}
	}
	contentType := resp.Header.Get("Content-Type")
	encoding := resp.Header.Get("Content-Encoding")
	if mediaExtension(contentType) == "" || (encoding != "" && !strings.EqualFold(encoding, "identity")) {
		failure := mediaFailure{status: http.StatusBadGateway, message: "instagram returned media in a format gramless cannot serve."}
		if resp.StatusCode == http.StatusPartialContent {
			failure.contentRange = contentRange
		}
		return failure
	}
	return mediaFailure{}
}

func (h *Handler) streamMedia(w http.ResponseWriter, req *http.Request, resp *http.Response) {
	if resp.StatusCode == http.StatusPartialContent {
		copyHeader(w.Header(), resp.Header, "Content-Range")
	}
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	for _, name := range []string{"Content-Length", "Accept-Ranges"} {
		copyHeader(w.Header(), resp.Header, name)
	}
	w.WriteHeader(resp.StatusCode)
	if req.Method != http.MethodGet {
		return
	}

	limit := h.maxTransferBytes
	if resp.ContentLength >= 0 {
		limit = min(limit, resp.ContentLength)
	}
	body := &io.LimitedReader{R: resp.Body, N: limit}
	written, err := io.Copy(w, body)
	h.bytesServed.Add(uint64(written))
	if err != nil || (resp.ContentLength >= 0 && written != resp.ContentLength) {
		panic(http.ErrAbortHandler)
	}
	if body.N == 0 {
		// Read at most one extra byte to distinguish exact-size and oversized bodies.
		if _, err := io.CopyN(io.Discard, resp.Body, 1); err != io.EOF {
			panic(http.ErrAbortHandler)
		}
	}
}

func boundedRange(value string, limit int64) string {
	parts := byteRange.FindStringSubmatch(value)
	if parts == nil {
		return ""
	}
	if parts[3] != "" {
		suffix, err := strconv.ParseInt(parts[3], 10, 64)
		if err != nil || suffix == 0 {
			return ""
		}
		return "bytes=-" + strconv.FormatInt(min(suffix, limit), 10)
	}
	start, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return ""
	}
	end := start + min(limit-1, math.MaxInt64-start)
	if parts[2] != "" {
		requestedEnd, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil || requestedEnd < start {
			return ""
		}
		end = min(end, requestedEnd)
	}
	return "bytes=" + strconv.FormatInt(start, 10) + "-" + strconv.FormatInt(end, 10)
}

func partialRangeSize(value, requested string) (int64, bool) {
	parts := partialRange.FindStringSubmatch(value)
	bounds := byteRange.FindStringSubmatch(requested)
	if parts == nil || bounds == nil {
		return 0, false
	}
	start, startErr := strconv.ParseInt(parts[1], 10, 64)
	end, endErr := strconv.ParseInt(parts[2], 10, 64)
	if startErr != nil || endErr != nil || start > end || end-start == math.MaxInt64 {
		return 0, false
	}
	var length int64
	if parts[3] != "*" {
		var err error
		length, err = strconv.ParseInt(parts[3], 10, 64)
		if err != nil || end >= length {
			return 0, false
		}
	}
	span := end - start + 1
	// The request header was normalized to numeric bounds by boundedRange.
	if bounds[3] != "" {
		suffix, _ := strconv.ParseInt(bounds[3], 10, 64)
		return span, span <= suffix && start >= length-suffix
	}
	first, _ := strconv.ParseInt(bounds[1], 10, 64)
	last, _ := strconv.ParseInt(bounds[2], 10, 64)
	return span, start >= first && end <= last
}

func copyHeader(dst, src http.Header, name string) {
	if value := src.Get(name); value != "" {
		dst.Set(name, value)
	}
}

func mediaExtension(raw string) string {
	kind, _, err := mime.ParseMediaType(raw)
	if err != nil {
		return ""
	}
	switch kind {
	case "image/jpeg":
		return ".jpg"
	case "video/quicktime":
		return ".mov"
	case "video/ogg":
		return ".ogv"
	case "image/png", "image/gif", "image/webp", "image/avif", "image/heic", "image/heif", "video/mp4", "video/webm":
		_, subtype, _ := strings.Cut(kind, "/")
		return "." + subtype
	default:
		return ""
	}
}
