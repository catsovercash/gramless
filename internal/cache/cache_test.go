package cache

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type waitingContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *waitingContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestSharedLoadSurvivesCallerCancellation(t *testing.T) {
	c := New[string](time.Minute, 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{})
	release := make(chan struct{})
	canceled := make(chan error, 1)
	var calls atomic.Int32
	load := func(ctx context.Context) (string, error) {
		if calls.Add(1) == 1 {
			close(entered)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-release:
			return "shared", nil
		}
	}
	go func() {
		_, err := c.GetOrLoad(ctx, "key", load)
		canceled <- err
	}()
	<-entered
	other := &waitingContext{Context: context.Background(), waiting: make(chan struct{})}
	loaded := make(chan string, 1)
	go func() {
		value, err := c.GetOrLoad(other, "key", load)
		if err != nil {
			t.Errorf("second caller returned %v", err)
		}
		loaded <- value
	}()
	<-other.waiting
	cancel()
	if err := <-canceled; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled caller returned %v", err)
	}
	close(release)
	if value := <-loaded; value != "shared" || calls.Load() != 1 {
		t.Fatalf("second caller got %q after %d loads", value, calls.Load())
	}
}

func TestSharedLoadStopsAfterLastCallerLeaves(t *testing.T) {
	c := New[string](time.Minute, 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{})
	stopped := make(chan error, 1)
	waitError := make(chan error, 1)
	go func() {
		_, err := c.GetOrLoad(ctx, "key", func(loadCtx context.Context) (string, error) {
			close(entered)
			<-loadCtx.Done()
			stopped <- loadCtx.Err()
			return "", loadCtx.Err()
		})
		waitError <- err
	}()
	<-entered
	cancel()
	if err := <-waitError; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller returned %v, want canceled", err)
	}
	select {
	case err := <-stopped:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("load returned %v, want canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("abandoned load kept running")
	}
	if value, err := c.GetOrLoad(context.Background(), "key", func(context.Context) (string, error) {
		return "new", nil
	}); err != nil || value != "new" {
		t.Fatalf("subsequent load got %q, %v", value, err)
	}
}

func TestCacheExpiresAndEvictsEntries(t *testing.T) {
	c := New[string](time.Minute, 2)
	now := time.Unix(100, 0)
	c.now = func() time.Time { return now }

	c.Set("first", "one")
	now = now.Add(time.Second)
	c.Set("second", "two")
	c.Set("third", "three")
	if _, ok := c.Get("first"); ok {
		t.Fatal("oldest entry survived eviction")
	}
	if value, ok := c.Get("second"); !ok || value != "two" {
		t.Fatalf("Get(second) = %q, %v", value, ok)
	}
	now = now.Add(time.Minute)
	if _, ok := c.Get("second"); ok {
		t.Fatal("entry survived its TTL")
	}
}

func TestCacheRetainsExplicitErrorOnlyUntilItsTTL(t *testing.T) {
	c := New[string](time.Minute, 2)
	now := time.Unix(100, 0)
	c.now = func() time.Time { return now }
	missing := errors.New("missing")
	calls := 0
	load := func(context.Context) (string, time.Duration, error) {
		calls++
		if calls == 1 {
			return "", 30 * time.Second, missing
		}
		return "available", time.Minute, nil
	}
	for range 2 {
		if _, err := c.GetOrLoadFor(context.Background(), "key", load); !errors.Is(err, missing) {
			t.Fatalf("lookup returned %v, want cached missing error", err)
		}
	}
	now = now.Add(30 * time.Second)
	if value, err := c.GetOrLoadFor(context.Background(), "key", load); err != nil || value != "available" {
		t.Fatalf("expired error: lookup got %q, %v", value, err)
	}
	if stats := c.Stats(); stats.Hits != 1 || stats.Loads != 2 || calls != 2 {
		t.Fatalf("stats %+v, provider calls %d", stats, calls)
	}
}

func TestStaleFallbackNeverExtendsExpiry(t *testing.T) {
	c := New[string](time.Minute, 2)
	now := time.Unix(100, 0)
	c.now = func() time.Time { return now }
	transient := errors.New("temporary failure")
	policy := StalePolicy{Window: 20 * time.Second, RetryDelay: 5 * time.Second, Allow: func(err error) bool { return errors.Is(err, transient) }}
	var loadErr error
	calls := 0
	load := func(context.Context) (string, time.Duration, error) {
		calls++
		if loadErr != nil {
			return "", 0, loadErr
		}
		return "cached", time.Minute, nil
	}
	get := func() (string, error) { return c.GetOrLoadStale(context.Background(), "key", policy, load) }
	if _, err := get(); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	loadErr = transient
	for range 2 {
		if value, err := get(); err != nil || value != "cached" {
			t.Fatalf("stale lookup = %q, %v", value, err)
		}
	}
	if calls != 2 {
		t.Fatalf("repeated lookup during backoff called loader %d times", calls)
	}
	now = now.Add(19 * time.Second)
	if value, err := get(); err != nil || value != "cached" {
		t.Fatalf("stale lookup near deadline = %q, %v", value, err)
	}
	now = now.Add(time.Second)
	if _, err := get(); !errors.Is(err, transient) {
		t.Fatalf("fallback extended its hard expiry, returned %v", err)
	}
	if stats := c.Stats(); stats.StaleHits != 3 {
		t.Fatalf("expected three stale hits, got %+v", stats)
	}
}

func TestIndependentExpirationAndEvictionUnderTraffic(t *testing.T) {
	info := New[int](15*time.Minute, 64)
	latest := New[int](5*time.Minute, 64)
	older := New[int](30*time.Minute, 64)
	var minute atomic.Int64
	clock := func() time.Time { return time.Unix(minute.Load()*60, 0) }
	for _, store := range []*Cache[int]{info, latest, older} {
		store.now = clock
		store.Set("popular", 1)
	}

	// Distinct grid keys put pressure on only the latest grid store.
	for round := range 20 {
		minute.Store(int64(round))
		var visitors sync.WaitGroup
		for client := range 16 {
			visitors.Add(1)
			go func() {
				defer visitors.Done()
				key := strconv.Itoa(round*16 + client)
				info.Get("popular")
				older.Get("popular")
				if _, err := latest.GetOrLoad(context.Background(), key, func(context.Context) (int, error) {
					return client, nil
				}); err != nil {
					t.Error(err)
				}
			}()
		}
		visitors.Wait()
		if round == 4 && (latest.Peek("popular").Present || !info.Peek("popular").Fresh || !older.Peek("popular").Fresh) {
			t.Fatal("grid eviction affected other stores or retained the earliest-expiring grid")
		}
		if round == 15 && (info.Peek("popular").Present || !older.Peek("popular").Fresh) {
			t.Fatal("profile and older grid did not expire independently")
		}
		if len(latest.entries) > latest.capacity {
			t.Fatalf("latest grid grew to %d entries", len(latest.entries))
		}
	}
	minute.Store(30)
	if older.Peek("popular").Present {
		t.Fatal("older grid survived its own deadline")
	}
}

func TestStatsCountsOnlyRetainedEntries(t *testing.T) {
	store := New[int](time.Minute, 2)
	now := time.Unix(1000, 0)
	store.now = func() time.Time { return now }
	store.Set("expired", 1)
	store.Store("retained", 2, nil, time.Minute, time.Minute)
	now = now.Add(time.Minute)
	if got := store.Stats().Entries; got != 1 {
		t.Fatalf("entries = %d, want one retained stale entry", got)
	}
}
