package instagram

import (
	"context"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	requestInterval = time.Second
	requestQueue    = 8
	defaultCooldown = time.Minute
	maximumCooldown = 15 * time.Minute
)

// ThrottleConfig controls outbound metadata requests. Zero values select defaults.
type ThrottleConfig struct {
	Budget int
	Window time.Duration
}

type requestThrottle struct {
	pending chan struct{}
	active  chan struct{}
	now     func() time.Time

	// Round trips run under active, including canonical redirects.
	budget ThrottleConfig
	starts []time.Time
	oldest int

	// Only the request holding active reads or changes nextStart.
	nextStart time.Time
	backoff   time.Duration
	resumeAt  atomic.Pointer[time.Time]
}

func newRequestThrottle(config ...ThrottleConfig) *requestThrottle {
	var limits ThrottleConfig
	if len(config) > 0 {
		limits = config[0]
	}
	if limits.Budget <= 0 {
		limits.Budget = 300
	}
	if limits.Window <= 0 {
		limits.Window = 15 * time.Minute
	}
	return &requestThrottle{
		pending: make(chan struct{}, requestQueue),
		active:  make(chan struct{}, 1),
		now:     time.Now,
		budget:  limits,
	}
}

func (t *requestThrottle) charge(now time.Time) error {
	if len(t.starts) < t.budget.Budget {
		t.starts = append(t.starts, now)
		return nil
	}
	retryAt := t.starts[t.oldest].Add(t.budget.Window)
	if now.Before(retryAt) {
		return &RateLimitError{RetryAt: retryAt}
	}
	t.starts[t.oldest] = now
	t.oldest = (t.oldest + 1) % len(t.starts)
	return nil
}

func (t *requestThrottle) acquire(ctx context.Context) (func(), error) {
	if err := t.cooldown(t.now()); err != nil {
		return nil, err
	}
	select {
	case t.pending <- struct{}{}:
	default:
		return nil, ErrBusy
	}

	select {
	case t.active <- struct{}{}:
	case <-ctx.Done():
		<-t.pending
		return nil, ctx.Err()
	}
	release := func() {
		<-t.active
		<-t.pending
	}

	now := t.now()
	if err := t.cooldown(now); err != nil {
		release()
		return nil, err
	}
	if delay := t.nextStart.Sub(now); delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
		}
	}
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	t.nextStart = t.now().Add(requestInterval)
	return release, nil
}

func (t *requestThrottle) pause(header string) error {
	now := t.now()
	resumeAt, valid := retryAfterDeadline(now, header)
	if valid {
		t.resetBackoff()
	} else {
		switch {
		case t.backoff == 0:
			t.backoff = defaultCooldown
		case t.backoff >= maximumCooldown/2:
			t.backoff = maximumCooldown
		default:
			t.backoff *= 2
		}
		resumeAt = now.Add(t.backoff)
	}
	t.resumeAt.Store(&resumeAt)
	return &RateLimitError{RetryAt: resumeAt}
}

func (t *requestThrottle) resetBackoff() { t.backoff = 0 }

func (t *requestThrottle) cooldown(now time.Time) *RateLimitError {
	if resumeAt := t.resumeAt.Load(); resumeAt != nil && now.Before(*resumeAt) {
		return &RateLimitError{RetryAt: *resumeAt}
	}
	return nil
}

func retryAfterDeadline(now time.Time, header string) (time.Time, bool) {
	header = strings.TrimSpace(header)
	if seconds, err := strconv.ParseInt(header, 10, 64); err == nil &&
		seconds >= 0 && seconds <= math.MaxInt64/int64(time.Second) {
		return now.Add(time.Duration(seconds) * time.Second), true
	}
	if date, err := http.ParseTime(header); err == nil {
		if date.Before(now) {
			return now, true
		}
		return date, true
	}
	return time.Time{}, false
}
