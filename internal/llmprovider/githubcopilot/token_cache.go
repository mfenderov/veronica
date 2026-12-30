package githubcopilot

import (
	"context"
	"strings"
	"sync"
	"time"
)

const (
	tokenCacheMargin          = 60 * time.Second
	tokenCacheNegativeBackoff = 30 * time.Second
)

type cacheEntry[T any] struct {
	value     T
	expiresAt time.Time
	errUntil  time.Time
	err       error
}

func (e *cacheEntry[T]) fresh(now time.Time, margin time.Duration) bool {
	if e.err != nil {
		return now.Before(e.errUntil)
	}
	return now.Before(e.expiresAt.Add(-margin))
}

func (e *cacheEntry[T]) result() (T, error) {
	if e.err != nil {
		var zero T
		return zero, e.err
	}
	return e.value, nil
}

type inflightCall[T any] struct {
	done  chan struct{}
	value T
	err   error
}

type tokenCache[T any] struct {
	mu         sync.Mutex
	entries    map[string]*cacheEntry[T]
	inflight   map[string]*inflightCall[T]
	now        func() time.Time
	margin     time.Duration
	defaultTTL time.Duration
}

func newTokenCache[T any](now func() time.Time, margin, defaultTTL time.Duration) *tokenCache[T] {
	if now == nil {
		now = time.Now
	}
	return &tokenCache[T]{
		entries:    make(map[string]*cacheEntry[T]),
		inflight:   make(map[string]*inflightCall[T]),
		now:        now,
		margin:     margin,
		defaultTTL: defaultTTL,
	}
}

func (c *tokenCache[T]) get(ctx context.Context, key string, mint func(context.Context) (T, time.Time, error)) (T, error) {
	c.mu.Lock()
	if entry, ok := c.entries[key]; ok && entry.fresh(c.now(), c.margin) {
		c.mu.Unlock()
		return entry.result()
	}
	if call, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.value, call.err
		case <-ctx.Done():
			var zero T
			return zero, ctx.Err()
		}
	}
	call := &inflightCall[T]{done: make(chan struct{})}
	c.inflight[key] = call
	c.mu.Unlock()

	value, expiresAt, err := mint(context.WithoutCancel(ctx))

	c.mu.Lock()
	c.storeLocked(key, value, expiresAt, err)
	delete(c.inflight, key)
	call.value = value
	call.err = err
	close(call.done)
	c.mu.Unlock()
	return value, err
}

func (c *tokenCache[T]) storeLocked(key string, value T, expiresAt time.Time, err error) {
	now := c.now()
	if err != nil {
		c.entries[key] = &cacheEntry[T]{err: err, errUntil: now.Add(tokenCacheNegativeBackoff)}
		return
	}
	if expiresAt.IsZero() {
		expiresAt = now.Add(c.defaultTTL)
	}
	c.entries[key] = &cacheEntry[T]{value: value, expiresAt: expiresAt}
}

func (c *tokenCache[T]) invalidate(key string) {
	c.mu.Lock()
	delete(c.entries, key)
	c.mu.Unlock()
}

func (c *tokenCache[T]) invalidateFailuresPrefix(prefix string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, entry := range c.entries {
		if entry.err != nil && strings.HasPrefix(key, prefix) {
			delete(c.entries, key)
		}
	}
}
