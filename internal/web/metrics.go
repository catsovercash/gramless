package web

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"gramless/internal/cache"
	"gramless/internal/instagram"
	"gramless/internal/proxy"
)

type metricsAuth struct {
	required bool
	digest   [sha256.Size]byte
}

func newMetricsAuth(token string) metricsAuth {
	return metricsAuth{required: token != "", digest: sha256.Sum256([]byte(token))}
}

func (auth metricsAuth) allows(r *http.Request) bool {
	if !auth.required {
		return true
	}
	headers := r.Header.Values("Authorization")
	if len(headers) != 1 {
		return false
	}
	scheme, token, found := strings.Cut(headers[0], " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	digest := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(auth.digest[:], digest[:]) == 1
}

type metadataMetrics struct {
	MediaRevalidations      uint64 `json:"media_revalidations"`
	IncomingRequests        uint64 `json:"incoming_requests"`
	AdmittedRequests        uint64 `json:"admitted_requests"`
	RejectedUpstreamFetches uint64 `json:"rejected_upstream_fetches"`
	RejectedRequests        uint64 `json:"rejected_requests"`
	ClientLimitRejections   uint64 `json:"client_limit_rejections"`
	instagram.FetchStats
	Requests        uint64      `json:"requests"`
	Response429     uint64      `json:"response_429"`
	LatestGridCache cache.Stats `json:"latest_grid_cache"`
	ProfileCache    cache.Stats `json:"profile_cache"`
	PostCache       cache.Stats `json:"post_cache"`
	OlderCache      cache.Stats `json:"older_cache"`
	HighlightCache  cache.Stats `json:"highlight_cache"`
}

func (s *site) serveMetrics(w http.ResponseWriter, media http.Handler) {
	admitted := s.requests.Load()
	snapshot := struct {
		BuildRevision    string          `json:"build_revision,omitempty"`
		IncomingRequests uint64          `json:"incoming_requests"`
		UptimeSeconds    int64           `json:"uptime_seconds"`
		Metadata         metadataMetrics `json:"metadata"`
		Media            proxy.Stats     `json:"media"`
	}{
		BuildRevision:    s.cachePolicy.BuildRevision,
		IncomingRequests: s.incoming.Load(),
		UptimeSeconds:    int64(time.Since(s.startedAt) / time.Second),
		Metadata: metadataMetrics{
			MediaRevalidations:    s.mediaRevalidations.Load(),
			ClientLimitRejections: s.clientLimitRejections.Load(),
			Requests:              admitted,
			AdmittedRequests:      admitted,
			IncomingRequests:      s.metadataIncoming.Load(),
			Response429:           s.limited.Load(),
			ProfileCache:          s.profiles.stats(),
			LatestGridCache:       s.profiles.latest.Stats(),
			PostCache:             s.posts.Stats(),
			OlderCache:            s.older.Stats(),
			HighlightCache:        s.highlights.Stats(),
		},
	}
	if reporter, ok := s.provider.(interface{ Stats() instagram.FetchStats }); ok {
		snapshot.Metadata.FetchStats = reporter.Stats()
	}
	rejections := snapshot.Metadata.ThrottleRejections
	snapshot.Metadata.RejectedUpstreamFetches = rejections.Cooldown + rejections.QueueFull + rejections.Budget
	snapshot.Metadata.RejectedRequests = snapshot.Metadata.ClientLimitRejections + snapshot.Metadata.RejectedUpstreamFetches
	if reporter, ok := media.(interface{ Stats() proxy.Stats }); ok {
		snapshot.Media = reporter.Stats()
	}
	w.Header().Set("Content-Type", "application/json")
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	_ = encoder.Encode(snapshot)
}
