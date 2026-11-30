package instagram

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"gramless/internal/retry"
)

const (
	requestInterval  = time.Second
	requestQueue     = 8
	defaultCooldown  = time.Minute
	maximumCooldown  = 15 * time.Minute
	MaxQueueCapacity = 4096
)

// ThrottleConfig controls outbound metadata requests. Zero values select defaults.
type ThrottleConfig struct {
	Budget        int
	Window        time.Duration
	Interval      time.Duration
	QueueCapacity int
	BaseCooldown  time.Duration
	MaxCooldown   time.Duration
}

func DefaultThrottleConfig() ThrottleConfig {
	return ThrottleConfig{
		Budget: 300, Window: 15 * time.Minute, Interval: requestInterval,
		QueueCapacity: requestQueue, BaseCooldown: defaultCooldown, MaxCooldown: maximumCooldown,
	}
}

type requestThrottle struct {
	pending chan struct{}
	active  chan struct{}
	now     func() time.Time

	// Round trips run under active, including canonical redirects.
	config   ThrottleConfig
	budgetMu sync.Mutex
	starts   []time.Time
	oldest   int

	// Only the request holding active reads or changes nextStart.
	nextStart         time.Time
	backoff           time.Duration
	loginRestricted   bool
	consecutiveLimits atomic.Uint64
	resumeAt          atomic.Pointer[time.Time]
	budgetUntil       atomic.Pointer[time.Time]
	rejectedCooldown  atomic.Uint64
	rejectedQueue     atomic.Uint64
	rejectedBudget    atomic.Uint64
}

func newRequestThrottle(limits ThrottleConfig) *requestThrottle {
	defaults := DefaultThrottleConfig()
	if limits.Budget <= 0 {
		limits.Budget = defaults.Budget
	}
	if limits.Window <= 0 {
		limits.Window = defaults.Window
	}
	if limits.Interval <= 0 {
		limits.Interval = defaults.Interval
	}
	if limits.QueueCapacity <= 0 || limits.QueueCapacity > MaxQueueCapacity {
		limits.QueueCapacity = defaults.QueueCapacity
	}
	if limits.BaseCooldown <= 0 {
		limits.BaseCooldown = defaults.BaseCooldown
	}
	if limits.MaxCooldown <= 0 {
		limits.MaxCooldown = defaults.MaxCooldown
	}
	limits.MaxCooldown = max(limits.MaxCooldown, limits.BaseCooldown)
	return &requestThrottle{
		pending: make(chan struct{}, limits.QueueCapacity),
		active:  make(chan struct{}, 1),
		now:     time.Now,
		config:  limits,
	}
}

func (t *requestThrottle) charge(now time.Time) error {
	t.budgetMu.Lock()
	defer t.budgetMu.Unlock()
	if err := t.checkBudget(now); err != nil {
		return err
	}
	if len(t.starts) < t.config.Budget {
		t.starts = append(t.starts, now)
	} else {
		t.starts[t.oldest] = now
		t.oldest = (t.oldest + 1) % len(t.starts)
	}
	if len(t.starts) == t.config.Budget {
		retryAt := t.starts[t.oldest].Add(t.config.Window)
		t.budgetUntil.Store(&retryAt)
	}
	return nil
}

// budgetSnapshot observes the ring without consuming an allowance.
func (t *requestThrottle) budgetSnapshot(now time.Time) (used int, oldest time.Time) {
	t.budgetMu.Lock()
	defer t.budgetMu.Unlock()
	for offset := range t.starts {
		start := t.starts[(t.oldest+offset)%len(t.starts)]
		if now.Before(start.Add(t.config.Window)) {
			if used == 0 {
				oldest = start
			}
			used++
		}
	}
	return used, oldest
}

func (t *requestThrottle) checkBudget(now time.Time) error {
	if deadline := t.budgetUntil.Load(); deadline != nil && now.Before(*deadline) {
		t.rejectedBudget.Add(1)
		return &RateLimitError{RetryAt: *deadline}
	}
	return nil
}

func (t *requestThrottle) checkAdmission(now time.Time) error {
	if err := t.cooldown(now); err != nil {
		t.rejectedCooldown.Add(1)
		return err
	}
	return t.checkBudget(now)
}

func (t *requestThrottle) acquire(ctx context.Context) (func(), error) {
	if err := t.checkAdmission(t.now()); err != nil {
		return nil, err
	}
	select {
	case t.pending <- struct{}{}:
	default:
		t.rejectedQueue.Add(1)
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
	if err := t.checkAdmission(now); err != nil {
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
	t.nextStart = t.now().Add(t.config.Interval)
	return release, nil
}

func (t *requestThrottle) pause(header string) error {
	t.consecutiveLimits.Add(1)
	now := t.now()
	resumeAt, valid := retry.AfterDeadline(now, header)
	if valid {
		t.backoff = 0
	} else {
		switch {
		case t.backoff == 0:
			t.backoff = t.config.BaseCooldown
		case t.backoff > t.config.MaxCooldown-t.backoff:
			t.backoff = t.config.MaxCooldown
		default:
			t.backoff *= 2
		}
		resumeAt = now.Add(retry.WithJitter(t.backoff, t.config.MaxCooldown))
	}
	t.resumeAt.Store(&resumeAt)
	return &RateLimitError{RetryAt: resumeAt}
}

// observeLogin runs under active. Two consecutive login responses start a pause.
func (t *requestThrottle) observeLogin(required bool) {
	if required && t.loginRestricted {
		resumeAt := t.now().Add(retry.WithJitter(t.config.BaseCooldown, t.config.MaxCooldown))
		t.resumeAt.Store(&resumeAt)
	}
	t.loginRestricted = required
}

func (t *requestThrottle) resetBackoff() {
	t.backoff = 0
	t.consecutiveLimits.Store(0)
}

func (t *requestThrottle) cooldown(now time.Time) *RateLimitError {
	if resumeAt := t.resumeAt.Load(); resumeAt != nil && now.Before(*resumeAt) {
		return &RateLimitError{RetryAt: *resumeAt}
	}
	return nil
}

type ThrottleRejections struct {
	Cooldown  uint64 `json:"cooldown"`
	QueueFull uint64 `json:"queue_full"`
	Budget    uint64 `json:"budget"`
}

func (t *requestThrottle) rejectionStats() ThrottleRejections {
	return ThrottleRejections{Cooldown: t.rejectedCooldown.Load(), QueueFull: t.rejectedQueue.Load(), Budget: t.rejectedBudget.Load()}
}
