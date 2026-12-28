package llmclient

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

const testToken = "control-secret-token"

type recordedRequest struct {
	method      string
	path        string
	escapedPath string
	rawQuery    string
	auth        string
	accept      string
	contentType string
	body        string
}

type recorder struct {
	mu       sync.Mutex
	requests []recordedRequest
}

func (r *recorder) record(req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	recorded := recordedRequest{
		method:      req.Method,
		path:        req.URL.Path,
		escapedPath: req.URL.EscapedPath(),
		rawQuery:    req.URL.RawQuery,
		auth:        req.Header.Get("Authorization"),
		accept:      req.Header.Get("Accept"),
		contentType: req.Header.Get("Content-Type"),
		body:        string(body),
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests = append(r.requests, recorded)
}

func (r *recorder) all() []recordedRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedRequest(nil), r.requests...)
}

func TestNewValidatesConfig(t *testing.T) {
	t.Parallel()

	if _, err := New(Config{}); err == nil {
		t.Fatal("New with empty token error = nil, want error")
	}

	invalidURLs := []struct {
		name string
		raw  string
	}{
		{"malformed", "://bad"},
		{"unsupported scheme", "ftp://example.com"},
		{"missing host", "http://"},
		{"userinfo", "http://user:pass@example.com"},
		{"query", "http://example.com?x=1"},
		{"fragment", "http://example.com#frag"},
		{"opaque", "not a url"},
	}
	for _, tc := range invalidURLs {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := New(Config{BaseURL: tc.raw, Token: testToken}); err == nil {
				t.Fatalf("New(%q) error = nil, want invalid base URL error", tc.raw)
			}
		})
	}

	client, err := New(Config{Token: testToken})
	if err != nil {
		t.Fatalf("New default base URL: %v", err)
	}
	if client.baseURL != DefaultBaseURL {
		t.Errorf("baseURL = %q, want %q", client.baseURL, DefaultBaseURL)
	}
	if client.token != testToken {
		t.Errorf("token = %q, want %q", client.token, testToken)
	}
	if client.unary.Timeout != 10*time.Second {
		t.Errorf("unary timeout = %v, want 10s", client.unary.Timeout)
	}
	if client.stream.Timeout != 0 {
		t.Errorf("stream timeout = %v, want 0", client.stream.Timeout)
	}

	trimmed, err := New(Config{BaseURL: "http://127.0.0.1:9999///", Token: testToken})
	if err != nil {
		t.Fatalf("New trailing slash: %v", err)
	}
	if trimmed.baseURL != "http://127.0.0.1:9999" {
		t.Errorf("trimmed baseURL = %q, want http://127.0.0.1:9999", trimmed.baseURL)
	}

	custom := &http.Client{Timeout: 42 * time.Second}
	customClient, err := New(Config{BaseURL: "http://127.0.0.1:9999", Token: testToken, HTTPClient: custom})
	if err != nil {
		t.Fatalf("New custom client: %v", err)
	}
	if customClient.unary != custom || customClient.stream != custom {
		t.Error("custom HTTPClient was not used for both unary and streaming requests")
	}
}

const (
	statusFixture = `{"version":"1.2.3","llm":"veronica-llm","keystore":"file","db":"sqlite","log_write_failures":3,"zones":[{"name":"default","default":true,"providers":["p1","p2"],"aliases":["fast"]}],"providers":2,"models":5,"active_cooldowns":1,"active_zone_tokens":4}`

	providersFixture = `[{"id":"p1","dialect":"anthropic","zone":"default","enabled":true},{"id":"p2","dialect":"copilot","zone":"eu","enabled":false}]`

	modelsFixture = `[{"provider":"p1","model_id":"m1","display_name":"Model One","zone":"default","enabled":true}]`

	zonesFixture = `[{"name":"default","default":true,"providers":["p1"],"aliases":["fast"]},{"name":"eu","default":false,"providers":[],"aliases":[]}]`

	requestsFixture = `[{"id":12,"request_id":"req_1","attempt_index":1,"fallback_from":"p0","upstream_request_id":"up1","ts":"2026-12-24T10:00:00Z","zone":"default","provider":"p1","model":"m1","status_code":200,"failure_class":"rate_limit","ttft_ms":120,"duration_ms":450,"input_tokens":10,"cached_input_tokens":2,"cache_write_tokens":3,"output_tokens":20,"reasoning_tokens":1,"input_unreported":true,"output_unreported":false,"cost_usd":0.0123}]`

	doctorFixture = `{"version":"1.2.3","config_path":"/etc/veronica/llm.yaml","llm":"veronica-llm","keystore":"file","db":"sqlite","log_write_failures":0,"zones":[{"name":"default","default":true,"providers":["p1"],"aliases":[]}],"providers":[{"id":"p1","dialect":"anthropic","zone":"default","enabled":true}],"active_cooldowns":[{"zone":"default","provider":"p1","token_digest":"digest1","model_id":"m1","kind":"rate_limit","reason":"429","until":"2026-12-24T11:00:00Z","updated_at":"2026-12-24T10:00:00Z"}],"checks":[{"name":"db","status":"ok","detail":"reachable"}],"healthy":true}`
)

func newReadFixtureServer(rec *recorder) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.record(r)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/control/v1/status":
			_, _ = io.WriteString(w, statusFixture)
		case "/control/v1/providers":
			_, _ = io.WriteString(w, providersFixture)
		case "/control/v1/models":
			_, _ = io.WriteString(w, modelsFixture)
		case "/control/v1/zones":
			_, _ = io.WriteString(w, zonesFixture)
		case "/control/v1/requests":
			_, _ = io.WriteString(w, requestsFixture)
		case "/control/v1/doctor":
			_, _ = io.WriteString(w, doctorFixture)
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestReadServiceCalls(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	server := newReadFixtureServer(rec)
	defer server.Close()

	client, err := New(Config{BaseURL: server.URL + "/", Token: testToken})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := t.Context()

	status, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	wantStatus := llmdomain.StatusSnapshot{
		Version:          "1.2.3",
		LLM:              "veronica-llm",
		KeyStore:         "file",
		DB:               "sqlite",
		LogWriteFailures: 3,
		Zones: []llmdomain.ZoneSummary{
			{Name: "default", Default: true, Providers: []string{"p1", "p2"}, Aliases: []string{"fast"}},
		},
		Providers:        2,
		Models:           5,
		ActiveCooldowns:  1,
		ActiveZoneTokens: 4,
	}
	if !reflect.DeepEqual(status, wantStatus) {
		t.Errorf("Status() = %+v, want %+v", status, wantStatus)
	}

	providers, err := client.ListProviders(ctx)
	if err != nil {
		t.Fatalf("ListProviders: %v", err)
	}
	wantProviders := []llmdomain.ProviderSummary{
		{ID: "p1", Dialect: "anthropic", Zone: "default", Enabled: true},
		{ID: "p2", Dialect: "copilot", Zone: "eu", Enabled: false},
	}
	if !reflect.DeepEqual(providers, wantProviders) {
		t.Errorf("ListProviders() = %+v, want %+v", providers, wantProviders)
	}

	models, err := client.ListModels(ctx)
	if err != nil {
		t.Fatalf("ListModels: %v", err)
	}
	wantModels := []llmdomain.ModelSummary{
		{Provider: "p1", ModelID: "m1", DisplayName: "Model One", Zone: "default", Enabled: true},
	}
	if !reflect.DeepEqual(models, wantModels) {
		t.Errorf("ListModels() = %+v, want %+v", models, wantModels)
	}

	zones, err := client.ListZones(ctx)
	if err != nil {
		t.Fatalf("ListZones: %v", err)
	}
	wantZones := []llmdomain.ZoneSummary{
		{Name: "default", Default: true, Providers: []string{"p1"}, Aliases: []string{"fast"}},
		{Name: "eu", Default: false, Providers: []string{}, Aliases: []string{}},
	}
	if !reflect.DeepEqual(zones, wantZones) {
		t.Errorf("ListZones() = %+v, want %+v", zones, wantZones)
	}

	requests, err := client.RecentRequests(ctx, 7)
	if err != nil {
		t.Fatalf("RecentRequests: %v", err)
	}
	cost := 0.0123
	wantRequests := []llmdomain.RequestLog{{
		ID:                12,
		RequestID:         "req_1",
		AttemptIndex:      1,
		FallbackFrom:      "p0",
		UpstreamRequestID: "up1",
		Timestamp:         time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
		Zone:              "default",
		Provider:          "p1",
		Model:             "m1",
		StatusCode:        200,
		FailureClass:      llmdomain.FailureRateLimit,
		TTFTMs:            120,
		DurationMs:        450,
		InputTokens:       10,
		CachedInputTokens: 2,
		CacheWriteTokens:  3,
		OutputTokens:      20,
		ReasoningTokens:   1,
		InputUnreported:   true,
		OutputUnreported:  false,
		CostUSD:           &cost,
	}}
	if !reflect.DeepEqual(requests, wantRequests) {
		t.Errorf("RecentRequests() = %+v, want %+v", requests, wantRequests)
	}

	doctor, err := client.Doctor(ctx)
	if err != nil {
		t.Fatalf("Doctor: %v", err)
	}
	wantDoctor := llmdomain.DoctorReport{
		Version:          "1.2.3",
		ConfigPath:       "/etc/veronica/llm.yaml",
		LLM:              "veronica-llm",
		KeyStore:         "file",
		DB:               "sqlite",
		LogWriteFailures: 0,
		Zones: []llmdomain.ZoneSummary{
			{Name: "default", Default: true, Providers: []string{"p1"}, Aliases: []string{}},
		},
		Providers: []llmdomain.ProviderSummary{
			{ID: "p1", Dialect: "anthropic", Zone: "default", Enabled: true},
		},
		ActiveCooldowns: []llmdomain.Cooldown{{
			Zone:        "default",
			Provider:    "p1",
			TokenDigest: "digest1",
			ModelID:     "m1",
			Kind:        llmdomain.CooldownKindRateLimit,
			Reason:      "429",
			Until:       time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC),
			UpdatedAt:   time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
		}},
		Checks:  []llmdomain.DoctorCheck{{Name: "db", Status: "ok", Detail: "reachable"}},
		Healthy: true,
	}
	if !reflect.DeepEqual(doctor, wantDoctor) {
		t.Errorf("Doctor() = %+v, want %+v", doctor, wantDoctor)
	}

	got := rec.all()
	bearer := "Bearer " + testToken
	wantRecorded := []recordedRequest{
		{method: http.MethodGet, path: "/control/v1/status", escapedPath: "/control/v1/status", auth: bearer},
		{method: http.MethodGet, path: "/control/v1/providers", escapedPath: "/control/v1/providers", auth: bearer},
		{method: http.MethodGet, path: "/control/v1/models", escapedPath: "/control/v1/models", auth: bearer},
		{method: http.MethodGet, path: "/control/v1/zones", escapedPath: "/control/v1/zones", auth: bearer},
		{method: http.MethodGet, path: "/control/v1/requests", escapedPath: "/control/v1/requests", rawQuery: "limit=7", auth: bearer},
		{method: http.MethodGet, path: "/control/v1/doctor", escapedPath: "/control/v1/doctor", auth: bearer},
	}
	if !reflect.DeepEqual(got, wantRecorded) {
		t.Errorf("recorded requests = %+v, want %+v", got, wantRecorded)
	}
}

func TestControlServiceCalls(t *testing.T) {
	t.Parallel()

	const providerID = "prov/ider 1"
	providerJSON := `{"id":"prov/ider 1","dialect":"anthropic","zone":"default","enabled":true}`
	metadataJSON := `{"provider":"prov/ider 1","display_name":"Hugging Face","notes":"preferred","updated_at":"2026-12-24T10:00:00Z"}`
	modelJSON := `{"provider":"p1","model_id":"m1","display_name":"Model One","zone":"default","enabled":false}`

	rec := &recorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.record(r)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.EscapedPath() == "/control/v1/providers/prov%2Fider%201/toggle":
			_, _ = io.WriteString(w, providerJSON)
		case r.Method == http.MethodPost && r.URL.EscapedPath() == "/control/v1/providers/prov%2Fider%201/metadata":
			_, _ = io.WriteString(w, metadataJSON)
		case r.Method == http.MethodPost && r.URL.Path == "/control/v1/models/toggle":
			_, _ = io.WriteString(w, modelJSON)
		case r.Method == http.MethodPost && r.URL.Path == "/control/v1/cooldowns/clear":
			_, _ = io.WriteString(w, `{"cleared":3}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := New(Config{BaseURL: server.URL, Token: testToken})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := t.Context()

	provider, err := client.ToggleProvider(ctx, providerID, true)
	if err != nil {
		t.Fatalf("ToggleProvider: %v", err)
	}
	wantProvider := llmdomain.ProviderSummary{ID: providerID, Dialect: "anthropic", Zone: "default", Enabled: true}
	if !reflect.DeepEqual(provider, wantProvider) {
		t.Errorf("ToggleProvider() = %+v, want %+v", provider, wantProvider)
	}

	displayName := "Hugging Face"
	notes := "preferred"
	metadata, err := client.UpdateProviderMetadata(ctx, providerID, llmdomain.ProviderMetadataUpdate{
		DisplayName: &displayName,
		Notes:       &notes,
	})
	if err != nil {
		t.Fatalf("UpdateProviderMetadata: %v", err)
	}
	wantMetadata := llmdomain.ProviderMetadata{
		Provider:    providerID,
		DisplayName: "Hugging Face",
		Notes:       "preferred",
		UpdatedAt:   time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
	}
	if !reflect.DeepEqual(metadata, wantMetadata) {
		t.Errorf("UpdateProviderMetadata() = %+v, want %+v", metadata, wantMetadata)
	}

	empty := ""
	if _, err := client.UpdateProviderMetadata(ctx, providerID, llmdomain.ProviderMetadataUpdate{DisplayName: &empty}); err != nil {
		t.Fatalf("UpdateProviderMetadata(clear): %v", err)
	}

	model, err := client.ToggleModel(ctx, "p1", "m1", false)
	if err != nil {
		t.Fatalf("ToggleModel: %v", err)
	}
	wantModel := llmdomain.ModelSummary{Provider: "p1", ModelID: "m1", DisplayName: "Model One", Zone: "default", Enabled: false}
	if !reflect.DeepEqual(model, wantModel) {
		t.Errorf("ToggleModel() = %+v, want %+v", model, wantModel)
	}

	cleared, err := client.ClearCooldown(ctx, llmdomain.ClearCooldownRequest{
		Zone:        "default",
		Provider:    "p1",
		ModelID:     "m1",
		TokenDigest: "digest",
	})
	if err != nil {
		t.Fatalf("ClearCooldown: %v", err)
	}
	if cleared != 3 {
		t.Errorf("ClearCooldown() = %d, want 3", cleared)
	}

	got := rec.all()
	bearer := "Bearer " + testToken
	wantRecorded := []recordedRequest{
		{
			method:      http.MethodPost,
			path:        "/control/v1/providers/prov/ider 1/toggle",
			escapedPath: "/control/v1/providers/prov%2Fider%201/toggle",
			auth:        bearer,
			contentType: "application/json",
			body:        `{"enabled":true}`,
		},
		{
			method:      http.MethodPost,
			path:        "/control/v1/providers/prov/ider 1/metadata",
			escapedPath: "/control/v1/providers/prov%2Fider%201/metadata",
			auth:        bearer,
			contentType: "application/json",
			body:        `{"display_name":"Hugging Face","notes":"preferred"}`,
		},
		{
			method:      http.MethodPost,
			path:        "/control/v1/providers/prov/ider 1/metadata",
			escapedPath: "/control/v1/providers/prov%2Fider%201/metadata",
			auth:        bearer,
			contentType: "application/json",
			body:        `{"display_name":""}`,
		},
		{
			method:      http.MethodPost,
			path:        "/control/v1/models/toggle",
			escapedPath: "/control/v1/models/toggle",
			auth:        bearer,
			contentType: "application/json",
			body:        `{"provider":"p1","model":"m1","enabled":false}`,
		},
		{
			method:      http.MethodPost,
			path:        "/control/v1/cooldowns/clear",
			escapedPath: "/control/v1/cooldowns/clear",
			auth:        bearer,
			contentType: "application/json",
			body:        `{"zone":"default","provider":"p1","model_id":"m1","token_digest":"digest"}`,
		},
	}
	if !reflect.DeepEqual(got, wantRecorded) {
		t.Errorf("recorded requests = %+v, want %+v", got, wantRecorded)
	}
}

func TestAuthFlowCalls(t *testing.T) {
	t.Parallel()

	rec := &recorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.record(r)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/control/v1/login/copilot/start":
			_, _ = io.WriteString(w, `{"provider":"copilot","device_code":"dev-code","user_code":"ABCD-1234","verification_uri":"https://github.com/login/device","interval":5,"expires_in":900}`)
		case r.Method == http.MethodPost && r.URL.Path == "/control/v1/login/copilot/poll":
			_, _ = io.WriteString(w, `{"provider":"copilot","status":"complete","key_name":"copilot-key"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := New(Config{BaseURL: server.URL, Token: testToken})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := t.Context()

	start, err := client.StartCopilotLogin(ctx, "copilot")
	if err != nil {
		t.Fatalf("StartCopilotLogin: %v", err)
	}
	wantStart := llmdomain.CopilotLoginStart{
		Provider:        "copilot",
		DeviceCode:      "dev-code",
		UserCode:        "ABCD-1234",
		VerificationURI: "https://github.com/login/device",
		Interval:        5,
		ExpiresIn:       900,
	}
	if !reflect.DeepEqual(start, wantStart) {
		t.Errorf("StartCopilotLogin() = %+v, want %+v", start, wantStart)
	}

	poll, err := client.PollCopilotLogin(ctx, "copilot", "dev-code")
	if err != nil {
		t.Fatalf("PollCopilotLogin: %v", err)
	}
	wantPoll := llmdomain.CopilotLoginPoll{
		Provider: "copilot",
		Status:   llmdomain.CopilotLoginComplete,
		KeyName:  "copilot-key",
	}
	if !reflect.DeepEqual(poll, wantPoll) {
		t.Errorf("PollCopilotLogin() = %+v, want %+v", poll, wantPoll)
	}

	got := rec.all()
	bearer := "Bearer " + testToken
	wantRecorded := []recordedRequest{
		{
			method:      http.MethodPost,
			path:        "/control/v1/login/copilot/start",
			escapedPath: "/control/v1/login/copilot/start",
			auth:        bearer,
			contentType: "application/json",
			body:        `{"provider":"copilot"}`,
		},
		{
			method:      http.MethodPost,
			path:        "/control/v1/login/copilot/poll",
			escapedPath: "/control/v1/login/copilot/poll",
			auth:        bearer,
			contentType: "application/json",
			body:        `{"provider":"copilot","device_code":"dev-code"}`,
		},
	}
	if !reflect.DeepEqual(got, wantRecorded) {
		t.Errorf("recorded requests = %+v, want %+v", got, wantRecorded)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type trackingBody struct {
	reader io.Reader
	mu     sync.Mutex
	closed bool
}

func (b *trackingBody) Read(p []byte) (int, error) {
	return b.reader.Read(p)
}

func (b *trackingBody) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	return nil
}

func (b *trackingBody) isClosed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}

func newStubClient(t *testing.T, status int, body string) (*Client, *trackingBody) {
	t.Helper()
	tracked := &trackingBody{reader: strings.NewReader(body)}
	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: status,
			Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
			Header:     make(http.Header),
			Body:       tracked,
			Request:    req,
		}, nil
	})}
	client, err := New(Config{BaseURL: "http://127.0.0.1:9092", Token: testToken, HTTPClient: httpClient})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return client, tracked
}

func TestErrorMappingAndBodyCap(t *testing.T) {
	t.Parallel()

	t.Run("json error envelope by status", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			status int
			name   string
			want   string
		}{
			{http.StatusUnauthorized, "401", "control API: 401 Unauthorized: nope"},
			{http.StatusNotFound, "404", "control API: 404 Not Found: nope"},
			{http.StatusInternalServerError, "500", "control API: 500 Internal Server Error: nope"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, `{"error":"nope"}`)
				}))
				defer server.Close()

				client, err := New(Config{BaseURL: server.URL, Token: testToken})
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				if _, err := client.Status(t.Context()); err == nil || err.Error() != tc.want {
					t.Fatalf("Status() error = %v, want %q", err, tc.want)
				}
			})
		}
	})

	t.Run("non json error body uses fixed message", func(t *testing.T) {
		t.Parallel()
		bodies := []string{
			"raw upstream secret body",
			`{"message":"not the envelope"}`,
			`{"error":""}`,
			`{"error":123}`,
			"",
		}
		for _, body := range bodies {
			t.Run(body, func(t *testing.T) {
				t.Parallel()
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, body)
				}))
				defer server.Close()

				client, err := New(Config{BaseURL: server.URL, Token: testToken})
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				_, err = client.Status(t.Context())
				want := "control API: 502 Bad Gateway: request failed"
				if err == nil || err.Error() != want {
					t.Fatalf("Status() error = %v, want %q", err, want)
				}
				if strings.Contains(err.Error(), "raw upstream secret body") {
					t.Fatal("error echoed raw response body")
				}
			})
		}
	})

	t.Run("oversized success body errors", func(t *testing.T) {
		t.Parallel()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"version":"`+strings.Repeat("a", 4<<20)+`"}`)
		}))
		defer server.Close()

		client, err := New(Config{BaseURL: server.URL, Token: testToken})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = client.Status(t.Context())
		if err == nil || !strings.Contains(err.Error(), "too large") {
			t.Fatalf("Status() error = %v, want body too large error", err)
		}
		if strings.Contains(err.Error(), strings.Repeat("a", 32)) {
			t.Fatal("error leaked response body")
		}
	})

	t.Run("malformed success json errors", func(t *testing.T) {
		t.Parallel()
		client, tracked := newStubClient(t, http.StatusOK, `{"version":`)
		_, err := client.Status(t.Context())
		if err == nil || !strings.Contains(err.Error(), "decode response") {
			t.Fatalf("Status() error = %v, want decode error", err)
		}
		if !tracked.isClosed() {
			t.Fatal("response body was not closed")
		}
	})

	t.Run("closes response body on every path", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name    string
			status  int
			body    string
			wantErr bool
		}{
			{"success", http.StatusOK, `{"version":"1.2.3"}`, false},
			{"error status", http.StatusUnauthorized, `{"error":"nope"}`, true},
			{"malformed success", http.StatusOK, `{bad`, true},
			{"oversized success", http.StatusOK, strings.Repeat("x", 4<<20+1), true},
			{"oversized error", http.StatusInternalServerError, strings.Repeat("x", 4<<20+1), true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				client, tracked := newStubClient(t, tc.status, tc.body)
				_, err := client.Status(t.Context())
				if (err != nil) != tc.wantErr {
					t.Fatalf("Status() error = %v, wantErr %v", err, tc.wantErr)
				}
				if !tracked.isClosed() {
					t.Fatal("response body was not closed")
				}
			})
		}
	})
}

func TestSubscribeEventsParsesSSEAndIgnoresComments(t *testing.T) {
	t.Parallel()

	t.Run("parses events and ignores comments", func(t *testing.T) {
		t.Parallel()
		ev1 := llmdomain.RequestEvent{
			RequestID:    "req_1",
			AttemptIndex: 0,
			Timestamp:    time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
			Zone:         "default",
			Provider:     "p1",
			Model:        "m1",
			StatusCode:   200,
			TTFTMs:       50,
			DurationMs:   200,
			InputTokens:  10,
			OutputTokens: 20,
		}
		ev2 := llmdomain.RequestEvent{
			RequestID:        "req_2",
			AttemptIndex:     1,
			FallbackFrom:     "p1",
			Timestamp:        time.Date(2026, 12, 24, 10, 0, 1, 0, time.UTC),
			Zone:             "eu",
			Provider:         "p2",
			Model:            "m2",
			StatusCode:       429,
			FailureClass:     llmdomain.FailureRateLimit,
			InputUnreported:  true,
			OutputUnreported: false,
		}
		payload1, err := json.Marshal(ev1)
		if err != nil {
			t.Fatalf("marshal ev1: %v", err)
		}
		payload2, err := json.Marshal(ev2)
		if err != nil {
			t.Fatalf("marshal ev2: %v", err)
		}

		rec := &recorder{}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rec.record(r)
			flusher, ok := w.(http.Flusher)
			if !ok {
				http.Error(w, "streaming unsupported", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, ": ping\n\n")
			flusher.Flush()
			_, _ = fmt.Fprintf(w, "data: %s\n\n", payload1)
			flusher.Flush()
			_, _ = io.WriteString(w, ": heartbeat\n\n")
			flusher.Flush()
			_, _ = fmt.Fprintf(w, "data: %s\n\n", payload2)
			flusher.Flush()
		}))
		defer server.Close()

		client, err := New(Config{BaseURL: server.URL, Token: testToken})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		events, err := client.SubscribeEvents(t.Context())
		if err != nil {
			t.Fatalf("SubscribeEvents: %v", err)
		}
		if events == nil {
			t.Fatal("SubscribeEvents channel = nil, want channel")
		}

		var got []llmdomain.RequestEvent
		for event := range events {
			got = append(got, event)
		}
		want := []llmdomain.RequestEvent{ev1, ev2}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("events = %+v, want %+v", got, want)
		}

		recorded := rec.all()
		if len(recorded) != 1 {
			t.Fatalf("recorded requests = %d, want 1", len(recorded))
		}
		req := recorded[0]
		if req.method != http.MethodGet || req.path != "/control/v1/events" || req.auth != "Bearer "+testToken || req.accept != "text/event-stream" {
			t.Errorf("event request = %+v, want GET /control/v1/events with bearer and Accept: text/event-stream", req)
		}
	})

	t.Run("accumulates multiple data lines and ignores other fields", func(t *testing.T) {
		t.Parallel()
		want := llmdomain.RequestEvent{
			RequestID:    "req_multi",
			Timestamp:    time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC),
			Zone:         "default",
			Provider:     "p1",
			Model:        "m1",
			StatusCode:   503,
			DurationMs:   75,
			FailureClass: llmdomain.FailureTransient,
		}
		indented, err := json.MarshalIndent(want, "", " ")
		if err != nil {
			t.Fatalf("marshal event: %v", err)
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			flusher, ok := w.(http.Flusher)
			if !ok {
				http.Error(w, "streaming unsupported", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "event: request\nid: 7\n")
			for line := range strings.SplitSeq(string(indented), "\n") {
				_, _ = fmt.Fprintf(w, "data: %s\n", line)
			}
			_, _ = io.WriteString(w, "\n")
			flusher.Flush()
		}))
		defer server.Close()

		client, err := New(Config{BaseURL: server.URL, Token: testToken})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		events, err := client.SubscribeEvents(t.Context())
		if err != nil {
			t.Fatalf("SubscribeEvents: %v", err)
		}
		var got []llmdomain.RequestEvent
		for event := range events {
			got = append(got, event)
		}
		if !reflect.DeepEqual(got, []llmdomain.RequestEvent{want}) {
			t.Errorf("events = %+v, want [%+v]", got, want)
		}
	})

	t.Run("cancel closes channel and server sees cancellation", func(t *testing.T) {
		t.Parallel()
		release := make(chan struct{})
		headersSent := make(chan struct{})
		handlerDone := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			flusher, ok := w.(http.Flusher)
			if !ok {
				http.Error(w, "streaming unsupported", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, ": connected\n\n")
			flusher.Flush()
			close(headersSent)
			select {
			case <-r.Context().Done():
			case <-release:
			}
			close(handlerDone)
		}))
		defer func() {
			close(release)
			server.Close()
		}()

		client, err := New(Config{BaseURL: server.URL, Token: testToken})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		events, err := client.SubscribeEvents(ctx)
		if err != nil {
			t.Fatalf("SubscribeEvents: %v", err)
		}
		select {
		case <-headersSent:
		case <-time.After(5 * time.Second):
			t.Fatal("server did not send SSE headers")
		}

		cancel()
		select {
		case _, ok := <-events:
			if ok {
				t.Fatal("received event after cancel, want closed channel")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("events channel did not close after cancel")
		}
		select {
		case <-handlerDone:
		case <-time.After(5 * time.Second):
			t.Fatal("server handler did not observe request cancellation")
		}
	})

	t.Run("initial 401 returns error synchronously", func(t *testing.T) {
		t.Parallel()
		rec := &recorder{}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rec.record(r)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"unauthorized"}`)
		}))
		defer server.Close()

		client, err := New(Config{BaseURL: server.URL, Token: testToken})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		events, err := client.SubscribeEvents(t.Context())
		if err == nil {
			t.Fatal("SubscribeEvents error = nil, want 401 error")
		}
		if events != nil {
			t.Fatalf("SubscribeEvents channel = %v, want nil", events)
		}
		want := "control API: 401 Unauthorized: unauthorized"
		if err.Error() != want {
			t.Errorf("SubscribeEvents error = %q, want %q", err, want)
		}
		if strings.Contains(err.Error(), testToken) {
			t.Fatal("error leaked bearer token")
		}
		recorded := rec.all()
		if len(recorded) != 1 || recorded[0].auth != "Bearer "+testToken || recorded[0].accept != "text/event-stream" {
			t.Errorf("event request = %+v, want bearer and Accept: text/event-stream", recorded)
		}
	})

	t.Run("initial error closes body and uses fixed fallback", func(t *testing.T) {
		t.Parallel()
		client, tracked := newStubClient(t, http.StatusServiceUnavailable, "upstream exploded")
		events, err := client.SubscribeEvents(t.Context())
		if err == nil || err.Error() != "control API: 503 Service Unavailable: request failed" {
			t.Fatalf("SubscribeEvents error = %v, want fixed 503 error", err)
		}
		if events != nil {
			t.Fatalf("SubscribeEvents channel = %v, want nil", events)
		}
		if !tracked.isClosed() {
			t.Fatal("response body was not closed")
		}
	})

	t.Run("malformed JSON closes channel", func(t *testing.T) {
		t.Parallel()
		release := make(chan struct{})
		handlerDone := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			flusher, ok := w.(http.Flusher)
			if !ok {
				http.Error(w, "streaming unsupported", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, ": connected\n\n")
			flusher.Flush()
			_, _ = io.WriteString(w, "data: {not-json}\n\n")
			flusher.Flush()
			select {
			case <-r.Context().Done():
			case <-release:
			}
			close(handlerDone)
		}))
		defer func() {
			close(release)
			server.Close()
		}()

		client, err := New(Config{BaseURL: server.URL, Token: testToken})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		events, err := client.SubscribeEvents(t.Context())
		if err != nil {
			t.Fatalf("SubscribeEvents: %v", err)
		}
		select {
		case _, ok := <-events:
			if ok {
				t.Fatal("received event from malformed JSON, want closed channel")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("events channel did not close on malformed JSON")
		}
		select {
		case <-handlerDone:
		case <-time.After(5 * time.Second):
			t.Fatal("server handler did not observe disconnect after malformed JSON")
		}
	})
}
