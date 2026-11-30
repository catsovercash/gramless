package web

import (
	"net/http"
	"time"

	"gramless/internal/telemetry"
)

type instanceStatus struct {
	Uptime          time.Duration
	Revision        string
	Metadata, Media telemetry.Availability
}

func (s *site) status(w http.ResponseWriter, _ *http.Request) {
	status := instanceStatus{
		Uptime:   time.Since(s.startedAt).Truncate(time.Second),
		Revision: s.cachePolicy.BuildRevision,
		Metadata: telemetry.Unknown,
		Media:    s.media.Availability(),
	}
	if reporter, ok := s.provider.(interface{ Availability() telemetry.Availability }); ok {
		status.Metadata = reporter.Availability()
	}
	s.render(w, http.StatusOK, pageData{Title: "instance status", Status: &status})
}
