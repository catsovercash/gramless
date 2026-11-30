package telemetry

import (
	"testing"
	"time"
)

func TestLatencyAverageAndSamples(t *testing.T) {
	var l Latency
	if stats := l.Snapshot(); stats != (ResponseTiming{}) {
		t.Fatalf("empty stats = %+v", stats)
	}
	l.Observe(500 * time.Microsecond)
	l.Observe(1500 * time.Microsecond)
	l.Observe(4 * time.Millisecond)
	if stats := l.Snapshot(); stats != (ResponseTiming{AverageMS: 2, Samples: 3}) {
		t.Fatalf("stats = %+v", stats)
	}
}
