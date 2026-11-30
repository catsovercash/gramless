// Package telemetry provides aggregate measurements for the metrics endpoint.
package telemetry

import (
	"math"
	"slices"
	"sync"
	"time"
)

type ResponseTiming struct {
	AverageMS float64 `json:"upstream_average_response_ms"`
	Samples   uint64  `json:"upstream_timed_responses"`
	P50MS     *int    `json:"upstream_p50_response_ms"`
	P95MS     *int    `json:"upstream_p95_response_ms"`
	P99MS     *int    `json:"upstream_p99_response_ms"`
}

// Bucket ceilings in milliseconds; a final bucket holds observations above them all.
var latencyCeilings = [...]int{1, 5, 10, 25, 50, 100, 250, 500, 1000, 2500, 5000, 10000, 30000, 60000, 120000}

// Latency records a running mean and bounded histogram without retaining individual requests.
type Latency struct {
	mu      sync.Mutex
	timing  ResponseTiming
	buckets [len(latencyCeilings) + 1]uint64
}

func (l *Latency) Observe(duration time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.timing.Samples++
	ms := float64(duration) / float64(time.Millisecond)
	l.timing.AverageMS += (ms - l.timing.AverageMS) / float64(l.timing.Samples)
	bucket, _ := slices.BinarySearchFunc(latencyCeilings[:], ms, func(ceiling int, observation float64) int {
		if float64(ceiling) < observation {
			return -1
		}
		return 1
	})
	l.buckets[bucket]++
}

func (l *Latency) Snapshot() ResponseTiming {
	l.mu.Lock()
	defer l.mu.Unlock()
	timing := l.timing
	timing.P50MS = l.percentile(.50)
	timing.P95MS = l.percentile(.95)
	timing.P99MS = l.percentile(.99)
	return timing
}

// percentile returns the nearest rank's bucket ceiling, or nil if there is no finite estimate.
func (l *Latency) percentile(fraction float64) *int {
	rank := uint64(math.Ceil(float64(l.timing.Samples) * fraction))
	if rank == 0 {
		return nil
	}
	var count uint64
	for i, ceiling := range latencyCeilings {
		count += l.buckets[i]
		if count >= rank {
			return &ceiling
		}
	}
	return nil
}
