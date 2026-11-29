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
)

type requestThrottle struct {
	pending chan struct{}
	active  chan struct{}
	now     func() time.Time

	// Only the request holding active reads or changes nextStart.
	nextStart time.Time
	resumeAt  atomic.Pointer[time.Time]
}

func newRequestThrottle() *requestThrottle {
	return &requestThrottle{
		pending: make(chan struct{}, requestQueue),
		active:  make(chan struct{}, 1),
		now:     time.Now,
	}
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
	resumeAt := retryAfterDeadline(t.now(), header)
	t.resumeAt.Store(&resumeAt)
	return &RateLimitError{RetryAt: resumeAt}
}

func (t *requestThrottle) cooldown(now time.Time) *RateLimitError {
	if resumeAt := t.resumeAt.Load(); resumeAt != nil && now.Before(*resumeAt) {
		return &RateLimitError{RetryAt: *resumeAt}
	}
	return nil
}

func retryAfterDeadline(now time.Time, header string) time.Time {
	header = strings.TrimSpace(header)
	if seconds, err := strconv.ParseInt(header, 10, 64); err == nil &&
		seconds >= 0 && seconds <= math.MaxInt64/int64(time.Second) {
		return now.Add(time.Duration(seconds) * time.Second)
	}
	if date, err := http.ParseTime(header); err == nil {
		if date.Before(now) {
			return now
		}
		return date
	}
	return now.Add(defaultCooldown)
}
