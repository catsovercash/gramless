package instagram

import (
	"errors"
	"testing"
	"time"
)

func TestRollingBudgetExpiresIndividualRequests(t *testing.T) {
	gate := newRequestThrottle(ThrottleConfig{Budget: 2, Window: time.Minute})
	start := time.Unix(0, 0)
	for _, offset := range []time.Duration{0, 10 * time.Second} {
		if err := gate.charge(start.Add(offset)); err != nil {
			t.Fatal(err)
		}
	}
	check := func(offset, deadline time.Duration) {
		t.Helper()
		var limit *RateLimitError
		if err := gate.charge(start.Add(offset)); !errors.As(err, &limit) || !limit.RetryAt.Equal(start.Add(deadline)) {
			t.Fatalf("budget at %s returned %v, want retry at %s", offset, err, deadline)
		}
	}
	check(59*time.Second, time.Minute)
	if err := gate.charge(start.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	check(61*time.Second, 70*time.Second)
}
