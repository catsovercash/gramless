package web

import (
	"encoding/json"
	"net/http"
	"time"

	"gramless/internal/cache"
	"gramless/internal/instagram"
	"gramless/internal/proxy"
)

type metadataMetrics struct {
	RejectedRequests      uint64 `json:"rejected_requests"`
	ClientLimitRejections uint64 `json:"client_limit_rejections"`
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
	snapshot := struct {
		UptimeSeconds int64           `json:"uptime_seconds"`
		Metadata      metadataMetrics `json:"metadata"`
		Media         proxy.Stats     `json:"media"`
	}{
		UptimeSeconds: int64(time.Since(s.startedAt) / time.Second),
		Metadata: metadataMetrics{
			ClientLimitRejections: s.clientLimitRejections.Load(),
			Requests:              s.requests.Load(),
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
	snapshot.Metadata.RejectedRequests = snapshot.Metadata.ClientLimitRejections + rejections.Cooldown + rejections.QueueFull + rejections.Budget
	if reporter, ok := media.(interface{ Stats() proxy.Stats }); ok {
		snapshot.Media = reporter.Stats()
	}
	w.Header().Set("Content-Type", "application/json")
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	_ = encoder.Encode(snapshot)
}
