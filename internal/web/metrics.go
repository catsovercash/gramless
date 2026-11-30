package web

import (
	"encoding/json"
	"net/http"

	"gramless/internal/cache"
	"gramless/internal/instagram"
	"gramless/internal/proxy"
)

type metadataMetrics struct {
	instagram.FetchStats
	Requests       uint64      `json:"requests"`
	Response429    uint64      `json:"response_429"`
	ProfileCache   cache.Stats `json:"profile_cache"`
	PostCache      cache.Stats `json:"post_cache"`
	OlderCache     cache.Stats `json:"older_cache"`
	HighlightCache cache.Stats `json:"highlight_cache"`
}

func (s *site) serveMetrics(w http.ResponseWriter, media http.Handler) {
	snapshot := struct {
		Metadata metadataMetrics `json:"metadata"`
		Media    proxy.Stats     `json:"media"`
	}{
		Metadata: metadataMetrics{
			Requests:       s.requests.Load(),
			Response429:    s.limited.Load(),
			ProfileCache:   s.profiles.stats(),
			PostCache:      s.posts.Stats(),
			OlderCache:     s.older.Stats(),
			HighlightCache: s.highlights.Stats(),
		},
	}
	if reporter, ok := s.provider.(interface{ Stats() instagram.FetchStats }); ok {
		snapshot.Metadata.FetchStats = reporter.Stats()
	}
	if reporter, ok := media.(interface{ Stats() proxy.Stats }); ok {
		snapshot.Media = reporter.Stats()
	}
	w.Header().Set("Content-Type", "application/json")
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	_ = encoder.Encode(snapshot)
}
