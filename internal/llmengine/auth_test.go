package llmengine

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

type fakeZoneTokenStore struct {
	mu        sync.Mutex
	tokens    map[string]llmdomain.ZoneToken
	nextID    int
	lookupErr error
	lookups   int
}

func newFakeZoneTokenStore() *fakeZoneTokenStore {
	return &fakeZoneTokenStore{tokens: make(map[string]llmdomain.ZoneToken)}
}

func (f *fakeZoneTokenStore) CreateZoneToken(_ context.Context, zone llmdomain.Zone, tokenHash []byte, label string, now time.Time) (llmdomain.ZoneToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	token := llmdomain.ZoneToken{
		ID:        fmt.Sprintf("tok-%d", f.nextID),
		Zone:      zone,
		TokenHash: append([]byte(nil), tokenHash...),
		Label:     label,
		CreatedAt: now.UTC(),
	}
	f.tokens[string(tokenHash)] = token
	return token, nil
}

func (f *fakeZoneTokenStore) LookupZoneToken(_ context.Context, tokenHash []byte) (*llmdomain.ZoneToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookups++
	if f.lookupErr != nil {
		return nil, f.lookupErr
	}
	token, ok := f.tokens[string(tokenHash)]
	if !ok || token.RevokedAt != nil {
		return nil, fmt.Errorf("lookup zone token: %w", llmdomain.ErrTokenNotFound)
	}
	return &token, nil
}

func (f *fakeZoneTokenStore) RevokeZoneToken(_ context.Context, id string, now time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for key, token := range f.tokens {
		if token.ID != id {
			continue
		}
		revokedAt := now
		token.RevokedAt = &revokedAt
		f.tokens[key] = token
		return nil
	}
	return fmt.Errorf("revoke zone token: %w", llmdomain.ErrTokenNotFound)
}

func (f *fakeZoneTokenStore) ListZoneTokens(context.Context) ([]llmdomain.ZoneToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lookupErr != nil {
		return nil, f.lookupErr
	}
	out := make([]llmdomain.ZoneToken, 0, len(f.tokens))
	for _, token := range f.tokens {
		out = append(out, token)
	}
	return out, nil
}

func (f *fakeZoneTokenStore) issue(t *testing.T, zone llmdomain.Zone, token string) llmdomain.ZoneToken {
	t.Helper()
	hash := sha256.Sum256([]byte(token))
	issued, err := f.CreateZoneToken(t.Context(), zone, hash[:], "test", time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("CreateZoneToken(%q): %v", zone, err)
	}
	return issued
}

func (f *fakeZoneTokenStore) setLookupErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookupErr = err
}

func (f *fakeZoneTokenStore) lookupCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lookups
}

func newPersonalProvider() *fakeProvider {
	provider := newFakeProvider()
	provider.id = "other"
	provider.zone = "personal"
	return provider
}

func newTwoZoneHarness(t *testing.T, store *fakeZoneTokenStore, mutate func(*Config)) (*harness, *fakeProvider) {
	t.Helper()
	personal := newPersonalProvider()
	h := newHarness(t, func(cfg *Config) {
		cfg.Zones = []llmdomain.Zone{"work", "personal"}
		cfg.Providers = append(cfg.Providers, personal)
		if store != nil {
			cfg.ZoneTokens = store
		}
		if mutate != nil {
			mutate(cfg)
		}
	})
	return h, personal
}

func assertNoAuthSideEffects(t *testing.T, h *harness, personal *fakeProvider) {
	t.Helper()
	if calls := h.provider.callCount(); calls != 0 {
		t.Errorf("work provider calls = %d, want 0", calls)
	}
	if calls := personal.callCount(); calls != 0 {
		t.Errorf("personal provider calls = %d, want 0", calls)
	}
	if calls := h.provider.listCallCount(); calls != 0 {
		t.Errorf("work provider list calls = %d, want 0", calls)
	}
	if body := h.provider.countBodyCopy(); len(body) != 0 {
		t.Errorf("count_tokens body = %q, want empty", body)
	}
	if entries := h.logs.entriesCopy(); len(entries) != 0 {
		t.Errorf("log entries = %d, want 0", len(entries))
	}
}

func TestExtractAuthCredential(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		headers       map[string]string
		wantValue     string
		wantBearer    bool
		wantMalformed bool
	}{
		{name: "bearer", headers: map[string]string{"Authorization": "Bearer tok"}, wantValue: "tok", wantBearer: true},
		{name: "case insensitive bearer", headers: map[string]string{"Authorization": "bEaReR tok"}, wantValue: "tok", wantBearer: true},
		{name: "trimmed bearer", headers: map[string]string{"Authorization": "  Bearer   tok  "}, wantValue: "tok", wantBearer: true},
		{name: "api key", headers: map[string]string{"x-api-key": " key-tok "}, wantValue: "key-tok"},
		{name: "bearer wins over api key", headers: map[string]string{"Authorization": "Bearer tok", "x-api-key": "other"}, wantValue: "tok", wantBearer: true},
		{name: "missing", headers: nil},
		{name: "empty bearer", headers: map[string]string{"Authorization": "Bearer   "}, wantMalformed: true},
		{name: "non bearer scheme", headers: map[string]string{"Authorization": "Basic abc"}, wantMalformed: true},
		{name: "extra fields", headers: map[string]string{"Authorization": "Bearer a b"}, wantMalformed: true},
		{name: "non bearer does not fall back", headers: map[string]string{"Authorization": "Basic abc", "x-api-key": "key"}, wantMalformed: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(http.MethodGet, "/v1/models", http.NoBody)
			for name, value := range tc.headers {
				req.Header.Set(name, value)
			}
			cred := extractAuthCredential(req)
			if cred.value != tc.wantValue || cred.fromBearer != tc.wantBearer || cred.malformed != tc.wantMalformed {
				t.Errorf("extractAuthCredential() = %+v, want value=%q bearer=%v malformed=%v",
					cred, tc.wantValue, tc.wantBearer, tc.wantMalformed)
			}
		})
	}
}

func TestLoopbackNoTokenUsesPathOrDefaultZone(t *testing.T) {
	t.Parallel()

	store := newFakeZoneTokenStore()
	h, personal := newTwoZoneHarness(t, store, nil)

	recorder := postMessages(h.handler, "/z/work/v1/messages", `{"model":"hf/Smart"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("path zone status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if call := h.provider.lastCall(t); call.Zone != "work" {
		t.Errorf("path attempt Zone = %q, want work", call.Zone)
	}
	if personal.callCount() != 0 {
		t.Errorf("personal provider calls = %d, want 0", personal.callCount())
	}

	recorder = postMessages(h.handler, "/v1/messages", `{"model":"hf/Smart"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("bare default zone status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if call := h.provider.lastCall(t); call.Zone != "work" {
		t.Errorf("bare attempt Zone = %q, want work", call.Zone)
	}
	if store.lookupCount() != 0 {
		t.Errorf("zone token lookups = %d, want 0 without token", store.lookupCount())
	}

	noDefault := newHarness(t, func(cfg *Config) { cfg.DefaultZone = "" })
	recorder = postMessages(noDefault.handler, "/v1/messages", `{"model":"hf/Smart"}`)
	assertAnthropicError(t, recorder, http.StatusBadRequest, "invalid_request_error",
		"zone required: use /z/<zone>/v1/... or set default_zone")
	if noDefault.provider.callCount() != 0 {
		t.Errorf("no-default provider calls = %d, want 0", noDefault.provider.callCount())
	}
	if entries := noDefault.logs.entriesCopy(); len(entries) != 0 {
		t.Errorf("no-default log entries = %d, want 0", len(entries))
	}
}

func TestLoopbackWithGatewayTokenAllowsPathAndDefaultZone(t *testing.T) {
	t.Parallel()

	store := newFakeZoneTokenStore()
	h, personal := newTwoZoneHarness(t, store, func(cfg *Config) {
		cfg.Loopback = true
		cfg.GatewayToken = "gw-secret"
	})
	tests := []struct {
		name    string
		headers map[string]string
		path    string
		body    string
		want    llmdomain.Zone
	}{
		{
			name: "no token path zone",
			path: "/z/work/v1/messages",
			body: `{"model":"hf/Smart"}`,
			want: "work",
		},
		{
			name: "no token default zone",
			path: "/v1/messages",
			body: `{"model":"hf/Smart"}`,
			want: "work",
		},
		{
			name:    "gateway bearer personal zone",
			headers: map[string]string{"Authorization": "Bearer gw-secret"},
			path:    "/z/personal/v1/messages",
			body:    `{"model":"other/Smart"}`,
			want:    "personal",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			recorder := doRequest(h.handler, http.MethodPost, tc.path, tc.body, tc.headers)
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
			}
			provider := h.provider
			if tc.want == "personal" {
				provider = personal
			}
			if call := provider.lastCall(t); call.Zone != tc.want {
				t.Errorf("attempt Zone = %q, want %q", call.Zone, tc.want)
			}
		})
	}
	if h.provider.callCount() != 2 || personal.callCount() != 1 {
		t.Errorf("provider calls = work:%d personal:%d, want 2/1", h.provider.callCount(), personal.callCount())
	}
	if store.lookupCount() != 1 {
		t.Errorf("zone token lookups = %d, want 1", store.lookupCount())
	}
}

func TestNonLoopbackNoTokenReturns401(t *testing.T) {
	t.Parallel()

	h, personal := newTwoZoneHarness(t, newFakeZoneTokenStore(), func(cfg *Config) {
		cfg.Loopback = false
		cfg.GatewayToken = "gw-secret"
	})
	tests := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"messages bare", http.MethodPost, "/v1/messages", `{"model":"hf/Smart"}`},
		{"messages zone", http.MethodPost, "/z/work/v1/messages", `{"model":"hf/Smart"}`},
		{"messages unknown zone", http.MethodPost, "/z/ghost/v1/messages", `{"model":"hf/Smart"}`},
		{"models", http.MethodGet, "/v1/models", ""},
		{"count tokens", http.MethodPost, "/v1/messages/count_tokens", `{"model":"hf/Smart"}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			recorder := doRequest(h.handler, tc.method, tc.path, tc.body, nil)
			assertAnthropicError(t, recorder, http.StatusUnauthorized, "authentication_error", "authentication required")
		})
	}
	assertNoAuthSideEffects(t, h, personal)
}

func TestGatewayTokenAllowsPathAndDefaultZone(t *testing.T) {
	t.Parallel()

	store := newFakeZoneTokenStore()
	h, personal := newTwoZoneHarness(t, store, func(cfg *Config) {
		cfg.Loopback = false
		cfg.GatewayToken = "gw-secret"
	})
	gwHeaders := map[string]string{"Authorization": "Bearer gw-secret"}

	recorder := doRequest(h.handler, http.MethodPost, "/z/work/v1/messages", `{"model":"hf/Smart"}`, gwHeaders)
	if recorder.Code != http.StatusOK {
		t.Fatalf("/z/work status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if call := h.provider.lastCall(t); call.Zone != "work" {
		t.Errorf("work attempt Zone = %q, want work", call.Zone)
	}
	if store.lookupCount() == 0 {
		t.Error("zone token store was not consulted before gateway token check")
	}

	recorder = doRequest(h.handler, http.MethodPost, "/z/personal/v1/messages", `{"model":"other/Smart"}`, gwHeaders)
	if recorder.Code != http.StatusOK {
		t.Fatalf("/z/personal status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if call := personal.lastCall(t); call.Zone != "personal" {
		t.Errorf("personal attempt Zone = %q, want personal", call.Zone)
	}

	recorder = doRequest(h.handler, http.MethodPost, "/v1/messages", `{"model":"hf/Smart"}`, gwHeaders)
	if recorder.Code != http.StatusOK {
		t.Fatalf("bare status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if call := h.provider.lastCall(t); call.Zone != "work" {
		t.Errorf("bare attempt Zone = %q, want work", call.Zone)
	}
	if h.provider.callCount() != 2 || personal.callCount() != 1 {
		t.Errorf("provider calls = work:%d personal:%d, want 2/1", h.provider.callCount(), personal.callCount())
	}

	recorder = doRequest(h.handler, http.MethodPost, "/z/ghost/v1/messages", `{"model":"hf/Smart"}`, gwHeaders)
	assertAnthropicError(t, recorder, http.StatusNotFound, "not_found_error", "unknown zone")

	recorder = doRequest(h.handler, http.MethodPost, "/z/work/v1/messages", `{"model":"hf/Smart"}`, map[string]string{"x-api-key": "gw-secret"})
	assertAnthropicError(t, recorder, http.StatusUnauthorized, "authentication_error", "invalid authentication token")

	recorder = doRequest(h.handler, http.MethodPost, "/z/work/v1/messages", `{"model":"hf/Smart"}`, map[string]string{"Authorization": "  bearer   gw-secret  "})
	if recorder.Code != http.StatusOK {
		t.Fatalf("case-insensitive bearer status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if h.provider.callCount() != 3 || personal.callCount() != 1 {
		t.Errorf("provider calls after rejects = work:%d personal:%d, want 3/1", h.provider.callCount(), personal.callCount())
	}
	if entries := h.logs.entriesCopy(); len(entries) != 4 {
		t.Errorf("log entries = %d, want 4", len(entries))
	}

	noDefault, _ := newTwoZoneHarness(t, store, func(cfg *Config) {
		cfg.Loopback = false
		cfg.GatewayToken = "gw-secret"
		cfg.DefaultZone = ""
	})
	recorder = doRequest(noDefault.handler, http.MethodPost, "/v1/messages", `{"model":"hf/Smart"}`, gwHeaders)
	assertAnthropicError(t, recorder, http.StatusBadRequest, "invalid_request_error",
		"zone required: use /z/<zone>/v1/... or set default_zone")
	if noDefault.provider.callCount() != 0 {
		t.Errorf("no-default provider calls = %d, want 0", noDefault.provider.callCount())
	}
}

func TestZoneTokenAllowsItsZoneAndMismatch403(t *testing.T) {
	t.Parallel()

	store := newFakeZoneTokenStore()
	store.issue(t, "work", "work-token")
	store.issue(t, "personal", "personal-token")
	h, personal := newTwoZoneHarness(t, store, func(cfg *Config) {
		cfg.Loopback = false
		cfg.DefaultZone = "personal"
	})
	workBearer := map[string]string{"Authorization": "Bearer work-token"}
	personalBearer := map[string]string{"Authorization": "Bearer personal-token"}

	recorder := doRequest(h.handler, http.MethodPost, "/z/work/v1/messages", `{"model":"hf/Smart"}`, workBearer)
	if recorder.Code != http.StatusOK {
		t.Fatalf("work token on work path status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if call := h.provider.lastCall(t); call.Zone != "work" {
		t.Errorf("work attempt Zone = %q, want work", call.Zone)
	}

	recorder = doRequest(h.handler, http.MethodPost, "/z/work/v1/messages", `{"model":"hf/Smart"}`, personalBearer)
	assertAnthropicError(t, recorder, http.StatusForbidden, "permission_error", "zone token does not match path zone")
	recorder = doRequest(h.handler, http.MethodPost, "/z/personal/v1/messages", `{"model":"other/Smart"}`, workBearer)
	assertAnthropicError(t, recorder, http.StatusForbidden, "permission_error", "zone token does not match path zone")
	if h.provider.callCount() != 1 || personal.callCount() != 0 {
		t.Errorf("provider calls after mismatch = work:%d personal:%d, want 1/0",
			h.provider.callCount(), personal.callCount())
	}

	recorder = doRequest(h.handler, http.MethodPost, "/v1/messages", `{"model":"hf/Smart"}`, workBearer)
	if recorder.Code != http.StatusOK {
		t.Fatalf("bare work token status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if call := h.provider.lastCall(t); call.Zone != "work" {
		t.Errorf("bare work token attempt Zone = %q, want work", call.Zone)
	}

	recorder = doRequest(h.handler, http.MethodPost, "/v1/messages", `{"model":"other/Smart"}`, personalBearer)
	if recorder.Code != http.StatusOK {
		t.Fatalf("bare personal token status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if call := personal.lastCall(t); call.Zone != "personal" {
		t.Errorf("bare personal token attempt Zone = %q, want personal", call.Zone)
	}
	if h.provider.callCount() != 2 || personal.callCount() != 1 {
		t.Errorf("provider calls = work:%d personal:%d, want 2/1", h.provider.callCount(), personal.callCount())
	}

	recorder = doRequest(h.handler, http.MethodPost, "/z/work/v1/messages", `{"model":"hf/Smart"}`, map[string]string{"x-api-key": "work-token"})
	if recorder.Code != http.StatusOK {
		t.Fatalf("x-api-key work token status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	recorder = doRequest(h.handler, http.MethodPost, "/z/personal/v1/messages", `{"model":"other/Smart"}`, map[string]string{"x-api-key": "work-token"})
	assertAnthropicError(t, recorder, http.StatusForbidden, "permission_error", "zone token does not match path zone")

	recorder = doRequest(h.handler, http.MethodPost, "/z/work/v1/messages", `{"model":"hf/Smart"}`, map[string]string{"Authorization": "  bearer   work-token  "})
	if recorder.Code != http.StatusOK {
		t.Fatalf("case-insensitive bearer status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	if h.provider.callCount() != 4 || personal.callCount() != 1 {
		t.Errorf("provider calls = work:%d personal:%d, want 4/1", h.provider.callCount(), personal.callCount())
	}
	if entries := h.logs.entriesCopy(); len(entries) != 5 {
		t.Errorf("log entries = %d, want 5", len(entries))
	}
}

func TestZoneTokenNotConfiguredZone403(t *testing.T) {
	t.Parallel()

	store := newFakeZoneTokenStore()
	store.issue(t, "ghost", "ghost-token")
	h, personal := newTwoZoneHarness(t, store, func(cfg *Config) { cfg.Loopback = false })
	ghostBearer := map[string]string{"Authorization": "Bearer ghost-token"}

	recorder := doRequest(h.handler, http.MethodPost, "/v1/messages", `{"model":"hf/Smart"}`, ghostBearer)
	assertAnthropicError(t, recorder, http.StatusForbidden, "permission_error", "token zone is not configured")

	recorder = doRequest(h.handler, http.MethodPost, "/z/ghost/v1/messages", `{"model":"hf/Smart"}`, ghostBearer)
	assertAnthropicError(t, recorder, http.StatusForbidden, "permission_error", "token zone is not configured")

	recorder = doRequest(h.handler, http.MethodPost, "/z/work/v1/messages", `{"model":"hf/Smart"}`, ghostBearer)
	assertAnthropicError(t, recorder, http.StatusForbidden, "permission_error", "zone token does not match path zone")

	assertNoAuthSideEffects(t, h, personal)
}

func TestUnknownOrRevokedToken401(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		loopback     bool
		gatewayToken string
		revokeZone   string
		headers      map[string]string
	}{
		{
			name:     "loopback unknown bearer",
			loopback: true,
			headers:  map[string]string{"Authorization": "Bearer unknown-token"},
		},
		{
			name:    "non-loopback unknown bearer",
			headers: map[string]string{"Authorization": "Bearer unknown-token"},
		},
		{
			name:    "unknown api key",
			headers: map[string]string{"x-api-key": "unknown-token"},
		},
		{
			name:       "revoked zone token",
			loopback:   true,
			revokeZone: "revoked-token",
			headers:    map[string]string{"Authorization": "Bearer revoked-token"},
		},
		{
			name:         "loopback rejects unknown bearer with gateway configured",
			loopback:     true,
			gatewayToken: "gw-secret",
			headers:      map[string]string{"Authorization": "Bearer unknown-token"},
		},
		{
			name:         "gateway token via api key rejected",
			gatewayToken: "gw-secret",
			headers:      map[string]string{"x-api-key": "gw-secret"},
		},
		{
			name:    "malformed authorization",
			headers: map[string]string{"Authorization": "Basic abc"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeZoneTokenStore()
			if tc.revokeZone != "" {
				issued := store.issue(t, "work", tc.revokeZone)
				if err := store.RevokeZoneToken(t.Context(), issued.ID, time.Date(2026, 12, 24, 13, 0, 0, 0, time.UTC)); err != nil {
					t.Fatalf("RevokeZoneToken: %v", err)
				}
			}
			h, personal := newTwoZoneHarness(t, store, func(cfg *Config) {
				cfg.Loopback = tc.loopback
				cfg.GatewayToken = tc.gatewayToken
			})
			recorder := doRequest(h.handler, http.MethodPost, "/z/work/v1/messages", `{"model":"hf/Smart"}`, tc.headers)
			assertAnthropicError(t, recorder, http.StatusUnauthorized, "authentication_error", "invalid authentication token")
			assertNoAuthSideEffects(t, h, personal)
		})
	}
}

func TestAuthStoreErrorFailsClosed503(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		loopback     bool
		gatewayToken string
		headers      map[string]string
	}{
		{
			name:     "loopback bearer",
			loopback: true,
			headers:  map[string]string{"Authorization": "Bearer some-token"},
		},
		{
			name:    "non-loopback bearer",
			headers: map[string]string{"Authorization": "Bearer some-token"},
		},
		{
			name:    "api key",
			headers: map[string]string{"x-api-key": "some-token"},
		},
		{
			name:         "gateway token fails closed",
			gatewayToken: "gw-secret",
			headers:      map[string]string{"Authorization": "Bearer gw-secret"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeZoneTokenStore()
			store.setLookupErr(errors.New("store offline"))
			h, personal := newTwoZoneHarness(t, store, func(cfg *Config) {
				cfg.Loopback = tc.loopback
				cfg.GatewayToken = tc.gatewayToken
			})
			recorder := doRequest(h.handler, http.MethodPost, "/z/work/v1/messages", `{"model":"hf/Smart"}`, tc.headers)
			assertAnthropicError(t, recorder, http.StatusServiceUnavailable, "api_error", "auth store unavailable")
			body := recorder.Body.String()
			if strings.Contains(body, "store offline") || strings.Contains(body, "gw-secret") || strings.Contains(body, "some-token") {
				t.Errorf("error body leaked internal detail or token: %q", body)
			}
			if store.lookupCount() == 0 {
				t.Error("zone token store was not consulted")
			}
			assertNoAuthSideEffects(t, h, personal)
		})
	}
}

func TestAuthAppliesToCountTokensAndModels(t *testing.T) {
	t.Parallel()

	store := newFakeZoneTokenStore()
	store.issue(t, "work", "work-token")
	h, personal := newTwoZoneHarness(t, store, func(cfg *Config) {
		cfg.Loopback = false
		cfg.GatewayToken = "gw-secret"
	})
	workBearer := map[string]string{"Authorization": "Bearer work-token"}
	gwBearer := map[string]string{"Authorization": "Bearer gw-secret"}

	noToken := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"messages", http.MethodPost, "/v1/messages", `{"model":"hf/Smart"}`},
		{"count tokens", http.MethodPost, "/v1/messages/count_tokens", `{"model":"hf/Smart"}`},
		{"models", http.MethodGet, "/v1/models", ""},
		{"zone messages", http.MethodPost, "/z/work/v1/messages", `{"model":"hf/Smart"}`},
		{"zone count tokens", http.MethodPost, "/z/work/v1/messages/count_tokens", `{"model":"hf/Smart"}`},
		{"zone models", http.MethodGet, "/z/work/v1/models", ""},
	}
	for _, tc := range noToken {
		t.Run("no token "+tc.name, func(t *testing.T) {
			recorder := doRequest(h.handler, tc.method, tc.path, tc.body, nil)
			assertAnthropicError(t, recorder, http.StatusUnauthorized, "authentication_error", "authentication required")
		})
	}

	mismatch := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"messages", http.MethodPost, "/z/personal/v1/messages", `{"model":"other/Smart"}`},
		{"count tokens", http.MethodPost, "/z/personal/v1/messages/count_tokens", `{"model":"other/Smart"}`},
		{"models", http.MethodGet, "/z/personal/v1/models", ""},
	}
	for _, tc := range mismatch {
		t.Run("mismatch "+tc.name, func(t *testing.T) {
			recorder := doRequest(h.handler, tc.method, tc.path, tc.body, workBearer)
			assertAnthropicError(t, recorder, http.StatusForbidden, "permission_error", "zone token does not match path zone")
		})
	}
	assertNoAuthSideEffects(t, h, personal)

	routes := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"messages", http.MethodPost, "/v1/messages", `{"model":"hf/Smart"}`},
		{"count tokens", http.MethodPost, "/v1/messages/count_tokens", `{"model":"hf/Smart"}`},
		{"models", http.MethodGet, "/v1/models", ""},
	}
	for _, tc := range routes {
		t.Run("work token "+tc.name, func(t *testing.T) {
			recorder := doRequest(h.handler, tc.method, tc.path, tc.body, workBearer)
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
			}
		})
		t.Run("gateway token "+tc.name, func(t *testing.T) {
			recorder := doRequest(h.handler, tc.method, tc.path, tc.body, gwBearer)
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
			}
		})
	}
	if h.provider.callCount() != 2 || personal.callCount() != 0 {
		t.Errorf("provider calls = work:%d personal:%d, want 2/0", h.provider.callCount(), personal.callCount())
	}
	if entries := h.logs.entriesCopy(); len(entries) != 2 {
		t.Errorf("log entries = %d, want 2", len(entries))
	}
}

func TestHealthRequiresGatewayTokenOnNonLoopback(t *testing.T) {
	t.Parallel()

	store := newFakeZoneTokenStore()
	store.issue(t, "work", "work-token")
	h, _ := newTwoZoneHarness(t, store, func(cfg *Config) {
		cfg.Loopback = false
		cfg.GatewayToken = "gw-secret"
	})
	emptyGateway, _ := newTwoZoneHarness(t, store, func(cfg *Config) { cfg.Loopback = false })
	loopback, _ := newTwoZoneHarness(t, store, func(cfg *Config) { cfg.GatewayToken = "gw-secret" })

	rejected := []struct {
		name    string
		headers map[string]string
		wantMsg string
	}{
		{"missing", nil, "authentication required"},
		{"wrong bearer", map[string]string{"Authorization": "Bearer wrong"}, "invalid authentication token"},
		{"gateway api key", map[string]string{"x-api-key": "gw-secret"}, "invalid authentication token"},
		{"zone token", map[string]string{"Authorization": "Bearer work-token"}, "invalid authentication token"},
		{"malformed", map[string]string{"Authorization": "Basic abc"}, "invalid authentication token"},
	}
	endpoints := []string{"/healthz", "/readyz"}
	for _, endpoint := range endpoints {
		for _, tc := range rejected {
			t.Run(endpoint+"/"+tc.name, func(t *testing.T) {
				recorder := doRequest(h.handler, http.MethodGet, endpoint, "", tc.headers)
				assertAnthropicError(t, recorder, http.StatusUnauthorized, "authentication_error", tc.wantMsg)
			})
		}
		t.Run(endpoint+"/gateway bearer", func(t *testing.T) {
			recorder := doRequest(h.handler, http.MethodGet, endpoint, "", map[string]string{"Authorization": "Bearer gw-secret"})
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
			}
		})
		t.Run(endpoint+"/case-insensitive bearer", func(t *testing.T) {
			recorder := doRequest(h.handler, http.MethodGet, endpoint, "", map[string]string{"Authorization": "  bearer   gw-secret  "})
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
			}
		})
		t.Run(endpoint+"/empty gateway fails closed", func(t *testing.T) {
			recorder := doRequest(emptyGateway.handler, http.MethodGet, endpoint, "", map[string]string{"Authorization": "Bearer anything"})
			assertAnthropicError(t, recorder, http.StatusUnauthorized, "authentication_error", "invalid authentication token")
		})
		t.Run(endpoint+"/loopback without token", func(t *testing.T) {
			recorder := doRequest(loopback.handler, http.MethodGet, endpoint, "", nil)
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
			}
		})
	}
}
