package proxy

import (
	"crypto/sha256"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"gramless/internal/cache"
)

const (
	previewTTL        = 2 * time.Minute
	maxPreviewBytes   = 256 * 1024
	maxPreviewHeaders = 1024
	maxCachedPreviews = 128
	maxPreviewLoads   = 16
)

type previewImage struct {
	body          []byte
	contentType   string
	contentLength string
	acceptRanges  string
}

func (h *Handler) servePreviewImage(w http.ResponseWriter, image previewImage) {
	w.Header().Set("Content-Type", image.contentType)
	if image.contentLength != "" {
		w.Header().Set("Content-Length", image.contentLength)
	}
	if image.acceptRanges != "" {
		w.Header().Set("Accept-Ranges", image.acceptRanges)
	}
	w.WriteHeader(http.StatusOK)
	n, _ := w.Write(image.body)
	h.bytesServed.Add(uint64(n))
}

type previewLoad struct {
	done    chan struct{}
	image   previewImage
	expires time.Time
	failure mediaFailure
	retry   bool
}

type previewCache struct {
	entries *cache.Cache[previewImage]
	mu      sync.Mutex
	pending map[string]*previewLoad
	shared  uint64
	loads   uint64
}

func newPreviewCache() *previewCache {
	return &previewCache{
		entries: cache.New[previewImage](previewTTL, maxCachedPreviews),
		pending: make(map[string]*previewLoad),
	}
}

func (c *previewCache) lookup(key string) (previewImage, *previewLoad, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if image, ok := c.entries.Get(key); ok {
		return image, nil, false
	}
	if load, ok := c.pending[key]; ok {
		c.shared++
		return previewImage{}, load, false
	}
	if len(c.pending) >= maxPreviewLoads {
		return previewImage{}, nil, false
	}
	load := &previewLoad{done: make(chan struct{})}
	c.pending[key] = load
	c.loads++
	return previewImage{}, load, true
}

func (c *previewCache) finish(key string, load *previewLoad, image previewImage, expires time.Time, failure mediaFailure, retry bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ttl := time.Until(expires); ttl > 0 {
		c.entries.SetFor(key, image, ttl)
		load.image = image
		load.expires = expires
	}
	load.failure = failure
	load.retry = retry
	delete(c.pending, key)
	close(load.done)
}

func (c *previewCache) stats() cache.Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	stats := c.entries.Stats()
	stats.Shared = c.shared
	stats.Loads = c.loads
	return stats
}

func (h *Handler) servePreview(w http.ResponseWriter, req *http.Request) {
	// Keep signed media URLs out of retained cache keys.
	digest := sha256.Sum256([]byte(req.URL.String()))
	key := string(digest[:])
	for {
		image, load, leader := h.previews.lookup(key)
		if image.body != nil {
			h.servePreviewImage(w, image)
			return
		}
		if load == nil {
			h.serveMedia(w, req, "")
			return
		}
		if leader {
			h.fillPreview(w, req, key, load)
			return
		}
		select {
		case <-req.Context().Done():
			return
		case <-load.done:
			if time.Now().Before(load.expires) {
				h.servePreviewImage(w, load.image)
				return
			}
			if load.failure.status != 0 {
				load.failure.serve(w)
				return
			}
			if load.retry && req.Context().Err() == nil {
				continue
			}
		}
		h.serveMedia(w, req, "")
		return
	}
}

func (h *Handler) fillPreview(w http.ResponseWriter, req *http.Request, key string, load *previewLoad) {
	complete := func(image previewImage, expires time.Time, failure mediaFailure, retry bool) {
		if load != nil {
			h.previews.finish(key, load, image, expires, failure, retry)
			load = nil
		}
	}
	defer complete(previewImage{}, time.Time{}, mediaFailure{}, false)
	resp, failure := h.fetchMedia(req)
	var image previewImage
	var expires time.Time
	if failure.status == 0 {
		defer resp.Body.Close()
		// Redirect chains can have their own freshness and privacy rules.
		if resp.Request == nil || resp.Request.Response == nil {
			var err error
			image, expires, err = readPreview(resp)
			if err != nil {
				failure = mediaFailure{status: http.StatusBadGateway, message: "gramless could not read this preview from instagram. try again later."}
			}
		}
	}
	// A canceled leader cannot give its failure to a still-active visitor.
	sharedFailure := failure
	retry := failure.status != 0 && req.Context().Err() != nil
	if retry {
		sharedFailure = mediaFailure{}
	}
	complete(image, expires, sharedFailure, retry)
	switch {
	case failure.status != 0:
		failure.serve(w)
	case image.body != nil:
		h.servePreviewImage(w, image)
	default:
		h.streamMedia(w, req, resp)
	}
}

func readPreview(resp *http.Response) (previewImage, time.Time, error) {
	if resp.StatusCode != http.StatusOK || resp.ContentLength <= 0 || resp.ContentLength > maxPreviewBytes ||
		len(resp.Header.Values("Content-Range")) != 0 || len(resp.Header.Values("Set-Cookie")) != 0 ||
		len(resp.Trailer) != 0 {
		return previewImage{}, time.Time{}, nil
	}
	image := previewImage{
		contentType:   resp.Header.Get("Content-Type"),
		contentLength: resp.Header.Get("Content-Length"),
		acceptRanges:  resp.Header.Get("Accept-Ranges"),
	}
	if len(image.contentType)+len(image.contentLength)+len(image.acceptRanges) > maxPreviewHeaders ||
		!strings.HasPrefix(strings.ToLower(strings.TrimSpace(image.contentType)), "image/") {
		return previewImage{}, time.Time{}, nil
	}
	now := time.Now()
	ttl := previewFreshness(resp.Header, now)
	if ttl <= 0 {
		return previewImage{}, time.Time{}, nil
	}

	// The upstream transport frames the declared size. Require its EOF before
	// retaining the image, and bound the allocation even for a malformed body.
	size := int(resp.ContentLength)
	body := make([]byte, size+1)
	for n := 0; n < len(body); {
		read, err := resp.Body.Read(body[n:])
		n += read
		if err == io.EOF && n == size {
			image.body = body[:n]
			if len(resp.Trailer) != 0 {
				return image, time.Time{}, nil
			}
			image.contentType = strings.Clone(image.contentType)
			image.contentLength = strings.Clone(image.contentLength)
			image.acceptRanges = strings.Clone(image.acceptRanges)
			return image, now.Add(ttl), nil
		}
		if err != nil {
			break
		}
	}
	return previewImage{}, time.Time{}, io.ErrUnexpectedEOF
}

func previewFreshness(header http.Header, now time.Time) time.Duration {
	var size int
	for _, name := range []string{"Cache-Control", "Vary", "Date", "Age", "Expires"} {
		for _, value := range header.Values(name) {
			size += len(value)
			if size > maxPreviewHeaders {
				return 0
			}
		}
	}
	for _, name := range []string{"Date", "Age", "Expires"} {
		if len(header.Values(name)) > 1 {
			return 0
		}
	}

	for _, value := range header.Values("Vary") {
		for _, name := range strings.Split(value, ",") {
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "", "accept-encoding", "user-agent":
			default:
				return 0
			}
		}
	}

	// The local cap starts with the fetch. Explicit freshness can shorten it.
	var lifetime time.Duration
	var hasLifetime bool
	for _, value := range header.Values("Cache-Control") {
		for _, directive := range strings.Split(value, ",") {
			name, argument, _ := strings.Cut(strings.TrimSpace(directive), "=")
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "no-store", "private", "no-cache":
				return 0
			case "max-age", "s-maxage":
				duration, ok := deltaSeconds(strings.Trim(strings.TrimSpace(argument), `"`))
				if !ok {
					return 0
				}
				if !hasLifetime || duration < lifetime {
					lifetime, hasLifetime = duration, true
				}
			}
		}
	}

	date := now
	if value := header.Get("Date"); value != "" {
		var err error
		date, err = http.ParseTime(value)
		if err != nil {
			return 0
		}
	}
	age := max(now.Sub(date), 0)
	if value := header.Get("Age"); value != "" {
		seconds, ok := deltaSeconds(strings.TrimSpace(value))
		if !ok {
			return 0
		}
		age = max(age, seconds)
	}
	if !hasLifetime {
		if value := header.Get("Expires"); value != "" {
			expires, err := http.ParseTime(value)
			if err != nil {
				return 0
			}
			lifetime, hasLifetime = expires.Sub(date), true
		}
	}
	if !hasLifetime {
		return previewTTL
	}
	if age >= lifetime {
		return 0
	}
	return min(previewTTL, lifetime-age)
}

func deltaSeconds(value string) (time.Duration, bool) {
	const maxSeconds = uint64((1<<63 - 1) / time.Second)
	seconds, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return 0, false
	}
	return time.Duration(min(seconds, maxSeconds)) * time.Second, true
}
