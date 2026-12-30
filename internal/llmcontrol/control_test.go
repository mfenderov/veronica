package llmcontrol

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

const (
	testToken    = "control-test-token"
	bearerHeader = "Bearer " + testToken
)

type fakeRead struct {
	mu           sync.Mutex
	status       llmdomain.StatusSnapshot
	providers    []llmdomain.ProviderSummary
	models       []llmdomain.ModelSummary
	zones        []llmdomain.ZoneSummary
	requests     []llmdomain.RequestLog
	doctor       llmdomain.DoctorReport
	err          error
	calls        int
	requestCalls int
	lastLimit    int
}

func (f *fakeRead) Status(context.Context) (llmdomain.StatusSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return llmdomain.StatusSnapshot{}, f.err
	}
	return f.status, nil
}

func (f *fakeRead) ListProviders(context.Context) ([]llmdomain.ProviderSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return f.providers, nil
}

func (f *fakeRead) ListModels(context.Context) ([]llmdomain.ModelSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return f.models, nil
}

func (f *fakeRead) ListZones(context.Context) ([]llmdomain.ZoneSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return f.zones, nil
}

func (f *fakeRead) RecentRequests(_ context.Context, limit int) ([]llmdomain.RequestLog, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.requestCalls++
	f.lastLimit = limit
	if f.err != nil {
		return nil, f.err
	}
	return f.requests, nil
}

func (f *fakeRead) Doctor(context.Context) (llmdomain.DoctorReport, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return llmdomain.DoctorReport{}, f.err
	}
	return f.doctor, nil
}

func (f *fakeRead) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeRead) requestCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requestCalls
}

func (f *fakeRead) lastLimitValue() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastLimit
}

type providerToggleCall struct {
	providerID string
	enabled    bool
}

type modelToggleCall struct {
	providerID string
	modelID    string
	enabled    bool
}

type updateMetadataCall struct {
	providerID string
	update     llmdomain.ProviderMetadataUpdate
}

type fakeControl struct {
	mu                sync.Mutex
	providerSummary   llmdomain.ProviderSummary
	modelSummary      llmdomain.ModelSummary
	providerMetadata  llmdomain.ProviderMetadata
	cleared           int
	toggleProviderErr error
	toggleModelErr    error
	updateMetadataErr error
	clearErr          error
	calls             int
	providerCalls     []providerToggleCall
	modelCalls        []modelToggleCall
	metadataCalls     []updateMetadataCall
	clearCalls        []llmdomain.ClearCooldownRequest
}

func (f *fakeControl) ToggleProvider(_ context.Context, providerID string, enabled bool) (llmdomain.ProviderSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.providerCalls = append(f.providerCalls, providerToggleCall{providerID: providerID, enabled: enabled})
	if f.toggleProviderErr != nil {
		return llmdomain.ProviderSummary{}, f.toggleProviderErr
	}
	return f.providerSummary, nil
}

func (f *fakeControl) ToggleModel(_ context.Context, providerID, modelID string, enabled bool) (llmdomain.ModelSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.modelCalls = append(f.modelCalls, modelToggleCall{providerID: providerID, modelID: modelID, enabled: enabled})
	if f.toggleModelErr != nil {
		return llmdomain.ModelSummary{}, f.toggleModelErr
	}
	return f.modelSummary, nil
}

func (f *fakeControl) UpdateProviderMetadata(_ context.Context, providerID string, update llmdomain.ProviderMetadataUpdate) (llmdomain.ProviderMetadata, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.metadataCalls = append(f.metadataCalls, updateMetadataCall{providerID: providerID, update: update})
	if f.updateMetadataErr != nil {
		return llmdomain.ProviderMetadata{}, f.updateMetadataErr
	}
	return f.providerMetadata, nil
}

func (f *fakeControl) ClearCooldown(_ context.Context, req llmdomain.ClearCooldownRequest) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.clearCalls = append(f.clearCalls, req)
	if f.clearErr != nil {
		return 0, f.clearErr
	}
	return f.cleared, nil
}

func (f *fakeControl) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeControl) providerCallsCopy() []providerToggleCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]providerToggleCall(nil), f.providerCalls...)
}

func (f *fakeControl) modelCallsCopy() []modelToggleCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]modelToggleCall(nil), f.modelCalls...)
}

func (f *fakeControl) clearCallsCopy() []llmdomain.ClearCooldownRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]llmdomain.ClearCooldownRequest(nil), f.clearCalls...)
}

func (f *fakeControl) metadataCallsCopy() []updateMetadataCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]updateMetadataCall(nil), f.metadataCalls...)
}

type pollLoginCall struct {
	providerID string
	deviceCode string
}

type fakeAuth struct {
	mu         sync.Mutex
	start      llmdomain.CopilotLoginStart
	poll       llmdomain.CopilotLoginPoll
	startErr   error
	pollErr    error
	calls      int
	startCalls []string
	pollCalls  []pollLoginCall
}

func (f *fakeAuth) StartCopilotLogin(_ context.Context, providerID string) (llmdomain.CopilotLoginStart, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.startCalls = append(f.startCalls, providerID)
	if f.startErr != nil {
		return llmdomain.CopilotLoginStart{}, f.startErr
	}
	return f.start, nil
}

func (f *fakeAuth) PollCopilotLogin(_ context.Context, providerID, deviceCode string) (llmdomain.CopilotLoginPoll, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.pollCalls = append(f.pollCalls, pollLoginCall{providerID: providerID, deviceCode: deviceCode})
	if f.pollErr != nil {
		return llmdomain.CopilotLoginPoll{}, f.pollErr
	}
	return f.poll, nil
}

func (f *fakeAuth) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeAuth) startCallsCopy() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.startCalls...)
}

func (f *fakeAuth) pollCallsCopy() []pollLoginCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]pollLoginCall(nil), f.pollCalls...)
}

type fakeEventStream struct {
	mu       sync.Mutex
	ch       chan llmdomain.RequestEvent
	err      error
	calls    int
	contexts []context.Context
}

func (f *fakeEventStream) SubscribeEvents(ctx context.Context) (<-chan llmdomain.RequestEvent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.contexts = append(f.contexts, ctx)
	if f.err != nil {
		return nil, f.err
	}
	if f.ch != nil {
		return f.ch, nil
	}
	closed := make(chan llmdomain.RequestEvent)
	close(closed)
	return closed, nil
}

func (f *fakeEventStream) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeEventStream) subscribedContext() context.Context {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.contexts) == 0 {
		return nil
	}
	return f.contexts[len(f.contexts)-1]
}

func (f *fakeEventStream) setErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

type testFixture struct {
	read    *fakeRead
	control *fakeControl
	auth    *fakeAuth
	events  *fakeEventStream
	handler http.Handler
}

func newFixture(t *testing.T, opts ...func(*Config)) *testFixture {
	t.Helper()
	f := &testFixture{
		read:    &fakeRead{},
		control: &fakeControl{},
		auth:    &fakeAuth{},
		events:  &fakeEventStream{},
	}
	cfg := Config{
		Read:    f.read,
		Control: f.control,
		Auth:    f.auth,
		Events:  f.events,
		Token:   testToken,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	handler, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	f.handler = handler
	return f
}

func (f *testFixture) totalCalls() int {
	return f.read.callCount() + f.control.callCount() + f.auth.callCount() + f.events.callCount()
}

func serve(t *testing.T, handler http.Handler, method, target, body, authorization string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func assertCommonJSON(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int) {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d (body %q)", rec.Code, wantStatus, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
}

func assertJSONError(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantMessage string) {
	t.Helper()
	assertCommonJSON(t, rec, wantStatus)
	encoded, err := json.Marshal(struct {
		Error string `json:"error"`
	}{Error: wantMessage})
	if err != nil {
		t.Fatalf("json.Marshal(error) error = %v", err)
	}
	if got := rec.Body.String(); got != string(encoded) {
		t.Errorf("body = %q, want %q", got, string(encoded))
	}
}

func assertJSONBody(t *testing.T, rec *httptest.ResponseRecorder, wantBody string) {
	t.Helper()
	assertCommonJSON(t, rec, http.StatusOK)
	if got := rec.Body.String(); got != wantBody {
		t.Errorf("body = %q, want %q", got, wantBody)
	}
}

type routeCase struct {
	name            string
	method          string
	path            string
	body            string
	allow           string
	wantValidStatus int
}

func allRoutes() []routeCase {
	return []routeCase{
		{name: "status", method: http.MethodGet, path: "/control/v1/status", allow: http.MethodGet, wantValidStatus: http.StatusOK},
		{name: "providers", method: http.MethodGet, path: "/control/v1/providers", allow: http.MethodGet, wantValidStatus: http.StatusOK},
		{name: "models", method: http.MethodGet, path: "/control/v1/models", allow: http.MethodGet, wantValidStatus: http.StatusOK},
		{name: "zones", method: http.MethodGet, path: "/control/v1/zones", allow: http.MethodGet, wantValidStatus: http.StatusOK},
		{name: "requests", method: http.MethodGet, path: "/control/v1/requests", allow: http.MethodGet, wantValidStatus: http.StatusOK},
		{name: "doctor", method: http.MethodGet, path: "/control/v1/doctor", allow: http.MethodGet, wantValidStatus: http.StatusOK},
		{name: "events", method: http.MethodGet, path: "/control/v1/events", allow: http.MethodGet, wantValidStatus: http.StatusOK},
		{name: "toggle provider", method: http.MethodPost, path: "/control/v1/providers/hf/toggle", body: `{"enabled":false}`, allow: http.MethodPost, wantValidStatus: http.StatusOK},
		{name: "update provider metadata", method: http.MethodPost, path: "/control/v1/providers/hf/metadata", body: `{"display_name":"HF"}`, allow: http.MethodPost, wantValidStatus: http.StatusOK},
		{name: "toggle model", method: http.MethodPost, path: "/control/v1/models/toggle", body: `{"provider":"hf","model":"Smart","enabled":true}`, allow: http.MethodPost, wantValidStatus: http.StatusOK},
		{name: "clear cooldowns", method: http.MethodPost, path: "/control/v1/cooldowns/clear", body: `{"zone":"work","provider":"hf"}`, allow: http.MethodPost, wantValidStatus: http.StatusOK},
		{name: "login start", method: http.MethodPost, path: "/control/v1/login/copilot/start", body: `{"provider":"copilot"}`, allow: http.MethodPost, wantValidStatus: http.StatusOK},
		{name: "login poll", method: http.MethodPost, path: "/control/v1/login/copilot/poll", body: `{"provider":"copilot","device_code":"dev"}`, allow: http.MethodPost, wantValidStatus: http.StatusOK},
		{name: "unknown path", method: http.MethodGet, path: "/control/v1/unknown", wantValidStatus: http.StatusNotFound},
	}
}

func TestControlAuthRequiredForAllRoutes(t *testing.T) {
	t.Parallel()

	t.Run("New rejects invalid config", func(t *testing.T) {
		t.Parallel()
		valid := func() Config {
			return Config{
				Read:    &fakeRead{},
				Control: &fakeControl{},
				Events:  &fakeEventStream{},
				Token:   testToken,
			}
		}
		cases := []struct {
			name   string
			mutate func(*Config)
		}{
			{name: "empty token", mutate: func(c *Config) { c.Token = "" }},
			{name: "nil read", mutate: func(c *Config) { c.Read = nil }},
			{name: "nil control", mutate: func(c *Config) { c.Control = nil }},
			{name: "nil events", mutate: func(c *Config) { c.Events = nil }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cfg := valid()
				tc.mutate(&cfg)
				handler, err := New(cfg)
				if err == nil {
					t.Fatal("New() error = nil, want error")
				}
				if handler != nil {
					t.Errorf("New() handler = %v, want nil", handler)
				}
			})
		}
		handler, err := New(valid())
		if err != nil || handler == nil {
			t.Fatalf("New(valid) = (%v, %v), want non-nil handler and nil error", handler, err)
		}
	})

	authCases := []struct {
		name          string
		authorization string
	}{
		{name: "no header", authorization: ""},
		{name: "token without scheme", authorization: testToken},
		{name: "wrong scheme", authorization: "Basic " + testToken},
		{name: "scheme only", authorization: "Bearer"},
		{name: "empty token", authorization: "Bearer "},
		{name: "double space", authorization: "Bearer  " + testToken},
		{name: "leading space", authorization: " Bearer " + testToken},
		{name: "extra field", authorization: bearerHeader + " extra"},
		{name: "wrong token", authorization: "Bearer wrong-token"},
	}

	for _, route := range allRoutes() {
		t.Run("route/"+route.name, func(t *testing.T) {
			for _, ac := range authCases {
				t.Run(ac.name, func(t *testing.T) {
					f := newFixture(t)
					rec := serve(t, f.handler, route.method, route.path, route.body, ac.authorization)
					assertJSONError(t, rec, http.StatusUnauthorized, "unauthorized")
					if calls := f.totalCalls(); calls != 0 {
						t.Errorf("service calls = %d, want 0", calls)
					}
				})
			}

			t.Run("valid token", func(t *testing.T) {
				f := newFixture(t)
				rec := serve(t, f.handler, route.method, route.path, route.body, bearerHeader)
				if rec.Code != route.wantValidStatus {
					t.Fatalf("status = %d, want %d (body %q)", rec.Code, route.wantValidStatus, rec.Body.String())
				}
				if route.wantValidStatus == http.StatusNotFound {
					assertJSONError(t, rec, http.StatusNotFound, "not found")
					if calls := f.totalCalls(); calls != 0 {
						t.Errorf("service calls = %d, want 0", calls)
					}
					return
				}
				if route.name == "events" {
					if got := rec.Header().Get("Content-Type"); got != "text/event-stream" {
						t.Errorf("Content-Type = %q, want text/event-stream", got)
					}
					if got := f.events.callCount(); got != 1 {
						t.Errorf("SubscribeEvents calls = %d, want 1", got)
					}
					return
				}
				if got := rec.Header().Get("Content-Type"); got != "application/json" {
					t.Errorf("Content-Type = %q, want application/json", got)
				}
				if calls := f.totalCalls(); calls == 0 {
					t.Error("valid request made 0 service calls")
				}
			})
		})
	}

	t.Run("bearer scheme is case-insensitive", func(t *testing.T) {
		for _, scheme := range []string{"bearer", "BEARER", "BeArEr"} {
			f := newFixture(t)
			rec := serve(t, f.handler, http.MethodGet, "/control/v1/status", "", scheme+" "+testToken)
			assertCommonJSON(t, rec, http.StatusOK)
		}
	})
}

func richRead() *fakeRead {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	cost := 0.0125
	zone := llmdomain.ZoneSummary{Name: "work", Default: true, Providers: []string{"hf"}, Aliases: []string{"smart"}}
	provider := llmdomain.ProviderSummary{ID: "hf", Dialect: "anthropic", Zone: "work", Enabled: true}
	return &fakeRead{
		status: llmdomain.StatusSnapshot{
			Version:          "1.2.3",
			LLM:              "ok",
			KeyStore:         "unlocked",
			DB:               "ok",
			LogWriteFailures: 2,
			Zones:            []llmdomain.ZoneSummary{zone},
			Providers:        1,
			Models:           3,
			ActiveCooldowns:  4,
			ActiveZoneTokens: 5,
		},
		providers: []llmdomain.ProviderSummary{provider},
		models: []llmdomain.ModelSummary{{
			Provider:    "hf",
			ModelID:     "Smart",
			DisplayName: "Smart Tier",
			Zone:        "work",
			Enabled:     true,
		}},
		zones: []llmdomain.ZoneSummary{zone},
		requests: []llmdomain.RequestLog{{
			ID:                7,
			RequestID:         "req-1",
			AttemptIndex:      0,
			FallbackFrom:      "other",
			UpstreamRequestID: "up-1",
			Timestamp:         t0,
			Zone:              "work",
			Provider:          "hf",
			Model:             "Smart",
			StatusCode:        http.StatusOK,
			FailureClass:      llmdomain.FailureTransient,
			TTFTMs:            12,
			DurationMs:        34,
			InputTokens:       5,
			CachedInputTokens: 1,
			CacheWriteTokens:  2,
			OutputTokens:      3,
			ReasoningTokens:   4,
			InputUnreported:   false,
			OutputUnreported:  true,
			CostUSD:           &cost,
		}},
		doctor: llmdomain.DoctorReport{
			Version:          "1.2.3",
			ConfigPath:       "/etc/veronica/llm.yaml",
			LLM:              "ok",
			KeyStore:         "unlocked",
			DB:               "ok",
			LogWriteFailures: 1,
			Zones:            []llmdomain.ZoneSummary{zone},
			Providers:        []llmdomain.ProviderSummary{provider},
			ActiveCooldowns: []llmdomain.Cooldown{{
				Zone:        "work",
				Provider:    "hf",
				TokenDigest: "digest-1",
				ModelID:     "Smart",
				Kind:        llmdomain.CooldownKindRateLimit,
				Reason:      "429",
				Until:       t0.Add(time.Minute),
				UpdatedAt:   t0,
			}},
			Checks: []llmdomain.DoctorCheck{
				{Name: "config", Status: "ok"},
				{Name: "db", Status: "error", Detail: "error"},
			},
			Healthy: false,
		},
	}
}

const (
	statusJSON    = `{"version":"1.2.3","llm":"ok","keystore":"unlocked","db":"ok","log_write_failures":2,"zones":[{"name":"work","default":true,"providers":["hf"],"aliases":["smart"]}],"providers":1,"models":3,"active_cooldowns":4,"active_zone_tokens":5}`
	providersJSON = `[{"id":"hf","dialect":"anthropic","zone":"work","enabled":true}]`
	modelsJSON    = `[{"provider":"hf","model_id":"Smart","display_name":"Smart Tier","zone":"work","enabled":true}]`
	zonesJSON     = `[{"name":"work","default":true,"providers":["hf"],"aliases":["smart"]}]`
	requestsJSON  = `[{"id":7,"request_id":"req-1","attempt_index":0,"fallback_from":"other","upstream_request_id":"up-1","ts":"2026-12-24T10:00:00Z","zone":"work","provider":"hf","model":"Smart","status_code":200,"failure_class":"transient","ttft_ms":12,"duration_ms":34,"input_tokens":5,"cached_input_tokens":1,"cache_write_tokens":2,"output_tokens":3,"reasoning_tokens":4,"input_unreported":false,"output_unreported":true,"cost_usd":0.0125}]`
	doctorJSON    = `{"version":"1.2.3","config_path":"/etc/veronica/llm.yaml","llm":"ok","keystore":"unlocked","db":"ok","log_write_failures":1,"zones":[{"name":"work","default":true,"providers":["hf"],"aliases":["smart"]}],"providers":[{"id":"hf","dialect":"anthropic","zone":"work","enabled":true}],"active_cooldowns":[{"zone":"work","provider":"hf","token_digest":"digest-1","model_id":"Smart","kind":"rate_limit","reason":"429","until":"2026-12-24T10:01:00Z","updated_at":"2026-12-24T10:00:00Z"}],"checks":[{"name":"config","status":"ok"},{"name":"db","status":"error","detail":"error"}],"healthy":false}`
)

func TestReadEndpoints(t *testing.T) {
	t.Parallel()

	t.Run("status providers models zones doctor requests", func(t *testing.T) {
		cases := []struct {
			name     string
			path     string
			wantBody string
		}{
			{name: "status", path: "/control/v1/status", wantBody: statusJSON},
			{name: "providers", path: "/control/v1/providers", wantBody: providersJSON},
			{name: "models", path: "/control/v1/models", wantBody: modelsJSON},
			{name: "zones", path: "/control/v1/zones", wantBody: zonesJSON},
			{name: "doctor", path: "/control/v1/doctor", wantBody: doctorJSON},
			{name: "requests", path: "/control/v1/requests?limit=7", wantBody: requestsJSON},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				read := richRead()
				f := newFixture(t, func(c *Config) { c.Read = read })
				rec := serve(t, f.handler, http.MethodGet, tc.path, "", bearerHeader)
				assertJSONBody(t, rec, tc.wantBody)
			})
		}
	})

	t.Run("requests limit defaults and explicit", func(t *testing.T) {
		read := richRead()
		f := newFixture(t, func(c *Config) { c.Read = read })

		rec := serve(t, f.handler, http.MethodGet, "/control/v1/requests", "", bearerHeader)
		assertJSONBody(t, rec, requestsJSON)
		if got := read.lastLimitValue(); got != 50 {
			t.Errorf("default limit = %d, want 50", got)
		}

		rec = serve(t, f.handler, http.MethodGet, "/control/v1/requests?limit=", "", bearerHeader)
		assertJSONBody(t, rec, requestsJSON)
		if got := read.lastLimitValue(); got != 50 {
			t.Errorf("empty limit = %d, want 50", got)
		}

		rec = serve(t, f.handler, http.MethodGet, "/control/v1/requests?limit=7", "", bearerHeader)
		assertJSONBody(t, rec, requestsJSON)
		if got := read.lastLimitValue(); got != 7 {
			t.Errorf("limit = %d, want 7", got)
		}

		rec = serve(t, f.handler, http.MethodGet, "/control/v1/requests?limit=500", "", bearerHeader)
		assertJSONBody(t, rec, requestsJSON)
		if got := read.lastLimitValue(); got != 500 {
			t.Errorf("max limit = %d, want 500", got)
		}
	})

	t.Run("requests rejects invalid limit", func(t *testing.T) {
		for _, raw := range []string{"abc", "0", "-1", "501", "9999", "1.5"} {
			t.Run(raw, func(t *testing.T) {
				read := richRead()
				f := newFixture(t, func(c *Config) { c.Read = read })
				rec := serve(t, f.handler, http.MethodGet, "/control/v1/requests?limit="+raw, "", bearerHeader)
				assertJSONError(t, rec, http.StatusBadRequest, "limit must be between 1 and 500")
				if got := read.requestCallCount(); got != 0 {
					t.Errorf("RecentRequests calls = %d, want 0", got)
				}
			})
		}
	})

	t.Run("nil slices marshal as empty arrays", func(t *testing.T) {
		f := newFixture(t)
		for _, tc := range []struct {
			path string
			want string
		}{
			{path: "/control/v1/providers", want: "[]"},
			{path: "/control/v1/models", want: "[]"},
			{path: "/control/v1/zones", want: "[]"},
			{path: "/control/v1/requests", want: "[]"},
			{path: "/control/v1/status", want: `{"version":"","llm":"","keystore":"","db":"","log_write_failures":0,"zones":[],"providers":0,"models":0,"active_cooldowns":0,"active_zone_tokens":0}`},
			{path: "/control/v1/doctor", want: `{"version":"","llm":"","keystore":"","db":"","log_write_failures":0,"zones":[],"providers":[],"active_cooldowns":[],"checks":[],"healthy":false}`},
		} {
			rec := serve(t, f.handler, http.MethodGet, tc.path, "", bearerHeader)
			assertJSONBody(t, rec, tc.want)
		}
	})

	t.Run("service errors use fixed message", func(t *testing.T) {
		read := richRead()
		read.err = errors.New("store secret failure detail")
		f := newFixture(t, func(c *Config) { c.Read = read })
		rec := serve(t, f.handler, http.MethodGet, "/control/v1/status", "", bearerHeader)
		assertJSONError(t, rec, http.StatusInternalServerError, "internal error")
		if strings.Contains(rec.Body.String(), "secret") {
			t.Errorf("error body leaked internal error: %q", rec.Body.String())
		}
	})
}

func TestToggleProviderAndModel(t *testing.T) {
	t.Parallel()

	t.Run("toggle provider success", func(t *testing.T) {
		f := newFixture(t)
		f.control.providerSummary = llmdomain.ProviderSummary{ID: "hf-eu", Dialect: "anthropic", Zone: "work", Enabled: false}
		rec := serve(t, f.handler, http.MethodPost, "/control/v1/providers/hf-eu/toggle", `{"enabled":false}`, bearerHeader)
		assertJSONBody(t, rec, `{"id":"hf-eu","dialect":"anthropic","zone":"work","enabled":false}`)
		calls := f.control.providerCallsCopy()
		if len(calls) != 1 || calls[0].providerID != "hf-eu" || calls[0].enabled {
			t.Errorf("ToggleProvider calls = %+v, want [{hf-eu false}]", calls)
		}
	})

	t.Run("toggle model success", func(t *testing.T) {
		f := newFixture(t)
		f.control.modelSummary = llmdomain.ModelSummary{Provider: "hf", ModelID: "Smart", DisplayName: "Smart Tier", Zone: "work", Enabled: true}
		rec := serve(t, f.handler, http.MethodPost, "/control/v1/models/toggle", `{"provider":"hf","model":"Smart","enabled":true}`, bearerHeader)
		assertJSONBody(t, rec, `{"provider":"hf","model_id":"Smart","display_name":"Smart Tier","zone":"work","enabled":true}`)
		calls := f.control.modelCallsCopy()
		if len(calls) != 1 || calls[0].providerID != "hf" || calls[0].modelID != "Smart" || !calls[0].enabled {
			t.Errorf("ToggleModel calls = %+v, want [{hf Smart true}]", calls)
		}
	})

	t.Run("toggle errors map to statuses", func(t *testing.T) {
		cases := []struct {
			name       string
			path       string
			body       string
			setErr     func(*fakeControl)
			wantStatus int
			wantError  string
			leak       string
		}{
			{
				name: "provider not found",
				path: "/control/v1/providers/missing/toggle",
				body: `{"enabled":true}`,
				setErr: func(c *fakeControl) {
					c.toggleProviderErr = fmt.Errorf("lookup provider: %w", llmdomain.ErrProviderNotFound)
				},
				wantStatus: http.StatusNotFound,
				wantError:  "provider not found",
				leak:       "lookup provider",
			},
			{
				name:       "model not found",
				path:       "/control/v1/models/toggle",
				body:       `{"provider":"hf","model":"Missing","enabled":true}`,
				setErr:     func(c *fakeControl) { c.toggleModelErr = fmt.Errorf("lookup model: %w", llmdomain.ErrModelNotFound) },
				wantStatus: http.StatusNotFound,
				wantError:  "model not found",
				leak:       "lookup model",
			},
			{
				name: "invalid control request",
				path: "/control/v1/providers/hf/toggle",
				body: `{"enabled":true}`,
				setErr: func(c *fakeControl) {
					c.toggleProviderErr = fmt.Errorf("%w: model-special detail", llmdomain.ErrInvalidControlRequest)
				},
				wantStatus: http.StatusBadRequest,
				wantError:  "invalid request",
				leak:       "model-special",
			},
			{
				name:       "internal error",
				path:       "/control/v1/providers/hf/toggle",
				body:       `{"enabled":true}`,
				setErr:     func(c *fakeControl) { c.toggleProviderErr = errors.New("store secret detail") },
				wantStatus: http.StatusInternalServerError,
				wantError:  "internal error",
				leak:       "secret detail",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newFixture(t)
				tc.setErr(f.control)
				rec := serve(t, f.handler, http.MethodPost, tc.path, tc.body, bearerHeader)
				assertJSONError(t, rec, tc.wantStatus, tc.wantError)
				if strings.Contains(rec.Body.String(), tc.leak) {
					t.Errorf("error body leaked %q: %q", tc.leak, rec.Body.String())
				}
			})
		}
	})

	t.Run("toggle provider rejects invalid bodies", func(t *testing.T) {
		bodies := []struct {
			name string
			body string
		}{
			{name: "empty body", body: ""},
			{name: "whitespace body", body: " \n\t"},
			{name: "malformed json", body: "{"},
			{name: "unknown field", body: `{"enabled":true,"secret_field":"top-secret"}`},
			{name: "trailing json", body: `{"enabled":true}{"enabled":false}`},
			{name: "trailing junk", body: `{"enabled":true} junk`},
			{name: "wrong type", body: `{"enabled":"yes"}`},
			{name: "null body", body: "null"},
		}
		for _, tc := range bodies {
			t.Run(tc.name, func(t *testing.T) {
				f := newFixture(t)
				rec := serve(t, f.handler, http.MethodPost, "/control/v1/providers/hf/toggle", tc.body, bearerHeader)
				assertJSONError(t, rec, http.StatusBadRequest, "invalid request")
				if calls := f.control.callCount(); calls != 0 {
					t.Errorf("control calls = %d, want 0", calls)
				}
				if strings.Contains(rec.Body.String(), "top-secret") {
					t.Errorf("error body echoed request input: %q", rec.Body.String())
				}
			})
		}
	})

	t.Run("toggle model requires provider and model", func(t *testing.T) {
		for _, body := range []string{
			`{"model":"Smart","enabled":true}`,
			`{"provider":"hf","enabled":true}`,
			`{"provider":"","model":"Smart","enabled":true}`,
			`{"provider":"hf","model":"","enabled":true}`,
		} {
			t.Run(body, func(t *testing.T) {
				f := newFixture(t)
				rec := serve(t, f.handler, http.MethodPost, "/control/v1/models/toggle", body, bearerHeader)
				assertJSONError(t, rec, http.StatusBadRequest, "invalid request")
				if calls := f.control.callCount(); calls != 0 {
					t.Errorf("control calls = %d, want 0", calls)
				}
			})
		}
	})

	t.Run("toggle model rejects unknown field", func(t *testing.T) {
		f := newFixture(t)
		rec := serve(t, f.handler, http.MethodPost, "/control/v1/models/toggle", `{"provider":"hf","model":"Smart","enabled":true,"extra":1}`, bearerHeader)
		assertJSONError(t, rec, http.StatusBadRequest, "invalid request")
		if calls := f.control.callCount(); calls != 0 {
			t.Errorf("control calls = %d, want 0", calls)
		}
	})
}

func TestUpdateProviderMetadataEndpoint(t *testing.T) {
	t.Parallel()

	updatedAt := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	t.Run("valid body returns provider metadata", func(t *testing.T) {
		f := newFixture(t)
		f.control.providerMetadata = llmdomain.ProviderMetadata{
			Provider: "hf", DisplayName: "Hugging Face", Notes: "preferred", UpdatedAt: updatedAt,
		}
		rec := serve(t, f.handler, http.MethodPost, "/control/v1/providers/hf/metadata",
			`{"display_name":"Hugging Face","notes":"preferred"}`, bearerHeader)
		assertJSONBody(t, rec,
			`{"provider":"hf","display_name":"Hugging Face","notes":"preferred","updated_at":"2026-12-24T10:00:00Z"}`)
		displayName := "Hugging Face"
		notes := "preferred"
		want := updateMetadataCall{
			providerID: "hf",
			update:     llmdomain.ProviderMetadataUpdate{DisplayName: &displayName, Notes: &notes},
		}
		calls := f.control.metadataCallsCopy()
		if len(calls) != 1 || calls[0].providerID != want.providerID || !reflect.DeepEqual(calls[0].update, want.update) {
			t.Errorf("UpdateProviderMetadata calls = %+v, want [%+v]", calls, want)
		}
	})

	t.Run("single field update leaves omitted field nil", func(t *testing.T) {
		f := newFixture(t)
		f.control.providerMetadata = llmdomain.ProviderMetadata{Provider: "hf", Notes: "only notes", UpdatedAt: updatedAt}
		rec := serve(t, f.handler, http.MethodPost, "/control/v1/providers/hf/metadata", `{"notes":"only notes"}`, bearerHeader)
		assertJSONBody(t, rec, `{"provider":"hf","notes":"only notes","updated_at":"2026-12-24T10:00:00Z"}`)
		calls := f.control.metadataCallsCopy()
		if len(calls) != 1 || calls[0].providerID != "hf" || calls[0].update.DisplayName != nil ||
			calls[0].update.Notes == nil || *calls[0].update.Notes != "only notes" {
			t.Errorf("UpdateProviderMetadata calls = %+v, want hf with notes only", calls)
		}
	})

	t.Run("strict decode rejects invalid bodies", func(t *testing.T) {
		bodies := []struct {
			name string
			body string
		}{
			{name: "empty body", body: ""},
			{name: "whitespace body", body: " \n\t"},
			{name: "malformed json", body: "{"},
			{name: "unknown field", body: `{"display_name":"HF","secret_field":"top-secret"}`},
			{name: "command field", body: `{"command":"status"}`},
			{name: "secret field", body: `{"secret":"top-secret"}`},
			{name: "credential field", body: `{"credential":"top-secret"}`},
			{name: "base_url field", body: `{"base_url":"https://example.invalid"}`},
			{name: "zone field", body: `{"zone":"work"}`},
			{name: "fallbacks field", body: `{"fallbacks":["other"]}`},
			{name: "trailing json", body: `{"notes":"a"}{"notes":"b"}`},
			{name: "trailing junk", body: `{"notes":"a"} junk`},
			{name: "wrong type", body: `{"display_name":123}`},
			{name: "null body", body: "null"},
		}
		for _, tc := range bodies {
			t.Run(tc.name, func(t *testing.T) {
				f := newFixture(t)
				rec := serve(t, f.handler, http.MethodPost, "/control/v1/providers/hf/metadata", tc.body, bearerHeader)
				assertJSONError(t, rec, http.StatusBadRequest, "invalid request")
				if calls := f.control.callCount(); calls != 0 {
					t.Errorf("control calls = %d, want 0", calls)
				}
				if strings.Contains(rec.Body.String(), "top-secret") {
					t.Errorf("error body echoed request input: %q", rec.Body.String())
				}
			})
		}
	})

	t.Run("body over 64 KiB rejected", func(t *testing.T) {
		f := newFixture(t)
		big := `{"notes":"` + strings.Repeat("a", 70*1024) + `"}`
		rec := serve(t, f.handler, http.MethodPost, "/control/v1/providers/hf/metadata", big, bearerHeader)
		assertJSONError(t, rec, http.StatusBadRequest, "invalid request")
		if calls := f.control.callCount(); calls != 0 {
			t.Errorf("control calls = %d, want 0", calls)
		}
		if strings.Contains(rec.Body.String(), "aaaa") {
			t.Errorf("error body echoed oversized input: %q", rec.Body.String())
		}
	})

	t.Run("service errors map to fixed statuses", func(t *testing.T) {
		cases := []struct {
			name       string
			setErr     error
			wantStatus int
			wantError  string
			leak       string
		}{
			{
				name:       "provider not found",
				setErr:     fmt.Errorf("lookup provider metadata: %w", llmdomain.ErrProviderNotFound),
				wantStatus: http.StatusNotFound,
				wantError:  "provider not found",
				leak:       "lookup provider metadata",
			},
			{
				name:       "invalid control request",
				setErr:     fmt.Errorf("%w: display_name contains invalid characters", llmdomain.ErrInvalidControlRequest),
				wantStatus: http.StatusBadRequest,
				wantError:  "invalid request",
				leak:       "display_name contains",
			},
			{
				name:       "internal error",
				setErr:     errors.New("metadata db failure secret"),
				wantStatus: http.StatusInternalServerError,
				wantError:  "internal error",
				leak:       "secret",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newFixture(t)
				f.control.updateMetadataErr = tc.setErr
				rec := serve(t, f.handler, http.MethodPost, "/control/v1/providers/hf/metadata", `{"notes":"hello"}`, bearerHeader)
				assertJSONError(t, rec, tc.wantStatus, tc.wantError)
				if strings.Contains(rec.Body.String(), tc.leak) {
					t.Errorf("error body leaked %q: %q", tc.leak, rec.Body.String())
				}
			})
		}
	})
}

func TestClearCooldownEndpoint(t *testing.T) {
	t.Parallel()

	t.Run("decodes optional fields and returns cleared count", func(t *testing.T) {
		f := newFixture(t)
		f.control.cleared = 2
		rec := serve(t, f.handler, http.MethodPost, "/control/v1/cooldowns/clear", `{"zone":"work","provider":"hf","model_id":"Smart","token_digest":"abc123"}`, bearerHeader)
		assertJSONBody(t, rec, `{"cleared":2}`)
		want := llmdomain.ClearCooldownRequest{Zone: "work", Provider: "hf", ModelID: "Smart", TokenDigest: "abc123"}
		calls := f.control.clearCallsCopy()
		if len(calls) != 1 || calls[0] != want {
			t.Errorf("ClearCooldown calls = %+v, want [%+v]", calls, want)
		}
	})

	t.Run("optional fields may be omitted", func(t *testing.T) {
		f := newFixture(t)
		rec := serve(t, f.handler, http.MethodPost, "/control/v1/cooldowns/clear", `{"zone":"work","provider":"hf"}`, bearerHeader)
		assertJSONBody(t, rec, `{"cleared":0}`)
		want := llmdomain.ClearCooldownRequest{Zone: "work", Provider: "hf"}
		calls := f.control.clearCallsCopy()
		if len(calls) != 1 || calls[0] != want {
			t.Errorf("ClearCooldown calls = %+v, want [%+v]", calls, want)
		}
	})

	t.Run("invalid request error returns 400", func(t *testing.T) {
		f := newFixture(t)
		f.control.clearErr = fmt.Errorf("%w: provider is required (secret-detail)", llmdomain.ErrInvalidControlRequest)
		rec := serve(t, f.handler, http.MethodPost, "/control/v1/cooldowns/clear", `{"zone":"work","provider":"hf"}`, bearerHeader)
		assertJSONError(t, rec, http.StatusBadRequest, "invalid request")
		if strings.Contains(rec.Body.String(), "secret-detail") {
			t.Errorf("error body leaked detail: %q", rec.Body.String())
		}
	})

	t.Run("internal error returns fixed 500", func(t *testing.T) {
		f := newFixture(t)
		f.control.clearErr = errors.New("cooldown db failure secret")
		rec := serve(t, f.handler, http.MethodPost, "/control/v1/cooldowns/clear", `{"zone":"work","provider":"hf"}`, bearerHeader)
		assertJSONError(t, rec, http.StatusInternalServerError, "internal error")
		if strings.Contains(rec.Body.String(), "secret") {
			t.Errorf("error body leaked internal error: %q", rec.Body.String())
		}
	})

	t.Run("unknown field rejected", func(t *testing.T) {
		f := newFixture(t)
		rec := serve(t, f.handler, http.MethodPost, "/control/v1/cooldowns/clear", `{"zone":"work","provider":"hf","secret_field":"top-secret"}`, bearerHeader)
		assertJSONError(t, rec, http.StatusBadRequest, "invalid request")
		if calls := f.control.callCount(); calls != 0 {
			t.Errorf("control calls = %d, want 0", calls)
		}
	})

	t.Run("body over 64 KiB rejected", func(t *testing.T) {
		f := newFixture(t)
		big := `{"zone":"work","provider":"` + strings.Repeat("a", 70*1024) + `"}`
		rec := serve(t, f.handler, http.MethodPost, "/control/v1/cooldowns/clear", big, bearerHeader)
		assertJSONError(t, rec, http.StatusBadRequest, "invalid request")
		if calls := f.control.callCount(); calls != 0 {
			t.Errorf("control calls = %d, want 0", calls)
		}
		if strings.Contains(rec.Body.String(), "aaaa") {
			t.Errorf("error body echoed oversized input: %q", rec.Body.String())
		}
	})
}

func TestCopilotLoginEndpoints(t *testing.T) {
	t.Parallel()

	startFixture := llmdomain.CopilotLoginStart{
		Provider:        "copilot",
		DeviceCode:      "dev-secret-code",
		UserCode:        "ABCD-1234",
		VerificationURI: "https://github.com/login/device",
		Interval:        5,
		ExpiresIn:       900,
	}

	t.Run("start success", func(t *testing.T) {
		f := newFixture(t)
		f.auth.start = startFixture
		rec := serve(t, f.handler, http.MethodPost, "/control/v1/login/copilot/start", `{"provider":"copilot"}`, bearerHeader)
		assertJSONBody(t, rec, `{"provider":"copilot","device_code":"dev-secret-code","user_code":"ABCD-1234","verification_uri":"https://github.com/login/device","interval":5,"expires_in":900}`)
		calls := f.auth.startCallsCopy()
		if len(calls) != 1 || calls[0] != "copilot" {
			t.Errorf("StartCopilotLogin calls = %+v, want [copilot]", calls)
		}
	})

	t.Run("poll success", func(t *testing.T) {
		f := newFixture(t)
		f.auth.poll = llmdomain.CopilotLoginPoll{Provider: "copilot", Status: llmdomain.CopilotLoginComplete, KeyName: "default"}
		rec := serve(t, f.handler, http.MethodPost, "/control/v1/login/copilot/poll", `{"provider":"copilot","device_code":"dev-secret-code"}`, bearerHeader)
		assertJSONBody(t, rec, `{"provider":"copilot","status":"complete","key_name":"default"}`)
		want := pollLoginCall{providerID: "copilot", deviceCode: "dev-secret-code"}
		calls := f.auth.pollCallsCopy()
		if len(calls) != 1 || calls[0] != want {
			t.Errorf("PollCopilotLogin calls = %+v, want [%+v]", calls, want)
		}
	})

	t.Run("poll pending omits key_name", func(t *testing.T) {
		f := newFixture(t)
		f.auth.poll = llmdomain.CopilotLoginPoll{Provider: "copilot", Status: llmdomain.CopilotLoginPending}
		rec := serve(t, f.handler, http.MethodPost, "/control/v1/login/copilot/poll", `{"provider":"copilot","device_code":"dev"}`, bearerHeader)
		assertJSONBody(t, rec, `{"provider":"copilot","status":"pending"}`)
	})

	t.Run("missing required fields return 400", func(t *testing.T) {
		cases := []struct {
			name string
			path string
			body string
		}{
			{name: "start empty object", path: "/control/v1/login/copilot/start", body: `{}`},
			{name: "start empty provider", path: "/control/v1/login/copilot/start", body: `{"provider":""}`},
			{name: "start empty body", path: "/control/v1/login/copilot/start", body: ""},
			{name: "poll missing provider", path: "/control/v1/login/copilot/poll", body: `{"device_code":"dev"}`},
			{name: "poll missing device_code", path: "/control/v1/login/copilot/poll", body: `{"provider":"copilot"}`},
			{name: "poll empty device_code", path: "/control/v1/login/copilot/poll", body: `{"provider":"copilot","device_code":""}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newFixture(t)
				rec := serve(t, f.handler, http.MethodPost, tc.path, tc.body, bearerHeader)
				assertJSONError(t, rec, http.StatusBadRequest, "invalid request")
				if calls := f.auth.callCount(); calls != 0 {
					t.Errorf("auth calls = %d, want 0", calls)
				}
			})
		}
	})

	t.Run("unknown field returns 400", func(t *testing.T) {
		cases := []struct {
			name string
			path string
			body string
		}{
			{name: "start", path: "/control/v1/login/copilot/start", body: `{"provider":"copilot","extra":1}`},
			{name: "poll", path: "/control/v1/login/copilot/poll", body: `{"provider":"copilot","device_code":"dev","extra":1}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newFixture(t)
				rec := serve(t, f.handler, http.MethodPost, tc.path, tc.body, bearerHeader)
				assertJSONError(t, rec, http.StatusBadRequest, "invalid request")
				if calls := f.auth.callCount(); calls != 0 {
					t.Errorf("auth calls = %d, want 0", calls)
				}
			})
		}
	})

	t.Run("unsupported returns 404", func(t *testing.T) {
		cases := []struct {
			name   string
			path   string
			body   string
			setErr func(*fakeAuth)
		}{
			{
				name:   "start",
				path:   "/control/v1/login/copilot/start",
				body:   `{"provider":"copilot"}`,
				setErr: func(a *fakeAuth) { a.startErr = fmt.Errorf("start lookup: %w", llmdomain.ErrCopilotLoginUnsupported) },
			},
			{
				name:   "poll",
				path:   "/control/v1/login/copilot/poll",
				body:   `{"provider":"copilot","device_code":"dev"}`,
				setErr: func(a *fakeAuth) { a.pollErr = fmt.Errorf("poll lookup: %w", llmdomain.ErrCopilotLoginUnsupported) },
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newFixture(t)
				tc.setErr(f.auth)
				rec := serve(t, f.handler, http.MethodPost, tc.path, tc.body, bearerHeader)
				assertJSONError(t, rec, http.StatusNotFound, "copilot login unsupported")
				if strings.Contains(rec.Body.String(), "lookup") {
					t.Errorf("error body leaked detail: %q", rec.Body.String())
				}
			})
		}
	})

	t.Run("upstream errors return fixed 502", func(t *testing.T) {
		cases := []struct {
			name     string
			path     string
			body     string
			setErr   func(*fakeAuth)
			wantText string
		}{
			{
				name:     "start",
				path:     "/control/v1/login/copilot/start",
				body:     `{"provider":"copilot"}`,
				setErr:   func(a *fakeAuth) { a.startErr = errors.New("github upstream token-xyz failure") },
				wantText: "copilot login start failed",
			},
			{
				name:     "poll",
				path:     "/control/v1/login/copilot/poll",
				body:     `{"provider":"copilot","device_code":"dev"}`,
				setErr:   func(a *fakeAuth) { a.pollErr = errors.New("github upstream token-xyz failure") },
				wantText: "copilot login failed",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newFixture(t)
				tc.setErr(f.auth)
				rec := serve(t, f.handler, http.MethodPost, tc.path, tc.body, bearerHeader)
				assertJSONError(t, rec, http.StatusBadGateway, tc.wantText)
				if strings.Contains(rec.Body.String(), "token-xyz") {
					t.Errorf("error body leaked upstream detail: %q", rec.Body.String())
				}
			})
		}
	})

	t.Run("invalid control request from auth flow returns 400", func(t *testing.T) {
		f := newFixture(t)
		f.auth.startErr = fmt.Errorf("%w: provider is required", llmdomain.ErrInvalidControlRequest)
		rec := serve(t, f.handler, http.MethodPost, "/control/v1/login/copilot/start", `{"provider":"copilot"}`, bearerHeader)
		assertJSONError(t, rec, http.StatusBadRequest, "invalid request")
	})

	t.Run("nil auth returns 503", func(t *testing.T) {
		cases := []struct {
			name string
			path string
			body string
		}{
			{name: "start", path: "/control/v1/login/copilot/start", body: `{"provider":"copilot"}`},
			{name: "poll", path: "/control/v1/login/copilot/poll", body: `{"provider":"copilot","device_code":"dev"}`},
			{name: "start empty body", path: "/control/v1/login/copilot/start", body: ""},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newFixture(t, func(c *Config) { c.Auth = nil })
				rec := serve(t, f.handler, http.MethodPost, tc.path, tc.body, bearerHeader)
				assertJSONError(t, rec, http.StatusServiceUnavailable, "copilot login unavailable")
				if calls := f.totalCalls(); calls != 0 {
					t.Errorf("service calls = %d, want 0", calls)
				}
			})
		}
	})
}

func TestEventsSSEStreamsContentFreeEvents(t *testing.T) {
	t.Parallel()

	t.Run("streams events, heartbeats and cancels on disconnect", func(t *testing.T) {
		eventsCh := make(chan llmdomain.RequestEvent, 4)
		events := &fakeEventStream{ch: eventsCh}
		handler, err := New(Config{
			Read:      &fakeRead{},
			Control:   &fakeControl{},
			Auth:      &fakeAuth{},
			Events:    events,
			Token:     testToken,
			Heartbeat: 10 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		srv := httptest.NewServer(handler)
		defer srv.Close()

		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/control/v1/events", http.NoBody)
		if err != nil {
			t.Fatalf("NewRequestWithContext() error = %v", err)
		}
		req.Header.Set("Authorization", bearerHeader)
		client := srv.Client()
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("Do() error = %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		if got := resp.Header.Get("Content-Type"); got != "text/event-stream" {
			t.Errorf("Content-Type = %q, want text/event-stream", got)
		}
		if got := resp.Header.Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
		if got := resp.Header.Get("X-Accel-Buffering"); got != "no" {
			t.Errorf("X-Accel-Buffering = %q, want no", got)
		}

		streamCtx, cancelStream := context.WithCancel(t.Context())
		defer cancelStream()
		lines := make(chan string, 64)
		go func() {
			defer close(lines)
			scanner := bufio.NewScanner(resp.Body)
			for scanner.Scan() {
				select {
				case lines <- scanner.Text():
				case <-streamCtx.Done():
					return
				}
			}
		}()

		readCtx, cancelRead := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancelRead()
		var seen []string
		readLine := func() string {
			t.Helper()
			select {
			case line, ok := <-lines:
				if !ok {
					t.Fatal("SSE stream closed unexpectedly")
				}
				seen = append(seen, line)
				return line
			case <-readCtx.Done():
				t.Fatal("timed out waiting for SSE line")
				return ""
			}
		}

		if line := readLine(); line != ": connected" {
			t.Fatalf("first SSE line = %q, want %q", line, ": connected")
		}
		if line := readLine(); line != "" {
			t.Fatalf("second SSE line = %q, want blank line", line)
		}

		t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		ev1 := llmdomain.RequestEvent{
			RequestID:         "req-1",
			AttemptIndex:      0,
			FallbackFrom:      "other",
			Timestamp:         t0,
			Zone:              "work",
			Provider:          "hf",
			Model:             "Smart",
			StatusCode:        http.StatusOK,
			FailureClass:      llmdomain.FailureTransient,
			TTFTMs:            10,
			DurationMs:        20,
			InputTokens:       3,
			CachedInputTokens: 1,
			CacheWriteTokens:  2,
			OutputTokens:      4,
			ReasoningTokens:   1,
			InputUnreported:   false,
			OutputUnreported:  true,
		}
		ev2 := llmdomain.RequestEvent{
			RequestID:        "req-2",
			AttemptIndex:     1,
			Timestamp:        t0.Add(time.Second),
			Zone:             "work",
			Provider:         "backup",
			Model:            "Fast",
			StatusCode:       http.StatusTooManyRequests,
			FailureClass:     llmdomain.FailureRateLimit,
			DurationMs:       5,
			InputTokens:      2,
			InputUnreported:  true,
			OutputUnreported: false,
		}
		eventsCh <- ev1
		eventsCh <- ev2

		pings := 0
		readEvent := func() llmdomain.RequestEvent {
			t.Helper()
			for {
				line := readLine()
				switch {
				case line == ": ping":
					pings++
				case line == "":
				case strings.HasPrefix(line, "data: "):
					var ev llmdomain.RequestEvent
					if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
						t.Fatalf("decode SSE data %q: %v", line, err)
					}
					if next := readLine(); next != "" {
						t.Fatalf("line after data = %q, want blank line", next)
					}
					return ev
				default:
					t.Fatalf("unexpected SSE line %q", line)
				}
			}
		}

		if got := readEvent(); !reflect.DeepEqual(got, ev1) {
			t.Errorf("event 1 = %+v, want %+v", got, ev1)
		}
		if got := readEvent(); !reflect.DeepEqual(got, ev2) {
			t.Errorf("event 2 = %+v, want %+v", got, ev2)
		}

		for pings == 0 {
			line := readLine()
			switch line {
			case ": ping":
				pings++
			case "":
			default:
				t.Fatalf("unexpected SSE line while waiting for heartbeat: %q", line)
			}
		}

		subCtx := events.subscribedContext()
		if subCtx == nil {
			t.Fatal("SubscribeEvents was not called")
		}
		if got := events.callCount(); got != 1 {
			t.Errorf("SubscribeEvents calls = %d, want 1", got)
		}

		joined := strings.Join(seen, "\n")
		for _, forbidden := range []string{testToken, "Authorization", "Bearer"} {
			if strings.Contains(joined, forbidden) {
				t.Errorf("SSE response leaked %q: %s", forbidden, joined)
			}
		}

		if err := resp.Body.Close(); err != nil {
			t.Errorf("close response body: %v", err)
		}
		select {
		case <-subCtx.Done():
		case <-readCtx.Done():
			t.Fatal("subscription context was not canceled after client disconnect")
		}
	})

	t.Run("closed channel ends response", func(t *testing.T) {
		closed := make(chan llmdomain.RequestEvent)
		close(closed)
		events := &fakeEventStream{ch: closed}
		handler, err := New(Config{
			Read:    &fakeRead{},
			Control: &fakeControl{},
			Auth:    &fakeAuth{},
			Events:  events,
			Token:   testToken,
		})
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		rec := serve(t, handler, http.MethodGet, "/control/v1/events", "", bearerHeader)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body %q)", rec.Code, rec.Body.String())
		}
		if got := rec.Body.String(); got != ": connected\n\n" {
			t.Errorf("body = %q, want %q", got, ": connected\n\n")
		}
		if got := events.callCount(); got != 1 {
			t.Errorf("SubscribeEvents calls = %d, want 1", got)
		}
	})

	t.Run("subscribe error returns 503 before SSE headers", func(t *testing.T) {
		events := &fakeEventStream{}
		events.setErr(errors.New("event hub secret failure"))
		handler, err := New(Config{
			Read:    &fakeRead{},
			Control: &fakeControl{},
			Auth:    &fakeAuth{},
			Events:  events,
			Token:   testToken,
		})
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		rec := serve(t, handler, http.MethodGet, "/control/v1/events", "", bearerHeader)
		assertJSONError(t, rec, http.StatusServiceUnavailable, "event stream unavailable")
		if strings.Contains(rec.Body.String(), "secret") {
			t.Errorf("error body leaked subscription error: %q", rec.Body.String())
		}
		if got := rec.Header().Get("X-Accel-Buffering"); got != "" {
			t.Errorf("X-Accel-Buffering = %q, want empty on error", got)
		}
		if got := events.callCount(); got != 1 {
			t.Errorf("SubscribeEvents calls = %d, want 1", got)
		}
	})
}

func TestEventsStopsOnConfigContextCancel(t *testing.T) {
	t.Parallel()

	configCtx, cancelConfig := context.WithCancel(t.Context())
	defer cancelConfig()
	events := &fakeEventStream{ch: make(chan llmdomain.RequestEvent)}
	inner, err := New(Config{
		Read:    &fakeRead{},
		Control: &fakeControl{},
		Auth:    &fakeAuth{},
		Events:  events,
		Token:   testToken,
		Context: configCtx,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	handlerDone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inner.ServeHTTP(w, r)
		close(handlerDone)
	}))
	defer srv.Close()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/control/v1/events", http.NoBody)
	if err != nil {
		t.Fatalf("NewRequestWithContext() error = %v", err)
	}
	req.Header.Set("Authorization", bearerHeader)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("Do() error = %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	lines := make(chan string, 8)
	scanDone := make(chan struct{})
	go func() {
		defer close(scanDone)
		defer close(lines)
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
	}()

	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case line, ok := <-lines:
		if !ok || line != ": connected" {
			t.Fatalf("first SSE line = %q (ok=%v), want : connected", line, ok)
		}
	case <-timer.C:
		t.Fatal("timed out waiting for SSE connected frame")
	}
	subCtx := events.subscribedContext()
	if subCtx == nil {
		t.Fatal("SubscribeEvents was not called")
	}

	cancelConfig()

	select {
	case <-handlerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("event handler did not return after Config.Context cancel")
	}
	select {
	case <-subCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("subscription context was not canceled after Config.Context cancel")
	}
	select {
	case <-scanDone:
	case <-time.After(2 * time.Second):
		t.Fatal("SSE response did not close after Config.Context cancel")
	}
	for line := range lines {
		if strings.Contains(line, "error") {
			t.Fatalf("SSE stream wrote error frame after cancel: %q", line)
		}
	}
}

func TestMethodNotAllowedAndUnknownPath(t *testing.T) {
	t.Parallel()

	for _, route := range allRoutes() {
		if route.name == "unknown path" {
			continue
		}
		wrongMethod := http.MethodPost
		if route.method == http.MethodPost {
			wrongMethod = http.MethodGet
		}
		t.Run("405/"+route.name, func(t *testing.T) {
			f := newFixture(t)
			rec := serve(t, f.handler, wrongMethod, route.path, route.body, bearerHeader)
			assertJSONError(t, rec, http.StatusMethodNotAllowed, "method not allowed")
			if got := rec.Header().Get("Allow"); got != route.allow {
				t.Errorf("Allow = %q, want %q", got, route.allow)
			}
			if calls := f.totalCalls(); calls != 0 {
				t.Errorf("service calls = %d, want 0", calls)
			}
		})
	}

	t.Run("unknown path returns JSON 404", func(t *testing.T) {
		cases := []struct {
			name   string
			method string
			path   string
		}{
			{name: "GET unknown", method: http.MethodGet, path: "/control/v1/unknown"},
			{name: "POST unknown", method: http.MethodPost, path: "/control/v1/unknown"},
			{name: "outside control prefix", method: http.MethodGet, path: "/healthz"},
			{name: "trailing slash", method: http.MethodGet, path: "/control/v1/status/"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f := newFixture(t)
				rec := serve(t, f.handler, tc.method, tc.path, "", bearerHeader)
				assertJSONError(t, rec, http.StatusNotFound, "not found")
				if calls := f.totalCalls(); calls != 0 {
					t.Errorf("service calls = %d, want 0", calls)
				}
			})
		}
	})
}
