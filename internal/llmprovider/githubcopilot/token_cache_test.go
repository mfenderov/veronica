package githubcopilot

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(now time.Time) *fakeClock {
	return &fakeClock{now: now}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestTokenCacheSingleFlightNegativeBackoffAndCancel(t *testing.T) {
	t.Parallel()

	base := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

	t.Run("concurrent cold misses call mint once", func(t *testing.T) {
		t.Parallel()

		clock := newFakeClock(base)
		cache := newTokenCache[string](clock.Now, tokenCacheMargin, time.Hour)
		var calls atomic.Int32
		started := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		mint := func(context.Context) (string, time.Time, error) {
			calls.Add(1)
			once.Do(func() { close(started) })
			<-release
			return "token", clock.Now().Add(time.Hour), nil
		}

		const workers = 8
		results := make(chan string, workers)
		errs := make(chan error, workers)
		var wg sync.WaitGroup

		wg.Add(1)
		go func() {
			defer wg.Done()
			value, err := cache.get(t.Context(), "k", mint)
			results <- value
			errs <- err
		}()
		<-started
		for range workers - 1 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				value, err := cache.get(t.Context(), "k", mint)
				results <- value
				errs <- err
			}()
		}
		close(release)
		wg.Wait()
		close(results)
		close(errs)

		for err := range errs {
			if err != nil {
				t.Errorf("get() error = %v, want nil", err)
			}
		}
		for value := range results {
			if value != "token" {
				t.Errorf("get() value = %q, want token", value)
			}
		}
		if got := calls.Load(); got != 1 {
			t.Errorf("mint calls = %d, want 1", got)
		}
	})

	t.Run("failure cached for 30s", func(t *testing.T) {
		t.Parallel()

		clock := newFakeClock(base)
		cache := newTokenCache[string](clock.Now, tokenCacheMargin, time.Hour)
		mintErr := errors.New("mint failed")
		var calls atomic.Int32
		mint := func(context.Context) (string, time.Time, error) {
			if calls.Add(1) == 1 {
				return "", time.Time{}, mintErr
			}
			return "ok", time.Time{}, nil
		}

		value, err := cache.get(t.Context(), "k", mint)
		if !errors.Is(err, mintErr) || value != "" {
			t.Fatalf("get() = (%q, %v), want (\"\", mint failed)", value, err)
		}
		value, err = cache.get(t.Context(), "k", mint)
		if !errors.Is(err, mintErr) || value != "" {
			t.Fatalf("cached get() = (%q, %v), want (\"\", mint failed)", value, err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("mint calls = %d, want 1", got)
		}

		clock.Advance(29 * time.Second)
		if _, err := cache.get(t.Context(), "k", mint); !errors.Is(err, mintErr) {
			t.Fatalf("get() after 29s error = %v, want cached mint error", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("mint calls after 29s = %d, want 1", got)
		}

		clock.Advance(2 * time.Second)
		value, err = cache.get(t.Context(), "k", mint)
		if err != nil || value != "ok" {
			t.Fatalf("get() after backoff = (%q, %v), want (ok, nil)", value, err)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("mint calls after backoff = %d, want 2", got)
		}
	})

	t.Run("caller cancel does not cancel mint", func(t *testing.T) {
		t.Parallel()

		clock := newFakeClock(base)
		cache := newTokenCache[string](clock.Now, tokenCacheMargin, time.Hour)
		started := make(chan context.Context, 1)
		release := make(chan struct{})
		var calls atomic.Int32
		mint := func(ctx context.Context) (string, time.Time, error) {
			calls.Add(1)
			started <- ctx
			<-release
			return "kept", time.Time{}, nil
		}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		type result struct {
			value string
			err   error
		}
		resultCh := make(chan result, 1)
		go func() {
			value, err := cache.get(ctx, "k", mint)
			resultCh <- result{value: value, err: err}
		}()

		mintCtx := <-started
		cancel()
		if mintCtx.Done() != nil {
			t.Fatal("mint context has Done channel, want context.WithoutCancel")
		}
		if mintCtx.Err() != nil {
			t.Fatalf("mint context error = %v, want nil", mintCtx.Err())
		}
		close(release)

		res := <-resultCh
		if res.err != nil || res.value != "kept" {
			t.Fatalf("get() = (%q, %v), want (kept, nil)", res.value, res.err)
		}
		value, err := cache.get(t.Context(), "k", mint)
		if err != nil || value != "kept" {
			t.Fatalf("cached get() = (%q, %v), want (kept, nil)", value, err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("mint calls = %d, want 1", got)
		}
	})

	t.Run("expiry refreshes", func(t *testing.T) {
		t.Parallel()

		clock := newFakeClock(base)
		cache := newTokenCache[string](clock.Now, tokenCacheMargin, time.Hour)
		var calls atomic.Int32
		mint := func(context.Context) (string, time.Time, error) {
			if calls.Add(1) == 1 {
				return "token-1", clock.Now().Add(2 * time.Minute), nil
			}
			return "token-2", clock.Now().Add(2 * time.Minute), nil
		}

		assertValue := func(want string, wantCalls int32) {
			t.Helper()
			value, err := cache.get(t.Context(), "k", mint)
			if err != nil || value != want {
				t.Fatalf("get() = (%q, %v), want (%q, nil)", value, err, want)
			}
			if got := calls.Load(); got != wantCalls {
				t.Fatalf("mint calls = %d, want %d", got, wantCalls)
			}
		}

		assertValue("token-1", 1)
		assertValue("token-1", 1)
		clock.Advance(30 * time.Second)
		assertValue("token-1", 1)
		clock.Advance(31 * time.Second)
		assertValue("token-2", 2)
	})

	t.Run("zero expiry uses default ttl", func(t *testing.T) {
		t.Parallel()

		clock := newFakeClock(base)
		cache := newTokenCache[string](clock.Now, 0, modelsCacheTTL)
		var calls atomic.Int32
		mint := func(context.Context) (string, time.Time, error) {
			calls.Add(1)
			return "cached", time.Time{}, nil
		}
		value, err := cache.get(t.Context(), "k", mint)
		if err != nil || value != "cached" {
			t.Fatalf("get() = (%q, %v), want (cached, nil)", value, err)
		}
		clock.Advance(modelsCacheTTL - time.Second)
		if _, err := cache.get(t.Context(), "k", mint); err != nil {
			t.Fatalf("get() before ttl error = %v", err)
		}
		clock.Advance(2 * time.Second)
		if _, err := cache.get(t.Context(), "k", mint); err != nil {
			t.Fatalf("get() after ttl error = %v", err)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("mint calls = %d, want 2", got)
		}
	})

	t.Run("invalidateFailuresPrefix clears matching failures only", func(t *testing.T) {
		t.Parallel()

		clock := newFakeClock(base)
		cache := newTokenCache[string](clock.Now, tokenCacheMargin, time.Hour)
		var calls atomic.Int32
		expires := clock.Now().Add(time.Hour)
		success := func(_ context.Context) (string, time.Time, error) {
			return "v" + strconv.Itoa(int(calls.Add(1))), expires, nil
		}
		failure := func(_ context.Context) (string, time.Time, error) {
			calls.Add(1)
			return "", time.Time{}, errors.New("upstream failure")
		}
		if _, err := cache.get(t.Context(), "models:a:fail", failure); err == nil {
			t.Fatal("get(models:a:fail) error = nil, want cached failure")
		}
		if _, err := cache.get(t.Context(), "models:a:ok", success); err != nil {
			t.Fatalf("get(models:a:ok): %v", err)
		}
		if _, err := cache.get(t.Context(), "models:b:fail", failure); err == nil {
			t.Fatal("get(models:b:fail) error = nil, want cached failure")
		}
		cache.invalidateFailuresPrefix("models:a:")
		if _, err := cache.get(t.Context(), "models:b:fail", failure); err == nil {
			t.Fatal("unmatched failure evicted, want still cached")
		}
		if _, err := cache.get(t.Context(), "models:a:ok", success); err != nil {
			t.Fatalf("cached success after invalidateFailuresPrefix: %v", err)
		}
		value, err := cache.get(t.Context(), "models:a:fail", success)
		if err != nil || value != "v4" {
			t.Fatalf("cleared failure after invalidateFailuresPrefix = (%q, %v), want v4", value, err)
		}
		if got := calls.Load(); got != 4 {
			t.Fatalf("mint calls = %d, want 4", got)
		}
	})

	t.Run("invalidate forces remint", func(t *testing.T) {
		t.Parallel()

		clock := newFakeClock(base)
		cache := newTokenCache[string](clock.Now, tokenCacheMargin, time.Hour)
		var calls atomic.Int32
		mint := func(context.Context) (string, time.Time, error) {
			if calls.Add(1) == 1 {
				return "first", clock.Now().Add(time.Hour), nil
			}
			return "second", clock.Now().Add(time.Hour), nil
		}
		value, err := cache.get(t.Context(), "k", mint)
		if err != nil || value != "first" {
			t.Fatalf("get() = (%q, %v), want (first, nil)", value, err)
		}
		value, err = cache.get(t.Context(), "k", mint)
		if err != nil || value != "first" {
			t.Fatalf("cached get() = (%q, %v), want (first, nil)", value, err)
		}
		cache.invalidate("k")
		value, err = cache.get(t.Context(), "k", mint)
		if err != nil || value != "second" {
			t.Fatalf("get() after invalidate = (%q, %v), want (second, nil)", value, err)
		}
		cache.invalidate("missing")
		value, err = cache.get(t.Context(), "k", mint)
		if err != nil || value != "second" {
			t.Fatalf("cached get() after missing invalidate = (%q, %v), want (second, nil)", value, err)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("mint calls = %d, want 2", got)
		}
	})
}
