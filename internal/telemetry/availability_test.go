package telemetry

import (
	"testing"
	"time"
)

func TestAvailabilityExpiresWithoutMoreProbes(t *testing.T) {
	var observations Observations
	now := time.Unix(1000, 0)
	if got := observations.Recent(now); got != Unknown {
		t.Fatalf("startup state = %q", got)
	}
	observations.Record(now, Responding)
	observations.Record(now.Add(-time.Second), Failed)
	if got := observations.Recent(now.Add(4 * time.Minute)); got != Responding {
		t.Fatalf("recent state = %q", got)
	}
	if got := observations.Recent(now.Add(5 * time.Minute)); got != Unknown {
		t.Fatalf("expired state = %q", got)
	}
}
