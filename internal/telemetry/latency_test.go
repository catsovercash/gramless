package telemetry

import (
	"encoding/json"
	"sync"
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
	if stats := l.Snapshot(); stats.AverageMS != 2 || stats.Samples != 3 {
		t.Fatalf("stats = %+v", stats)
	}
}

func TestLatencyPercentilesWithConcurrentObservations(t *testing.T) {
	var recorder Latency
	snapshotJSON := func() map[string]any {
		t.Helper()
		data, err := json.Marshal(recorder.Snapshot())
		var result map[string]any
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	for _, key := range []string{"upstream_p50_response_ms", "upstream_p95_response_ms", "upstream_p99_response_ms"} {
		if value, exists := snapshotJSON()[key]; !exists || value != nil {
			t.Fatalf("empty %s: %v, exists=%v", key, value, exists)
		}
	}
	var workers sync.WaitGroup
	for _, group := range []struct{ count, ms int }{{90, 10}, {8, 100}, {2, 1000}} {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for range group.count {
				recorder.Observe(time.Duration(group.ms) * time.Millisecond)
			}
		}()
	}
	workers.Wait()
	stats := snapshotJSON()
	for key, want := range map[string]float64{
		"upstream_p50_response_ms": 10, "upstream_p95_response_ms": 100, "upstream_p99_response_ms": 1000,
	} {
		if stats[key] != want {
			t.Errorf("%s = %v, want %v", key, stats[key], want)
		}
	}
}
