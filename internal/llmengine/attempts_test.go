package llmengine

import (
	"context"
	"encoding/json"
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

type cooldownKey struct {
	zone     llmdomain.Zone
	provider string
	digest   string
	model    string
}

type fakeCooldownStore struct {
	mu          sync.Mutex
	rows        map[cooldownKey]llmdomain.Cooldown
	activeErr   error
	upsertErr   error
	listErr     error
	clearErr    error
	activeCalls int
	upserts     int
	clears      []llmdomain.CooldownQuery
}

func newFakeCooldownStore() *fakeCooldownStore {
	return &fakeCooldownStore{rows: make(map[cooldownKey]llmdomain.Cooldown)}
}

func keyForCooldown(cd llmdomain.Cooldown) cooldownKey {
	return cooldownKey{zone: cd.Zone, provider: cd.Provider, digest: cd.TokenDigest, model: cd.ModelID}
}

func (f *fakeCooldownStore) UpsertCooldown(_ context.Context, cd llmdomain.Cooldown) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.upserts++
	if f.upsertErr != nil {
		return f.upsertErr
	}
	f.rows[keyForCooldown(cd)] = cd
	return nil
}

func (f *fakeCooldownStore) ActiveCooldown(_ context.Context, q llmdomain.CooldownQuery, now time.Time) (*llmdomain.Cooldown, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.activeCalls++
	if f.activeErr != nil {
		return nil, f.activeErr
	}
	keys := []cooldownKey{{zone: q.Zone, provider: q.Provider, digest: q.TokenDigest, model: q.ModelID}}
	if q.ModelID != "" {
		keys = append(keys, cooldownKey{zone: q.Zone, provider: q.Provider, digest: q.TokenDigest})
	}
	for _, key := range keys {
		cd, ok := f.rows[key]
		if ok && cd.Until.After(now) {
			copied := cd
			return &copied, nil
		}
	}
	return nil, nil
}

func (f *fakeCooldownStore) ClearCooldown(_ context.Context, q llmdomain.CooldownQuery) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clears = append(f.clears, q)
	if f.clearErr != nil {
		return f.clearErr
	}
	for key := range f.rows {
		if key.zone != q.Zone || key.provider != q.Provider || key.digest != q.TokenDigest {
			continue
		}
		if q.ModelID != "" && key.model != q.ModelID {
			continue
		}
		delete(f.rows, key)
	}
	return nil
}

func (f *fakeCooldownStore) ListCooldowns(_ context.Context, now time.Time) ([]llmdomain.Cooldown, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := make([]llmdomain.Cooldown, 0, len(f.rows))
	for _, cd := range f.rows {
		if cd.Until.After(now) {
			out = append(out, cd)
		}
	}
	return out, nil
}

func (f *fakeCooldownStore) snapshot() []llmdomain.Cooldown {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]llmdomain.Cooldown, 0, len(f.rows))
	for _, cd := range f.rows {
		out = append(out, cd)
	}
	return out
}

func (f *fakeCooldownStore) onlyRow(t *testing.T) llmdomain.Cooldown {
	t.Helper()
	rows := f.snapshot()
	if len(rows) != 1 {
		t.Fatalf("cooldown rows = %d, want 1: %+v", len(rows), rows)
	}
	return rows[0]
}

func (f *fakeCooldownStore) setActiveErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.activeErr = err
}

func (f *fakeCooldownStore) setUpsertErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.upsertErr = err
}

func (f *fakeCooldownStore) setListErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listErr = err
}

func (f *fakeCooldownStore) setClearErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clearErr = err
}

func (f *fakeCooldownStore) clearQueries() []llmdomain.CooldownQuery {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]llmdomain.CooldownQuery(nil), f.clears...)
}

func (f *fakeCooldownStore) upsertCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.upserts
}

func (f *fakeCooldownStore) lookupCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.activeCalls
}

type policyProvider struct {
	*fakeProvider
	mu          sync.Mutex
	digest      string
	digestErr   error
	digestCalls int
	refreshes   int
	refreshErr  error
	onRefresh   func()
}

func newPolicyProvider() *policyProvider {
	base := newAttemptProvider("a")
	return &policyProvider{fakeProvider: base}
}

func (p *policyProvider) CredentialDigest(context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.digestCalls++
	if p.digestErr != nil {
		return "", p.digestErr
	}
	return p.digest, nil
}

func (p *policyProvider) RefreshToken(context.Context) error {
	p.mu.Lock()
	p.refreshes++
	err := p.refreshErr
	hook := p.onRefresh
	p.mu.Unlock()
	if hook != nil {
		hook()
	}
	return err
}

func (p *policyProvider) setDigest(digest string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.digest = digest
}

func (p *policyProvider) refreshCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.refreshes
}

func (p *policyProvider) digestCallCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.digestCalls
}

func newAttemptProvider(id string) *fakeProvider {
	provider := newFakeProvider()
	provider.id = id
	return provider
}

func (f *fakeProvider) callsCopy() []llmdomain.AttemptRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]llmdomain.AttemptRequest(nil), f.calls...)
}

type trackingBody struct {
	reader io.Reader
	closed bool
}

func (b *trackingBody) Read(p []byte) (int, error) { return b.reader.Read(p) }

func (b *trackingBody) Close() error {
	b.closed = true
	return nil
}

func newAttemptsHarness(t *testing.T, providers []llmdomain.Provider, mutate func(*Config)) *harness {
	t.Helper()
	return newHarness(t, func(cfg *Config) {
		cfg.Providers = providers
		if mutate != nil {
			mutate(cfg)
		}
	})
}

func workAlias(target Target, fallbacks ...Target) map[llmdomain.Zone]map[string]Alias {
	return map[llmdomain.Zone]map[string]Alias{
		"work": {"smart": {Target: target, Fallbacks: fallbacks}},
	}
}

func failureUpstream(status int, class llmdomain.FailureClass, retryAfter time.Duration, body string) *llmdomain.UpstreamResponse {
	return &llmdomain.UpstreamResponse{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Failure:    &llmdomain.FailureInfo{Class: class, RetryAfter: retryAfter},
	}
}

func okUpstream() *llmdomain.UpstreamResponse {
	return &llmdomain.UpstreamResponse{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"id":"ok","usage":{"input_tokens":3,"output_tokens":2}}`)),
	}
}

func respondFailure(status int, class llmdomain.FailureClass, retryAfter time.Duration, body string) func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
	return func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return failureUpstream(status, class, retryAfter, body), nil
	}
}

func respondOK() func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
	return func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return okUpstream(), nil
	}
}

func respondSequence(responders ...func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error)) func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
	var index atomic.Int32
	return func(ctx context.Context, req llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		i := int(index.Add(1)) - 1
		if i >= len(responders) {
			i = len(responders) - 1
		}
		return responders[i](ctx, req)
	}
}

func assertAttemptLog(t *testing.T, entry llmdomain.RequestLog, index int, provider, model, fallbackFrom string, status int, class llmdomain.FailureClass) {
	t.Helper()
	if entry.AttemptIndex != index || entry.Provider != provider || entry.Model != model ||
		entry.FallbackFrom != fallbackFrom || entry.StatusCode != status || entry.FailureClass != class {
		t.Errorf("log row = index:%d provider:%q model:%q from:%q status:%d class:%q, want index:%d provider:%q model:%q from:%q status:%d class:%q",
			entry.AttemptIndex, entry.Provider, entry.Model, entry.FallbackFrom, entry.StatusCode, entry.FailureClass,
			index, provider, model, fallbackFrom, status, class)
	}
	if entry.Zone != "work" {
		t.Errorf("log row Zone = %q, want work", entry.Zone)
	}
	if entry.CostUSD != nil {
		t.Errorf("log row CostUSD = %v, want nil", *entry.CostUSD)
	}
}

func TestEngineAttemptDefaults(t *testing.T) {
	t.Parallel()

	engine, err := New(newValidationConfig())
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if engine.ttftTimeout != 60*time.Second {
		t.Errorf("ttftTimeout = %v, want 60s default", engine.ttftTimeout)
	}
	if engine.maxTransientRetries != 1 {
		t.Errorf("maxTransientRetries = %d, want 1 default", engine.maxTransientRetries)
	}

	cfg := newValidationConfig()
	cfg.TTFTTimeout = 5 * time.Second
	cfg.MaxTransientRetries = -1
	engine, err = New(cfg)
	if err != nil {
		t.Fatalf("New() with negative retries error = %v", err)
	}
	if engine.ttftTimeout != 5*time.Second {
		t.Errorf("ttftTimeout = %v, want 5s", engine.ttftTimeout)
	}
	if engine.maxTransientRetries != 0 {
		t.Errorf("maxTransientRetries = %d, want 0 for negative", engine.maxTransientRetries)
	}
}

func TestTransientRetrySameTargetThenSuccess(t *testing.T) {
	t.Parallel()

	a := newAttemptProvider("a")
	a.respond = respondSequence(
		respondFailure(http.StatusServiceUnavailable, llmdomain.FailureTransient, 0, `{"type":"error"}`),
		respondOK(),
	)
	h := newAttemptsHarness(t, []llmdomain.Provider{a}, func(cfg *Config) {
		cfg.MaxTransientRetries = 1
	})

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"a/m"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	calls := a.callsCopy()
	if len(calls) != 2 {
		t.Fatalf("provider calls = %d, want 2", len(calls))
	}
	for i, call := range calls {
		if call.AttemptIndex != i {
			t.Errorf("call[%d].AttemptIndex = %d, want %d", i, call.AttemptIndex, i)
		}
		if call.ProviderID != "a" || call.Model != "m" {
			t.Errorf("call[%d] target = %s/%s, want a/m", i, call.ProviderID, call.Model)
		}
	}
	entries := h.logs.entriesCopy()
	if len(entries) != 2 {
		t.Fatalf("log rows = %d, want 2: %+v", len(entries), entries)
	}
	assertAttemptLog(t, entries[0], 0, "a", "m", "", http.StatusServiceUnavailable, llmdomain.FailureTransient)
	if !entries[0].InputUnreported || !entries[0].OutputUnreported {
		t.Errorf("failure row unreported flags = input:%v output:%v, want true/true",
			entries[0].InputUnreported, entries[0].OutputUnreported)
	}
	assertAttemptLog(t, entries[1], 1, "a", "m", "", http.StatusOK, "")
	if entries[1].InputTokens != 3 || entries[1].OutputTokens != 2 {
		t.Errorf("success row tokens = in:%d out:%d, want 3/2", entries[1].InputTokens, entries[1].OutputTokens)
	}
	if entries[1].InputUnreported || entries[1].OutputUnreported {
		t.Errorf("success row unreported flags = input:%v output:%v, want false/false",
			entries[1].InputUnreported, entries[1].OutputUnreported)
	}
}

func TestTransientExhaustedFallsBackSameZone(t *testing.T) {
	t.Parallel()

	a := newAttemptProvider("a")
	b := newAttemptProvider("b")
	var bodies []*trackingBody
	a.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		body := &trackingBody{reader: strings.NewReader(`{"type":"error"}`)}
		bodies = append(bodies, body)
		return &llmdomain.UpstreamResponse{
			StatusCode: http.StatusServiceUnavailable,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       body,
			Failure:    &llmdomain.FailureInfo{Class: llmdomain.FailureTransient},
		}, nil
	}
	b.respond = respondOK()
	h := newAttemptsHarness(t, []llmdomain.Provider{a, b}, func(cfg *Config) {
		cfg.MaxTransientRetries = 1
		cfg.Aliases = workAlias(Target{ProviderID: "a", Model: "m"}, Target{ProviderID: "b", Model: "fallback-model"})
	})

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"smart"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	acalls := a.callsCopy()
	bcalls := b.callsCopy()
	if len(acalls) != 2 || len(bcalls) != 1 {
		t.Fatalf("calls = a:%d b:%d, want a:2 b:1", len(acalls), len(bcalls))
	}
	if acalls[0].AttemptIndex != 0 || acalls[1].AttemptIndex != 1 || bcalls[0].AttemptIndex != 2 {
		t.Errorf("attempt indexes = a:%d,a:%d,b:%d, want 0,1,2",
			acalls[0].AttemptIndex, acalls[1].AttemptIndex, bcalls[0].AttemptIndex)
	}
	var sent map[string]json.RawMessage
	if err := json.Unmarshal(bcalls[0].Body, &sent); err != nil {
		t.Fatalf("fallback body is not JSON: %v", err)
	}
	if string(sent["model"]) != `"fallback-model"` {
		t.Errorf("fallback rewritten model = %s, want \"fallback-model\"", sent["model"])
	}
	entries := h.logs.entriesCopy()
	if len(entries) != 3 {
		t.Fatalf("log rows = %d, want 3: %+v", len(entries), entries)
	}
	assertAttemptLog(t, entries[0], 0, "a", "m", "", http.StatusServiceUnavailable, llmdomain.FailureTransient)
	assertAttemptLog(t, entries[1], 1, "a", "m", "", http.StatusServiceUnavailable, llmdomain.FailureTransient)
	assertAttemptLog(t, entries[2], 2, "b", "fallback-model", "a/m", http.StatusOK, "")
	if len(bodies) != 2 {
		t.Fatalf("primary response bodies = %d, want 2", len(bodies))
	}
	for i, body := range bodies {
		if !body.closed {
			t.Errorf("primary response body[%d] was not closed", i)
		}
	}
}

func TestRateLimitRecordsCooldownAndFallsBack(t *testing.T) {
	t.Parallel()

	a := newAttemptProvider("a")
	b := newAttemptProvider("b")
	a.respond = respondFailure(http.StatusTooManyRequests, llmdomain.FailureRateLimit, 5*time.Second, `{"type":"error"}`)
	b.respond = respondOK()
	store := newFakeCooldownStore()
	h := newAttemptsHarness(t, []llmdomain.Provider{a, b}, func(cfg *Config) {
		cfg.Cooldowns = store
		cfg.Aliases = workAlias(Target{ProviderID: "a", Model: "m"}, Target{ProviderID: "b", Model: "m"})
	})

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"smart"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if a.callCount() != 1 || b.callCount() != 1 {
		t.Fatalf("calls = a:%d b:%d, want a:1 b:1", a.callCount(), b.callCount())
	}
	cd := store.onlyRow(t)
	if cd.Zone != "work" || cd.Provider != "a" || cd.TokenDigest != "" || cd.ModelID != "" ||
		cd.Kind != llmdomain.CooldownKindRateLimit || cd.Reason != string(llmdomain.FailureRateLimit) {
		t.Errorf("cooldown row = %+v, want work/a/empty digest/provider-wide/rate_limit", cd)
	}
	if cd.Until.Sub(cd.UpdatedAt) != 5*time.Second {
		t.Errorf("cooldown duration = %v, want 5s", cd.Until.Sub(cd.UpdatedAt))
	}
	entries := h.logs.entriesCopy()
	if len(entries) != 2 {
		t.Fatalf("log rows = %d, want 2: %+v", len(entries), entries)
	}
	assertAttemptLog(t, entries[0], 0, "a", "m", "", http.StatusTooManyRequests, llmdomain.FailureRateLimit)
	assertAttemptLog(t, entries[1], 1, "b", "m", "a/m", http.StatusOK, "")

	recorder = postMessages(h.handler, "/z/work/v1/messages", `{"model":"smart"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("second status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if a.callCount() != 1 {
		t.Errorf("cooled primary calls = %d, want 1 total (skipped on second request)", a.callCount())
	}
	if b.callCount() != 2 {
		t.Errorf("fallback calls = %d, want 2 total", b.callCount())
	}
	entries = h.logs.entriesCopy()
	if len(entries) != 3 {
		t.Fatalf("log rows after second request = %d, want 3: %+v", len(entries), entries)
	}
	assertAttemptLog(t, entries[2], 0, "b", "m", "", http.StatusOK, "")
	if store.upsertCount() != 1 {
		t.Errorf("cooldown upserts = %d, want 1", store.upsertCount())
	}
}

func TestModelUnsupportedCooldownIsModelScoped(t *testing.T) {
	t.Parallel()

	a := newAttemptProvider("a")
	b := newAttemptProvider("b")
	a.respond = func(_ context.Context, req llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		if req.Model == "m1" {
			return failureUpstream(http.StatusBadRequest, llmdomain.FailureModelUnsupported, 0,
				`{"type":"error","error":{"type":"invalid_request_error","message":"model_not_supported"}}`), nil
		}
		return okUpstream(), nil
	}
	b.respond = respondOK()
	store := newFakeCooldownStore()
	h := newAttemptsHarness(t, []llmdomain.Provider{a, b}, func(cfg *Config) {
		cfg.Cooldowns = store
		cfg.Aliases = workAlias(Target{ProviderID: "a", Model: "m1"}, Target{ProviderID: "b", Model: "m1"})
	})

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"smart"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if a.callCount() != 1 || b.callCount() != 1 {
		t.Fatalf("calls = a:%d b:%d, want a:1 b:1", a.callCount(), b.callCount())
	}
	cd := store.onlyRow(t)
	if cd.Zone != "work" || cd.Provider != "a" || cd.TokenDigest != "" || cd.ModelID != "m1" ||
		cd.Kind != llmdomain.CooldownKindModelUnsupported || cd.Reason != string(llmdomain.FailureModelUnsupported) {
		t.Errorf("cooldown row = %+v, want work/a/empty digest/model m1/model_unsupported", cd)
	}
	if cd.Until.Sub(cd.UpdatedAt) != 6*time.Hour {
		t.Errorf("cooldown duration = %v, want 6h", cd.Until.Sub(cd.UpdatedAt))
	}
	entries := h.logs.entriesCopy()
	if len(entries) != 2 {
		t.Fatalf("log rows = %d, want 2: %+v", len(entries), entries)
	}
	assertAttemptLog(t, entries[0], 0, "a", "m1", "", http.StatusBadRequest, llmdomain.FailureModelUnsupported)
	assertAttemptLog(t, entries[1], 1, "b", "m1", "a/m1", http.StatusOK, "")

	recorder = postMessages(h.handler, "/z/work/v1/messages", `{"model":"a/m2"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("sibling model status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if a.callCount() != 2 || b.callCount() != 1 {
		t.Errorf("calls after sibling model = a:%d b:%d, want a:2 b:1", a.callCount(), b.callCount())
	}
	if calls := a.callsCopy(); calls[len(calls)-1].Model != "m2" {
		t.Errorf("second a call model = %q, want m2", calls[len(calls)-1].Model)
	}
	if rows := store.snapshot(); len(rows) != 1 {
		t.Errorf("cooldown rows = %d, want 1", len(rows))
	}
}

func TestAuthInvalidNoFallbackAndLapsedCooldown(t *testing.T) {
	t.Parallel()

	a := newAttemptProvider("a")
	b := newAttemptProvider("b")
	a.respond = respondFailure(http.StatusUnauthorized, llmdomain.FailureAuthInvalid, 0, "")
	b.respond = respondOK()
	store := newFakeCooldownStore()
	h := newAttemptsHarness(t, []llmdomain.Provider{a, b}, func(cfg *Config) {
		cfg.Cooldowns = store
		cfg.Aliases = workAlias(Target{ProviderID: "a", Model: "m"}, Target{ProviderID: "b", Model: "m"})
	})

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"smart"}`)
	assertAnthropicError(t, recorder, http.StatusUnauthorized, "authentication_error", "upstream error")
	if a.callCount() != 1 || b.callCount() != 0 {
		t.Fatalf("calls = a:%d b:%d, want a:1 b:0", a.callCount(), b.callCount())
	}
	cd := store.onlyRow(t)
	if cd.Zone != "work" || cd.Provider != "a" || cd.TokenDigest != "" || cd.ModelID != "" ||
		cd.Kind != llmdomain.CooldownKindLapsed || cd.Reason != string(llmdomain.FailureAuthInvalid) {
		t.Errorf("cooldown row = %+v, want work/a/provider-wide/lapsed", cd)
	}
	if cd.Until.Sub(cd.UpdatedAt) != time.Hour {
		t.Errorf("cooldown duration = %v, want 1h", cd.Until.Sub(cd.UpdatedAt))
	}
	entry := h.logs.onlyEntry(t)
	assertAttemptLog(t, entry, 0, "a", "m", "", http.StatusUnauthorized, llmdomain.FailureAuthInvalid)

	recorder = postMessages(h.handler, "/z/work/v1/messages", `{"model":"a/m"}`)
	assertAnthropicError(t, recorder, http.StatusUnauthorized, "authentication_error", "provider credential invalid")
	if a.callCount() != 1 || b.callCount() != 0 {
		t.Errorf("calls after cooled request = a:%d b:%d, want a:1 b:0", a.callCount(), b.callCount())
	}
	if entries := h.logs.entriesCopy(); len(entries) != 1 {
		t.Errorf("log rows after cooled request = %d, want 1", len(entries))
	}
}

func TestAuthExpiredRefreshesOnceThenSucceeds(t *testing.T) {
	t.Parallel()

	a := newPolicyProvider()
	var mu sync.Mutex
	var events []string
	record := func(event string) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, event)
	}
	a.onRefresh = func() { record("refresh") }
	var attempts atomic.Int32
	a.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		record("attempt")
		if attempts.Add(1) == 1 {
			return failureUpstream(http.StatusUnauthorized, llmdomain.FailureAuthExpired, 0, ""), nil
		}
		return okUpstream(), nil
	}
	store := newFakeCooldownStore()
	h := newAttemptsHarness(t, []llmdomain.Provider{a}, func(cfg *Config) {
		cfg.Cooldowns = store
	})

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"a/m"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if a.refreshCount() != 1 {
		t.Errorf("refresh calls = %d, want 1", a.refreshCount())
	}
	calls := a.callsCopy()
	if len(calls) != 2 || calls[0].AttemptIndex != 0 || calls[1].AttemptIndex != 1 {
		t.Fatalf("calls = %+v, want 2 attempts indexed 0,1", calls)
	}
	mu.Lock()
	gotEvents := append([]string(nil), events...)
	mu.Unlock()
	wantEvents := []string{"attempt", "refresh", "attempt"}
	if strings.Join(gotEvents, ",") != strings.Join(wantEvents, ",") {
		t.Errorf("events = %v, want %v", gotEvents, wantEvents)
	}
	if rows := store.snapshot(); len(rows) != 0 {
		t.Errorf("cooldown rows = %d, want 0", len(rows))
	}
	entries := h.logs.entriesCopy()
	if len(entries) != 2 {
		t.Fatalf("log rows = %d, want 2: %+v", len(entries), entries)
	}
	assertAttemptLog(t, entries[0], 0, "a", "m", "", http.StatusUnauthorized, llmdomain.FailureAuthExpired)
	assertAttemptLog(t, entries[1], 1, "a", "m", "", http.StatusOK, "")
}

func TestAuthExpiredRefreshFailureBecomesAuthInvalid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		build      func() llmdomain.Provider
		refreshers int
	}{
		{
			name: "refresh error",
			build: func() llmdomain.Provider {
				p := newPolicyProvider()
				p.refreshErr = errors.New("refresh failed")
				p.respond = respondFailure(http.StatusUnauthorized, llmdomain.FailureAuthExpired, 0, "")
				return p
			},
			refreshers: 1,
		},
		{
			name: "no refresher",
			build: func() llmdomain.Provider {
				p := newAttemptProvider("a")
				p.respond = respondFailure(http.StatusUnauthorized, llmdomain.FailureAuthExpired, 0, "")
				return p
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := tc.build()
			b := newAttemptProvider("b")
			b.respond = respondOK()
			store := newFakeCooldownStore()
			h := newAttemptsHarness(t, []llmdomain.Provider{a, b}, func(cfg *Config) {
				cfg.Cooldowns = store
				cfg.Aliases = workAlias(Target{ProviderID: "a", Model: "m"}, Target{ProviderID: "b", Model: "m"})
			})

			recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"smart"}`)
			assertAnthropicError(t, recorder, http.StatusUnauthorized, "authentication_error", "upstream error")
			if b.callCount() != 0 {
				t.Errorf("fallback calls = %d, want 0", b.callCount())
			}
			if policy, ok := a.(*policyProvider); ok && policy.refreshCount() != tc.refreshers {
				t.Errorf("refresh calls = %d, want %d", policy.refreshCount(), tc.refreshers)
			}
			cd := store.onlyRow(t)
			if cd.Provider != "a" || cd.ModelID != "" || cd.Kind != llmdomain.CooldownKindLapsed ||
				cd.Reason != string(llmdomain.FailureAuthInvalid) || cd.Until.Sub(cd.UpdatedAt) != time.Hour {
				t.Errorf("cooldown row = %+v, want provider-wide lapsed 1h", cd)
			}
			entry := h.logs.onlyEntry(t)
			assertAttemptLog(t, entry, 0, "a", "m", "", http.StatusUnauthorized, llmdomain.FailureAuthInvalid)
		})
	}
}

func TestRestrictedHoldClampAndNoFallback(t *testing.T) {
	t.Parallel()

	body := `{"type":"error","error":{"type":"permission_error","message":"policy restricted"}}`
	tests := []struct {
		name       string
		retryAfter time.Duration
		want       time.Duration
	}{
		{name: "min clamp", retryAfter: 10 * time.Second, want: time.Minute},
		{name: "max clamp", retryAfter: 48 * time.Hour, want: 24 * time.Hour},
		{name: "default", retryAfter: 0, want: time.Hour},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newAttemptProvider("a")
			b := newAttemptProvider("b")
			a.respond = respondFailure(http.StatusForbidden, llmdomain.FailureRestricted, tc.retryAfter, body)
			b.respond = respondOK()
			store := newFakeCooldownStore()
			h := newAttemptsHarness(t, []llmdomain.Provider{a, b}, func(cfg *Config) {
				cfg.Cooldowns = store
				cfg.Aliases = workAlias(Target{ProviderID: "a", Model: "m"}, Target{ProviderID: "b", Model: "m"})
			})

			recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"smart"}`)
			if recorder.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403 (body %s)", recorder.Code, recorder.Body.String())
			}
			if recorder.Body.String() != body {
				t.Errorf("body = %q, want upstream body", recorder.Body.String())
			}
			if a.callCount() != 1 || b.callCount() != 0 {
				t.Fatalf("calls = a:%d b:%d, want a:1 b:0", a.callCount(), b.callCount())
			}
			cd := store.onlyRow(t)
			if cd.Zone != "work" || cd.Provider != "a" || cd.TokenDigest != "" || cd.ModelID != "" ||
				cd.Kind != llmdomain.CooldownKindRestrictedHold || cd.Reason != string(llmdomain.FailureRestricted) {
				t.Errorf("cooldown row = %+v, want work/a/provider-wide/restricted_hold", cd)
			}
			if got := cd.Until.Sub(cd.UpdatedAt); got != tc.want {
				t.Errorf("cooldown duration = %v, want %v", got, tc.want)
			}
			entry := h.logs.onlyEntry(t)
			assertAttemptLog(t, entry, 0, "a", "m", "", http.StatusForbidden, llmdomain.FailureRestricted)
		})
	}
}

func TestCallerFaultNoRetryNoFallbackNoCooldown(t *testing.T) {
	t.Parallel()

	body := `{"type":"error","error":{"type":"invalid_request_error","message":"bad request"}}`
	a := newAttemptProvider("a")
	b := newAttemptProvider("b")
	a.respond = respondFailure(http.StatusBadRequest, llmdomain.FailureCallerFault, 0, body)
	b.respond = respondOK()
	store := newFakeCooldownStore()
	h := newAttemptsHarness(t, []llmdomain.Provider{a, b}, func(cfg *Config) {
		cfg.Cooldowns = store
		cfg.Aliases = workAlias(Target{ProviderID: "a", Model: "m"}, Target{ProviderID: "b", Model: "m"})
	})

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"smart"}`)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %s)", recorder.Code, recorder.Body.String())
	}
	if recorder.Body.String() != body {
		t.Errorf("body = %q, want upstream body", recorder.Body.String())
	}
	if a.callCount() != 1 || b.callCount() != 0 {
		t.Fatalf("calls = a:%d b:%d, want a:1 b:0", a.callCount(), b.callCount())
	}
	if rows := store.snapshot(); len(rows) != 0 || store.upsertCount() != 0 {
		t.Errorf("cooldown rows = %+v upserts = %d, want none", rows, store.upsertCount())
	}
	entry := h.logs.onlyEntry(t)
	assertAttemptLog(t, entry, 0, "a", "m", "", http.StatusBadRequest, llmdomain.FailureCallerFault)
}

func TestActiveCooldownSkipsToFallback(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	store := newFakeCooldownStore()
	err := store.UpsertCooldown(t.Context(), llmdomain.Cooldown{
		Zone: "work", Provider: "a", TokenDigest: "", ModelID: "",
		Kind: llmdomain.CooldownKindRateLimit, Reason: "rate_limit",
		Until: base.Add(time.Hour), UpdatedAt: base,
	})
	if err != nil {
		t.Fatalf("seed cooldown: %v", err)
	}
	a := newAttemptProvider("a")
	b := newAttemptProvider("b")
	a.respond = respondOK()
	b.respond = respondOK()
	h := newAttemptsHarness(t, []llmdomain.Provider{a, b}, func(cfg *Config) {
		cfg.Cooldowns = store
		cfg.Aliases = workAlias(Target{ProviderID: "a", Model: "m"}, Target{ProviderID: "b", Model: "m"})
	})

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"smart"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if a.callCount() != 0 {
		t.Errorf("cooled primary calls = %d, want 0", a.callCount())
	}
	if b.callCount() != 1 {
		t.Errorf("fallback calls = %d, want 1", b.callCount())
	}
	if store.lookupCount() != 2 {
		t.Errorf("cooldown lookups = %d, want 2", store.lookupCount())
	}
	entry := h.logs.onlyEntry(t)
	assertAttemptLog(t, entry, 0, "b", "m", "", http.StatusOK, "")
}

func TestAllTargetsCooledReturnsMappedError(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name       string
		kind       llmdomain.CooldownKind
		modelID    string
		wantStatus int
		wantType   string
		wantMsg    string
	}{
		{
			name: "rate limit", kind: llmdomain.CooldownKindRateLimit,
			wantStatus: http.StatusTooManyRequests, wantType: "rate_limit_error", wantMsg: "provider temporarily unavailable",
		},
		{
			name: "restricted hold", kind: llmdomain.CooldownKindRestrictedHold,
			wantStatus: http.StatusTooManyRequests, wantType: "rate_limit_error", wantMsg: "provider temporarily unavailable",
		},
		{
			name: "model unsupported", kind: llmdomain.CooldownKindModelUnsupported, modelID: "m",
			wantStatus: http.StatusNotFound, wantType: "not_found_error", wantMsg: "model not supported",
		},
		{
			name: "lapsed", kind: llmdomain.CooldownKindLapsed,
			wantStatus: http.StatusUnauthorized, wantType: "authentication_error", wantMsg: "provider credential invalid",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newFakeCooldownStore()
			err := store.UpsertCooldown(t.Context(), llmdomain.Cooldown{
				Zone: "work", Provider: "a", TokenDigest: "", ModelID: tc.modelID,
				Kind: tc.kind, Reason: string(tc.kind),
				Until: base.Add(time.Hour), UpdatedAt: base,
			})
			if err != nil {
				t.Fatalf("seed cooldown: %v", err)
			}
			a := newAttemptProvider("a")
			a.respond = respondOK()
			h := newAttemptsHarness(t, []llmdomain.Provider{a}, func(cfg *Config) {
				cfg.Cooldowns = store
			})
			recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"a/m"}`)
			assertAnthropicError(t, recorder, tc.wantStatus, tc.wantType, tc.wantMsg)
			if a.callCount() != 0 {
				t.Errorf("provider calls = %d, want 0", a.callCount())
			}
			if entries := h.logs.entriesCopy(); len(entries) != 0 {
				t.Errorf("log rows = %d, want 0", len(entries))
			}
		})
	}

	t.Run("first skipped kind wins", func(t *testing.T) {
		t.Parallel()
		store := newFakeCooldownStore()
		for _, row := range []llmdomain.Cooldown{
			{Zone: "work", Provider: "a", ModelID: "", Kind: llmdomain.CooldownKindRateLimit, Until: base.Add(time.Hour), UpdatedAt: base},
			{Zone: "work", Provider: "b", ModelID: "", Kind: llmdomain.CooldownKindLapsed, Until: base.Add(time.Hour), UpdatedAt: base},
		} {
			if err := store.UpsertCooldown(t.Context(), row); err != nil {
				t.Fatalf("seed cooldown: %v", err)
			}
		}
		a := newAttemptProvider("a")
		b := newAttemptProvider("b")
		a.respond = respondOK()
		b.respond = respondOK()
		h := newAttemptsHarness(t, []llmdomain.Provider{a, b}, func(cfg *Config) {
			cfg.Cooldowns = store
			cfg.Aliases = workAlias(Target{ProviderID: "a", Model: "m"}, Target{ProviderID: "b", Model: "m"})
		})
		recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"smart"}`)
		assertAnthropicError(t, recorder, http.StatusTooManyRequests, "rate_limit_error", "provider temporarily unavailable")
		if a.callCount() != 0 || b.callCount() != 0 {
			t.Errorf("calls = a:%d b:%d, want 0/0", a.callCount(), b.callCount())
		}
	})
}

func TestRateLimitWithCooledFallbackReturnsMappedError(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	store := newFakeCooldownStore()
	err := store.UpsertCooldown(t.Context(), llmdomain.Cooldown{
		Zone: "work", Provider: "b", TokenDigest: "", ModelID: "",
		Kind: llmdomain.CooldownKindRateLimit, Reason: "rate_limit",
		Until: base.Add(time.Hour), UpdatedAt: base,
	})
	if err != nil {
		t.Fatalf("seed cooldown: %v", err)
	}
	const primaryBody = `{"type":"error","error":{"type":"rate_limit_error","message":"primary rate limited"}}`
	a := newAttemptProvider("a")
	b := newAttemptProvider("b")
	a.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return &llmdomain.UpstreamResponse{
			StatusCode: http.StatusTooManyRequests,
			Header: http.Header{
				"Content-Type": {"application/json"},
				"Retry-After":  {"5"},
			},
			Body:    io.NopCloser(strings.NewReader(primaryBody)),
			Failure: &llmdomain.FailureInfo{Class: llmdomain.FailureRateLimit},
		}, nil
	}
	b.respond = respondOK()
	h := newAttemptsHarness(t, []llmdomain.Provider{a, b}, func(cfg *Config) {
		cfg.Cooldowns = store
		cfg.Aliases = workAlias(Target{ProviderID: "a", Model: "m"}, Target{ProviderID: "b", Model: "m"})
	})

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"smart"}`)
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429 (body %s)", recorder.Code, recorder.Body.String())
	}
	if recorder.Body.String() != primaryBody {
		t.Errorf("body = %q, want primary failure body %q", recorder.Body.String(), primaryBody)
	}
	if got := recorder.Header().Get("Retry-After"); got != "5" {
		t.Errorf("Retry-After = %q, want 5", got)
	}
	if a.callCount() != 1 || b.callCount() != 0 {
		t.Fatalf("calls = a:%d b:%d, want a:1 b:0", a.callCount(), b.callCount())
	}
	entry := h.logs.onlyEntry(t)
	assertAttemptLog(t, entry, 0, "a", "m", "", http.StatusTooManyRequests, llmdomain.FailureRateLimit)
}

func TestTransientExhaustedWithCooledFallbackReturnsMappedError(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	store := newFakeCooldownStore()
	err := store.UpsertCooldown(t.Context(), llmdomain.Cooldown{
		Zone: "work", Provider: "b", TokenDigest: "", ModelID: "m",
		Kind: llmdomain.CooldownKindModelUnsupported, Reason: "model_unsupported",
		Until: base.Add(time.Hour), UpdatedAt: base,
	})
	if err != nil {
		t.Fatalf("seed cooldown: %v", err)
	}
	a := newAttemptProvider("a")
	b := newAttemptProvider("b")
	var bodiesMu sync.Mutex
	var bodies []*trackingBody
	var attempts atomic.Int32
	a.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		bodyText := `{"attempt":1}`
		if attempts.Add(1) == 2 {
			bodyText = `{"attempt":2}`
		}
		body := &trackingBody{reader: strings.NewReader(bodyText)}
		bodiesMu.Lock()
		bodies = append(bodies, body)
		bodiesMu.Unlock()
		return &llmdomain.UpstreamResponse{
			StatusCode: http.StatusServiceUnavailable,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       body,
			Failure:    &llmdomain.FailureInfo{Class: llmdomain.FailureTransient},
		}, nil
	}
	b.respond = respondOK()
	h := newAttemptsHarness(t, []llmdomain.Provider{a, b}, func(cfg *Config) {
		cfg.Cooldowns = store
		cfg.MaxTransientRetries = 1
		cfg.Aliases = workAlias(Target{ProviderID: "a", Model: "m"}, Target{ProviderID: "b", Model: "m"})
	})

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"smart"}`)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (body %s)", recorder.Code, recorder.Body.String())
	}
	if recorder.Body.String() != `{"attempt":2}` {
		t.Errorf("body = %q, want last primary failure body", recorder.Body.String())
	}
	if a.callCount() != 2 || b.callCount() != 0 {
		t.Fatalf("calls = a:%d b:%d, want a:2 b:0", a.callCount(), b.callCount())
	}
	entries := h.logs.entriesCopy()
	if len(entries) != 2 {
		t.Fatalf("log rows = %d, want 2: %+v", len(entries), entries)
	}
	assertAttemptLog(t, entries[0], 0, "a", "m", "", http.StatusServiceUnavailable, llmdomain.FailureTransient)
	assertAttemptLog(t, entries[1], 1, "a", "m", "", http.StatusServiceUnavailable, llmdomain.FailureTransient)
	bodiesMu.Lock()
	defer bodiesMu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("primary response bodies = %d, want 2", len(bodies))
	}
	for i, body := range bodies {
		if !body.closed {
			t.Errorf("primary response body[%d] was not closed", i)
		}
	}
}

func TestPrecommitStreamFailureWithCooledFallbackWritesPrimaryTerminal(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	store := newFakeCooldownStore()
	err := store.UpsertCooldown(t.Context(), llmdomain.Cooldown{
		Zone: "work", Provider: "b", TokenDigest: "", ModelID: "m",
		Kind: llmdomain.CooldownKindModelUnsupported, Reason: "model_unsupported",
		Until: base.Add(time.Hour), UpdatedAt: base,
	})
	if err != nil {
		t.Fatalf("seed cooldown: %v", err)
	}
	a := newAttemptProvider("a")
	b := newAttemptProvider("b")
	a.respond = func(context.Context, llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return sseUpstream(""), nil
	}
	b.respond = respondOK()
	h := newAttemptsHarness(t, []llmdomain.Provider{a, b}, func(cfg *Config) {
		cfg.Cooldowns = store
		cfg.MaxTransientRetries = -1
		cfg.Aliases = workAlias(Target{ProviderID: "a", Model: "m"}, Target{ProviderID: "b", Model: "m"})
	})

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"smart"}`)
	assertAnthropicError(t, recorder, http.StatusBadGateway, "api_error", "upstream stream empty")
	if a.callCount() != 1 || b.callCount() != 0 {
		t.Fatalf("calls = a:%d b:%d, want a:1 b:0", a.callCount(), b.callCount())
	}
	entry := h.logs.onlyEntry(t)
	assertAttemptLog(t, entry, 0, "a", "m", "", http.StatusOK, llmdomain.FailureTransient)
}

func TestAttemptAbortSlowTTFTFallsBack(t *testing.T) {
	t.Parallel()

	a := newAttemptProvider("a")
	b := newAttemptProvider("b")
	a.respond = func(ctx context.Context, _ llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	b.respond = respondOK()
	h := newAttemptsHarness(t, []llmdomain.Provider{a, b}, func(cfg *Config) {
		cfg.TTFTTimeout = 20 * time.Millisecond
		cfg.MaxTransientRetries = -1
		cfg.Aliases = workAlias(Target{ProviderID: "a", Model: "m"}, Target{ProviderID: "b", Model: "m"})
	})

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"smart"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if a.callCount() != 1 || b.callCount() != 1 {
		t.Fatalf("calls = a:%d b:%d, want a:1 b:1", a.callCount(), b.callCount())
	}
	entries := h.logs.entriesCopy()
	if len(entries) != 2 {
		t.Fatalf("log rows = %d, want 2: %+v", len(entries), entries)
	}
	assertAttemptLog(t, entries[0], 0, "a", "m", "", http.StatusBadGateway, llmdomain.FailureTransient)
	assertAttemptLog(t, entries[1], 1, "b", "m", "a/m", http.StatusOK, "")
}

func TestCredentialDigestScopesCooldown(t *testing.T) {
	t.Parallel()

	a := newPolicyProvider()
	a.setDigest("digest-1")
	a.respond = respondFailure(http.StatusUnauthorized, llmdomain.FailureAuthInvalid, 0, "")
	store := newFakeCooldownStore()
	h := newAttemptsHarness(t, []llmdomain.Provider{a}, func(cfg *Config) {
		cfg.Cooldowns = store
	})

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"a/m"}`)
	assertAnthropicError(t, recorder, http.StatusUnauthorized, "authentication_error", "upstream error")
	if a.callCount() != 1 {
		t.Fatalf("calls = %d, want 1", a.callCount())
	}
	if cd := store.onlyRow(t); cd.TokenDigest != "digest-1" {
		t.Errorf("cooldown digest = %q, want digest-1", cd.TokenDigest)
	}

	a.setDigest("digest-2")
	recorder = postMessages(h.handler, "/z/work/v1/messages", `{"model":"a/m"}`)
	assertAnthropicError(t, recorder, http.StatusUnauthorized, "authentication_error", "upstream error")
	if a.callCount() != 2 {
		t.Fatalf("calls after digest change = %d, want 2", a.callCount())
	}
	rows := store.snapshot()
	if len(rows) != 2 {
		t.Fatalf("cooldown rows = %d, want 2: %+v", len(rows), rows)
	}
	digests := map[string]bool{}
	for _, row := range rows {
		digests[row.TokenDigest] = true
	}
	if !digests["digest-1"] || !digests["digest-2"] {
		t.Errorf("cooldown digests = %v, want digest-1 and digest-2", digests)
	}

	a.setDigest("digest-3")
	a.respond = respondOK()
	recorder = postMessages(h.handler, "/z/work/v1/messages", `{"model":"a/m"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status with new digest = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if a.callCount() != 3 {
		t.Fatalf("calls with new digest = %d, want 3", a.callCount())
	}
	if rows := store.snapshot(); len(rows) != 2 {
		t.Errorf("cooldown rows after success = %d, want 2", len(rows))
	}

	a.setDigest("digest-1")
	a.respond = respondOK()
	recorder = postMessages(h.handler, "/z/work/v1/messages", `{"model":"a/m"}`)
	assertAnthropicError(t, recorder, http.StatusUnauthorized, "authentication_error", "provider credential invalid")
	if a.callCount() != 3 {
		t.Errorf("calls with old cooled digest = %d, want 3 (blocked)", a.callCount())
	}
	if a.digestCallCount() == 0 {
		t.Error("credential digest was never computed")
	}
}

func TestCredentialDigestErrorUsesEmptyDigest(t *testing.T) {
	t.Parallel()

	a := newPolicyProvider()
	a.digestErr = errors.New("digest unavailable")
	a.respond = respondFailure(http.StatusUnauthorized, llmdomain.FailureAuthInvalid, 0, "")
	store := newFakeCooldownStore()
	h := newAttemptsHarness(t, []llmdomain.Provider{a}, func(cfg *Config) {
		cfg.Cooldowns = store
	})

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"a/m"}`)
	assertAnthropicError(t, recorder, http.StatusUnauthorized, "authentication_error", "upstream error")
	if a.callCount() != 1 {
		t.Errorf("provider calls = %d, want 1", a.callCount())
	}
	if cd := store.onlyRow(t); cd.TokenDigest != "" {
		t.Errorf("cooldown digest = %q, want empty on digest error", cd.TokenDigest)
	}
	if entries := h.logs.entriesCopy(); len(entries) != 1 {
		t.Errorf("log rows = %d, want 1", len(entries))
	}
}

func TestCooldownStoreErrorsAreNonFatal(t *testing.T) {
	t.Parallel()

	t.Run("active lookup error fails open", func(t *testing.T) {
		t.Parallel()
		store := newFakeCooldownStore()
		store.setActiveErr(errors.New("db down"))
		a := newAttemptProvider("a")
		a.respond = respondOK()
		h := newAttemptsHarness(t, []llmdomain.Provider{a}, func(cfg *Config) {
			cfg.Cooldowns = store
		})
		recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"a/m"}`)
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
		}
		if a.callCount() != 1 {
			t.Errorf("provider calls = %d, want 1", a.callCount())
		}
	})

	t.Run("upsert error does not fail request", func(t *testing.T) {
		t.Parallel()
		store := newFakeCooldownStore()
		store.setUpsertErr(errors.New("disk full"))
		a := newAttemptProvider("a")
		b := newAttemptProvider("b")
		a.respond = respondFailure(http.StatusTooManyRequests, llmdomain.FailureRateLimit, 0, `{"type":"error"}`)
		b.respond = respondOK()
		h := newAttemptsHarness(t, []llmdomain.Provider{a, b}, func(cfg *Config) {
			cfg.Cooldowns = store
			cfg.Aliases = workAlias(Target{ProviderID: "a", Model: "m"}, Target{ProviderID: "b", Model: "m"})
		})
		recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"smart"}`)
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
		}
		if a.callCount() != 1 || b.callCount() != 1 {
			t.Errorf("calls = a:%d b:%d, want a:1 b:1", a.callCount(), b.callCount())
		}
		if rows := store.snapshot(); len(rows) != 0 {
			t.Errorf("cooldown rows = %d, want 0", len(rows))
		}
	})
}

func TestCallerCanceledLogsClientCanceledNoFallback(t *testing.T) {
	t.Parallel()

	a := newAttemptProvider("a")
	b := newAttemptProvider("b")
	a.respond = func(ctx context.Context, _ llmdomain.AttemptRequest) (*llmdomain.UpstreamResponse, error) {
		return nil, ctx.Err()
	}
	b.respond = respondOK()
	store := newFakeCooldownStore()
	h := newAttemptsHarness(t, []llmdomain.Provider{a, b}, func(cfg *Config) {
		cfg.Cooldowns = store
		cfg.Aliases = workAlias(Target{ProviderID: "a", Model: "m"}, Target{ProviderID: "b", Model: "m"})
	})

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequest(http.MethodPost, "/z/work/v1/messages", strings.NewReader(`{"model":"smart"}`)).WithContext(ctx)
	recorder := httptest.NewRecorder()
	h.handler.ServeHTTP(recorder, req)

	if a.callCount() != 1 || b.callCount() != 0 {
		t.Errorf("calls = a:%d b:%d, want a:1 b:0", a.callCount(), b.callCount())
	}
	if recorder.Body.Len() != 0 {
		t.Errorf("response body = %q, want empty", recorder.Body.String())
	}
	entry := h.logs.onlyEntry(t)
	assertAttemptLog(t, entry, 0, "a", "m", "", statusClientClosed, llmdomain.FailureClientCanceled)
	if !entry.InputUnreported || !entry.OutputUnreported {
		t.Errorf("log unreported flags = input:%v output:%v, want true/true", entry.InputUnreported, entry.OutputUnreported)
	}
	if rows := store.snapshot(); len(rows) != 0 {
		t.Errorf("cooldown rows = %d, want 0", len(rows))
	}
}
