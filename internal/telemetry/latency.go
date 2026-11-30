// Package telemetry provides aggregate measurements for the metrics endpoint.
package telemetry

import (
	"sync"
	"time"
)

type ResponseTiming struct {
	AverageMS float64 `json:"upstream_average_response_ms"`
	Samples   uint64  `json:"upstream_timed_responses"`
}

// Latency records a running mean without retaining individual requests.
type Latency struct {
	mu     sync.Mutex
	timing ResponseTiming
}

func (l *Latency) Observe(duration time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.timing.Samples++
	ms := float64(duration) / float64(time.Millisecond)
	l.timing.AverageMS += (ms - l.timing.AverageMS) / float64(l.timing.Samples)
}

func (l *Latency) Snapshot() ResponseTiming {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.timing
}
