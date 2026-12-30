package llmengine

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

type stepClock struct {
	mu   sync.Mutex
	now  time.Time
	step time.Duration
}

func newStepClock() *stepClock {
	return newStepClockAt(time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC), time.Millisecond)
}

func newStepClockAt(start time.Time, step time.Duration) *stepClock {
	return &stepClock{now: start, step: step}
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	current := c.now
	c.now = c.now.Add(c.step)
	return current
}

type fakeRequestLogs struct {
	mu           sync.Mutex
	entries      []llmdomain.RequestLog
	insertErr    error
	failures     uint64
	recentErr    error
	recentLimits []int
}

func (f *fakeRequestLogs) InsertRequestLog(_ context.Context, entry llmdomain.RequestLog) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.insertErr != nil {
		f.failures++
		return f.insertErr
	}
	f.entries = append(f.entries, entry)
	return nil
}

func (f *fakeRequestLogs) RecentRequestLogs(_ context.Context, limit int) ([]llmdomain.RequestLog, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recentLimits = append(f.recentLimits, limit)
	if f.recentErr != nil {
		return nil, f.recentErr
	}
	return append([]llmdomain.RequestLog(nil), f.entries...), nil
}

func (f *fakeRequestLogs) PruneRequestLogs(context.Context, time.Time, int) (int64, error) {
	return 0, nil
}

func (f *fakeRequestLogs) LogWriteFailures() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failures
}

func (f *fakeRequestLogs) entriesCopy() []llmdomain.RequestLog {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]llmdomain.RequestLog(nil), f.entries...)
}

func (f *fakeRequestLogs) setInsertErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.insertErr = err
}

func (f *fakeRequestLogs) setFailures(n uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failures = n
}

func (f *fakeRequestLogs) setRecentErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recentErr = err
}

func (f *fakeRequestLogs) recentLimitCalls() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int(nil), f.recentLimits...)
}

func (f *fakeRequestLogs) onlyEntry(t *testing.T) llmdomain.RequestLog {
	t.Helper()
	entries := f.entriesCopy()
	if len(entries) != 1 {
		t.Fatalf("log entries = %d, want 1: %+v", len(entries), entries)
	}
	return entries[0]
}

type fakeModelCache struct {
	mu         sync.Mutex
	entries    map[string][]llmdomain.ModelCacheEntry
	listErr    error
	replaceErr error
	replaces   int
}

func newFakeModelCache() *fakeModelCache {
	return &fakeModelCache{entries: map[string][]llmdomain.ModelCacheEntry{}}
}

func (f *fakeModelCache) ReplaceModelCache(_ context.Context, provider string, entries []llmdomain.ModelCacheEntry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.replaceErr != nil {
		return f.replaceErr
	}
	f.replaces++
	f.entries[provider] = append([]llmdomain.ModelCacheEntry(nil), entries...)
	return nil
}

func (f *fakeModelCache) ListModelCache(_ context.Context, provider string) ([]llmdomain.ModelCacheEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]llmdomain.ModelCacheEntry(nil), f.entries[provider]...), nil
}

func (f *fakeModelCache) replaceCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.replaces
}

func (f *fakeModelCache) setEntries(provider string, entries []llmdomain.ModelCacheEntry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries[provider] = append([]llmdomain.ModelCacheEntry(nil), entries...)
}

func (f *fakeModelCache) entriesCopy(provider string) []llmdomain.ModelCacheEntry {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]llmdomain.ModelCacheEntry(nil), f.entries[provider]...)
}

type fakeProvider struct {
	id        string
	zone      llmdomain.Zone
	mu        sync.Mutex
	calls     []llmdomain.AttemptRequest
	respond   func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error)
	models    []llmdomain.ModelInfo
	listErr   error
	listCalls int
	countResp []byte
	countErr  error
	countBody []byte
}

func newFakeProvider() *fakeProvider {
	return &fakeProvider{id: "hf", zone: "work"}
}

func (f *fakeProvider) ID() string { return f.id }

func (f *fakeProvider) Dialect() string { return "fake" }

func (f *fakeProvider) Zone() llmdomain.Zone { return f.zone }

func (f *fakeProvider) Messages(ctx context.Context, req llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	respond := f.respond
	f.mu.Unlock()
	if respond != nil {
		return respond(ctx, req)
	}
	return &llmdomain.UpstreamResponse{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(sampleSSEStream)),
	}, nil
}

func (f *fakeProvider) ListModels(context.Context) ([]llmdomain.ModelInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]llmdomain.ModelInfo(nil), f.models...), nil
}

func (f *fakeProvider) CountTokens(_ context.Context, body []byte) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.countBody = append([]byte(nil), body...)
	if f.countErr != nil {
		return nil, f.countErr
	}
	return f.countResp, nil
}

func (f *fakeProvider) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeProvider) lastCall(t *testing.T) llmdomain.AttemptRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		t.Fatal("provider was not called")
	}
	return f.calls[len(f.calls)-1]
}

func (f *fakeProvider) listCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listCalls
}

func (f *fakeProvider) countBodyCopy() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]byte(nil), f.countBody...)
}

type minimalProvider struct {
	id      string
	zone    llmdomain.Zone
	mu      sync.Mutex
	calls   int
	respond func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error)
}

func (m *minimalProvider) ID() string { return m.id }

func (m *minimalProvider) Dialect() string { return "fake" }

func (m *minimalProvider) Zone() llmdomain.Zone { return m.zone }

func (m *minimalProvider) Messages(ctx context.Context, req llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
	m.mu.Lock()
	m.calls++
	respond := m.respond
	m.mu.Unlock()
	if respond != nil {
		return respond(ctx, req)
	}
	return &llmdomain.UpstreamResponse{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"usage":{"input_tokens":1,"output_tokens":1}}`)),
	}, nil
}

func (m *minimalProvider) callCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

type errorReader struct {
	data []byte
	err  error
}

func (r *errorReader) Read(p []byte) (int, error) {
	if len(r.data) > 0 {
		n := copy(p, r.data)
		r.data = r.data[n:]
		return n, nil
	}
	return 0, r.err
}

type errorBody struct {
	data []byte
	err  error
}

func (b *errorBody) Read(p []byte) (int, error) {
	if len(b.data) > 0 {
		n := copy(p, b.data)
		b.data = b.data[n:]
		return n, nil
	}
	return 0, b.err
}

func (b *errorBody) Close() error { return nil }

type harness struct {
	engine   *Engine
	handler  http.Handler
	provider *fakeProvider
	logs     *fakeRequestLogs
	cache    *fakeModelCache
}

func newHarness(t *testing.T, mutate func(*Config)) *harness {
	t.Helper()
	provider := newFakeProvider()
	logs := &fakeRequestLogs{}
	cache := newFakeModelCache()
	cfg := Config{
		Version:      "v-test",
		DefaultZone:  "work",
		Zones:        []llmdomain.Zone{"work"},
		Providers:    []llmdomain.Provider{provider},
		Aliases:      map[llmdomain.Zone]map[string]Alias{},
		Logs:         logs,
		ModelCache:   cache,
		Now:          newStepClock().Now,
		MaxBodyBytes: defaultMaxBodyBytes,
		Loopback:     true,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	engine, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return &harness{engine: engine, handler: engine.Handler(), provider: provider, logs: logs, cache: cache}
}

func doRequest(handler http.Handler, method, target, body string, headers map[string]string) *httptest.ResponseRecorder {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)
	return recorder
}

func postMessages(handler http.Handler, target, body string) *httptest.ResponseRecorder {
	return doRequest(handler, http.MethodPost, target, body, nil)
}

func assertAnthropicError(t *testing.T, recorder *httptest.ResponseRecorder, status int, wantType, wantMessage string) {
	t.Helper()
	if recorder.Code != status {
		t.Fatalf("status = %d, want %d (body %s)", recorder.Code, status, recorder.Body.String())
	}
	if ct := recorder.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	var payload struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("error body is not JSON: %v (body %s)", err, recorder.Body.String())
	}
	if payload.Type != "error" {
		t.Errorf("error envelope type = %q, want error", payload.Type)
	}
	if payload.Error.Type != wantType {
		t.Errorf("error type = %q, want %q", payload.Error.Type, wantType)
	}
	if wantMessage != "" && payload.Error.Message != wantMessage {
		t.Errorf("error message = %q, want %q", payload.Error.Message, wantMessage)
	}
}

func assertLogUsage(t *testing.T, entry llmdomain.RequestLog, want usageStats) {
	t.Helper()
	if entry.InputTokens != want.inputTokens || entry.CachedInputTokens != want.cachedInputTokens ||
		entry.CacheWriteTokens != want.cacheWriteTokens || entry.OutputTokens != want.outputTokens {
		t.Errorf("log tokens = input:%d cached:%d cacheWrite:%d output:%d, want input:%d cached:%d cacheWrite:%d output:%d",
			entry.InputTokens, entry.CachedInputTokens, entry.CacheWriteTokens, entry.OutputTokens,
			want.inputTokens, want.cachedInputTokens, want.cacheWriteTokens, want.outputTokens)
	}
	if entry.ReasoningTokens != 0 {
		t.Errorf("ReasoningTokens = %d, want 0", entry.ReasoningTokens)
	}
	if entry.InputUnreported != want.inputUnreported() || entry.OutputUnreported != want.outputUnreported() {
		t.Errorf("log unreported = input:%v output:%v, want input:%v output:%v",
			entry.InputUnreported, entry.OutputUnreported, want.inputUnreported(), want.outputUnreported())
	}
}

func staticResponse(status int, header http.Header, body string) func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
	return func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return &llmdomain.UpstreamResponse{
			StatusCode: status,
			Header:     header,
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	}
}

func TestMessagesRewritesModelAndReturnsStream(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	body := `{"model":"hf/Smart","max_tokens":5,"messages":[{"role":"user","content":"hi"}],"stream":true}`
	recorder := doRequest(h.handler, http.MethodPost, "/z/work/v1/messages", body, map[string]string{
		"X-Request-Id":      "client-req-1",
		"Anthropic-Version": "2023-06-01",
	})

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if recorder.Body.String() != sampleSSEStream {
		t.Errorf("body = %q, want sample SSE stream", recorder.Body.String())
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

	call := h.provider.lastCall(t)
	if call.ProviderID != "hf" || call.Model != "Smart" || call.Zone != "work" {
		t.Errorf("attempt target = provider:%q model:%q zone:%q, want hf Smart work", call.ProviderID, call.Model, call.Zone)
	}
	if call.Method != http.MethodPost || call.Path != "/v1/messages" {
		t.Errorf("attempt method/path = %s %s, want POST /v1/messages", call.Method, call.Path)
	}
	if call.RequestID != "client-req-1" {
		t.Errorf("attempt RequestID = %q, want client-req-1", call.RequestID)
	}
	if call.AttemptIndex != 0 {
		t.Errorf("attempt AttemptIndex = %d, want 0", call.AttemptIndex)
	}
	if call.Header.Get("Anthropic-Version") != "2023-06-01" || call.Header.Get("X-Request-Id") != "client-req-1" {
		t.Errorf("attempt headers not cloned: %v", call.Header)
	}

	var sent map[string]json.RawMessage
	if err := json.Unmarshal(call.Body, &sent); err != nil {
		t.Fatalf("rewritten body is not JSON: %v", err)
	}
	if string(sent["model"]) != `"Smart"` {
		t.Errorf("rewritten model = %s, want \"Smart\"", sent["model"])
	}
	if string(sent["max_tokens"]) != `5` {
		t.Errorf("rewritten max_tokens = %s, want 5", sent["max_tokens"])
	}
	if !strings.Contains(string(sent["messages"]), `"content":"hi"`) {
		t.Errorf("rewritten messages = %s, want preserved content", sent["messages"])
	}

	entry := h.logs.onlyEntry(t)
	wantUsage := usageStats{inputTokens: 10, cachedInputTokens: 4, cacheWriteTokens: 2, outputTokens: 7, inputSeen: true, outputSeen: true}
	if entry.Zone != "work" || entry.Provider != "hf" || entry.Model != "Smart" {
		t.Errorf("log target = zone:%q provider:%q model:%q, want work hf Smart", entry.Zone, entry.Provider, entry.Model)
	}
	if entry.StatusCode != http.StatusOK || entry.FailureClass != "" {
		t.Errorf("log status/class = %d %q, want 200 empty", entry.StatusCode, entry.FailureClass)
	}
	if entry.AttemptIndex != 0 || entry.RequestID != "client-req-1" {
		t.Errorf("log attempt = index:%d requestID:%q, want 0 client-req-1", entry.AttemptIndex, entry.RequestID)
	}
	if entry.CostUSD != nil {
		t.Errorf("CostUSD = %v, want nil", *entry.CostUSD)
	}
	if entry.TTFTMs <= 0 || entry.DurationMs <= 0 || entry.Timestamp.IsZero() {
		t.Errorf("timing = ttft:%d duration:%d ts:%v, want positive", entry.TTFTMs, entry.DurationMs, entry.Timestamp)
	}
	assertLogUsage(t, entry, wantUsage)
}

func TestMessagesBareRouteUsesDefaultZone(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	recorder := postMessages(h.handler, "/v1/messages", `{"model":"hf/Smart"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if call := h.provider.lastCall(t); call.Zone != "work" {
		t.Errorf("attempt Zone = %q, want work", call.Zone)
	}
	if entry := h.logs.onlyEntry(t); entry.Zone != "work" {
		t.Errorf("log Zone = %q, want work", entry.Zone)
	}
}

func TestBareRoutesWithoutDefaultZoneReturn400(t *testing.T) {
	t.Parallel()

	h := newHarness(t, func(cfg *Config) { cfg.DefaultZone = "" })
	tests := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"messages", http.MethodPost, "/v1/messages", `{"model":"hf/Smart"}`},
		{"count tokens", http.MethodPost, "/v1/messages/count_tokens", `{"model":"hf/Smart"}`},
		{"models", http.MethodGet, "/v1/models", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			recorder := doRequest(h.handler, tc.method, tc.path, tc.body, nil)
			assertAnthropicError(t, recorder, http.StatusBadRequest, "invalid_request_error",
				"zone required: use /z/<zone>/v1/... or set default_zone")
		})
	}
	if h.provider.callCount() != 0 {
		t.Errorf("provider callCount = %d, want 0", h.provider.callCount())
	}
	if len(h.logs.entriesCopy()) != 0 {
		t.Errorf("log entries = %d, want 0", len(h.logs.entriesCopy()))
	}
}

func TestUnknownZoneReturns404(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	tests := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"messages unknown", http.MethodPost, "/z/personal/v1/messages", `{"model":"hf/Smart"}`},
		{"messages malformed", http.MethodPost, "/z/Bad/v1/messages", `{"model":"hf/Smart"}`},
		{"count tokens unknown", http.MethodPost, "/z/personal/v1/messages/count_tokens", `{"model":"hf/Smart"}`},
		{"models unknown", http.MethodGet, "/z/personal/v1/models", ""},
	}
	for _, tc := range tests {
		recorder := doRequest(h.handler, tc.method, tc.path, tc.body, nil)
		assertAnthropicError(t, recorder, http.StatusNotFound, "not_found_error", "unknown zone")
	}
	if h.provider.callCount() != 0 {
		t.Errorf("provider callCount = %d, want 0", h.provider.callCount())
	}
	if len(h.logs.entriesCopy()) != 0 {
		t.Errorf("log entries = %d, want 0", len(h.logs.entriesCopy()))
	}
}

func TestMessagesCrossZoneProviderReturns403(t *testing.T) {
	t.Parallel()

	personal := newFakeProvider()
	personal.id = "other"
	personal.zone = "personal"
	h := newHarness(t, func(cfg *Config) {
		cfg.Zones = []llmdomain.Zone{"work", "personal"}
		cfg.Providers = append(cfg.Providers, personal)
	})

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"other/model-x"}`)
	assertAnthropicError(t, recorder, http.StatusForbidden, "permission_error", "provider is not in this zone")

	recorder = postMessages(h.handler, "/z/personal/v1/messages", `{"model":"hf/Smart"}`)
	assertAnthropicError(t, recorder, http.StatusForbidden, "permission_error", "provider is not in this zone")

	if personal.callCount() != 0 || h.provider.callCount() != 0 {
		t.Errorf("provider calls = personal:%d work:%d, want 0", personal.callCount(), h.provider.callCount())
	}
	if len(h.logs.entriesCopy()) != 0 {
		t.Errorf("log entries = %d, want 0", len(h.logs.entriesCopy()))
	}
}

func TestMessagesInvalidTargetAndUnknownProvider(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		body    string
		status  int
		wantTyp string
		wantMsg string
	}{
		{"no slash", `{"model":"noslash"}`, http.StatusBadRequest, "invalid_request_error", "invalid model target"},
		{"empty model id", `{"model":"hf/"}`, http.StatusBadRequest, "invalid_request_error", "invalid model target"},
		{"empty provider", `{"model":"/Smart"}`, http.StatusBadRequest, "invalid_request_error", "invalid model target"},
		{"unknown provider", `{"model":"ghost/Smart"}`, http.StatusNotFound, "not_found_error", "unknown provider"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, nil)
			recorder := postMessages(h.handler, "/z/work/v1/messages", tc.body)
			assertAnthropicError(t, recorder, tc.status, tc.wantTyp, tc.wantMsg)
			if h.provider.callCount() != 0 {
				t.Errorf("provider callCount = %d, want 0", h.provider.callCount())
			}
			if len(h.logs.entriesCopy()) != 0 {
				t.Errorf("log entries = %d, want 0", len(h.logs.entriesCopy()))
			}
		})
	}
}

func TestMessagesMalformedBody(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		body string
	}{
		{"not json", `not json`},
		{"missing model", `{"max_tokens":5}`},
		{"non-string model", `{"model":123}`},
		{"empty model", `{"model":""}`},
		{"null model", `{"model":null}`},
		{"array body", `[]`},
		{"null body", `null`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, nil)
			recorder := postMessages(h.handler, "/z/work/v1/messages", tc.body)
			assertAnthropicError(t, recorder, http.StatusBadRequest, "invalid_request_error",
				"request body must contain a model string")
			if h.provider.callCount() != 0 {
				t.Errorf("provider callCount = %d, want 0", h.provider.callCount())
			}
			if len(h.logs.entriesCopy()) != 0 {
				t.Errorf("log entries = %d, want 0", len(h.logs.entriesCopy()))
			}
		})
	}
}

func TestMessagesBodyTooLarge(t *testing.T) {
	t.Parallel()

	h := newHarness(t, func(cfg *Config) { cfg.MaxBodyBytes = 16 })
	body := `{"model":"hf/Smart","messages":[],"padding":"0123456789"}`
	recorder := postMessages(h.handler, "/z/work/v1/messages", body)
	assertAnthropicError(t, recorder, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body too large")
	if h.provider.callCount() != 0 {
		t.Errorf("provider callCount = %d, want 0", h.provider.callCount())
	}
	if len(h.logs.entriesCopy()) != 0 {
		t.Errorf("log entries = %d, want 0", len(h.logs.entriesCopy()))
	}
}

func TestMessagesBodyReadError(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	req := httptest.NewRequest(http.MethodPost, "/z/work/v1/messages", &errorReader{err: errors.New("read failed")})
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	h.handler.ServeHTTP(recorder, req)
	assertAnthropicError(t, recorder, http.StatusBadRequest, "invalid_request_error", "invalid request body")
	if h.provider.callCount() != 0 {
		t.Errorf("provider callCount = %d, want 0", h.provider.callCount())
	}
}

func TestMessagesAliasResolution(t *testing.T) {
	t.Parallel()

	h := newHarness(t, func(cfg *Config) {
		cfg.Aliases = map[llmdomain.Zone]map[string]Alias{
			"work": {
				"smart": {
					Target:    Target{ProviderID: "hf", Model: "Smart"},
					Fallbacks: []Target{{ProviderID: "hf", Model: "Fast"}},
				},
			},
		}
	})
	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"smart","max_tokens":5}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	call := h.provider.lastCall(t)
	if call.ProviderID != "hf" || call.Model != "Smart" {
		t.Errorf("attempt target = %s/%s, want hf/Smart", call.ProviderID, call.Model)
	}
	var sent map[string]json.RawMessage
	if err := json.Unmarshal(call.Body, &sent); err != nil {
		t.Fatalf("rewritten body is not JSON: %v", err)
	}
	if string(sent["model"]) != `"Smart"` {
		t.Errorf("rewritten model = %s, want \"Smart\"", sent["model"])
	}
	if entry := h.logs.onlyEntry(t); entry.Model != "Smart" || entry.Provider != "hf" {
		t.Errorf("log target = %s/%s, want hf/Smart", entry.Provider, entry.Model)
	}
}

func TestMessagesAliasIsZoneScoped(t *testing.T) {
	t.Parallel()

	personal := newFakeProvider()
	personal.id = "other"
	personal.zone = "personal"
	h := newHarness(t, func(cfg *Config) {
		cfg.Zones = []llmdomain.Zone{"work", "personal"}
		cfg.Providers = append(cfg.Providers, personal)
		cfg.Aliases = map[llmdomain.Zone]map[string]Alias{
			"work": {"smart": {Target: Target{ProviderID: "hf", Model: "Smart"}}},
		}
	})

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"hf/Smart"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("work explicit target status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if call := h.provider.lastCall(t); call.Model != "Smart" {
		t.Errorf("work explicit target model = %q, want Smart", call.Model)
	}

	recorder = postMessages(h.handler, "/z/personal/v1/messages", `{"model":"smart"}`)
	assertAnthropicError(t, recorder, http.StatusBadRequest, "invalid_request_error", "invalid model target")
	if personal.callCount() != 0 || h.provider.callCount() != 1 {
		t.Errorf("provider calls = personal:%d work:%d, want 0 and 1", personal.callCount(), h.provider.callCount())
	}
}

func TestMessagesUpstreamFailureLogsAndPassesStatus(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	failureBody := `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`
	h.provider.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return &llmdomain.UpstreamResponse{
			StatusCode: http.StatusTooManyRequests,
			Header: http.Header{
				"Content-Type": {"application/json"},
				"Retry-After":  {"5"},
				"X-Request-Id": {"upstream-req-1"},
			},
			Body:    io.NopCloser(strings.NewReader(failureBody)),
			Failure: &llmdomain.FailureInfo{Class: llmdomain.FailureRateLimit, RetryAfter: 5 * time.Second},
		}, nil
	}

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"hf/Smart"}`)
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429 (body %s)", recorder.Code, recorder.Body.String())
	}
	if recorder.Body.String() != failureBody {
		t.Errorf("body = %q, want %q", recorder.Body.String(), failureBody)
	}
	if ct := recorder.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if ra := recorder.Header().Get("Retry-After"); ra != "5" {
		t.Errorf("Retry-After = %q, want 5", ra)
	}
	if cc := recorder.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	if xab := recorder.Header().Get("X-Accel-Buffering"); xab != "no" {
		t.Errorf("X-Accel-Buffering = %q, want no", xab)
	}

	entry := h.logs.onlyEntry(t)
	if entry.StatusCode != http.StatusTooManyRequests || entry.FailureClass != llmdomain.FailureRateLimit {
		t.Errorf("log status/class = %d %q, want 429 rate_limit", entry.StatusCode, entry.FailureClass)
	}
	if entry.UpstreamRequestID != "upstream-req-1" {
		t.Errorf("UpstreamRequestID = %q, want upstream-req-1", entry.UpstreamRequestID)
	}
	if entry.TTFTMs != entry.DurationMs || entry.DurationMs <= 0 {
		t.Errorf("timing = ttft:%d duration:%d, want equal positive", entry.TTFTMs, entry.DurationMs)
	}
	if entry.CostUSD != nil {
		t.Errorf("CostUSD = %v, want nil", *entry.CostUSD)
	}
	assertLogUsage(t, entry, usageStats{})
	if call := h.provider.lastCall(t); entry.RequestID != call.RequestID {
		t.Errorf("log RequestID = %q, want attempt %q", entry.RequestID, call.RequestID)
	}
}

func TestMessagesFailureBodyMappings(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		status         int
		header         http.Header
		body           string
		failure        *llmdomain.FailureInfo
		wantType       string
		wantUpstreamID string
	}{
		{
			name:     "empty auth_invalid",
			status:   http.StatusUnauthorized,
			header:   http.Header{},
			failure:  &llmdomain.FailureInfo{Class: llmdomain.FailureAuthInvalid},
			wantType: "authentication_error",
		},
		{
			name:     "invalid json caller_fault",
			status:   http.StatusBadRequest,
			header:   http.Header{"Content-Type": {"application/json"}},
			body:     `not-json`,
			failure:  &llmdomain.FailureInfo{Class: llmdomain.FailureCallerFault},
			wantType: "invalid_request_error",
		},
		{
			name:     "empty rate_limit",
			status:   http.StatusTooManyRequests,
			header:   http.Header{},
			failure:  &llmdomain.FailureInfo{Class: llmdomain.FailureRateLimit},
			wantType: "rate_limit_error",
		},
		{
			name:           "empty transient uses Request-Id fallback",
			status:         http.StatusServiceUnavailable,
			header:         http.Header{"Request-Id": {"up-fallback"}},
			failure:        &llmdomain.FailureInfo{Class: llmdomain.FailureTransient},
			wantType:       "api_error",
			wantUpstreamID: "up-fallback",
		},
		{
			name:     "empty model_unsupported",
			status:   http.StatusBadRequest,
			header:   http.Header{},
			failure:  &llmdomain.FailureInfo{Class: llmdomain.FailureModelUnsupported},
			wantType: "api_error",
		},
		{
			name:     "whitespace body",
			status:   http.StatusBadGateway,
			header:   http.Header{},
			body:     "   \n",
			failure:  &llmdomain.FailureInfo{Class: llmdomain.FailureTransient},
			wantType: "api_error",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, func(cfg *Config) { cfg.MaxTransientRetries = -1 })
			h.provider.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
				return &llmdomain.UpstreamResponse{
					StatusCode: tc.status,
					Header:     tc.header,
					Body:       io.NopCloser(strings.NewReader(tc.body)),
					Failure:    tc.failure,
				}, nil
			}
			recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"hf/Smart"}`)
			assertAnthropicError(t, recorder, tc.status, tc.wantType, "upstream error")
			entry := h.logs.onlyEntry(t)
			if entry.StatusCode != tc.status || entry.FailureClass != tc.failure.Class {
				t.Errorf("log status/class = %d %q, want %d %q", entry.StatusCode, entry.FailureClass, tc.status, tc.failure.Class)
			}
			if entry.UpstreamRequestID != tc.wantUpstreamID {
				t.Errorf("UpstreamRequestID = %q, want %q", entry.UpstreamRequestID, tc.wantUpstreamID)
			}
			assertLogUsage(t, entry, usageStats{})
			if entry.CostUSD != nil {
				t.Errorf("CostUSD = %v, want nil", *entry.CostUSD)
			}
		})
	}
}

func TestMessagesMissingCredentialFailure(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	h.provider.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return &llmdomain.UpstreamResponse{
			StatusCode: http.StatusUnauthorized,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader("")),
			Failure: &llmdomain.FailureInfo{
				Class: llmdomain.FailureAuthInvalid,
				Hint:  "credential missing for provider hf",
			},
		}, nil
	}

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"hf/Smart"}`)
	if recorder.Code == http.StatusOK {
		t.Fatal("missing credential must never return 200")
	}
	assertAnthropicError(t, recorder, http.StatusUnauthorized, "authentication_error", "upstream error")
	entry := h.logs.onlyEntry(t)
	if entry.StatusCode != http.StatusUnauthorized || entry.FailureClass != llmdomain.FailureAuthInvalid {
		t.Errorf("log status/class = %d %q, want 401 auth_invalid", entry.StatusCode, entry.FailureClass)
	}
	assertLogUsage(t, entry, usageStats{})
}

func TestMessagesProviderTransportError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		respond func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error)
	}{
		{
			name: "error",
			respond: func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
				return nil, errors.New("boom")
			},
		},
		{
			name: "nil response",
			respond: func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
				return nil, nil
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, func(cfg *Config) { cfg.MaxTransientRetries = -1 })
			h.provider.respond = tc.respond
			recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"hf/Smart"}`)
			assertAnthropicError(t, recorder, http.StatusBadGateway, "api_error", "upstream request failed")
			if h.provider.callCount() != 1 {
				t.Errorf("provider callCount = %d, want 1", h.provider.callCount())
			}
			entry := h.logs.onlyEntry(t)
			if entry.StatusCode != http.StatusBadGateway || entry.FailureClass != llmdomain.FailureTransient {
				t.Errorf("log status/class = %d %q, want 502 transient", entry.StatusCode, entry.FailureClass)
			}
			if entry.TTFTMs != entry.DurationMs || entry.DurationMs <= 0 {
				t.Errorf("timing = ttft:%d duration:%d, want equal positive", entry.TTFTMs, entry.DurationMs)
			}
			assertLogUsage(t, entry, usageStats{})
			if entry.CostUSD != nil {
				t.Errorf("CostUSD = %v, want nil", *entry.CostUSD)
			}
		})
	}
}

func TestMessagesClientCanceledLogs499(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	h.provider.respond = func(ctx context.Context, _ llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return nil, ctx.Err()
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/z/work/v1/messages", strings.NewReader(`{"model":"hf/Smart"}`)).WithContext(ctx)
	recorder := httptest.NewRecorder()
	h.handler.ServeHTTP(recorder, req)

	entry := h.logs.onlyEntry(t)
	if entry.StatusCode != 499 || entry.FailureClass != llmdomain.FailureClientCanceled {
		t.Errorf("log status/class = %d %q, want 499 client_canceled", entry.StatusCode, entry.FailureClass)
	}
	if entry.TTFTMs != entry.DurationMs {
		t.Errorf("timing = ttft:%d duration:%d, want equal", entry.TTFTMs, entry.DurationMs)
	}
	assertLogUsage(t, entry, usageStats{})
	if recorder.Body.Len() != 0 {
		t.Errorf("response body = %q, want empty", recorder.Body.String())
	}
}

func TestMessagesNonStreamingUsage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		header      http.Header
		body        string
		wantType    string
		wantUsage   usageStats
		wantBody    string
		wantStatus  int
		wantFailure llmdomain.FailureClass
	}{
		{
			name:       "full usage preserves content type",
			header:     http.Header{"Content-Type": {"application/json; charset=utf-8"}},
			body:       `{"id":"msg_1","usage":{"input_tokens":10,"cache_read_input_tokens":4,"cache_creation_input_tokens":2,"output_tokens":7}}`,
			wantType:   "application/json; charset=utf-8",
			wantBody:   `{"id":"msg_1","usage":{"input_tokens":10,"cache_read_input_tokens":4,"cache_creation_input_tokens":2,"output_tokens":7}}`,
			wantStatus: http.StatusOK,
			wantUsage:  usageStats{inputTokens: 10, cachedInputTokens: 4, cacheWriteTokens: 2, outputTokens: 7, inputSeen: true, outputSeen: true},
		},
		{
			name:       "default content type missing usage",
			body:       `{"id":"msg_2"}`,
			wantType:   "application/json",
			wantBody:   `{"id":"msg_2"}`,
			wantStatus: http.StatusOK,
		},
		{
			name:       "partial usage",
			header:     http.Header{"Content-Type": {"application/json"}},
			body:       `{"usage":{"input_tokens":3}}`,
			wantType:   "application/json",
			wantBody:   `{"usage":{"input_tokens":3}}`,
			wantStatus: http.StatusOK,
			wantUsage:  usageStats{inputTokens: 3, inputSeen: true},
		},
		{
			name:       "invalid json body",
			header:     http.Header{"Content-Type": {"application/json"}},
			body:       `not json`,
			wantType:   "application/json",
			wantBody:   `not json`,
			wantStatus: http.StatusOK,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, nil)
			h.provider.respond = staticResponse(http.StatusOK, tc.header, tc.body)
			recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"hf/Smart"}`)
			if recorder.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body %s)", recorder.Code, tc.wantStatus, recorder.Body.String())
			}
			if ct := recorder.Header().Get("Content-Type"); ct != tc.wantType {
				t.Errorf("Content-Type = %q, want %q", ct, tc.wantType)
			}
			if recorder.Body.String() != tc.wantBody {
				t.Errorf("body = %q, want %q", recorder.Body.String(), tc.wantBody)
			}
			if cc := recorder.Header().Get("Cache-Control"); cc != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", cc)
			}
			if xab := recorder.Header().Get("X-Accel-Buffering"); xab != "no" {
				t.Errorf("X-Accel-Buffering = %q, want no", xab)
			}
			entry := h.logs.onlyEntry(t)
			if entry.StatusCode != http.StatusOK || entry.FailureClass != "" {
				t.Errorf("log status/class = %d %q, want 200 empty", entry.StatusCode, entry.FailureClass)
			}
			if entry.TTFTMs != entry.DurationMs || entry.DurationMs <= 0 {
				t.Errorf("timing = ttft:%d duration:%d, want equal positive", entry.TTFTMs, entry.DurationMs)
			}
			assertLogUsage(t, entry, tc.wantUsage)
		})
	}
}

func TestMessagesNonStreamingNilBody(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	h.provider.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return &llmdomain.UpstreamResponse{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
		}, nil
	}
	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"hf/Smart"}`)
	if recorder.Code != http.StatusOK || recorder.Body.Len() != 0 {
		t.Fatalf("status/body = %d %q, want 200 empty", recorder.Code, recorder.Body.String())
	}
	assertLogUsage(t, h.logs.onlyEntry(t), usageStats{})
}

func TestMessagesNonStreamingReadErrorReturns502(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	h.provider.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return &llmdomain.UpstreamResponse{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       &errorBody{err: errors.New("read failed")},
		}, nil
	}
	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"hf/Smart"}`)
	assertAnthropicError(t, recorder, http.StatusBadGateway, "api_error", "upstream request failed")
	entry := h.logs.onlyEntry(t)
	if entry.StatusCode != http.StatusBadGateway || entry.FailureClass != llmdomain.FailureTransient {
		t.Errorf("log status/class = %d %q, want 502 transient", entry.StatusCode, entry.FailureClass)
	}
	if entry.TTFTMs != entry.DurationMs || entry.DurationMs <= 0 {
		t.Errorf("timing = ttft:%d duration:%d, want equal positive", entry.TTFTMs, entry.DurationMs)
	}
	assertLogUsage(t, entry, usageStats{})
}

type endlessBody struct {
	closed bool
}

func (b *endlessBody) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	return len(p), nil
}

func (b *endlessBody) Close() error {
	b.closed = true
	return nil
}

func TestMessagesNonStreamingResponseTooLargeReturns502(t *testing.T) {
	t.Parallel()

	h := newHarness(t, func(cfg *Config) { cfg.MaxBodyBytes = 64 })
	body := &endlessBody{}
	h.provider.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return &llmdomain.UpstreamResponse{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       body,
		}, nil
	}
	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"hf/Smart"}`)
	assertAnthropicError(t, recorder, http.StatusBadGateway, "api_error", "upstream response too large")
	if !body.closed {
		t.Fatal("upstream response body was not closed")
	}
	entry := h.logs.onlyEntry(t)
	if entry.StatusCode != http.StatusBadGateway || entry.FailureClass != llmdomain.FailureTransient {
		t.Errorf("log status/class = %d %q, want 502 transient", entry.StatusCode, entry.FailureClass)
	}
	assertLogUsage(t, entry, usageStats{})
}

func TestMessagesUpstreamFailureBodyTooLargeReturns502(t *testing.T) {
	t.Parallel()

	h := newHarness(t, func(cfg *Config) { cfg.MaxBodyBytes = 64 })
	body := &endlessBody{}
	h.provider.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return &llmdomain.UpstreamResponse{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       body,
			Failure:    &llmdomain.FailureInfo{Class: llmdomain.FailureRateLimit},
		}, nil
	}
	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"hf/Smart"}`)
	assertAnthropicError(t, recorder, http.StatusBadGateway, "api_error", "upstream response too large")
	if !body.closed {
		t.Fatal("upstream response body was not closed")
	}
	entry := h.logs.onlyEntry(t)
	if entry.StatusCode != http.StatusBadGateway || entry.FailureClass != llmdomain.FailureTransient {
		t.Errorf("log status/class = %d %q, want 502 transient", entry.StatusCode, entry.FailureClass)
	}
	assertLogUsage(t, entry, usageStats{})
}

func TestMessagesStreamingReadErrorLogsPartial(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	prefix := sseMessageStart + sseContentDelta
	h.provider.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return &llmdomain.UpstreamResponse{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       &errorBody{data: []byte(prefix), err: errors.New("stream broke")},
		}, nil
	}
	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"hf/Smart"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	if want := prefix + wantStreamErrorFrame; recorder.Body.String() != want {
		t.Errorf("body = %q, want %q", recorder.Body.String(), want)
	}
	entry := h.logs.onlyEntry(t)
	if entry.StatusCode != http.StatusOK || entry.FailureClass != llmdomain.FailureStreamTruncated {
		t.Errorf("log status/class = %d %q, want 200 stream_truncated", entry.StatusCode, entry.FailureClass)
	}
	assertLogUsage(t, entry, usageStats{inputTokens: 10, cachedInputTokens: 4, cacheWriteTokens: 2, inputSeen: true})
}

func TestMessagesGeneratesRequestID(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"hf/Smart"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	call := h.provider.lastCall(t)
	if !strings.HasPrefix(call.RequestID, "req_") || len(call.RequestID) != len("req_")+32 {
		t.Fatalf("attempt RequestID = %q, want req_ plus 32 hex chars", call.RequestID)
	}
	if _, err := hex.DecodeString(strings.TrimPrefix(call.RequestID, "req_")); err != nil {
		t.Fatalf("attempt RequestID = %q, want valid hex: %v", call.RequestID, err)
	}
	if entry := h.logs.onlyEntry(t); entry.RequestID != call.RequestID {
		t.Errorf("log RequestID = %q, want attempt %q", entry.RequestID, call.RequestID)
	}
}

func TestLogInsertFailureDoesNotFailRequest(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	h.logs.setInsertErr(errors.New("disk full"))
	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"hf/Smart"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if recorder.Body.String() != sampleSSEStream {
		t.Errorf("body = %q, want sample SSE stream", recorder.Body.String())
	}
	if h.logs.LogWriteFailures() != 1 {
		t.Errorf("LogWriteFailures() = %d, want 1", h.logs.LogWriteFailures())
	}
	if len(h.logs.entriesCopy()) != 0 {
		t.Errorf("log entries = %d, want 0", len(h.logs.entriesCopy()))
	}
	if got := h.engine.Readiness().LogWriteFailures; got != 1 {
		t.Errorf("Readiness().LogWriteFailures = %d, want 1", got)
	}
	readyz := doRequest(h.handler, http.MethodGet, "/readyz", "", nil)
	if readyz.Code != http.StatusOK {
		t.Fatalf("/readyz status = %d, want 200", readyz.Code)
	}
	var raw map[string]any
	if err := json.Unmarshal(readyz.Body.Bytes(), &raw); err != nil {
		t.Fatalf("/readyz body is not JSON: %v", err)
	}
	if raw["log_write_failures"] != float64(1) {
		t.Errorf("/readyz log_write_failures = %v, want 1", raw["log_write_failures"])
	}
}

func TestCountTokensRoute(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	h.provider.countResp = []byte(`{"input_tokens":42}`)
	body := `{"model":"hf/Smart","messages":[{"role":"user","content":"hi"}]}`
	recorder := doRequest(h.handler, http.MethodPost, "/z/work/v1/messages/count_tokens", body, map[string]string{
		"X-Request-Id": "ct-req-1",
	})
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if ct := recorder.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if recorder.Body.String() != `{"input_tokens":42}` {
		t.Errorf("body = %q, want input_tokens 42", recorder.Body.String())
	}
	var sent map[string]json.RawMessage
	if err := json.Unmarshal(h.provider.countBodyCopy(), &sent); err != nil {
		t.Fatalf("count_tokens body is not JSON: %v", err)
	}
	if string(sent["model"]) != `"Smart"` {
		t.Errorf("count_tokens model = %s, want \"Smart\"", sent["model"])
	}
	if _, ok := sent["messages"]; !ok {
		t.Error("count_tokens rewritten body missing messages")
	}
	if h.provider.callCount() != 0 {
		t.Errorf("Messages callCount = %d, want 0", h.provider.callCount())
	}
	if entries := h.logs.entriesCopy(); len(entries) != 0 {
		t.Errorf("count_tokens log entries = %d, want 0", len(entries))
	}

	bare := postMessages(h.handler, "/v1/messages/count_tokens", body)
	if bare.Code != http.StatusOK {
		t.Fatalf("bare count_tokens status = %d, want 200", bare.Code)
	}
	var bareSent map[string]json.RawMessage
	if err := json.Unmarshal(h.provider.countBodyCopy(), &bareSent); err != nil {
		t.Fatalf("bare count_tokens body is not JSON: %v", err)
	}
	if string(bareSent["model"]) != `"Smart"` {
		t.Errorf("bare count_tokens model = %s, want \"Smart\"", bareSent["model"])
	}
}

func TestCountTokensProviderErrorReturns502(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	h.provider.countErr = errors.New("count failed")
	recorder := postMessages(h.handler, "/z/work/v1/messages/count_tokens", `{"model":"hf/Smart"}`)
	assertAnthropicError(t, recorder, http.StatusBadGateway, "api_error", "upstream request failed")
	if len(h.logs.entriesCopy()) != 0 {
		t.Errorf("log entries = %d, want 0", len(h.logs.entriesCopy()))
	}

	malformed := postMessages(h.handler, "/z/work/v1/messages/count_tokens", `{}`)
	assertAnthropicError(t, malformed, http.StatusBadRequest, "invalid_request_error",
		"request body must contain a model string")
	if len(h.logs.entriesCopy()) != 0 {
		t.Errorf("malformed count_tokens log entries = %d, want 0", len(h.logs.entriesCopy()))
	}
}

func TestCountTokensUnsupportedProviderReturns501(t *testing.T) {
	t.Parallel()

	provider := &minimalProvider{id: "hf", zone: "work"}
	h := newHarness(t, func(cfg *Config) { cfg.Providers = []llmdomain.Provider{provider} })
	recorder := postMessages(h.handler, "/z/work/v1/messages/count_tokens", `{"model":"hf/Smart"}`)
	assertAnthropicError(t, recorder, http.StatusNotImplemented, "api_error", "count_tokens not supported")
	if provider.callCount() != 0 {
		t.Errorf("provider callCount = %d, want 0", provider.callCount())
	}
	if len(h.logs.entriesCopy()) != 0 {
		t.Errorf("log entries = %d, want 0", len(h.logs.entriesCopy()))
	}
}

type modelsResponse struct {
	Data    []modelRow `json:"data"`
	HasMore bool       `json:"has_more"`
}

func decodeModelsResponse(t *testing.T, recorder *httptest.ResponseRecorder) modelsResponse {
	t.Helper()
	var payload modelsResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("models response is not JSON: %v (body %s)", err, recorder.Body.String())
	}
	return payload
}

func TestModelsAggregatesCacheAndAliases(t *testing.T) {
	t.Parallel()

	h := newHarness(t, func(cfg *Config) {
		cfg.Aliases = map[llmdomain.Zone]map[string]Alias{
			"work": {"smart": {Target: Target{ProviderID: "hf", Model: "Smart"}}},
		}
	})
	h.provider.models = []llmdomain.ModelInfo{
		{ID: "Fast"},
		{ID: "Smart", DisplayName: "Smart Tier"},
	}

	recorder := doRequest(h.handler, http.MethodGet, "/z/work/v1/models", "", nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if ct := recorder.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	payload := decodeModelsResponse(t, recorder)
	want := []modelRow{
		{Type: "model", ID: "hf/Fast", DisplayName: "Fast"},
		{Type: "model", ID: "hf/Smart", DisplayName: "Smart Tier"},
		{Type: "model", ID: "smart", DisplayName: "smart -> hf/Smart"},
	}
	if !slices.Equal(payload.Data, want) {
		t.Errorf("data = %+v, want %+v", payload.Data, want)
	}
	if payload.HasMore {
		t.Error("has_more = true, want false")
	}
	if h.provider.listCallCount() != 1 {
		t.Errorf("ListModels calls = %d, want 1", h.provider.listCallCount())
	}
	if h.cache.replaceCount() != 1 {
		t.Errorf("ReplaceModelCache calls = %d, want 1", h.cache.replaceCount())
	}
	cached := h.cache.entriesCopy("hf")
	if len(cached) != 2 || cached[0].Provider != "hf" || cached[0].ModelID != "Fast" || cached[0].FetchedAt.IsZero() {
		t.Errorf("cached entries = %+v, want two entries with provider hf and fetched time", cached)
	}

	bare := doRequest(h.handler, http.MethodGet, "/v1/models", "", nil)
	if bare.Code != http.StatusOK {
		t.Fatalf("bare status = %d, want 200", bare.Code)
	}
	if !slices.Equal(decodeModelsResponse(t, bare).Data, want) {
		t.Errorf("bare data = %+v, want %+v", decodeModelsResponse(t, bare).Data, want)
	}
	if h.provider.listCallCount() != 1 {
		t.Errorf("ListModels calls after cache hit = %d, want 1", h.provider.listCallCount())
	}
	if h.cache.replaceCount() != 1 {
		t.Errorf("ReplaceModelCache calls after cache hit = %d, want 1", h.cache.replaceCount())
	}
}

func TestModelsOrdersProvidersAndAliases(t *testing.T) {
	t.Parallel()

	personal := newFakeProvider()
	personal.id = "personalprov"
	personal.zone = "personal"
	personal.models = []llmdomain.ModelInfo{{ID: "P"}}
	alpha := newFakeProvider()
	alpha.id = "alpha"
	alpha.models = []llmdomain.ModelInfo{{ID: "A"}}
	zeta := newFakeProvider()
	zeta.id = "zeta"
	zeta.models = []llmdomain.ModelInfo{{ID: "Z"}}
	h := newHarness(t, func(cfg *Config) {
		cfg.Zones = []llmdomain.Zone{"work", "personal"}
		cfg.Providers = []llmdomain.Provider{zeta, alpha, personal}
		cfg.Aliases = map[llmdomain.Zone]map[string]Alias{
			"work": {
				"zzz": {Target: Target{ProviderID: "alpha", Model: "A"}},
				"aaa": {Target: Target{ProviderID: "alpha", Model: "A"}},
			},
		}
	})

	recorder := doRequest(h.handler, http.MethodGet, "/z/work/v1/models", "", nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	var ids []string
	for _, row := range decodeModelsResponse(t, recorder).Data {
		ids = append(ids, row.ID)
	}
	wantIDs := []string{"alpha/A", "zeta/Z", "aaa", "zzz"}
	if !slices.Equal(ids, wantIDs) {
		t.Errorf("model IDs = %v, want %v", ids, wantIDs)
	}
	if alpha.listCallCount() != 1 || zeta.listCallCount() != 1 || personal.listCallCount() != 0 {
		t.Errorf("list calls = alpha:%d zeta:%d personal:%d, want 1, 1, 0",
			alpha.listCallCount(), zeta.listCallCount(), personal.listCallCount())
	}
}

func TestModelsErrors(t *testing.T) {
	t.Parallel()

	t.Run("lister error", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil)
		h.provider.listErr = errors.New("upstream down")
		recorder := doRequest(h.handler, http.MethodGet, "/z/work/v1/models", "", nil)
		assertAnthropicError(t, recorder, http.StatusBadGateway, "api_error", "upstream request failed")
		if h.cache.replaceCount() != 0 {
			t.Errorf("ReplaceModelCache calls = %d, want 0", h.cache.replaceCount())
		}
	})

	t.Run("cache list error", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil)
		h.cache.listErr = errors.New("cache down")
		recorder := doRequest(h.handler, http.MethodGet, "/z/work/v1/models", "", nil)
		assertAnthropicError(t, recorder, http.StatusBadGateway, "api_error", "upstream request failed")
		if h.provider.listCallCount() != 0 {
			t.Errorf("ListModels calls = %d, want 0", h.provider.listCallCount())
		}
	})

	t.Run("cache replace error", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil)
		h.provider.models = []llmdomain.ModelInfo{{ID: "Smart"}}
		h.cache.replaceErr = errors.New("cache write down")
		recorder := doRequest(h.handler, http.MethodGet, "/z/work/v1/models", "", nil)
		assertAnthropicError(t, recorder, http.StatusBadGateway, "api_error", "upstream request failed")
		if h.provider.listCallCount() != 1 {
			t.Errorf("ListModels calls = %d, want 1", h.provider.listCallCount())
		}
	})

	t.Run("provider without lister returns empty list", func(t *testing.T) {
		t.Parallel()
		provider := &minimalProvider{id: "hf", zone: "work"}
		h := newHarness(t, func(cfg *Config) { cfg.Providers = []llmdomain.Provider{provider} })
		recorder := doRequest(h.handler, http.MethodGet, "/z/work/v1/models", "", nil)
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
		}
		if recorder.Body.String() != `{"data":[],"has_more":false}` {
			t.Errorf("body = %q, want empty model list", recorder.Body.String())
		}
		if h.cache.replaceCount() != 0 {
			t.Errorf("ReplaceModelCache calls = %d, want 0", h.cache.replaceCount())
		}
	})

	t.Run("cached entries skip lister", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, nil)
		h.cache.setEntries("hf", []llmdomain.ModelCacheEntry{
			{Provider: "hf", ModelID: "Cached", DisplayName: "Cached Model", FetchedAt: time.Unix(0, 0).UTC()},
		})
		recorder := doRequest(h.handler, http.MethodGet, "/z/work/v1/models", "", nil)
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
		}
		want := []modelRow{{Type: "model", ID: "hf/Cached", DisplayName: "Cached Model"}}
		if !slices.Equal(decodeModelsResponse(t, recorder).Data, want) {
			t.Errorf("data = %+v, want %+v", decodeModelsResponse(t, recorder).Data, want)
		}
		if h.provider.listCallCount() != 0 {
			t.Errorf("ListModels calls = %d, want 0", h.provider.listCallCount())
		}
		if h.cache.replaceCount() != 0 {
			t.Errorf("ReplaceModelCache calls = %d, want 0", h.cache.replaceCount())
		}
	})
}

func TestHealthAndReadyz(t *testing.T) {
	t.Parallel()

	h := newHarness(t, nil)
	health := doRequest(h.handler, http.MethodGet, "/healthz", "", nil)
	if health.Code != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", health.Code)
	}
	if ct := health.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("/healthz Content-Type = %q, want application/json", ct)
	}
	if health.Body.String() != `{"status":"ok"}` {
		t.Errorf("/healthz body = %q, want {\"status\":\"ok\"}", health.Body.String())
	}

	readyz := doRequest(h.handler, http.MethodGet, "/readyz", "", nil)
	if readyz.Code != http.StatusOK {
		t.Fatalf("/readyz status = %d, want 200 (body %s)", readyz.Code, readyz.Body.String())
	}
	if ct := readyz.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("/readyz Content-Type = %q, want application/json", ct)
	}
	var raw map[string]any
	if err := json.Unmarshal(readyz.Body.Bytes(), &raw); err != nil {
		t.Fatalf("/readyz body is not JSON: %v", err)
	}
	if raw["version"] != "v-test" || raw["llm"] != "ok" || raw["keystore"] != "unlocked" || raw["db"] != "ok" {
		t.Errorf("/readyz fields = %v", raw)
	}
	if raw["log_write_failures"] != float64(0) {
		t.Errorf("/readyz log_write_failures = %v, want 0", raw["log_write_failures"])
	}
	zones, ok := raw["providers_by_zone"].(map[string]any)
	if !ok || len(zones) != 1 || zones["work"] != float64(1) {
		t.Errorf("/readyz providers_by_zone = %v, want map[work:1]", raw["providers_by_zone"])
	}

	readiness := h.engine.Readiness()
	if readiness.Version != "v-test" || readiness.LLM != "ok" || readiness.KeyStore != "unlocked" ||
		readiness.DB != "ok" || readiness.LogWriteFailures != 0 ||
		!maps.Equal(readiness.ProvidersByZone, map[string]int{"work": 1}) {
		t.Errorf("Readiness() = %+v", readiness)
	}
}

func TestReadinessCountsAcrossZones(t *testing.T) {
	t.Parallel()

	personal := newFakeProvider()
	personal.id = "other"
	personal.zone = "personal"
	h := newHarness(t, func(cfg *Config) {
		cfg.Zones = []llmdomain.Zone{"work", "personal"}
		cfg.Providers = append(cfg.Providers, personal)
	})
	readiness := h.engine.Readiness()
	if !maps.Equal(readiness.ProvidersByZone, map[string]int{"work": 1, "personal": 1}) {
		t.Fatalf("ProvidersByZone = %v, want work:1 personal:1", readiness.ProvidersByZone)
	}
	readiness.ProvidersByZone["work"] = 99
	if got := h.engine.Readiness().ProvidersByZone["work"]; got != 1 {
		t.Errorf("ProvidersByZone after caller mutation = %d, want 1 (copy expected)", got)
	}
}

func TestReadyzCustomReadiness(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		readiness  Readiness
		wantStatus int
	}{
		{
			name: "ready",
			readiness: Readiness{
				Version: "custom", LLM: "ok", KeyStore: "unlocked", DB: "ok",
				LogWriteFailures: 3, ProvidersByZone: map[string]int{"work": 5},
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "llm degraded",
			readiness: Readiness{
				Version: "custom", LLM: "degraded", KeyStore: "unlocked", DB: "ok",
				ProvidersByZone: map[string]int{"work": 1},
			},
			wantStatus: http.StatusServiceUnavailable,
		},
		{
			name: "db error",
			readiness: Readiness{
				Version: "custom", LLM: "ok", KeyStore: "unlocked", DB: "error",
				ProvidersByZone: map[string]int{"work": 1},
			},
			wantStatus: http.StatusServiceUnavailable,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, func(cfg *Config) {
				cfg.Readiness = func() Readiness { return tc.readiness }
			})
			if got := h.engine.Readiness(); !reflect.DeepEqual(got, tc.readiness) {
				t.Errorf("Readiness() = %+v, want %+v", got, tc.readiness)
			}
			recorder := doRequest(h.handler, http.MethodGet, "/readyz", "", nil)
			if recorder.Code != tc.wantStatus {
				t.Fatalf("/readyz status = %d, want %d (body %s)", recorder.Code, tc.wantStatus, recorder.Body.String())
			}
			var got Readiness
			if err := json.Unmarshal(recorder.Body.Bytes(), &got); err != nil {
				t.Fatalf("/readyz body is not JSON: %v", err)
			}
			if !reflect.DeepEqual(got, tc.readiness) {
				t.Errorf("/readyz body = %+v, want %+v", got, tc.readiness)
			}
		})
	}
}

func newValidationConfig() Config {
	return Config{
		Version:      "v",
		DefaultZone:  "work",
		Zones:        []llmdomain.Zone{"work", "personal"},
		Providers:    []llmdomain.Provider{newFakeProvider()},
		Logs:         &fakeRequestLogs{},
		ModelCache:   newFakeModelCache(),
		Now:          newStepClock().Now,
		MaxBodyBytes: defaultMaxBodyBytes,
		Loopback:     true,
	}
}

func TestNewRejectsCrossZoneAliasAndDuplicateProviders(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		build   func() Config
		wantErr string
	}{
		{
			name: "duplicate provider IDs",
			build: func() Config {
				cfg := newValidationConfig()
				cfg.Zones = []llmdomain.Zone{"work"}
				cfg.Providers = []llmdomain.Provider{newFakeProvider(), newFakeProvider()}
				return cfg
			},
			wantErr: "duplicate provider",
		},
		{
			name: "cross-zone alias target",
			build: func() Config {
				cfg := newValidationConfig()
				other := newFakeProvider()
				other.id = "other"
				other.zone = "personal"
				cfg.Providers = append(cfg.Providers, other)
				cfg.Aliases = map[llmdomain.Zone]map[string]Alias{
					"work": {"smart": {Target: Target{ProviderID: "other", Model: "X"}}},
				}
				return cfg
			},
			wantErr: "cross-zone",
		},
		{
			name: "cross-zone alias fallback",
			build: func() Config {
				cfg := newValidationConfig()
				other := newFakeProvider()
				other.id = "other"
				other.zone = "personal"
				cfg.Providers = append(cfg.Providers, other)
				cfg.Aliases = map[llmdomain.Zone]map[string]Alias{
					"work": {"smart": {
						Target:    Target{ProviderID: "hf", Model: "Smart"},
						Fallbacks: []Target{{ProviderID: "other", Model: "X"}},
					}},
				}
				return cfg
			},
			wantErr: "cross-zone",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := New(tc.build()); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("New() error = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestNewRejectsInvalidConfig(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{"nil logs", func(cfg *Config) { cfg.Logs = nil }, "Logs"},
		{"nil model cache", func(cfg *Config) { cfg.ModelCache = nil }, "ModelCache"},
		{"negative max body", func(cfg *Config) { cfg.MaxBodyBytes = -1 }, "MaxBodyBytes"},
		{"invalid zone", func(cfg *Config) { cfg.Zones = []llmdomain.Zone{"Bad Zone"} }, "invalid zone"},
		{
			name: "provider zone not configured",
			mutate: func(cfg *Config) {
				provider := newFakeProvider()
				provider.zone = "personal"
				cfg.Zones = []llmdomain.Zone{"work"}
				cfg.Providers = []llmdomain.Provider{provider}
			},
			wantErr: "not configured",
		},
		{"nil provider", func(cfg *Config) { cfg.Providers = []llmdomain.Provider{nil} }, "must not be nil"},
		{
			name: "empty provider ID",
			mutate: func(cfg *Config) {
				provider := newFakeProvider()
				provider.id = ""
				cfg.Providers = []llmdomain.Provider{provider}
			},
			wantErr: "provider ID",
		},
		{
			name: "alias zone not configured",
			mutate: func(cfg *Config) {
				cfg.Zones = []llmdomain.Zone{"work"}
				cfg.Aliases = map[llmdomain.Zone]map[string]Alias{
					"personal": {"smart": {Target: Target{ProviderID: "hf", Model: "Smart"}}},
				}
			},
			wantErr: "not configured",
		},
		{
			name: "alias unknown target provider",
			mutate: func(cfg *Config) {
				cfg.Aliases = map[llmdomain.Zone]map[string]Alias{
					"work": {"smart": {Target: Target{ProviderID: "ghost", Model: "X"}}},
				}
			},
			wantErr: "unknown provider",
		},
		{
			name: "alias unknown fallback provider",
			mutate: func(cfg *Config) {
				cfg.Aliases = map[llmdomain.Zone]map[string]Alias{
					"work": {"smart": {
						Target:    Target{ProviderID: "hf", Model: "Smart"},
						Fallbacks: []Target{{ProviderID: "ghost", Model: "X"}},
					}},
				}
			},
			wantErr: "unknown provider",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := newValidationConfig()
			tc.mutate(&cfg)
			if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("New() error = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestNewDefaultsAndValidAliases(t *testing.T) {
	t.Parallel()

	provider := newFakeProvider()
	cfg := Config{
		Version:     "v-default",
		DefaultZone: "work",
		Zones:       []llmdomain.Zone{"work"},
		Providers:   []llmdomain.Provider{provider},
		Aliases: map[llmdomain.Zone]map[string]Alias{
			"work": {"smart": {
				Target:    Target{ProviderID: "hf", Model: "Smart"},
				Fallbacks: []Target{{ProviderID: "hf", Model: "Fast"}},
			}},
		},
		Logs:         &fakeRequestLogs{},
		ModelCache:   newFakeModelCache(),
		Now:          nil,
		MaxBodyBytes: 0,
		Loopback:     true,
	}
	engine, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if engine.maxBodyBytes != defaultMaxBodyBytes {
		t.Errorf("maxBodyBytes = %d, want default %d", engine.maxBodyBytes, defaultMaxBodyBytes)
	}
	if engine.now == nil {
		t.Fatal("now = nil, want default clock")
	}
	if engine.Readiness().Version != "v-default" {
		t.Errorf("Readiness().Version = %q, want v-default", engine.Readiness().Version)
	}
}
