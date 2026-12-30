package llmengine

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultDrainGrace = 30 * time.Second
	// drainAbortWait bounds the safety wait after aborting streams at grace or
	// caller deadline end; part of the 44s worker drain budget.
	drainAbortWait = 2 * time.Second
)

func drainGraceOrDefault(grace time.Duration) time.Duration {
	if grace <= 0 {
		return defaultDrainGrace
	}
	return grace
}

type activeStream struct {
	aborted atomic.Bool
	abort   func()
}

type streamRegistry struct {
	mu     sync.Mutex
	active map[*activeStream]struct{}
	idle   chan struct{}
}

func newStreamRegistry() *streamRegistry {
	idle := make(chan struct{})
	close(idle)
	return &streamRegistry{active: make(map[*activeStream]struct{}), idle: idle}
}

func (r *streamRegistry) begin(abort func()) *activeStream {
	stream := &activeStream{abort: abort}
	r.mu.Lock()
	if len(r.active) == 0 {
		r.idle = make(chan struct{})
	}
	r.active[stream] = struct{}{}
	r.mu.Unlock()
	return stream
}

func (r *streamRegistry) end(stream *activeStream) {
	if stream == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.active[stream]; !ok {
		return
	}
	delete(r.active, stream)
	if len(r.active) == 0 {
		close(r.idle)
	}
}

func (r *streamRegistry) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.active)
}

func (r *streamRegistry) waitIdle(ctx context.Context) bool {
	for {
		r.mu.Lock()
		if len(r.active) == 0 {
			r.mu.Unlock()
			return true
		}
		idle := r.idle
		r.mu.Unlock()
		select {
		case <-idle:
		case <-ctx.Done():
			return false
		}
	}
}

func (r *streamRegistry) abortAll() {
	r.mu.Lock()
	entries := make([]*activeStream, 0, len(r.active))
	for stream := range r.active {
		entries = append(entries, stream)
	}
	r.mu.Unlock()
	for _, stream := range entries {
		if stream.aborted.Swap(true) {
			continue
		}
		stream.abort()
	}
}

// Drain rejects new messages and count_tokens requests, waits for active
// committed streams up to the configured drain grace or the caller context
// deadline (whichever comes first), then aborts any remaining streams.
func (e *Engine) Drain(ctx context.Context) error {
	e.draining.Store(true)
	if e.streams.count() == 0 {
		return nil
	}
	waitCtx, cancel := context.WithTimeout(ctx, e.drainGrace)
	defer cancel()
	if e.streams.waitIdle(waitCtx) {
		return nil
	}
	e.streams.abortAll()
	e.waitForAbortedStreams(ctx)
	return nil
}

func (e *Engine) waitForAbortedStreams(ctx context.Context) {
	waitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), drainAbortWait)
	defer cancel()
	if !e.streams.waitIdle(waitCtx) {
		slog.Warn("llm drain timed out waiting for aborted streams", "active", e.streams.count())
	}
}

func (e *Engine) rejectWhileDraining(w http.ResponseWriter) bool {
	if !e.draining.Load() {
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	writeAnthropicError(w, http.StatusServiceUnavailable, errorTypeOverloaded, "server restarting")
	return true
}
