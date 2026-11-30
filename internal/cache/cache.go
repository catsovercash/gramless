// Package cache provides a bounded, concurrent in-memory TTL cache.
package cache

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

const loadTimeout = 30 * time.Second

var errIncompleteLoad = errors.New("cache load did not finish")

type entry[T any] struct {
	value      T
	err        error
	freshUntil time.Time
	expires    time.Time
	stale      bool
}

type pendingLoad[T any] struct {
	done        chan struct{}
	cancel      context.CancelFunc
	waiters     int
	invalidated error
	value       T
	err         error
	stale       bool
}

type Cache[T any] struct {
	mu        sync.Mutex
	entries   map[string]entry[T]
	pending   map[string]*pendingLoad[T]
	ttl       time.Duration
	capacity  int
	now       func() time.Time
	stats     Stats
	staleHits atomic.Uint64
}

type Stats struct {
	Entries   int    `json:"cache_entries"`
	Hits      uint64 `json:"hits"`
	StaleHits uint64 `json:"stale_hits"`
	Shared    uint64 `json:"shared"`
	Loads     uint64 `json:"loads"`
}

func New[T any](ttl time.Duration, capacity int) *Cache[T] {
	return &Cache[T]{
		entries: make(map[string]entry[T]), ttl: ttl, capacity: capacity, now: time.Now,
		pending: make(map[string]*pendingLoad[T]),
	}
}

func (c *Cache[T]) Get(key string) (T, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.get(key); ok && c.now().Before(e.freshUntil) && e.err == nil {
		c.stats.Hits++
		if e.stale {
			c.staleHits.Add(1)
		}
		return e.value, true
	}
	var zero T
	return zero, false
}

type Snapshot[T any] struct {
	Value   T
	Err     error
	Present bool
	Fresh   bool
	Stale   bool
}

// Peek reads a retained result, including stale values, without recording a hit.
func (c *Cache[T]) Peek(key string) Snapshot[T] {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.get(key)
	fresh := ok && c.now().Before(e.freshUntil)
	return Snapshot[T]{Value: e.value, Err: e.err, Present: ok, Fresh: fresh, Stale: ok && (e.stale || !fresh)}
}

// Store records a result with separate fresh and stale lifetimes.
func (c *Cache[T]) Store(key string, value T, err error, ttl, stale time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ttl <= 0 {
		delete(c.entries, key)
		return
	}
	c.set(key, value, err, ttl, stale)
}

// Invalidate removes matching entries and discards matching in-flight results.
func (c *Cache[T]) Invalidate(match func(string, T) bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, entry := range c.entries {
		if match(key, entry.value) {
			delete(c.entries, key)
			if call := c.pending[key]; call != nil {
				call.invalidated = err
			}
		}
	}
	var zero T
	for key, call := range c.pending {
		if match(key, zero) {
			call.invalidated = err
		}
	}
}

// DelayRefresh temporarily reuses a retained value after a failed refresh.
func (c *Cache[T]) DelayRefresh(key string, delay time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.get(key); ok && e.err == nil && !c.now().Before(e.freshUntil) {
		e.freshUntil = minTime(c.now().Add(delay), e.expires)
		e.stale = true
		c.entries[key] = e
	}
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (c *Cache[T]) get(key string) (entry[T], bool) {
	if e, ok := c.entries[key]; ok {
		if c.now().Before(e.expires) {
			return e, true
		}
		delete(c.entries, key)
	}
	return entry[T]{}, false
}

func (c *Cache[T]) Set(key string, value T) {
	c.SetFor(key, value, c.ttl)
}

// SetFor stores a value with an explicit lifetime.
func (c *Cache[T]) SetFor(key string, value T, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.set(key, value, nil, ttl, 0)
}

func (c *Cache[T]) set(key string, value T, err error, ttl, staleWindow time.Duration) {
	if c.capacity <= 0 || ttl <= 0 {
		return
	}
	if _, exists := c.entries[key]; !exists && len(c.entries) >= c.capacity {
		var oldestKey string
		var oldest time.Time
		for k, e := range c.entries {
			if oldest.IsZero() || e.expires.Before(oldest) {
				oldestKey, oldest = k, e.expires
			}
		}
		delete(c.entries, oldestKey)
	}
	freshUntil := c.now().Add(ttl)
	c.entries[key] = entry[T]{value: value, err: err, freshUntil: freshUntil, expires: freshUntil.Add(staleWindow)}
}

// GetOrLoad shares one load per key until its deadline or until all callers leave.
func (c *Cache[T]) GetOrLoad(ctx context.Context, key string, load func(context.Context) (T, error)) (T, error) {
	return c.GetOrLoadFor(ctx, key, func(ctx context.Context) (T, time.Duration, error) {
		value, err := load(ctx)
		if err != nil {
			return value, 0, err
		}
		return value, c.ttl, nil
	})
}

// GetOrLoadFor retains results, including errors, only when the loader returns a positive TTL.
func (c *Cache[T]) GetOrLoadFor(ctx context.Context, key string, load func(context.Context) (T, time.Duration, error)) (T, error) {
	return c.GetOrLoadStale(ctx, key, StalePolicy{}, load)
}

// StalePolicy lets a cached success survive an eligible refresh failure up to Window past its TTL.
type StalePolicy struct {
	Window     time.Duration
	RetryDelay time.Duration
	Allow      func(error) bool
}

// GetOrLoadStale reuses a prior success only when Allow accepts the refresh error.
func (c *Cache[T]) GetOrLoadStale(ctx context.Context, key string, policy StalePolicy, load func(context.Context) (T, time.Duration, error)) (T, error) {
	return c.GetOrLoadChecked(ctx, key, policy, load, LoadChecks[T]{})
}

// LoadChecks allows validation before publishing a success and removal of stale media references.
type LoadChecks[T any] struct {
	Validate func(T) error
	Discard  func(T) bool
	OnReload func()
}

// GetOrLoadChecked runs checks under the cache lock. Callbacks must not call this cache.
func (c *Cache[T]) GetOrLoadChecked(ctx context.Context, key string, policy StalePolicy, load func(context.Context) (T, time.Duration, error), checks LoadChecks[T]) (T, error) {
	return c.getOrLoad(ctx, key, policy, load, nil, checks)
}

// LoadAndPublish coalesces a load and publishes its result only if it still owns the key.
// Publish must not call back into this cache.
func (c *Cache[T]) LoadAndPublish(ctx context.Context, key string, load func(context.Context) (T, error), publish func(T, error)) (T, error) {
	return c.getOrLoad(ctx, key, StalePolicy{}, func(ctx context.Context) (T, time.Duration, error) {
		value, err := load(ctx)
		return value, 0, err
	}, publish, LoadChecks[T]{})
}

func (c *Cache[T]) getOrLoad(ctx context.Context, key string, policy StalePolicy, load func(context.Context) (T, time.Duration, error), publish func(T, error), checks LoadChecks[T]) (T, error) {
	c.mu.Lock()
	e, retained := c.get(key)
	discard := retained && e.err == nil && checks.Discard != nil && checks.Discard(e.value)
	fresh := retained && c.now().Before(e.freshUntil)
	if fresh && !discard {
		c.stats.Hits++
		if e.stale {
			c.staleHits.Add(1)
		}
		c.mu.Unlock()
		return e.value, e.err
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		var zero T
		return zero, err
	}
	if discard {
		delete(c.entries, key)
	}
	call, exists := c.pending[key]
	if exists {
		c.stats.Shared++
	} else {
		c.stats.Loads++
		if discard && fresh && checks.OnReload != nil {
			checks.OnReload()
		}
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), loadTimeout)
		call = &pendingLoad[T]{done: make(chan struct{}), cancel: cancel, err: errIncompleteLoad}
		c.pending[key] = call
		go c.load(loadCtx, key, call, policy, load, publish, checks.Validate)
	}
	call.waiters++
	c.mu.Unlock()

	select {
	case <-ctx.Done():
		c.mu.Lock()
		call.waiters--
		if call.waiters == 0 && c.pending[key] == call {
			delete(c.pending, key)
			call.cancel()
		}
		c.mu.Unlock()
		var zero T
		return zero, ctx.Err()
	case <-call.done:
		if call.stale {
			c.staleHits.Add(1)
		}
		return call.value, call.err
	}
}

func (c *Cache[T]) load(ctx context.Context, key string, call *pendingLoad[T], policy StalePolicy, load func(context.Context) (T, time.Duration, error), publish func(T, error), check func(T) error) {
	var ttl time.Duration
	defer call.cancel()
	defer func() {
		// An interrupted loader leaves the initial error for its waiters.
		_ = recover()
		if err := ctx.Err(); err != nil {
			ttl = 0
			// Preserve a refresh verdict, such as a private profile, when deciding whether to serve stale data.
			if policy.Window <= 0 || call.err == nil || call.err == errIncompleteLoad {
				call.err = err
			}
		}
		allowStale := call.err != nil && policy.Window > 0 && policy.Allow != nil && policy.Allow(call.err)
		c.mu.Lock()
		if call.err == nil && check != nil {
			if err := check(call.value); err != nil {
				var zero T
				call.value, call.err, ttl = zero, err, 0
			}
		}
		if call.invalidated != nil {
			var zero T
			call.value, call.err = zero, call.invalidated
			if c.pending[key] == call {
				delete(c.pending, key)
			}
		} else if c.pending[key] == call {
			if publish != nil && ctx.Err() == nil && call.err != errIncompleteLoad {
				publish(call.value, call.err)
			}
			stale, exists := c.get(key)
			switch {
			case call.err == nil:
				c.set(key, call.value, nil, ttl, max(policy.Window, 0))
			case allowStale && exists && stale.err == nil:
				stale.freshUntil = minTime(c.now().Add(policy.RetryDelay), stale.expires)
				stale.stale = true
				call.stale = true
				c.entries[key] = stale
				call.value, call.err = stale.value, nil
			default:
				if policy.Window > 0 {
					delete(c.entries, key)
				}
				c.set(key, call.value, call.err, ttl, 0)
			}
			delete(c.pending, key)
		}
		close(call.done)
		c.mu.Unlock()
	}()
	call.value, ttl, call.err = load(ctx)
}

// Stats returns the number of retained hits, shared waits, and new loads.
func (c *Cache[T]) Stats() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	stats := c.stats
	now := c.now()
	for _, entry := range c.entries {
		if now.Before(entry.expires) {
			stats.Entries++
		}
	}
	stats.StaleHits = c.staleHits.Load()
	return stats
}
