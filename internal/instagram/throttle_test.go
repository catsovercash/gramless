package instagram

import (
	"context"
	"errors"
	"net/http"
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
	if got := gate.rejectionStats().Budget; got != 2 {
		t.Fatalf("budget rejections = %d, want 2", got)
	}
}

func TestFallbackCooldownDoublesAndResets(t *testing.T) {
	gate := newRequestThrottle(ThrottleConfig{})
	now := time.Unix(0, 0)
	gate.now = func() time.Time { return now }
	check := func(header string, want time.Duration) {
		t.Helper()
		var limit *RateLimitError
		if err := gate.pause(header); !errors.As(err, &limit) {
			t.Fatalf("pause(%q) = %v", header, err)
		}
		ceiling := want
		if header != "21" {
			ceiling = min(want+2*time.Second, gate.config.MaxCooldown)
		}
		if delay := limit.RetryAt.Sub(now); delay < want || delay > ceiling {
			t.Fatalf("pause(%q) = %s, want between %s and %s", header, delay, want, ceiling)
		}
		now = limit.RetryAt
	}
	for _, minutes := range []time.Duration{1, 2, 4, 8, 15, 15} {
		check("invalid", minutes*time.Minute)
	}
	check("21", 21*time.Second)
	check("", time.Minute)
	gate.resetBackoff()
	check("", time.Minute)
}

func TestThrottleUsesConfiguredIntervalQueueAndCooldown(t *testing.T) {
	config := ThrottleConfig{Interval: 4 * time.Second, QueueCapacity: 1, BaseCooldown: 3 * time.Second, MaxCooldown: 5 * time.Second}
	gate := newRequestThrottle(config)
	now := time.Unix(0, 0)
	gate.now = func() time.Time { return now }
	release, err := gate.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if !gate.nextStart.Equal(now.Add(config.Interval)) {
		t.Fatalf("next start = %s", gate.nextStart)
	}
	if _, err := gate.acquire(context.Background()); !errors.Is(err, ErrBusy) {
		t.Fatalf("second request returned %v, want a full queue", err)
	}
	for _, want := range []time.Duration{config.BaseCooldown, config.MaxCooldown} {
		var limit *RateLimitError
		if err := gate.pause(""); !errors.As(err, &limit) {
			t.Fatalf("configured cooldown returned %v", err)
		}
		ceiling := min(want+want/10, config.MaxCooldown)
		if delay := limit.RetryAt.Sub(now); delay < want || delay > ceiling {
			t.Fatalf("configured cooldown = %s, want between %s and %s", delay, want, ceiling)
		}
		now = limit.RetryAt
	}
}

func TestCooldownMetricsCountDownAndExpire(t *testing.T) {
	p := NewHTTPProvider(&http.Client{}, "")
	now := time.Unix(1000, 0)
	p.throttle.now = func() time.Time { return now }
	p.throttle.pause("12")
	now = now.Add(3*time.Second + 250*time.Millisecond)
	stats := p.Stats()
	if !stats.CooldownActive || stats.CooldownRemainingMS != 8750 || stats.CooldownUntil == nil ||
		!stats.CooldownUntil.Equal(time.Unix(1012, 0)) {
		t.Fatalf("unexpected active cooldown: %+v", stats)
	}
	now = time.Unix(1012, 0)
	if stats = p.Stats(); stats.CooldownActive || stats.CooldownRemainingMS != 0 || stats.CooldownUntil != nil {
		t.Fatalf("unexpected expired cooldown: %+v", stats)
	}
}

func TestQueueMetricsTrackActiveAndWaitingRequests(t *testing.T) {
	p := NewHTTPProviderWithThrottle(&http.Client{}, "", ThrottleConfig{QueueCapacity: 2})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	release, err := p.throttle.acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	queued := make(chan struct{}, 1)
	exited := make(chan error, 1)
	go func() {
		done, err := p.throttle.acquire(queuedContext{Context: ctx, queued: queued})
		if done != nil {
			done()
		}
		exited <- err
	}()
	select {
	case <-queued:
	case <-ctx.Done():
		t.Fatal("second request never queued")
	}
	if stats := p.Stats(); stats.QueueOccupancy != 2 || stats.QueueCapacity != 2 {
		t.Fatalf("unexpected occupied queue: %+v", stats)
	}
	cancel()
	if err := <-exited; !errors.Is(err, context.Canceled) {
		t.Fatalf("queued request returned %v", err)
	}
	if stats := p.Stats(); stats.QueueOccupancy != 1 {
		t.Fatalf("canceled request left a queue slot occupied: %+v", stats)
	}
}

func TestExhaustedBudgetRejectsBeforeQueueAdmission(t *testing.T) {
	gate := newRequestThrottle(ThrottleConfig{Budget: 1, Window: time.Minute, QueueCapacity: 1, Interval: time.Nanosecond})
	now := time.Unix(1000, 0)
	gate.now = func() time.Time { return now }
	release, err := gate.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := gate.charge(now); err != nil {
		t.Fatal(err)
	}
	var limit *RateLimitError
	if _, err := gate.acquire(context.Background()); !errors.As(err, &limit) || !limit.RetryAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("rejection = %v, want budget deadline", err)
	}
	if stats := gate.rejectionStats(); stats.Budget != 1 || stats.QueueFull != 0 || len(gate.pending) != 1 {
		t.Fatalf("unexpected admission state: %+v, pending=%d", stats, len(gate.pending))
	}
	release()
	now = now.Add(time.Minute)
	release, err = gate.acquire(context.Background())
	if err != nil {
		t.Fatalf("budget should have recovered: %v", err)
	}
	release()
}

func TestLocallyComputedCooldownHasJitter(t *testing.T) {
	gate := newRequestThrottle(ThrottleConfig{})
	now := time.Unix(1000, 0)
	gate.now = func() time.Time { return now }
	var limit *RateLimitError
	if err := gate.pause(""); !errors.As(err, &limit) {
		t.Fatalf("pause returned %v", err)
	}
	if delay := limit.RetryAt.Sub(now); delay <= time.Minute || delay > time.Minute+2*time.Second {
		t.Fatalf("fallback delay = %s, want base plus at most two seconds", delay)
	}
}

func TestBudgetMetricsTrackRollingExpiry(t *testing.T) {
	p := NewHTTPProviderWithThrottle(&http.Client{}, "", ThrottleConfig{Budget: 2, Window: time.Minute})
	now := time.Unix(1000, 0)
	p.throttle.now = func() time.Time { return now }
	for _, age := range []time.Duration{30 * time.Second, 0} {
		if err := p.throttle.charge(now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	if got := p.Stats().BudgetUsed; got != 2 {
		t.Fatalf("used = %d, want 2", got)
	}
	reset := p.Stats().BudgetResetAt
	if reset == nil || !reset.Equal(now.Add(30*time.Second)) {
		t.Fatalf("reset = %v, want oldest request expiry", reset)
	}
	now = now.Add(30 * time.Second)
	if p.Stats().BudgetResetAt != nil {
		t.Fatal("reset should be null when budget is available")
	}
	if p.Stats().BudgetRemaining != 1 {
		t.Fatal("one request should be available after expiry")
	}
	if got := p.Stats().BudgetUsed; got != 1 {
		t.Fatalf("used after expiry = %d, want 1", got)
	}
}

func TestConsecutiveRateLimitsIncludeRetryAfter(t *testing.T) {
	p := NewHTTPProvider(&http.Client{}, "")
	p.throttle.pause("")
	p.throttle.pause("30")
	if got := p.Stats().ConsecutiveRateLimits; got != 2 {
		t.Fatalf("streak = %d, want 2", got)
	}
	p.throttle.resetBackoff()
	if got := p.Stats().ConsecutiveRateLimits; got != 0 {
		t.Fatalf("reset streak = %d, want 0", got)
	}
}

func TestConcurrentBudgetExhaustionRejectsQueuedAndNewLookups(t *testing.T) {
	gate := newRequestThrottle(ThrottleConfig{Budget: 1, Window: time.Minute, QueueCapacity: 2})
	now := time.Unix(1000, 0)
	gate.now = func() time.Time { return now }
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	release, err := gate.acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	queued := make(chan struct{}, 1)
	const arrivals = 32
	results := make(chan error, arrivals+1)
	lookup := func(ctx context.Context) {
		done, err := gate.acquire(ctx)
		if done != nil {
			done()
		}
		results <- err
	}
	go lookup(queuedContext{Context: ctx, queued: queued})
	select {
	case <-queued:
	case <-ctx.Done():
		release()
		t.Fatal("second lookup never queued")
	}
	if err := gate.charge(now); err != nil {
		release()
		t.Fatal(err)
	}
	for range arrivals {
		go lookup(ctx)
	}
	check := func(err error) {
		t.Helper()
		var limit *RateLimitError
		if !errors.As(err, &limit) || !limit.RetryAt.Equal(now.Add(time.Minute)) {
			t.Errorf("got %v, want exhausted budget with rolling deadline", err)
		}
	}
	for range arrivals {
		check(<-results)
	}
	if got := len(gate.pending); got != 2 {
		t.Errorf("queue occupancy = %d, want original two requests", got)
	}
	release()
	check(<-results)
	if stats := gate.rejectionStats(); stats.Budget != arrivals+1 || stats.QueueFull != 0 || len(gate.pending) != 0 {
		t.Fatalf("unexpected final throttle state: %+v, pending=%d", stats, len(gate.pending))
	}
}
