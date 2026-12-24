package llmengine

import (
	"context"
	"errors"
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

const (
	sseMessageStart = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10,\"cache_read_input_tokens\":4,\"cache_creation_input_tokens\":2}}}\n\n"
	sseContentStart = "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"
	sseContentDelta = "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n"
	sseMessageDelta = "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":7}}\n\n"
	sseMessageStop  = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	ssePing         = "event: ping\ndata: {\"type\":\"ping\"}\n\n"

	sseOverloadedEvent = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"upstream overloaded detail\"}}\n\n"

	wantStreamErrorFrame = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"upstream stream interrupted\"}}\n\n"
)

const sampleSSEStream = sseMessageStart + sseContentStart + sseContentDelta + sseMessageDelta + sseMessageStop

type scriptedBody struct {
	chunks     [][]byte
	index      int
	offset     int
	beforeRead func(index int)
	closed     atomic.Bool
}

func (b *scriptedBody) Read(p []byte) (int, error) {
	if b.index >= len(b.chunks) {
		return 0, io.EOF
	}
	if b.offset == 0 && b.beforeRead != nil {
		b.beforeRead(b.index)
	}
	chunk := b.chunks[b.index]
	n := copy(p, chunk[b.offset:])
	b.offset += n
	if b.offset >= len(chunk) {
		b.index++
		b.offset = 0
	}
	return n, nil
}

func (b *scriptedBody) Close() error {
	b.closed.Store(true)
	return nil
}

type blockingStreamBody struct {
	mu          sync.Mutex
	data        []byte
	done        <-chan struct{}
	closed      chan struct{}
	closeOnce   sync.Once
	blocked     chan struct{}
	blockedOnce sync.Once
}

func newBlockingStreamBody(data []byte, done <-chan struct{}, blocked chan struct{}) *blockingStreamBody {
	return &blockingStreamBody{data: data, done: done, closed: make(chan struct{}), blocked: blocked}
}

func (b *blockingStreamBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	if len(b.data) > 0 {
		n := copy(p, b.data)
		b.data = b.data[n:]
		b.mu.Unlock()
		return n, nil
	}
	b.mu.Unlock()
	if b.blocked != nil {
		b.blockedOnce.Do(func() { close(b.blocked) })
	}
	select {
	case <-b.closed:
		return 0, io.ErrClosedPipe
	case <-b.done:
		return 0, context.Canceled
	}
}

func (b *blockingStreamBody) Close() error {
	b.closeOnce.Do(func() { close(b.closed) })
	return nil
}

func streamUpstream(body io.ReadCloser) *llmdomain.UpstreamResponse {
	return &llmdomain.UpstreamResponse{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       body,
	}
}

func sseUpstream(body string) *llmdomain.UpstreamResponse {
	return streamUpstream(io.NopCloser(strings.NewReader(body)))
}

func TestSSEUsageParsing(t *testing.T) {
	t.Parallel()

	parser := &sseParser{}
	data := []byte(sampleSSEStream)
	for i := 0; i < len(data); i += 5 {
		end := min(i+5, len(data))
		parser.feed(data[i:end])
	}

	usage := parser.usage
	if usage.inputTokens != 10 || usage.cachedInputTokens != 4 || usage.cacheWriteTokens != 2 || usage.outputTokens != 7 {
		t.Fatalf("usage = %+v, want input=10 cached=4 cacheWrite=2 output=7", usage)
	}
	if usage.inputUnreported() || usage.outputUnreported() {
		t.Fatalf("unreported flags = input:%v output:%v, want both false", usage.inputUnreported(), usage.outputUnreported())
	}
}

func TestSSEUsageMissingFlags(t *testing.T) {
	t.Parallel()

	parser := &sseParser{}
	parser.feed([]byte("data: {\"type\":\"message_start\",\"message\":{}}\n\ndata: {\"type\":\"message_delta\",\"usage\":{}}\n\n"))

	if parser.usage != (usageStats{}) {
		t.Fatalf("usage = %+v, want zero", parser.usage)
	}
	if !parser.usage.inputUnreported() || !parser.usage.outputUnreported() {
		t.Fatalf("unreported flags = input:%v output:%v, want both true", parser.usage.inputUnreported(), parser.usage.outputUnreported())
	}
}

func TestSSEParserIgnoresNonDataAndInvalidLines(t *testing.T) {
	t.Parallel()

	parser := &sseParser{}
	parser.feed([]byte("event: ping\r\n: keepalive\r\ndata: \r\ndata: [DONE]\r\ndata: not-json\r\ndata: {\"type\":\"message_start\"}\r\ndata: {\"type\":\"message_delta\"}\r\ndata: {\"type\":\"ping\"}\r\n\r\n"))
	if parser.usage != (usageStats{}) {
		t.Fatalf("usage after junk = %+v, want zero", parser.usage)
	}

	parser.feed([]byte("data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10,\"cache_read_input_tokens\":4,\"cache_creation_input_tokens\":2}}}\r\n"))
	parser.feed([]byte("data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":7}}\r\n"))

	if parser.usage.inputTokens != 10 || parser.usage.cachedInputTokens != 4 ||
		parser.usage.cacheWriteTokens != 2 || parser.usage.outputTokens != 7 {
		t.Fatalf("usage after valid events = %+v", parser.usage)
	}
	if parser.usage.inputUnreported() || parser.usage.outputUnreported() {
		t.Fatalf("unreported flags = input:%v output:%v, want both false", parser.usage.inputUnreported(), parser.usage.outputUnreported())
	}
}

func TestSSEParserLineCapAndUsage(t *testing.T) {
	t.Parallel()

	parser := &sseParser{}
	oversized := "data: " + strings.Repeat("x", maxSSELineBytes) + "\n"
	for i := 0; i < len(oversized); i += 32 * 1024 {
		end := min(i+32*1024, len(oversized))
		parser.feed([]byte(oversized[i:end]))
		if len(parser.pending) > maxSSELineBytes {
			t.Fatalf("pending line bytes = %d, want <= %d", len(parser.pending), maxSSELineBytes)
		}
	}
	if parser.contentSeen || parser.terminal || parser.precommitError != nil || parser.usage != (usageStats{}) {
		t.Fatalf("oversized line changed parser state: %+v", parser)
	}

	parser.feed([]byte(sseMessageStart + sseContentDelta + sseMessageDelta + sseMessageStop))
	wantUsage := usageStats{
		inputTokens:       10,
		cachedInputTokens: 4,
		cacheWriteTokens:  2,
		outputTokens:      7,
		inputSeen:         true,
		outputSeen:        true,
	}
	if parser.usage != wantUsage {
		t.Fatalf("usage = %+v, want %+v", parser.usage, wantUsage)
	}
	if !parser.contentSeen || !parser.terminal || parser.precommitError != nil {
		t.Fatalf("parser flags = content:%v terminal:%v error:%+v", parser.contentSeen, parser.terminal, parser.precommitError)
	}
}

func TestSSEParserMarkers(t *testing.T) {
	t.Parallel()

	t.Run("content delta requires non-empty object", func(t *testing.T) {
		t.Parallel()
		parser := &sseParser{}
		for _, line := range []string{
			"data: {\"type\":\"content_block_delta\",\"delta\":{}}\n\n",
			"data: {\"type\":\"content_block_delta\",\"delta\":null}\n\n",
			"data: {\"type\":\"content_block_delta\",\"delta\":\"text\"}\n\n",
			"data: {\"type\":\"content_block_delta\"}\n\n",
		} {
			parser.feed([]byte(line))
		}
		if parser.contentSeen {
			t.Fatal("contentSeen = true for empty/non-object deltas")
		}
		parser.feed([]byte("data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n"))
		if !parser.contentSeen {
			t.Fatal("contentSeen = false, want true")
		}
	})

	t.Run("terminal markers", func(t *testing.T) {
		t.Parallel()
		stop := &sseParser{}
		stop.feed([]byte("data: {\"type\":\"message_stop\"}\n\n"))
		if !stop.terminal {
			t.Error("message_stop did not set terminal")
		}
		done := &sseParser{}
		done.feed([]byte("data: [DONE]\n\n"))
		if !done.terminal {
			t.Error("[DONE] did not set terminal")
		}
	})

	t.Run("in-band error before content", func(t *testing.T) {
		t.Parallel()
		parser := &sseParser{}
		parser.feed([]byte(sseOverloadedEvent))
		if parser.precommitError == nil || parser.precommitError.ErrorType != "overloaded_error" {
			t.Fatalf("precommitError = %+v, want overloaded_error", parser.precommitError)
		}
		parser.feed([]byte(sseContentDelta))
		if parser.precommitError == nil || !parser.contentSeen {
			t.Fatalf("precommitError = %+v contentSeen = %v, want error kept and content seen", parser.precommitError, parser.contentSeen)
		}
	})

	t.Run("error after content does not set precommit error", func(t *testing.T) {
		t.Parallel()
		parser := &sseParser{}
		parser.feed([]byte(sseContentDelta))
		parser.feed([]byte(sseOverloadedEvent))
		if parser.precommitError != nil {
			t.Fatalf("precommitError = %+v, want nil after content", parser.precommitError)
		}
		if !parser.contentSeen {
			t.Fatal("contentSeen = false, want true")
		}
	})
}

func TestParseNonStreamingUsage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		body string
		want usageStats
	}{
		{
			name: "full",
			body: `{"usage":{"input_tokens":10,"cache_read_input_tokens":4,"cache_creation_input_tokens":2,"output_tokens":7}}`,
			want: usageStats{inputTokens: 10, cachedInputTokens: 4, cacheWriteTokens: 2, outputTokens: 7, inputSeen: true, outputSeen: true},
		},
		{"empty object", `{}`, usageStats{}},
		{"empty usage", `{"usage":{}}`, usageStats{}},
		{"null usage", `{"usage":null}`, usageStats{}},
		{"input only", `{"usage":{"input_tokens":3}}`, usageStats{inputTokens: 3, inputSeen: true}},
		{"output only", `{"usage":{"output_tokens":5}}`, usageStats{outputTokens: 5, outputSeen: true}},
		{"invalid json", `not json`, usageStats{}},
		{"array", `[]`, usageStats{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := parseUsageJSON([]byte(tc.body))
			if got != tc.want {
				t.Fatalf("parseUsageJSON(%s) = %+v, want %+v", tc.body, got, tc.want)
			}
		})
	}
}

func TestEngineStreamConfigDefaults(t *testing.T) {
	t.Parallel()

	engine, err := New(newValidationConfig())
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if engine.idleTimeout != 120*time.Second || engine.preambleMaxEvents != 64 || engine.preambleMaxBytes != 256*1024 {
		t.Fatalf("stream defaults = idle:%v events:%d bytes:%d, want 120s/64/256KiB",
			engine.idleTimeout, engine.preambleMaxEvents, engine.preambleMaxBytes)
	}

	cfg := newValidationConfig()
	cfg.IdleTimeout = 5 * time.Second
	cfg.PreambleMaxEvents = 3
	cfg.PreambleMaxBytes = 128
	engine, err = New(cfg)
	if err != nil {
		t.Fatalf("New() with overrides error = %v", err)
	}
	if engine.idleTimeout != 5*time.Second || engine.preambleMaxEvents != 3 || engine.preambleMaxBytes != 128 {
		t.Fatalf("stream overrides = idle:%v events:%d bytes:%d, want 5s/3/128",
			engine.idleTimeout, engine.preambleMaxEvents, engine.preambleMaxBytes)
	}
}

func TestPreambleBuffersUntilContentDelta(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	chunks := [][]byte{
		[]byte(sseMessageStart),
		[]byte(sseContentStart),
		[]byte(sseContentDelta),
		[]byte(sseMessageDelta),
		[]byte(sseMessageStop),
	}
	recorder := httptest.NewRecorder()
	var snapshots []string
	body := &scriptedBody{chunks: chunks, beforeRead: func(int) {
		snapshots = append(snapshots, recorder.Body.String())
	}}
	h.provider.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return streamUpstream(body), nil
	}

	req := httptest.NewRequest(http.MethodPost, "/z/work/v1/messages", strings.NewReader(`{"model":"hf/Smart","stream":true}`))
	req.Header.Set("Content-Type", "application/json")
	h.handler.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	wantBody := sseMessageStart + sseContentStart + sseContentDelta + sseMessageDelta + sseMessageStop
	if recorder.Body.String() != wantBody {
		t.Errorf("body = %q, want %q", recorder.Body.String(), wantBody)
	}
	if ct := recorder.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q, want text/event-stream", ct)
	}
	if cc := recorder.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	if xab := recorder.Header().Get("X-Accel-Buffering"); xab != "no" {
		t.Errorf("X-Accel-Buffering = %q, want no", xab)
	}
	if len(snapshots) != len(chunks) {
		t.Fatalf("snapshots = %d, want %d", len(snapshots), len(chunks))
	}
	for i := 0; i < 3; i++ {
		if snapshots[i] != "" {
			t.Errorf("snapshot[%d] = %q, want empty before content delta commit", i, snapshots[i])
		}
	}
	wantCommitted := sseMessageStart + sseContentStart + sseContentDelta
	if snapshots[3] != wantCommitted {
		t.Errorf("snapshot[3] = %q, want buffered preamble through content delta", snapshots[3])
	}
	if snapshots[4] != wantCommitted+sseMessageDelta {
		t.Errorf("snapshot[4] = %q, want post-commit delta forwarded", snapshots[4])
	}
	if !body.closed.Load() {
		t.Error("upstream body was not closed")
	}

	entry := h.logs.onlyEntry(t)
	if entry.StatusCode != http.StatusOK || entry.FailureClass != "" {
		t.Errorf("log status/class = %d %q, want 200 empty", entry.StatusCode, entry.FailureClass)
	}
	if entry.TTFTMs <= 0 || entry.DurationMs <= 0 {
		t.Errorf("timing = ttft:%d duration:%d, want positive", entry.TTFTMs, entry.DurationMs)
	}
	assertLogUsage(t, entry, usageStats{
		inputTokens: 10, cachedInputTokens: 4, cacheWriteTokens: 2, outputTokens: 7,
		inputSeen: true, outputSeen: true,
	})
}

func TestPreambleInBandOverloadedErrorFallsBack(t *testing.T) {
	t.Parallel()

	a := newAttemptProvider("a")
	b := newAttemptProvider("b")
	var bodies []*trackingBody
	a.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		body := &trackingBody{reader: strings.NewReader(sseOverloadedEvent)}
		bodies = append(bodies, body)
		return streamUpstream(body), nil
	}
	b.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return sseUpstream(sampleSSEStream), nil
	}
	h := newAttemptsHarness(t, []llmdomain.Provider{a, b}, func(cfg *Config) {
		cfg.MaxTransientRetries = -1
		cfg.Aliases = workAlias(Target{ProviderID: "a", Model: "m"}, Target{ProviderID: "b", Model: "m"})
	})

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"smart"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if recorder.Body.String() != sampleSSEStream {
		t.Errorf("body = %q, want fallback stream content only", recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), "overloaded") || strings.Contains(recorder.Body.String(), "event: error") {
		t.Errorf("client received primary error body: %q", recorder.Body.String())
	}
	if a.callCount() != 1 || b.callCount() != 1 {
		t.Fatalf("calls = a:%d b:%d, want a:1 b:1", a.callCount(), b.callCount())
	}
	if len(bodies) != 1 || !bodies[0].closed {
		t.Errorf("primary body closed = %v, want true", len(bodies) == 1 && bodies[0].closed)
	}
	entries := h.logs.entriesCopy()
	if len(entries) != 2 {
		t.Fatalf("log rows = %d, want 2: %+v", len(entries), entries)
	}
	assertAttemptLog(t, entries[0], 0, "a", "m", "", http.StatusOK, llmdomain.FailureTransient)
	assertAttemptLog(t, entries[1], 1, "b", "m", "a/m", http.StatusOK, "")
}

func TestPreambleExhaustedErrorsReturnAnthropicJSON(t *testing.T) {
	t.Parallel()

	a := newAttemptProvider("a")
	a.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return sseUpstream(sseOverloadedEvent), nil
	}
	h := newAttemptsHarness(t, []llmdomain.Provider{a}, nil)

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"a/m"}`)
	assertAnthropicError(t, recorder, 529, "overloaded_error", "upstream overloaded")
	if strings.Contains(recorder.Body.String(), "event:") || strings.Contains(recorder.Body.String(), "detail") {
		t.Errorf("body = %q, want content-free Anthropic JSON", recorder.Body.String())
	}
	if a.callCount() != 2 {
		t.Fatalf("provider calls = %d, want 2 (initial + retry)", a.callCount())
	}
	entries := h.logs.entriesCopy()
	if len(entries) != 2 {
		t.Fatalf("log rows = %d, want 2: %+v", len(entries), entries)
	}
	assertAttemptLog(t, entries[0], 0, "a", "m", "", http.StatusOK, llmdomain.FailureTransient)
	assertAttemptLog(t, entries[1], 1, "a", "m", "", http.StatusOK, llmdomain.FailureTransient)
}

func TestPreambleInBandErrorMappings(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		sse         string
		wantStatus  int
		wantType    string
		wantMessage string
		wantClass   llmdomain.FailureClass
	}{
		{
			name:        "overloaded_error",
			sse:         "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"secret detail\"}}\n\n",
			wantStatus:  529,
			wantType:    "overloaded_error",
			wantMessage: "upstream overloaded",
			wantClass:   llmdomain.FailureTransient,
		},
		{
			name:        "authentication_error",
			sse:         "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"authentication_error\",\"message\":\"secret detail\"}}\n\n",
			wantStatus:  http.StatusUnauthorized,
			wantType:    "authentication_error",
			wantMessage: "upstream authentication failed",
			wantClass:   llmdomain.FailureAuthInvalid,
		},
		{
			name:        "rate_limit_error",
			sse:         "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"secret detail\"}}\n\n",
			wantStatus:  http.StatusTooManyRequests,
			wantType:    "rate_limit_error",
			wantMessage: "upstream rate limited",
			wantClass:   llmdomain.FailureRateLimit,
		},
		{
			name:        "invalid_request_error",
			sse:         "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"message\":\"secret detail\"}}\n\n",
			wantStatus:  http.StatusBadRequest,
			wantType:    "invalid_request_error",
			wantMessage: "upstream rejected request",
			wantClass:   llmdomain.FailureCallerFault,
		},
		{
			name:        "api_error",
			sse:         "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"secret detail\"}}\n\n",
			wantStatus:  http.StatusBadGateway,
			wantType:    "api_error",
			wantMessage: "upstream error",
			wantClass:   llmdomain.FailureTransient,
		},
		{
			name:        "unknown error type",
			sse:         "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"billing_error\",\"message\":\"secret detail\"}}\n\n",
			wantStatus:  http.StatusBadGateway,
			wantType:    "api_error",
			wantMessage: "upstream error",
			wantClass:   llmdomain.FailureTransient,
		},
		{
			name:        "event name only",
			sse:         "event: error\ndata: {}\n\n",
			wantStatus:  http.StatusBadGateway,
			wantType:    "api_error",
			wantMessage: "upstream error",
			wantClass:   llmdomain.FailureTransient,
		},
		{
			name:        "type error without event name",
			sse:         "data: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"secret detail\"}}\n\n",
			wantStatus:  529,
			wantType:    "overloaded_error",
			wantMessage: "upstream overloaded",
			wantClass:   llmdomain.FailureTransient,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newAttemptProvider("a")
			sse := tc.sse
			a.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
				return sseUpstream(sse), nil
			}
			h := newAttemptsHarness(t, []llmdomain.Provider{a}, func(cfg *Config) {
				cfg.MaxTransientRetries = -1
			})
			recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"a/m"}`)
			assertAnthropicError(t, recorder, tc.wantStatus, tc.wantType, tc.wantMessage)
			if strings.Contains(recorder.Body.String(), "secret detail") {
				t.Errorf("body leaked upstream error message: %q", recorder.Body.String())
			}
			entry := h.logs.onlyEntry(t)
			assertAttemptLog(t, entry, 0, "a", "m", "", http.StatusOK, tc.wantClass)
		})
	}
}

func TestEmptyStreamRetriedThenFallback(t *testing.T) {
	t.Parallel()

	t.Run("retried then fallback succeeds", func(t *testing.T) {
		t.Parallel()
		a := newAttemptProvider("a")
		b := newAttemptProvider("b")
		a.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
			return sseUpstream(""), nil
		}
		b.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
			return sseUpstream(sampleSSEStream), nil
		}
		h := newAttemptsHarness(t, []llmdomain.Provider{a, b}, func(cfg *Config) {
			cfg.Aliases = workAlias(Target{ProviderID: "a", Model: "m"}, Target{ProviderID: "b", Model: "m"})
		})

		recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"smart"}`)
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
		}
		if recorder.Body.String() != sampleSSEStream {
			t.Errorf("body = %q, want fallback stream", recorder.Body.String())
		}
		if a.callCount() != 2 || b.callCount() != 1 {
			t.Fatalf("calls = a:%d b:%d, want a:2 b:1", a.callCount(), b.callCount())
		}
		entries := h.logs.entriesCopy()
		if len(entries) != 3 {
			t.Fatalf("log rows = %d, want 3: %+v", len(entries), entries)
		}
		assertAttemptLog(t, entries[0], 0, "a", "m", "", http.StatusOK, llmdomain.FailureTransient)
		assertAttemptLog(t, entries[1], 1, "a", "m", "", http.StatusOK, llmdomain.FailureTransient)
		assertAttemptLog(t, entries[2], 2, "b", "m", "a/m", http.StatusOK, "")
	})

	t.Run("all empty returns 502", func(t *testing.T) {
		t.Parallel()
		a := newAttemptProvider("a")
		a.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
			return sseUpstream(""), nil
		}
		h := newAttemptsHarness(t, []llmdomain.Provider{a}, nil)

		recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"a/m"}`)
		assertAnthropicError(t, recorder, http.StatusBadGateway, "api_error", "upstream stream empty")
		if a.callCount() != 2 {
			t.Fatalf("provider calls = %d, want 2 (initial + retry)", a.callCount())
		}
		entries := h.logs.entriesCopy()
		if len(entries) != 2 {
			t.Fatalf("log rows = %d, want 2: %+v", len(entries), entries)
		}
		assertAttemptLog(t, entries[0], 0, "a", "m", "", http.StatusOK, llmdomain.FailureTransient)
		assertAttemptLog(t, entries[1], 1, "a", "m", "", http.StatusOK, llmdomain.FailureTransient)
	})
}

func TestPreambleCapsCommitStream(t *testing.T) {
	t.Parallel()

	t.Run("event cap commits buffered preamble", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, func(cfg *Config) { cfg.PreambleMaxEvents = 2 })
		chunks := [][]byte{
			[]byte(ssePing),
			[]byte(ssePing),
			[]byte(ssePing),
			[]byte(sseContentDelta),
			[]byte(sseMessageStop),
		}
		recorder := httptest.NewRecorder()
		var snapshots []string
		body := &scriptedBody{chunks: chunks, beforeRead: func(int) {
			snapshots = append(snapshots, recorder.Body.String())
		}}
		h.provider.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
			return streamUpstream(body), nil
		}

		req := httptest.NewRequest(http.MethodPost, "/z/work/v1/messages", strings.NewReader(`{"model":"hf/Smart","stream":true}`))
		req.Header.Set("Content-Type", "application/json")
		h.handler.ServeHTTP(recorder, req)

		wantBody := ssePing + ssePing + ssePing + sseContentDelta + sseMessageStop
		if recorder.Code != http.StatusOK || recorder.Body.String() != wantBody {
			t.Fatalf("status/body = %d/%q, want 200/%q", recorder.Code, recorder.Body.String(), wantBody)
		}
		if len(snapshots) != len(chunks) {
			t.Fatalf("snapshots = %d, want %d", len(snapshots), len(chunks))
		}
		if snapshots[0] != "" || snapshots[1] != "" {
			t.Errorf("snapshots before cap = %q/%q, want empty", snapshots[0], snapshots[1])
		}
		if wantCommitted := ssePing + ssePing; snapshots[2] != wantCommitted {
			t.Errorf("snapshot[2] = %q, want buffered pings committed at cap", snapshots[2])
		}
		entry := h.logs.onlyEntry(t)
		if entry.StatusCode != http.StatusOK || entry.FailureClass != "" {
			t.Errorf("log status/class = %d %q, want 200 empty", entry.StatusCode, entry.FailureClass)
		}
	})

	t.Run("byte cap commits buffered preamble", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, func(cfg *Config) { cfg.PreambleMaxBytes = 16 })
		chunks := [][]byte{
			[]byte(ssePing),
			[]byte(sseContentDelta),
			[]byte(sseMessageStop),
		}
		recorder := httptest.NewRecorder()
		var snapshots []string
		body := &scriptedBody{chunks: chunks, beforeRead: func(int) {
			snapshots = append(snapshots, recorder.Body.String())
		}}
		h.provider.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
			return streamUpstream(body), nil
		}

		req := httptest.NewRequest(http.MethodPost, "/z/work/v1/messages", strings.NewReader(`{"model":"hf/Smart","stream":true}`))
		req.Header.Set("Content-Type", "application/json")
		h.handler.ServeHTTP(recorder, req)

		wantBody := ssePing + sseContentDelta + sseMessageStop
		if recorder.Code != http.StatusOK || recorder.Body.String() != wantBody {
			t.Fatalf("status/body = %d/%q, want 200/%q", recorder.Code, recorder.Body.String(), wantBody)
		}
		if len(snapshots) != len(chunks) {
			t.Fatalf("snapshots = %d, want %d", len(snapshots), len(chunks))
		}
		if snapshots[0] != "" || snapshots[1] != ssePing {
			t.Errorf("snapshots = %q/%q, want empty then committed ping", snapshots[0], snapshots[1])
		}
		entry := h.logs.onlyEntry(t)
		if entry.StatusCode != http.StatusOK || entry.FailureClass != "" {
			t.Errorf("log status/class = %d %q, want 200 empty", entry.StatusCode, entry.FailureClass)
		}
	})
}

func TestPostCommitBareEOFLogsStreamTruncatedAndErrorFrame(t *testing.T) {
	t.Parallel()

	a := newAttemptProvider("a")
	b := newAttemptProvider("b")
	partial := sseMessageStart + sseContentDelta
	a.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return sseUpstream(partial), nil
	}
	b.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return sseUpstream(sampleSSEStream), nil
	}
	h := newAttemptsHarness(t, []llmdomain.Provider{a, b}, func(cfg *Config) {
		cfg.Aliases = workAlias(Target{ProviderID: "a", Model: "m"}, Target{ProviderID: "b", Model: "m"})
	})

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"smart"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if wantBody := partial + wantStreamErrorFrame; recorder.Body.String() != wantBody {
		t.Errorf("body = %q, want %q", recorder.Body.String(), wantBody)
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

func TestPostCommitReadErrorLogsStreamTruncated(t *testing.T) {
	t.Parallel()

	a := newAttemptProvider("a")
	b := newAttemptProvider("b")
	partial := sseMessageStart + sseContentDelta
	a.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return streamUpstream(&errorBody{data: []byte(partial), err: errors.New("stream broke")}), nil
	}
	b.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return sseUpstream(sampleSSEStream), nil
	}
	h := newAttemptsHarness(t, []llmdomain.Provider{a, b}, func(cfg *Config) {
		cfg.Aliases = workAlias(Target{ProviderID: "a", Model: "m"}, Target{ProviderID: "b", Model: "m"})
	})

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"smart"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if wantBody := partial + wantStreamErrorFrame; recorder.Body.String() != wantBody {
		t.Errorf("body = %q, want %q", recorder.Body.String(), wantBody)
	}
	if a.callCount() != 1 || b.callCount() != 0 {
		t.Fatalf("calls = a:%d b:%d, want a:1 b:0", a.callCount(), b.callCount())
	}
	entry := h.logs.onlyEntry(t)
	assertAttemptLog(t, entry, 0, "a", "m", "", http.StatusOK, llmdomain.FailureStreamTruncated)
}

func TestIdleTimeoutLogsIdleTimeoutAndErrorFrame(t *testing.T) {
	t.Parallel()

	a := newAttemptProvider("a")
	b := newAttemptProvider("b")
	prefix := sseMessageStart + sseContentDelta
	a.respond = func(ctx context.Context, _ llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return streamUpstream(newBlockingStreamBody([]byte(prefix), ctx.Done(), nil)), nil
	}
	b.respond = respondOK()
	h := newAttemptsHarness(t, []llmdomain.Provider{a, b}, func(cfg *Config) {
		cfg.IdleTimeout = 20 * time.Millisecond
		cfg.Aliases = workAlias(Target{ProviderID: "a", Model: "m"}, Target{ProviderID: "b", Model: "m"})
	})

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"smart"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if wantBody := prefix + wantStreamErrorFrame; recorder.Body.String() != wantBody {
		t.Errorf("body = %q, want %q", recorder.Body.String(), wantBody)
	}
	if a.callCount() != 1 || b.callCount() != 0 {
		t.Fatalf("calls = a:%d b:%d, want a:1 b:0", a.callCount(), b.callCount())
	}
	entry := h.logs.onlyEntry(t)
	assertAttemptLog(t, entry, 0, "a", "m", "", http.StatusOK, llmdomain.FailureIdleTimeout)
}

func TestPreambleTimeoutFallsBackToHealthyProvider(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{
			name: "ttft timeout falls back",
			mutate: func(cfg *Config) {
				cfg.TTFTTimeout = 20 * time.Millisecond
				cfg.MaxTransientRetries = -1
			},
		},
		{
			name: "idle timeout falls back",
			mutate: func(cfg *Config) {
				cfg.IdleTimeout = 20 * time.Millisecond
				cfg.MaxTransientRetries = -1
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newAttemptProvider("a")
			b := newAttemptProvider("b")
			a.respond = func(ctx context.Context, _ llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
				return streamUpstream(newBlockingStreamBody([]byte(sseMessageStart), ctx.Done(), nil)), nil
			}
			b.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
				return sseUpstream(sampleSSEStream), nil
			}
			h := newAttemptsHarness(t, []llmdomain.Provider{a, b}, func(cfg *Config) {
				tc.mutate(cfg)
				cfg.Aliases = workAlias(Target{ProviderID: "a", Model: "m"}, Target{ProviderID: "b", Model: "m"})
			})

			recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"smart"}`)
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
			}
			if recorder.Body.String() != sampleSSEStream {
				t.Errorf("body = %q, want fallback stream", recorder.Body.String())
			}
			if a.callCount() != 1 || b.callCount() != 1 {
				t.Fatalf("calls = a:%d b:%d, want a:1 b:1", a.callCount(), b.callCount())
			}
			entries := h.logs.entriesCopy()
			if len(entries) != 2 {
				t.Fatalf("log rows = %d, want 2: %+v", len(entries), entries)
			}
			assertAttemptLog(t, entries[0], 0, "a", "m", "", http.StatusOK, llmdomain.FailureTransient)
			assertAttemptLog(t, entries[1], 1, "b", "m", "a/m", http.StatusOK, "")
		})
	}
}

func TestPostCommitInBandErrorForwardedThenGenericFrameOnEOF(t *testing.T) {
	t.Parallel()

	a := newAttemptProvider("a")
	b := newAttemptProvider("b")
	body := &scriptedBody{chunks: [][]byte{
		[]byte(sseMessageStart),
		[]byte(sseContentDelta),
		[]byte(sseOverloadedEvent),
	}}
	a.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return streamUpstream(body), nil
	}
	b.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return sseUpstream(sampleSSEStream), nil
	}
	h := newAttemptsHarness(t, []llmdomain.Provider{a, b}, func(cfg *Config) {
		cfg.Aliases = workAlias(Target{ProviderID: "a", Model: "m"}, Target{ProviderID: "b", Model: "m"})
	})

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"smart"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	wantBody := sseMessageStart + sseContentDelta + sseOverloadedEvent + wantStreamErrorFrame
	if recorder.Body.String() != wantBody {
		t.Errorf("body = %q, want %q", recorder.Body.String(), wantBody)
	}
	if a.callCount() != 1 || b.callCount() != 0 {
		t.Fatalf("calls = a:%d b:%d, want a:1 b:0", a.callCount(), b.callCount())
	}
	if !body.closed.Load() {
		t.Error("upstream stream body was not closed")
	}
	entry := h.logs.onlyEntry(t)
	assertAttemptLog(t, entry, 0, "a", "m", "", http.StatusOK, llmdomain.FailureStreamTruncated)
}

func TestPreambleTimeoutReturns503(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{
			name: "ttft timeout",
			mutate: func(cfg *Config) {
				cfg.TTFTTimeout = 20 * time.Millisecond
				cfg.MaxTransientRetries = -1
			},
		},
		{
			name: "idle timeout",
			mutate: func(cfg *Config) {
				cfg.IdleTimeout = 20 * time.Millisecond
				cfg.MaxTransientRetries = -1
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newAttemptProvider("a")
			a.respond = func(ctx context.Context, _ llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
				return streamUpstream(newBlockingStreamBody([]byte(sseMessageStart), ctx.Done(), nil)), nil
			}
			h := newAttemptsHarness(t, []llmdomain.Provider{a}, tc.mutate)

			recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"a/m"}`)
			assertAnthropicError(t, recorder, http.StatusServiceUnavailable, "api_error", "upstream stream timeout")
			if a.callCount() != 1 {
				t.Fatalf("provider calls = %d, want 1", a.callCount())
			}
			entry := h.logs.onlyEntry(t)
			assertAttemptLog(t, entry, 0, "a", "m", "", http.StatusOK, llmdomain.FailureTransient)
		})
	}
}

func TestClientCancelLogsClientCanceled(t *testing.T) {
	t.Parallel()

	a := newAttemptProvider("a")
	b := newAttemptProvider("b")
	prefix := sseMessageStart + sseContentDelta
	blocked := make(chan struct{})
	a.respond = func(ctx context.Context, _ llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return streamUpstream(newBlockingStreamBody([]byte(prefix), ctx.Done(), blocked)), nil
	}
	b.respond = respondOK()
	h := newAttemptsHarness(t, []llmdomain.Provider{a, b}, func(cfg *Config) {
		cfg.Aliases = workAlias(Target{ProviderID: "a", Model: "m"}, Target{ProviderID: "b", Model: "m"})
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/z/work/v1/messages", strings.NewReader(`{"model":"smart"}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	done := make(chan struct{})
	go func() {
		h.handler.ServeHTTP(recorder, req)
		close(done)
	}()
	<-blocked
	cancel()
	<-done

	if recorder.Body.String() != prefix {
		t.Errorf("body = %q, want content only without error frame", recorder.Body.String())
	}
	if a.callCount() != 1 || b.callCount() != 0 {
		t.Fatalf("calls = a:%d b:%d, want a:1 b:0", a.callCount(), b.callCount())
	}
	entry := h.logs.onlyEntry(t)
	assertAttemptLog(t, entry, 0, "a", "m", "", http.StatusOK, llmdomain.FailureClientCanceled)
}

func TestPreambleReadErrorReturns502(t *testing.T) {
	t.Parallel()

	a := newAttemptProvider("a")
	a.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return streamUpstream(&errorBody{data: []byte(sseMessageStart), err: errors.New("stream broke")}), nil
	}
	h := newAttemptsHarness(t, []llmdomain.Provider{a}, func(cfg *Config) {
		cfg.MaxTransientRetries = -1
	})

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"a/m"}`)
	assertAnthropicError(t, recorder, http.StatusBadGateway, "api_error", "upstream stream interrupted")
	if strings.Contains(recorder.Body.String(), "event:") {
		t.Errorf("body = %q, want Anthropic JSON error", recorder.Body.String())
	}
	entry := h.logs.onlyEntry(t)
	assertAttemptLog(t, entry, 0, "a", "m", "", http.StatusOK, llmdomain.FailureTransient)
	assertLogUsage(t, entry, usageStats{inputTokens: 10, cachedInputTokens: 4, cacheWriteTokens: 2, inputSeen: true})
}

func TestPreambleClientCancelLogs499(t *testing.T) {
	t.Parallel()

	a := newAttemptProvider("a")
	b := newAttemptProvider("b")
	blocked := make(chan struct{})
	a.respond = func(ctx context.Context, _ llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return streamUpstream(newBlockingStreamBody([]byte(sseMessageStart), ctx.Done(), blocked)), nil
	}
	b.respond = respondOK()
	h := newAttemptsHarness(t, []llmdomain.Provider{a, b}, func(cfg *Config) {
		cfg.Aliases = workAlias(Target{ProviderID: "a", Model: "m"}, Target{ProviderID: "b", Model: "m"})
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/z/work/v1/messages", strings.NewReader(`{"model":"smart"}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	done := make(chan struct{})
	go func() {
		h.handler.ServeHTTP(recorder, req)
		close(done)
	}()
	<-blocked
	cancel()
	<-done

	if recorder.Body.Len() != 0 {
		t.Errorf("body = %q, want empty", recorder.Body.String())
	}
	if a.callCount() != 1 || b.callCount() != 0 {
		t.Fatalf("calls = a:%d b:%d, want a:1 b:0", a.callCount(), b.callCount())
	}
	entry := h.logs.onlyEntry(t)
	assertAttemptLog(t, entry, 0, "a", "m", "", statusClientClosed, llmdomain.FailureClientCanceled)
}

func TestStreamWithMessageStopLogsSuccess(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	h.provider.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return streamUpstream(&errorBody{data: []byte(sampleSSEStream), err: errors.New("late read error")}), nil
	}

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"hf/Smart"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if recorder.Body.String() != sampleSSEStream {
		t.Errorf("body = %q, want sample stream without error frame", recorder.Body.String())
	}
	entry := h.logs.onlyEntry(t)
	if entry.StatusCode != http.StatusOK || entry.FailureClass != "" {
		t.Errorf("log status/class = %d %q, want 200 empty", entry.StatusCode, entry.FailureClass)
	}
	if entry.TTFTMs <= 0 || entry.DurationMs <= 0 || entry.Timestamp.IsZero() {
		t.Errorf("timing = ttft:%d duration:%d ts:%v, want positive", entry.TTFTMs, entry.DurationMs, entry.Timestamp)
	}
	if entry.CostUSD != nil {
		t.Errorf("CostUSD = %v, want nil", *entry.CostUSD)
	}
	assertLogUsage(t, entry, usageStats{
		inputTokens: 10, cachedInputTokens: 4, cacheWriteTokens: 2, outputTokens: 7,
		inputSeen: true, outputSeen: true,
	})
}
