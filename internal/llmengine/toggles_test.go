package llmengine

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

type runtimeStateScope struct {
	scopeType string
	scopeID   string
}

type runtimeStateSet struct {
	scopeType string
	scopeID   string
	enabled   bool
	now       time.Time
}

type fakeRuntimeState struct {
	mu      sync.Mutex
	states  map[runtimeStateScope]bool
	getErr  error
	setErr  error
	listErr error
	sets    []runtimeStateSet
}

func newFakeRuntimeState() *fakeRuntimeState {
	return &fakeRuntimeState{states: make(map[runtimeStateScope]bool)}
}

func (f *fakeRuntimeState) SetRuntimeState(_ context.Context, scopeType, scopeID string, enabled bool, now time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.setErr != nil {
		return f.setErr
	}
	f.sets = append(f.sets, runtimeStateSet{scopeType: scopeType, scopeID: scopeID, enabled: enabled, now: now})
	f.states[runtimeStateScope{scopeType: scopeType, scopeID: scopeID}] = enabled
	return nil
}

func (f *fakeRuntimeState) GetRuntimeState(_ context.Context, scopeType, scopeID string) (bool, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return false, false, f.getErr
	}
	enabled, found := f.states[runtimeStateScope{scopeType: scopeType, scopeID: scopeID}]
	return enabled, found, nil
}

func (f *fakeRuntimeState) ListRuntimeStates(_ context.Context, scopeType string) (map[string]bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := make(map[string]bool)
	for key, enabled := range f.states {
		if key.scopeType == scopeType {
			out[key.scopeID] = enabled
		}
	}
	return out, nil
}

func (f *fakeRuntimeState) set(scopeType, scopeID string, enabled bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.states[runtimeStateScope{scopeType: scopeType, scopeID: scopeID}] = enabled
}

func (f *fakeRuntimeState) setGetErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getErr = err
}

func (f *fakeRuntimeState) setSetErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setErr = err
}

func (f *fakeRuntimeState) setCalls() []runtimeStateSet {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]runtimeStateSet(nil), f.sets...)
}

func (f *fakeRuntimeState) state(scopeType, scopeID string) (bool, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	enabled, found := f.states[runtimeStateScope{scopeType: scopeType, scopeID: scopeID}]
	return enabled, found
}

func TestDisabledProviderOmittedFromModelsAndExplicit404(t *testing.T) {
	t.Parallel()

	store := newFakeRuntimeState()
	store.set(llmdomain.RuntimeScopeProvider, "hf", false)
	h := newHarness(t, func(cfg *Config) {
		cfg.RuntimeState = store
	})
	h.provider.models = []llmdomain.ModelInfo{{ID: "Smart", DisplayName: "Smart Tier"}}

	models := doRequest(h.handler, http.MethodGet, "/z/work/v1/models", "", nil)
	if models.Code != http.StatusOK {
		t.Fatalf("models status = %d, want 200 (body %s)", models.Code, models.Body.String())
	}
	if models.Body.String() != `{"data":[],"has_more":false}` {
		t.Errorf("models body = %q, want empty data", models.Body.String())
	}
	if h.provider.listCallCount() != 0 {
		t.Errorf("ListModels calls = %d, want 0", h.provider.listCallCount())
	}
	if h.cache.replaceCount() != 0 {
		t.Errorf("ReplaceModelCache calls = %d, want 0", h.cache.replaceCount())
	}

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"hf/Smart"}`)
	assertAnthropicError(t, recorder, http.StatusNotFound, "not_found_error", "model not available")
	if h.provider.callCount() != 0 {
		t.Errorf("provider calls = %d, want 0", h.provider.callCount())
	}
	if entries := h.logs.entriesCopy(); len(entries) != 0 {
		t.Errorf("log entries = %d, want 0", len(entries))
	}

	count := postMessages(h.handler, "/z/work/v1/messages/count_tokens", `{"model":"hf/Smart"}`)
	assertAnthropicError(t, count, http.StatusNotFound, "not_found_error", "model not available")
}

func TestDisabledModelOmittedAnd404(t *testing.T) {
	t.Parallel()

	store := newFakeRuntimeState()
	store.set(llmdomain.RuntimeScopeModel, "hf/Smart", false)
	h := newHarness(t, func(cfg *Config) {
		cfg.RuntimeState = store
		cfg.Aliases = map[llmdomain.Zone]map[string]Alias{
			"work": {"smart": {Target: Target{ProviderID: "hf", Model: "Smart"}}},
		}
	})
	h.provider.models = []llmdomain.ModelInfo{
		{ID: "Smart", DisplayName: "Smart Tier"},
		{ID: "Fast", DisplayName: "Fast Tier"},
	}

	models := doRequest(h.handler, http.MethodGet, "/z/work/v1/models", "", nil)
	if models.Code != http.StatusOK {
		t.Fatalf("models status = %d, want 200 (body %s)", models.Code, models.Body.String())
	}
	wantModels := []modelRow{{Type: "model", ID: "hf/Fast", DisplayName: "Fast Tier"}}
	if data := decodeModelsResponse(t, models).Data; !slices.Equal(data, wantModels) {
		t.Errorf("models data = %+v, want %+v", data, wantModels)
	}

	disabled := postMessages(h.handler, "/z/work/v1/messages", `{"model":"hf/Smart"}`)
	assertAnthropicError(t, disabled, http.StatusNotFound, "not_found_error", "model not available")

	disabledAlias := postMessages(h.handler, "/z/work/v1/messages", `{"model":"smart"}`)
	assertAnthropicError(t, disabledAlias, http.StatusNotFound, "not_found_error", "model not available")
	if h.provider.callCount() != 0 {
		t.Errorf("provider calls = %d, want 0", h.provider.callCount())
	}
	if entries := h.logs.entriesCopy(); len(entries) != 0 {
		t.Errorf("log entries = %d, want 0", len(entries))
	}

	enabled := postMessages(h.handler, "/z/work/v1/messages", `{"model":"hf/Fast"}`)
	if enabled.Code != http.StatusOK {
		t.Fatalf("enabled model status = %d, want 200 (body %s)", enabled.Code, enabled.Body.String())
	}
	if call := h.provider.lastCall(t); call.Model != "Fast" {
		t.Errorf("attempt model = %q, want Fast", call.Model)
	}
}

func TestAliasSkipsDisabledProviderToFallback(t *testing.T) {
	t.Parallel()

	store := newFakeRuntimeState()
	store.set(llmdomain.RuntimeScopeProvider, "hf", false)
	backup := newFakeProvider()
	backup.id = "backup"
	backup.models = []llmdomain.ModelInfo{{ID: "Fast", DisplayName: "Fast"}}
	h := newHarness(t, func(cfg *Config) {
		cfg.RuntimeState = store
		cfg.Providers = append(cfg.Providers, backup)
		cfg.Aliases = map[llmdomain.Zone]map[string]Alias{
			"work": {"smart": {
				Target:    Target{ProviderID: "hf", Model: "Smart"},
				Fallbacks: []Target{{ProviderID: "backup", Model: "Fast"}},
			}},
		}
	})

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"smart","max_tokens":5}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if recorder.Body.String() != sampleSSEStream {
		t.Errorf("body = %q, want sample SSE stream", recorder.Body.String())
	}
	if h.provider.callCount() != 0 {
		t.Errorf("disabled provider calls = %d, want 0", h.provider.callCount())
	}
	if backup.callCount() != 1 {
		t.Fatalf("fallback provider calls = %d, want 1", backup.callCount())
	}
	if call := backup.lastCall(t); call.ProviderID != "backup" || call.Model != "Fast" || call.Zone != "work" {
		t.Errorf("attempt target = %s/%s zone %q, want backup/Fast work", call.ProviderID, call.Model, call.Zone)
	}
	entry := h.logs.onlyEntry(t)
	if entry.Provider != "backup" || entry.Model != "Fast" || entry.Zone != "work" || entry.StatusCode != http.StatusOK {
		t.Errorf("log row = provider:%q model:%q zone:%q status:%d, want backup Fast work 200",
			entry.Provider, entry.Model, entry.Zone, entry.StatusCode)
	}

	models := doRequest(h.handler, http.MethodGet, "/z/work/v1/models", "", nil)
	if models.Code != http.StatusOK {
		t.Fatalf("models status = %d, want 200 (body %s)", models.Code, models.Body.String())
	}
	if !slices.ContainsFunc(decodeModelsResponse(t, models).Data, func(row modelRow) bool { return row.ID == "smart" }) {
		t.Errorf("models data = %+v, want alias smart row", decodeModelsResponse(t, models).Data)
	}
	if h.provider.listCallCount() != 0 {
		t.Errorf("disabled provider ListModels calls = %d, want 0", h.provider.listCallCount())
	}
}

func TestDisabledAliasAllTargetsReturns404(t *testing.T) {
	t.Parallel()

	store := newFakeRuntimeState()
	store.set(llmdomain.RuntimeScopeModel, "hf/Smart", false)
	store.set(llmdomain.RuntimeScopeModel, "hf/Fast", false)
	h := newHarness(t, func(cfg *Config) {
		cfg.RuntimeState = store
		cfg.Aliases = map[llmdomain.Zone]map[string]Alias{
			"work": {"smart": {
				Target:    Target{ProviderID: "hf", Model: "Smart"},
				Fallbacks: []Target{{ProviderID: "hf", Model: "Fast"}},
			}},
		}
	})
	h.provider.models = []llmdomain.ModelInfo{{ID: "Smart"}, {ID: "Fast"}, {ID: "Other"}}

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"smart"}`)
	assertAnthropicError(t, recorder, http.StatusNotFound, "not_found_error", "model not available")
	if h.provider.callCount() != 0 {
		t.Errorf("provider calls = %d, want 0", h.provider.callCount())
	}
	if entries := h.logs.entriesCopy(); len(entries) != 0 {
		t.Errorf("log entries = %d, want 0", len(entries))
	}

	models := doRequest(h.handler, http.MethodGet, "/z/work/v1/models", "", nil)
	if models.Code != http.StatusOK {
		t.Fatalf("models status = %d, want 200 (body %s)", models.Code, models.Body.String())
	}
	var ids []string
	for _, row := range decodeModelsResponse(t, models).Data {
		ids = append(ids, row.ID)
	}
	if !slices.Equal(ids, []string{"hf/Other"}) {
		t.Errorf("model IDs = %v, want [hf/Other]", ids)
	}
}

func TestReenableRestoresRouting(t *testing.T) {
	t.Parallel()

	store := newFakeRuntimeState()
	store.set(llmdomain.RuntimeScopeProvider, "hf", false)
	h := newHarness(t, func(cfg *Config) {
		cfg.RuntimeState = store
	})
	h.provider.models = []llmdomain.ModelInfo{{ID: "Smart", DisplayName: "Smart Tier"}}

	blocked := postMessages(h.handler, "/z/work/v1/messages", `{"model":"hf/Smart"}`)
	assertAnthropicError(t, blocked, http.StatusNotFound, "not_found_error", "model not available")

	summary, err := h.engine.ToggleProvider(t.Context(), "hf", true)
	if err != nil {
		t.Fatalf("ToggleProvider() error = %v", err)
	}
	if summary.ID != "hf" || !summary.Enabled {
		t.Errorf("ToggleProvider() = %+v, want hf enabled", summary)
	}

	restored := postMessages(h.handler, "/z/work/v1/messages", `{"model":"hf/Smart"}`)
	if restored.Code != http.StatusOK {
		t.Fatalf("restored status = %d, want 200 (body %s)", restored.Code, restored.Body.String())
	}
	if h.provider.callCount() != 1 {
		t.Errorf("provider calls = %d, want 1", h.provider.callCount())
	}

	models := doRequest(h.handler, http.MethodGet, "/z/work/v1/models", "", nil)
	if models.Code != http.StatusOK {
		t.Fatalf("models status = %d, want 200 (body %s)", models.Code, models.Body.String())
	}
	wantModels := []modelRow{{Type: "model", ID: "hf/Smart", DisplayName: "Smart Tier"}}
	if data := decodeModelsResponse(t, models).Data; !slices.Equal(data, wantModels) {
		t.Errorf("models data = %+v, want %+v", data, wantModels)
	}

	if _, err := h.engine.ToggleModel(t.Context(), "hf", "Smart", false); err != nil {
		t.Fatalf("ToggleModel(disable) error = %v", err)
	}
	disabled := postMessages(h.handler, "/z/work/v1/messages", `{"model":"hf/Smart"}`)
	assertAnthropicError(t, disabled, http.StatusNotFound, "not_found_error", "model not available")

	if _, err := h.engine.ToggleModel(t.Context(), "hf", "Smart", true); err != nil {
		t.Fatalf("ToggleModel(enable) error = %v", err)
	}
	reenabled := postMessages(h.handler, "/z/work/v1/messages", `{"model":"hf/Smart"}`)
	if reenabled.Code != http.StatusOK {
		t.Fatalf("reenabled model status = %d, want 200 (body %s)", reenabled.Code, reenabled.Body.String())
	}
	if h.provider.callCount() != 2 {
		t.Errorf("provider calls = %d, want 2", h.provider.callCount())
	}
}

type warnCaptureHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *warnCaptureHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *warnCaptureHandler) Handle(_ context.Context, record slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, record.Clone())
	return nil
}

func (h *warnCaptureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h *warnCaptureHandler) WithGroup(string) slog.Handler { return h }

func (h *warnCaptureHandler) warningsWithMessage(substr string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	count := 0
	for _, record := range h.records {
		if record.Level >= slog.LevelWarn && strings.Contains(record.Message, substr) {
			count++
		}
	}
	return count
}

func TestRuntimeStateStoreErrorFailsOpenWithWarning(t *testing.T) {
	capture := &warnCaptureHandler{}
	previous := slog.Default()
	slog.SetDefault(slog.New(capture))
	t.Cleanup(func() { slog.SetDefault(previous) })

	store := newFakeRuntimeState()
	store.setGetErr(errors.New("store down"))
	h := newHarness(t, func(cfg *Config) {
		cfg.RuntimeState = store
	})
	h.provider.models = []llmdomain.ModelInfo{{ID: "Smart"}}

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"hf/Smart"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if h.provider.callCount() != 1 {
		t.Errorf("provider calls = %d, want 1", h.provider.callCount())
	}

	models := doRequest(h.handler, http.MethodGet, "/z/work/v1/models", "", nil)
	if models.Code != http.StatusOK {
		t.Fatalf("models status = %d, want 200 (body %s)", models.Code, models.Body.String())
	}
	wantModels := []modelRow{{Type: "model", ID: "hf/Smart", DisplayName: "Smart"}}
	if data := decodeModelsResponse(t, models).Data; !slices.Equal(data, wantModels) {
		t.Errorf("models data = %+v, want %+v", data, wantModels)
	}

	providers, err := h.engine.ListProviders(t.Context())
	if err != nil {
		t.Fatalf("ListProviders() error = %v", err)
	}
	if len(providers) != 1 || !providers[0].Enabled {
		t.Errorf("ListProviders() = %+v, want single enabled provider", providers)
	}

	if got := capture.warningsWithMessage("runtime state lookup failed"); got == 0 {
		t.Errorf("runtime state warnings = %d, want at least 1", got)
	}
}
