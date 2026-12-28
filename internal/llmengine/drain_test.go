package llmengine

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

type drainGatedBody struct {
	prefix    []byte
	tail      []byte
	release   <-chan struct{}
	blocked   chan struct{}
	blockOnce sync.Once
	sentTail  bool
}

func (b *drainGatedBody) Read(p []byte) (int, error) {
	if len(b.prefix) > 0 {
		n := copy(p, b.prefix)
		b.prefix = b.prefix[n:]
		return n, nil
	}
	if !b.sentTail {
		b.blockOnce.Do(func() { close(b.blocked) })
		<-b.release
		b.sentTail = true
	}
	if len(b.tail) > 0 {
		n := copy(p, b.tail)
		b.tail = b.tail[n:]
		return n, nil
	}
	return 0, io.EOF
}

func (b *drainGatedBody) Close() error { return nil }

type drainCancelBody struct {
	prefix    []byte
	done      <-chan struct{}
	blocked   chan struct{}
	blockOnce sync.Once
	observed  atomic.Bool
}

func (b *drainCancelBody) Read(p []byte) (int, error) {
	if len(b.prefix) > 0 {
		n := copy(p, b.prefix)
		b.prefix = b.prefix[n:]
		return n, nil
	}
	b.blockOnce.Do(func() { close(b.blocked) })
	<-b.done
	b.observed.Store(true)
	return 0, context.Canceled
}

func (b *drainCancelBody) Close() error { return nil }

type drainRequestRun struct {
	recorder *httptest.ResponseRecorder
	done     chan struct{}
}

func startStreamRequest(handler http.Handler, body string) *drainRequestRun {
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/z/work/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	run := &drainRequestRun{recorder: recorder, done: make(chan struct{})}
	go func() {
		defer close(run.done)
		handler.ServeHTTP(recorder, req)
	}()
	return run
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func waitDrainDone(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Drain to return")
		return nil
	}
}

func waitDraining(t *testing.T, engine *Engine) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for !engine.draining.Load() {
		select {
		case <-deadline:
			t.Fatal("timed out waiting for engine to enter draining state")
		case <-time.After(time.Millisecond):
		}
	}
}

func findLogEntry(t *testing.T, logs *fakeRequestLogs, provider string) llmdomain.RequestLog {
	t.Helper()
	for _, entry := range logs.entriesCopy() {
		if entry.Provider == provider {
			return entry
		}
	}
	t.Fatalf("no log entry for provider %q", provider)
	return llmdomain.RequestLog{}
}

func TestDrainRejectsNewRequestsWith503Overloaded(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	if err := h.engine.Drain(t.Context()); err != nil {
		t.Fatalf("Drain() error = %v", err)
	}
	targets := []string{
		"/v1/messages",
		"/z/work/v1/messages",
		"/v1/messages/count_tokens",
		"/z/work/v1/messages/count_tokens",
	}
	for _, target := range targets {
		recorder := postMessages(h.handler, target, `{"model":"hf/Smart"}`)
		assertAnthropicError(t, recorder, http.StatusServiceUnavailable, "overloaded_error", "server restarting")
		if cc := recorder.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("%s Cache-Control = %q, want no-store", target, cc)
		}
		if xab := recorder.Header().Get("X-Accel-Buffering"); xab != "no" {
			t.Errorf("%s X-Accel-Buffering = %q, want no", target, xab)
		}
	}
	if h.provider.callCount() != 0 {
		t.Errorf("provider callCount = %d, want 0", h.provider.callCount())
	}
	if len(h.logs.entriesCopy()) != 0 {
		t.Errorf("log entries = %d, want 0", len(h.logs.entriesCopy()))
	}
}

func TestDrainFastExitWhenNoActiveStreams(t *testing.T) {
	t.Parallel()

	h := newHarness(t, func(cfg *Config) { cfg.DrainGrace = 30 * time.Second })
	start := time.Now()
	if err := h.engine.Drain(t.Context()); err != nil {
		t.Fatalf("Drain() error = %v", err)
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Errorf("Drain() waited %v with zero active streams, want fast exit", elapsed)
	}
	start = time.Now()
	if err := h.engine.Drain(t.Context()); err != nil {
		t.Fatalf("second Drain() error = %v", err)
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Errorf("second Drain() waited %v with zero active streams, want fast exit", elapsed)
	}
}

func TestDrainGraceDefaults(t *testing.T) {
	t.Parallel()

	engine, err := New(newValidationConfig())
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if engine.drainGrace != 30*time.Second {
		t.Errorf("drainGrace default = %v, want 30s", engine.drainGrace)
	}
	cfg := newValidationConfig()
	cfg.DrainGrace = 2 * time.Second
	engine, err = New(cfg)
	if err != nil {
		t.Fatalf("New() with override error = %v", err)
	}
	if engine.drainGrace != 2*time.Second {
		t.Errorf("drainGrace override = %v, want 2s", engine.drainGrace)
	}
}

func TestDrainWaitsForActiveStreamToCompleteWithinGrace(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	blocked := make(chan struct{})
	prefix := sseMessageStart + sseContentStart + sseContentDelta
	tail := sseMessageDelta + sseMessageStop
	body := &drainGatedBody{prefix: []byte(prefix), tail: []byte(tail), release: release, blocked: blocked}
	a := newAttemptProvider("a")
	a.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return streamUpstream(body), nil
	}
	h := newAttemptsHarness(t, []llmdomain.Provider{a}, func(cfg *Config) {
		cfg.DrainGrace = 2 * time.Second
	})

	run := startStreamRequest(h.handler, `{"model":"a/m"}`)
	<-blocked
	drainDone := make(chan error, 1)
	go func() { drainDone <- h.engine.Drain(t.Context()) }()
	waitDraining(t, h.engine)
	select {
	case err := <-drainDone:
		t.Fatalf("Drain returned early (err=%v) before active stream completed", err)
	case <-time.After(20 * time.Millisecond):
	}

	close(release)
	waitClosed(t, run.done, "stream handler")
	if err := waitDrainDone(t, drainDone); err != nil {
		t.Fatalf("Drain() error = %v", err)
	}

	if run.recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", run.recorder.Code, run.recorder.Body.String())
	}
	wantBody := prefix + tail
	if got := run.recorder.Body.String(); got != wantBody {
		t.Errorf("body = %q, want %q", got, wantBody)
	}
	if strings.Contains(run.recorder.Body.String(), "server restarting") {
		t.Errorf("body contains restart frame: %q", run.recorder.Body.String())
	}
	if a.callCount() != 1 {
		t.Errorf("provider calls = %d, want 1", a.callCount())
	}
	entry := h.logs.onlyEntry(t)
	assertAttemptLog(t, entry, 0, "a", "m", "", http.StatusOK, "")
	if entry.TTFTMs <= 0 {
		t.Errorf("TTFTMs = %d, want positive", entry.TTFTMs)
	}
	assertLogUsage(t, entry, usageStats{
		inputTokens: 10, cachedInputTokens: 4, cacheWriteTokens: 2, outputTokens: 7,
		inputSeen: true, outputSeen: true,
	})
}

func TestDrainAbortsActiveStreamAtGraceWithRestartFrame(t *testing.T) {
	t.Parallel()

	prefix := sseMessageStart + sseContentDelta
	blocked := make(chan struct{})
	bodyCh := make(chan *drainCancelBody, 1)
	a := newAttemptProvider("a")
	a.respond = func(ctx context.Context, _ llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		body := &drainCancelBody{prefix: []byte(prefix), done: ctx.Done(), blocked: blocked}
		bodyCh <- body
		return streamUpstream(body), nil
	}
	b := newAttemptProvider("b")
	b.respond = respondOK()
	h := newAttemptsHarness(t, []llmdomain.Provider{a, b}, func(cfg *Config) {
		cfg.DrainGrace = 20 * time.Millisecond
		cfg.Aliases = workAlias(Target{ProviderID: "a", Model: "m"}, Target{ProviderID: "b", Model: "m"})
	})

	run := startStreamRequest(h.handler, `{"model":"smart"}`)
	body := <-bodyCh
	<-blocked
	if err := h.engine.Drain(t.Context()); err != nil {
		t.Fatalf("Drain() error = %v", err)
	}
	waitClosed(t, run.done, "stream handler")

	if !body.observed.Load() {
		t.Error("upstream body did not observe cancellation")
	}
	if run.recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", run.recorder.Code, run.recorder.Body.String())
	}
	wantBody := prefix + sseRestartFrame
	if got := run.recorder.Body.String(); got != wantBody {
		t.Errorf("body = %q, want %q", got, wantBody)
	}
	if n := strings.Count(run.recorder.Body.String(), sseRestartFrame); n != 1 {
		t.Errorf("restart frame count = %d, want 1", n)
	}
	if a.callCount() != 1 || b.callCount() != 0 {
		t.Fatalf("calls = a:%d b:%d, want a:1 b:0", a.callCount(), b.callCount())
	}
	entry := h.logs.onlyEntry(t)
	assertAttemptLog(t, entry, 0, "a", "m", "", http.StatusOK, llmdomain.FailureStreamTruncated)
	if entry.TTFTMs <= 0 {
		t.Errorf("TTFTMs = %d, want positive", entry.TTFTMs)
	}
	assertLogUsage(t, entry, usageStats{inputTokens: 10, cachedInputTokens: 4, cacheWriteTokens: 2, inputSeen: true})
}

func TestDrainHonorsCallerDeadline(t *testing.T) {
	t.Parallel()

	prefix := sseMessageStart + sseContentDelta
	blocked := make(chan struct{})
	bodyCh := make(chan *drainCancelBody, 1)
	a := newAttemptProvider("a")
	a.respond = func(ctx context.Context, _ llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		body := &drainCancelBody{prefix: []byte(prefix), done: ctx.Done(), blocked: blocked}
		bodyCh <- body
		return streamUpstream(body), nil
	}
	h := newAttemptsHarness(t, []llmdomain.Provider{a}, func(cfg *Config) {
		cfg.DrainGrace = 5 * time.Second
	})

	run := startStreamRequest(h.handler, `{"model":"a/m"}`)
	body := <-bodyCh
	<-blocked
	drainCtx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := h.engine.Drain(drainCtx); err != nil {
		t.Fatalf("Drain() error = %v", err)
	}
	elapsed := time.Since(start)
	waitClosed(t, run.done, "stream handler")

	if elapsed > time.Second {
		t.Errorf("Drain() took %v with 20ms caller deadline and 5s grace, want fast abort", elapsed)
	}
	if !body.observed.Load() {
		t.Error("upstream body did not observe cancellation")
	}
	if run.recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", run.recorder.Code, run.recorder.Body.String())
	}
	wantBody := prefix + sseRestartFrame
	if got := run.recorder.Body.String(); got != wantBody {
		t.Errorf("body = %q, want %q", got, wantBody)
	}
	entry := h.logs.onlyEntry(t)
	assertAttemptLog(t, entry, 0, "a", "m", "", http.StatusOK, llmdomain.FailureStreamTruncated)
}

func TestDrainMultipleStreamsWaitsAndAbortsRemaining(t *testing.T) {
	t.Parallel()

	releaseA := make(chan struct{})
	blockedA := make(chan struct{})
	prefixA := sseMessageStart + sseContentStart + sseContentDelta
	tailA := sseMessageDelta + sseMessageStop
	a := newAttemptProvider("a")
	a.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		body := &drainGatedBody{prefix: []byte(prefixA), tail: []byte(tailA), release: releaseA, blocked: blockedA}
		return streamUpstream(body), nil
	}

	prefixB := sseMessageStart + sseContentDelta
	blockedB := make(chan struct{})
	bodyBCh := make(chan *drainCancelBody, 1)
	b := newAttemptProvider("b")
	b.respond = func(ctx context.Context, _ llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		body := &drainCancelBody{prefix: []byte(prefixB), done: ctx.Done(), blocked: blockedB}
		bodyBCh <- body
		return streamUpstream(body), nil
	}
	h := newAttemptsHarness(t, []llmdomain.Provider{a, b}, func(cfg *Config) {
		cfg.DrainGrace = 300 * time.Millisecond
	})

	runA := startStreamRequest(h.handler, `{"model":"a/m"}`)
	runB := startStreamRequest(h.handler, `{"model":"b/m"}`)
	<-blockedA
	<-blockedB
	bodyB := <-bodyBCh

	drainDone := make(chan error, 1)
	go func() { drainDone <- h.engine.Drain(t.Context()) }()
	close(releaseA)
	waitClosed(t, runA.done, "completing stream handler")
	waitClosed(t, runB.done, "blocked stream handler")
	if err := waitDrainDone(t, drainDone); err != nil {
		t.Fatalf("Drain() error = %v", err)
	}

	if runA.recorder.Code != http.StatusOK {
		t.Fatalf("stream A status = %d, want 200 (body %s)", runA.recorder.Code, runA.recorder.Body.String())
	}
	if wantBody := prefixA + tailA; runA.recorder.Body.String() != wantBody {
		t.Errorf("stream A body = %q, want %q", runA.recorder.Body.String(), wantBody)
	}
	if strings.Contains(runA.recorder.Body.String(), "server restarting") {
		t.Errorf("stream A body contains restart frame: %q", runA.recorder.Body.String())
	}
	if runB.recorder.Code != http.StatusOK {
		t.Fatalf("stream B status = %d, want 200 (body %s)", runB.recorder.Code, runB.recorder.Body.String())
	}
	if wantBody := prefixB + sseRestartFrame; runB.recorder.Body.String() != wantBody {
		t.Errorf("stream B body = %q, want %q", runB.recorder.Body.String(), wantBody)
	}
	if !bodyB.observed.Load() {
		t.Error("blocked upstream body did not observe cancellation")
	}
	if a.callCount() != 1 || b.callCount() != 1 {
		t.Fatalf("calls = a:%d b:%d, want a:1 b:1", a.callCount(), b.callCount())
	}
	entries := h.logs.entriesCopy()
	if len(entries) != 2 {
		t.Fatalf("log rows = %d, want 2: %+v", len(entries), entries)
	}
	entryA := findLogEntry(t, h.logs, "a")
	assertAttemptLog(t, entryA, 0, "a", "m", "", http.StatusOK, "")
	entryB := findLogEntry(t, h.logs, "b")
	assertAttemptLog(t, entryB, 0, "b", "m", "", http.StatusOK, llmdomain.FailureStreamTruncated)
	assertLogUsage(t, entryA, usageStats{
		inputTokens: 10, cachedInputTokens: 4, cacheWriteTokens: 2, outputTokens: 7,
		inputSeen: true, outputSeen: true,
	})
	assertLogUsage(t, entryB, usageStats{inputTokens: 10, cachedInputTokens: 4, cacheWriteTokens: 2, inputSeen: true})
	if active := h.engine.streams.count(); active != 0 {
		t.Errorf("active streams after Drain = %d, want 0", active)
	}
}

func TestStreamRegistryEndIdempotentAndAbortOnce(t *testing.T) {
	t.Parallel()

	registry := newStreamRegistry()
	if !registry.waitIdle(t.Context()) {
		t.Fatal("new registry is not idle")
	}
	var aborts atomic.Int32
	stream := registry.begin(func() { aborts.Add(1) })
	if registry.count() != 1 {
		t.Fatalf("count = %d, want 1", registry.count())
	}
	registry.abortAll()
	registry.abortAll()
	if aborts.Load() != 1 {
		t.Errorf("abort calls = %d, want 1", aborts.Load())
	}
	if !stream.aborted.Load() {
		t.Error("stream.aborted = false, want true")
	}
	registry.end(stream)
	registry.end(stream)
	registry.end(nil)
	if registry.count() != 0 {
		t.Fatalf("count after end = %d, want 0", registry.count())
	}
	if !registry.waitIdle(t.Context()) {
		t.Fatal("registry is not idle after end")
	}

	blocked := registry.begin(func() {})
	fastCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if registry.waitIdle(fastCtx) {
		t.Fatal("waitIdle returned true with an active stream and canceled context")
	}
	registry.end(blocked)
}
