package githubcopilot

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

var testInstant = time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

const testModelsBody = `{"data":[{"id":"claude-sonnet","display_name":"Claude Sonnet","supported_endpoints":["/v1/messages"]}]}`

var defaultUpstreamHosts = []string{"api.github.com", "api.githubcopilot.com"}

type capturedRequest struct {
	method string
	path   string
	host   string
	header http.Header
	body   string
}

func captureRequest(r *http.Request) capturedRequest {
	body, _ := io.ReadAll(r.Body)
	return capturedRequest{
		method: r.Method,
		path:   r.URL.Path,
		host:   r.Host,
		header: r.Header.Clone(),
		body:   string(body),
	}
}

func writeJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

func readBodyClose(t *testing.T, resp *llmdomain.UpstreamResponse) string {
	t.Helper()
	if resp == nil || resp.Body == nil {
		return ""
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("close response body: %v", err)
	}
	return string(body)
}

type fakeSecretStore struct {
	mu           sync.Mutex
	secret       []byte
	err          error
	lastReturned []byte
}

func (f *fakeSecretStore) PutSecret(context.Context, string, string, []byte) error { return nil }

func (f *fakeSecretStore) GetSecret(ctx context.Context, _, _ string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	f.lastReturned = append([]byte(nil), f.secret...)
	return f.lastReturned, nil
}

func (f *fakeSecretStore) ListSecrets(context.Context) ([]llmdomain.SecretMetadata, error) {
	return nil, nil
}

func (f *fakeSecretStore) DeleteSecret(context.Context, string, string) error { return nil }

func (f *fakeSecretStore) returnedSecret() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastReturned
}

func (f *fakeSecretStore) setError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *fakeSecretStore) clearSecret() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.secret = nil
}

func assertCleared(t *testing.T, buf []byte) {
	t.Helper()
	for i, b := range buf {
		if b != 0 {
			t.Fatalf("secret byte %d not cleared: %d", i, b)
		}
	}
}

type rewriteTransport struct {
	routes map[string]*url.URL
	next   http.RoundTripper
}

func (t *rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	target, ok := t.routes[req.URL.Hostname()]
	if !ok {
		return nil, errors.New("unexpected upstream host")
	}
	clone := req.Clone(req.Context())
	clone.Host = req.URL.Host
	clone.URL.Scheme = target.Scheme
	clone.URL.Host = target.Host
	next := t.next
	if next == nil {
		next = http.DefaultTransport
	}
	return next.RoundTrip(clone)
}

func newRewriteClient(t *testing.T, srv *httptest.Server, hosts ...string) *http.Client {
	t.Helper()
	target, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}
	routes := make(map[string]*url.URL, len(hosts))
	for _, host := range hosts {
		routes[host] = target
	}
	return &http.Client{Transport: &rewriteTransport{routes: routes, next: srv.Client().Transport}}
}

func newProviderWithHosts(t *testing.T, srv *httptest.Server, secret string, hosts []string, mutate func(*Config)) (*Provider, *fakeSecretStore) {
	t.Helper()
	store := &fakeSecretStore{secret: []byte(secret)}
	client := newRewriteClient(t, srv, hosts...)
	cfg := Config{
		ID:           "copilot",
		Zone:         "work",
		SecretKey:    "api_key",
		SecretStore:  store,
		StreamClient: client,
		UnaryClient:  client,
		Now:          func() time.Time { return testInstant },
	}
	if mutate != nil {
		mutate(&cfg)
	}
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return p, store
}

func newDefaultProvider(t *testing.T, srv *httptest.Server, secret string, mutate func(*Config)) (*Provider, *fakeSecretStore) {
	t.Helper()
	return newProviderWithHosts(t, srv, secret, defaultUpstreamHosts, mutate)
}

func assertAuthFailureResponse(t *testing.T, resp *llmdomain.UpstreamResponse, hint string) {
	t.Helper()
	if resp == nil {
		t.Fatal("response = nil, want auth failure response")
	}
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", resp.StatusCode)
	}
	if resp.Failure == nil {
		t.Fatal("failure = nil, want auth failure")
	}
	if resp.Failure.Class != llmdomain.FailureAuthInvalid {
		t.Errorf("failure class = %q, want %q", resp.Failure.Class, llmdomain.FailureAuthInvalid)
	}
	if resp.Failure.Hint != hint {
		t.Errorf("failure hint = %q, want %q", resp.Failure.Hint, hint)
	}
	if len(resp.Header) != 0 {
		t.Errorf("response headers = %v, want empty", resp.Header)
	}
	if body := readBodyClose(t, resp); body != "" {
		t.Errorf("response body = %q, want empty", body)
	}
}

func validConfig() Config {
	return Config{
		ID:           "copilot",
		Zone:         "work",
		SecretKey:    "api_key",
		SecretStore:  &fakeSecretStore{},
		StreamClient: http.DefaultClient,
		UnaryClient:  http.DefaultClient,
	}
}

func TestConfigValidationAndDefaults(t *testing.T) {
	t.Parallel()

	invalid := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{name: "empty id", mutate: func(c *Config) { c.ID = "" }, want: "ID must not be empty"},
		{name: "invalid zone", mutate: func(c *Config) { c.Zone = "BAD" }, want: "invalid zone"},
		{name: "empty clone zone", mutate: func(c *Config) { c.Zone = "" }, want: "invalid zone"},
		{name: "empty secret key", mutate: func(c *Config) { c.SecretKey = "" }, want: "SecretKey must not be empty"},
		{name: "nil secret store", mutate: func(c *Config) { c.SecretStore = nil }, want: "SecretStore must not be nil"},
		{name: "nil stream client", mutate: func(c *Config) { c.StreamClient = nil }, want: "StreamClient must not be nil"},
		{name: "nil unary client", mutate: func(c *Config) { c.UnaryClient = nil }, want: "UnaryClient must not be nil"},
		{name: "invalid github host", mutate: func(c *Config) { c.GitHubHost = "evil.com" }, want: "GitHubHost is not supported"},
		{name: "nested ghe host", mutate: func(c *Config) { c.GitHubHost = "sub.acme.ghe.com" }, want: "GitHubHost is not supported"},
		{name: "uppercase ghe host", mutate: func(c *Config) { c.GitHubHost = "ACME.ghe.com" }, want: "GitHubHost is not supported"},
		{name: "ghe suffix trick", mutate: func(c *Config) { c.GitHubHost = "acme.ghe.com.evil" }, want: "GitHubHost is not supported"},
	}

	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg := validConfig()
			tc.mutate(&cfg)
			if _, err := New(cfg); err == nil {
				t.Fatal("New() error = nil, want validation error")
			} else if !strings.Contains(err.Error(), tc.want) || !strings.HasPrefix(err.Error(), "githubcopilot: ") {
				t.Errorf("New() error = %q, want prefix and substring %q", err.Error(), tc.want)
			}
		})
	}

	t.Run("defaults to github.com and time.Now", func(t *testing.T) {
		t.Parallel()

		p, err := New(validConfig())
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		if p.ID() != "copilot" || p.Dialect() != Dialect || p.Zone() != llmdomain.Zone("work") {
			t.Errorf("identity = (%q, %q, %q), want (copilot, %q, work)", p.ID(), p.Dialect(), p.Zone(), Dialect)
		}
		if p.githubHost != "github.com" {
			t.Errorf("githubHost = %q, want github.com", p.githubHost)
		}
		if p.githubAPIBase != defaultGitHubAPIBase {
			t.Errorf("githubAPIBase = %q, want %q", p.githubAPIBase, defaultGitHubAPIBase)
		}
		if p.defaultEndpointBase != defaultCopilotAPIBase {
			t.Errorf("defaultEndpointBase = %q, want %q", p.defaultEndpointBase, defaultCopilotAPIBase)
		}
		if p.now == nil || p.now().IsZero() {
			t.Fatal("now not defaulted to time.Now")
		}
	})

	t.Run("ghe host derives api and copilot endpoints", func(t *testing.T) {
		t.Parallel()

		cfg := validConfig()
		cfg.GitHubHost = "acme.ghe.com"
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		if p.githubHost != "acme.ghe.com" {
			t.Errorf("githubHost = %q, want acme.ghe.com", p.githubHost)
		}
		if p.githubAPIBase != "https://api.acme.ghe.com" {
			t.Errorf("githubAPIBase = %q, want https://api.acme.ghe.com", p.githubAPIBase)
		}
		if p.defaultEndpointBase != "https://copilot-api.acme.ghe.com" {
			t.Errorf("defaultEndpointBase = %q, want https://copilot-api.acme.ghe.com", p.defaultEndpointBase)
		}
	})
}

func TestRejectsClassicAndAppTokensNoDial(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		secret string
	}{
		{name: "classic ghp token", secret: "ghp_classic_secret"},
		{name: "app ghs token", secret: "ghs_app_secret"},
		{name: "unknown prefix", secret: "random-token-secret"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)

			p, store := newDefaultProvider(t, srv, tc.secret, nil)
			resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
				Model:  "claude-sonnet",
				Header: http.Header{"Accept": []string{"text/event-stream"}},
				Body:   []byte(`{"model":"claude-sonnet","messages":[{"role":"user","content":"hi"}]}`),
			})
			if err != nil {
				t.Fatalf("Messages() error = %v", err)
			}
			assertAuthFailureResponse(t, resp, "unsupported GitHub token type")
			if got := hits.Load(); got != 0 {
				t.Fatalf("upstream hits = %d, want 0", got)
			}
			if strings.Contains(resp.Failure.Hint, tc.secret) {
				t.Errorf("failure hint leaked token: %q", resp.Failure.Hint)
			}
			assertCleared(t, store.returnedSecret())

			digest, err := p.CredentialDigest(t.Context())
			if err == nil || digest != "" {
				t.Fatalf("CredentialDigest() = (%q, %v), want (\"\", error)", digest, err)
			}
			if strings.Contains(err.Error(), tc.secret) {
				t.Errorf("CredentialDigest() error leaked token: %q", err.Error())
			}
			if _, err := p.ListModels(t.Context()); err == nil || strings.Contains(err.Error(), tc.secret) {
				t.Fatalf("ListModels() error = %v, want error without token", err)
			}
			if err := p.RefreshToken(t.Context()); err == nil || strings.Contains(err.Error(), tc.secret) {
				t.Fatalf("RefreshToken() error = %v, want error without token", err)
			}
			if got := hits.Load(); got != 0 {
				t.Fatalf("upstream hits after credential calls = %d, want 0", got)
			}
		})
	}
}

func TestMissingAndStoreErrorCredentials(t *testing.T) {
	t.Parallel()

	t.Run("missing secret returns auth failure without dial", func(t *testing.T) {
		t.Parallel()

		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)

		p, store := newDefaultProvider(t, srv, "github_pat_unused", nil)
		store.setError(llmdomain.ErrSecretNotFound)
		resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
			Model: "claude-sonnet",
			Body:  []byte(`{"messages":[]}`),
		})
		if err != nil {
			t.Fatalf("Messages() error = %v", err)
		}
		assertAuthFailureResponse(t, resp, "credential missing for provider copilot")
		if digest, err := p.CredentialDigest(t.Context()); err == nil || digest != "" {
			t.Errorf("CredentialDigest() = (%q, %v), want empty and error", digest, err)
		}
		if _, err := p.ListModels(t.Context()); err == nil {
			t.Error("ListModels() error = nil, want missing credential error")
		}
		if err := p.RefreshToken(t.Context()); err == nil {
			t.Error("RefreshToken() error = nil, want missing credential error")
		}
		if got := hits.Load(); got != 0 {
			t.Fatalf("upstream hits = %d, want 0", got)
		}
	})

	t.Run("empty secret returns auth failure without dial", func(t *testing.T) {
		t.Parallel()

		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
		}))
		t.Cleanup(srv.Close)

		p, store := newDefaultProvider(t, srv, "removed", nil)
		store.clearSecret()
		resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
			Model: "claude-sonnet",
			Body:  []byte(`{"messages":[]}`),
		})
		if err != nil {
			t.Fatalf("Messages() error = %v", err)
		}
		assertAuthFailureResponse(t, resp, "credential missing for provider copilot")
		if got := hits.Load(); got != 0 {
			t.Fatalf("upstream hits = %d, want 0", got)
		}
	})

	t.Run("secret store error propagates without dial", func(t *testing.T) {
		t.Parallel()

		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
		}))
		t.Cleanup(srv.Close)

		p, store := newDefaultProvider(t, srv, "github_pat_unused", nil)
		store.setError(errors.New("store closed"))
		resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
			Model: "claude-sonnet",
			Body:  []byte(`{"messages":[]}`),
		})
		if err == nil {
			t.Fatal("Messages() error = nil, want store error")
		}
		if resp != nil {
			t.Errorf("Messages() response = %#v, want nil", resp)
		}
		if !strings.Contains(err.Error(), "load credential for provider copilot") || !strings.Contains(err.Error(), "store closed") {
			t.Errorf("Messages() error = %q, want wrapped store error", err.Error())
		}
		if _, err := p.CredentialDigest(t.Context()); err == nil {
			t.Error("CredentialDigest() error = nil, want store error")
		}
		if _, err := p.ListModels(t.Context()); err == nil {
			t.Error("ListModels() error = nil, want store error")
		}
		if err := p.RefreshToken(t.Context()); err == nil {
			t.Error("RefreshToken() error = nil, want store error")
		}
		if got := hits.Load(); got != 0 {
			t.Fatalf("upstream hits = %d, want 0", got)
		}
	})

	t.Run("credential digest and refresh resolve without dial", func(t *testing.T) {
		t.Parallel()

		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
		}))
		t.Cleanup(srv.Close)

		const secret = "github_pat_digest_secret"
		p, store := newDefaultProvider(t, srv, secret, nil)
		digest, err := p.CredentialDigest(t.Context())
		if err != nil {
			t.Fatalf("CredentialDigest() error = %v", err)
		}
		if want := llmdomain.DigestToken([]byte(secret)); digest != want {
			t.Errorf("CredentialDigest() = %q, want %q", digest, want)
		}
		assertCleared(t, store.returnedSecret())

		if err := p.RefreshToken(t.Context()); err != nil {
			t.Fatalf("RefreshToken() error = %v", err)
		}
		assertCleared(t, store.returnedSecret())
		if got := hits.Load(); got != 0 {
			t.Fatalf("upstream hits = %d, want 0", got)
		}
	})
}

func spoofedHeader() http.Header {
	h := http.Header{}
	h.Set("Accept", "text/event-stream")
	h.Set("Anthropic-Version", "2023-06-01")
	h.Set("Anthropic-Beta", "beta-1")
	h.Set("X-Client-Request-Id", "client\r\n-injected")
	h.Set("Traceparent", "00-abc-def-01")
	h.Set("Tracestate", "vendor=value")
	h.Set("B3", "abc-def-1")
	h.Set("X-B3-Traceid", "abc")
	h.Set("X-B3-Spanid", "def")
	h.Set("X-B3-Sampled", "1")
	h.Set("X-B3-Flags", "0")
	h.Set("Editor-Version", "spoofed/1")
	h.Set("Editor-Plugin-Version", "spoofed-plugin/1")
	h.Set("Copilot-Integration-Id", "spoofed")
	h.Set("User-Agent", "spoofed-agent")
	h.Set("Openai-Intent", "spoofed")
	h.Set("X-GitHub-Api-Version", "1999-01-01")
	h.Set("X-Request-Id", "spoofed-req")
	h.Set("X-Initiator", "spoofed")
	h.Set("Copilot-Vision-Request", "true")
	h.Set("Authorization", "Bearer spoofed")
	h.Set("X-Api-Key", "spoofed-key")
	h.Set("X-Dropped", "drop")
	return h
}

func assertProtectedHeaders(t *testing.T, got capturedRequest, wantInitiator, wantVision, wantIntegrationID, wantAuthorization string) {
	t.Helper()
	if got.header.Get("Copilot-Integration-Id") != wantIntegrationID {
		t.Errorf("Copilot-Integration-Id = %q, want %q", got.header.Get("Copilot-Integration-Id"), wantIntegrationID)
	}
	if got.header.Get("Editor-Version") != editorVersion {
		t.Errorf("Editor-Version = %q, want %q", got.header.Get("Editor-Version"), editorVersion)
	}
	if got.header.Get("Editor-Plugin-Version") != editorPluginVersion {
		t.Errorf("Editor-Plugin-Version = %q, want %q", got.header.Get("Editor-Plugin-Version"), editorPluginVersion)
	}
	if got.header.Get("User-Agent") != copilotUserAgent {
		t.Errorf("User-Agent = %q, want %q", got.header.Get("User-Agent"), copilotUserAgent)
	}
	if got.header.Get("Openai-Intent") != "conversation-panel" {
		t.Errorf("Openai-Intent = %q, want conversation-panel", got.header.Get("Openai-Intent"))
	}
	if got.header.Get("X-GitHub-Api-Version") != gitHubAPIVersion {
		t.Errorf("X-GitHub-Api-Version = %q, want %q", got.header.Get("X-GitHub-Api-Version"), gitHubAPIVersion)
	}
	requestID := got.header.Get("X-Request-Id")
	if !strings.HasPrefix(requestID, "req_") || len(requestID) <= len("req_") || requestID == "spoofed-req" {
		t.Errorf("X-Request-Id = %q, want fresh req_ prefixed value", requestID)
	}
	if got.header.Get("X-Initiator") != wantInitiator {
		t.Errorf("X-Initiator = %q, want %q", got.header.Get("X-Initiator"), wantInitiator)
	}
	if got.header.Get("Authorization") != wantAuthorization {
		t.Errorf("Authorization = %q, want %q", got.header.Get("Authorization"), wantAuthorization)
	}
	if values := got.header.Values("Authorization"); len(values) != 1 {
		t.Errorf("Authorization values = %v, want exactly 1", values)
	}
	if wantVision == "true" {
		if got.header.Get("Copilot-Vision-Request") != "true" {
			t.Errorf("Copilot-Vision-Request = %q, want true", got.header.Get("Copilot-Vision-Request"))
		}
	} else if values := got.header.Values("Copilot-Vision-Request"); len(values) != 0 {
		t.Errorf("Copilot-Vision-Request = %v, want absent", values)
	}
}

func assertAllowlistedHeaders(t *testing.T, got capturedRequest) {
	t.Helper()
	want := map[string]string{
		"Accept":              "text/event-stream",
		"Anthropic-Version":   "2023-06-01",
		"Anthropic-Beta":      "beta-1",
		"X-Client-Request-Id": "client-injected",
		"Traceparent":         "00-abc-def-01",
		"Tracestate":          "vendor=value",
		"B3":                  "abc-def-1",
		"X-B3-Traceid":        "abc",
		"X-B3-Spanid":         "def",
		"X-B3-Sampled":        "1",
		"X-B3-Flags":          "0",
	}
	for name, value := range want {
		if got := got.header.Get(name); got != value {
			t.Errorf("%s = %q, want %q", name, got, value)
		}
	}
	for _, name := range []string{"X-Api-Key", "X-Dropped"} {
		if value := got.header.Get(name); value != "" {
			t.Errorf("%s = %q, want dropped", name, value)
		}
	}
}

func TestProtectedHeadersAndInitiatorVision(t *testing.T) {
	t.Parallel()

	modelsCh := make(chan capturedRequest, 1)
	messagesCh := make(chan capturedRequest, 8)
	var userHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/copilot_internal/user":
			userHits.Add(1)
			writeJSON(w, `{"copilot_plan":"individual","access_type_sku":"copilot_pro","endpoints":{"api":"https://api.githubcopilot.com"}}`)
		case "/models":
			modelsCh <- captureRequest(r)
			writeJSON(w, testModelsBody)
		case "/v1/messages":
			messagesCh <- captureRequest(r)
			writeJSON(w, `{"ok":true}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	const secret = "github_pat_header_secret"
	p, store := newDefaultProvider(t, srv, secret, nil)

	cases := []struct {
		name          string
		body          string
		wantInitiator string
		wantVision    string
	}{
		{
			name:          "user message with spoofed protected headers",
			body:          `{"messages":[{"role":"user","content":"hi"}]}`,
			wantInitiator: "user",
			wantVision:    "",
		},
		{
			name:          "last assistant role becomes agent",
			body:          `{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"}]}`,
			wantInitiator: "agent",
			wantVision:    "",
		},
		{
			name:          "image content sets vision",
			body:          `{"messages":[{"role":"user","content":[{"type":"text","text":"what"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"abc"}}]}]}`,
			wantInitiator: "user",
			wantVision:    "true",
		},
		{
			name:          "text array without image does not set vision",
			body:          `{"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`,
			wantInitiator: "user",
			wantVision:    "",
		},
		{
			name:          "malformed body defaults agent",
			body:          `not-json`,
			wantInitiator: "agent",
			wantVision:    "",
		},
		{
			name:          "empty messages defaults agent",
			body:          `{"messages":[]}`,
			wantInitiator: "agent",
			wantVision:    "",
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
				Model:  "claude-sonnet",
				Header: spoofedHeader(),
				Body:   []byte(tc.body),
			})
			if err != nil {
				t.Fatalf("Messages() error = %v", err)
			}
			if resp.StatusCode != http.StatusOK || resp.Failure != nil {
				t.Fatalf("Messages() = status %d failure %#v, want 200 nil", resp.StatusCode, resp.Failure)
			}
			if body := readBodyClose(t, resp); body != `{"ok":true}` {
				t.Errorf("response body = %q, want ok", body)
			}
			got := <-messagesCh
			if got.method != http.MethodPost || got.path != "/v1/messages" || got.host != "api.githubcopilot.com" {
				t.Errorf("upstream request = %s %s host %q, want POST /v1/messages host api.githubcopilot.com",
					got.method, got.path, got.host)
			}
			if got.body != tc.body {
				t.Errorf("upstream body = %q, want %q", got.body, tc.body)
			}
			if contentType := got.header.Get("Content-Type"); contentType != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", contentType)
			}
			assertProtectedHeaders(t, got, tc.wantInitiator, tc.wantVision, integrationIDPat, "Bearer "+secret)
			if i == 0 {
				assertAllowlistedHeaders(t, got)
			}
		})
	}

	t.Run("preserves sanitized client content type", func(t *testing.T) {
		header := http.Header{}
		header.Set("Content-Type", "application/json; charset=utf-8")
		header.Set("Editor-Version", "spoofed/1")
		resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
			Model:  "claude-sonnet",
			Header: header,
			Body:   []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
		})
		if err != nil {
			t.Fatalf("Messages() error = %v", err)
		}
		if resp.StatusCode != http.StatusOK || resp.Failure != nil {
			t.Fatalf("Messages() = status %d failure %#v, want 200 nil", resp.StatusCode, resp.Failure)
		}
		_ = readBodyClose(t, resp)
		got := <-messagesCh
		if contentType := got.header.Get("Content-Type"); contentType != "application/json; charset=utf-8" {
			t.Errorf("Content-Type = %q, want preserved client value", contentType)
		}
		assertProtectedHeaders(t, got, "user", "", integrationIDPat, "Bearer "+secret)
	})

	modelReq := <-modelsCh
	if modelReq.method != http.MethodGet || modelReq.path != "/models" || modelReq.host != "api.githubcopilot.com" {
		t.Errorf("models request = %s %s host %q, want GET /models host api.githubcopilot.com",
			modelReq.method, modelReq.path, modelReq.host)
	}
	assertProtectedHeaders(t, modelReq, "agent", "", integrationIDPat, "Bearer "+secret)
	if got := userHits.Load(); got != 1 {
		t.Errorf("user lookup hits = %d, want 1", got)
	}
	assertCleared(t, store.returnedSecret())
}

func TestInitiatorVisionAndHeaderHelpers(t *testing.T) {
	t.Parallel()

	initiatorCases := []struct {
		name string
		body string
		want string
	}{
		{name: "empty", body: "", want: "agent"},
		{name: "malformed", body: "not-json", want: "agent"},
		{name: "no messages", body: `{}`, want: "agent"},
		{name: "empty messages", body: `{"messages":[]}`, want: "agent"},
		{name: "user", body: `{"messages":[{"role":"user"}]}`, want: "user"},
		{name: "last assistant", body: `{"messages":[{"role":"user"},{"role":"assistant"}]}`, want: "agent"},
		{name: "last user", body: `{"messages":[{"role":"assistant"},{"role":"user"}]}`, want: "user"},
		{name: "uppercase user", body: `{"messages":[{"role":"USER"}]}`, want: "agent"},
		{name: "null messages", body: `{"messages":null}`, want: "agent"},
	}
	for _, tc := range initiatorCases {
		t.Run("initiator "+tc.name, func(t *testing.T) {
			t.Parallel()
			if got := initiatorFromBody([]byte(tc.body)); got != tc.want {
				t.Errorf("initiatorFromBody(%q) = %q, want %q", tc.body, got, tc.want)
			}
		})
	}

	visionCases := []struct {
		name string
		body string
		want bool
	}{
		{name: "empty", body: "", want: false},
		{name: "malformed", body: "not-json", want: false},
		{name: "string content", body: `{"messages":[{"role":"user","content":"hi"}]}`, want: false},
		{name: "text array", body: `{"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`, want: false},
		{name: "image", body: `{"messages":[{"role":"user","content":[{"type":"image"}]}]}`, want: true},
		{name: "image in second message", body: `{"messages":[{"role":"user","content":"hi"},{"role":"user","content":[{"type":"text"},{"type":"image"}]}]}`, want: true},
		{name: "null content", body: `{"messages":[{"role":"user","content":null}]}`, want: false},
		{name: "non object item", body: `{"messages":[{"role":"user","content":["image"]}]}`, want: false},
	}
	for _, tc := range visionCases {
		t.Run("vision "+tc.name, func(t *testing.T) {
			t.Parallel()
			if got := hasVisionContent([]byte(tc.body)); got != tc.want {
				t.Errorf("hasVisionContent(%q) = %v, want %v", tc.body, got, tc.want)
			}
		})
	}

	t.Run("applyCopilotHeaders overrides spoofed values and clears vision", func(t *testing.T) {
		t.Parallel()
		header := http.Header{}
		header.Add("Editor-Version", "evil1")
		header.Add("Editor-Version", "evil2")
		header.Set("Copilot-Integration-Id", "evil")
		header.Set("Copilot-Vision-Request", "true")
		header.Set("X-Initiator", "evil")
		header.Set("X-Request-Id", "evil")
		header.Set("X-GitHub-Api-Version", "evil")
		header.Set("Openai-Intent", "evil")
		header.Set("User-Agent", "evil")
		header.Set("Editor-Plugin-Version", "evil")

		applyCopilotHeaders(header, integrationIDCustomApp, "req_test", "user", false)
		if got := header.Values("Editor-Version"); !slices.Equal(got, []string{editorVersion}) {
			t.Errorf("Editor-Version values = %v, want [%s]", got, editorVersion)
		}
		if got := header.Get("Copilot-Integration-Id"); got != integrationIDCustomApp {
			t.Errorf("Copilot-Integration-Id = %q, want %q", got, integrationIDCustomApp)
		}
		if got := header.Get("Copilot-Vision-Request"); got != "" {
			t.Errorf("Copilot-Vision-Request = %q, want absent", got)
		}
		if got := header.Get("X-Initiator"); got != "user" {
			t.Errorf("X-Initiator = %q, want user", got)
		}
		if got := header.Get("X-Request-Id"); got != "req_test" {
			t.Errorf("X-Request-Id = %q, want req_test", got)
		}
		if got := header.Get("Openai-Intent"); got != "conversation-panel" {
			t.Errorf("Openai-Intent = %q, want conversation-panel", got)
		}
		if got := header.Get("Editor-Plugin-Version"); got != editorPluginVersion {
			t.Errorf("Editor-Plugin-Version = %q, want %q", got, editorPluginVersion)
		}

		applyCopilotHeaders(header, integrationIDPat, "req_two", "agent", true)
		if got := header.Get("Copilot-Vision-Request"); got != "true" {
			t.Errorf("Copilot-Vision-Request = %q, want true", got)
		}
		if got := header.Values("Copilot-Vision-Request"); len(got) != 1 {
			t.Errorf("Copilot-Vision-Request values = %v, want exactly 1", got)
		}
	})
}

func TestModelRoutingUsesSupportedEndpoints(t *testing.T) {
	t.Parallel()

	t.Run("routes only models supporting messages endpoint", func(t *testing.T) {
		t.Parallel()

		clock := newFakeClock(testInstant)
		var modelsHits, messagesHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/copilot_internal/user":
				writeJSON(w, `{"copilot_plan":"individual","access_type_sku":"copilot_pro","endpoints":{}}`)
			case "/models":
				modelsHits.Add(1)
				writeJSON(w, `{"data":[`+
					`{"id":"model-a","display_name":"Model A","supported_endpoints":["/v1/messages"]},`+
					`{"id":"model-b","display_name":"Model B","supported_endpoints":["/chat/completions"]},`+
					`{"id":"model-c","supported_endpoints":[]}]}`)
			case "/v1/messages":
				messagesHits.Add(1)
				writeJSON(w, `{"ok":true}`)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		p, _ := newDefaultProvider(t, srv, "github_pat_route", func(c *Config) {
			c.Now = clock.Now
		})
		call := func(model string) *llmdomain.UpstreamResponse {
			t.Helper()
			resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
				Model: model,
				Body:  []byte(`{"model":"` + model + `","messages":[{"role":"user","content":"hi"}]}`),
			})
			if err != nil {
				t.Fatalf("Messages(%q) error = %v", model, err)
			}
			if resp == nil {
				t.Fatalf("Messages(%q) response = nil", model)
			}
			return resp
		}

		respA := call("model-a")
		if respA.StatusCode != http.StatusOK || respA.Failure != nil {
			t.Fatalf("model-a response = status %d failure %#v, want 200 nil", respA.StatusCode, respA.Failure)
		}
		_ = readBodyClose(t, respA)
		if got := messagesHits.Load(); got != 1 {
			t.Fatalf("messages hits = %d, want 1", got)
		}

		for _, model := range []string{"model-b", "model-c", "missing-model"} {
			resp := call(model)
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("%s status = %d, want 400", model, resp.StatusCode)
			}
			if resp.Failure == nil || resp.Failure.Class != llmdomain.FailureModelUnsupported {
				t.Errorf("%s failure = %#v, want model unsupported", model, resp.Failure)
			}
			if body := readBodyClose(t, resp); body != "" {
				t.Errorf("%s response body = %q, want empty", model, body)
			}
		}
		if got := messagesHits.Load(); got != 1 {
			t.Fatalf("messages hits after unsupported = %d, want 1", got)
		}
		if got := modelsHits.Load(); got != 1 {
			t.Fatalf("models hits = %d, want 1", got)
		}

		clock.Advance(4 * time.Minute)
		resp := call("model-a")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("cached model-a status = %d, want 200", resp.StatusCode)
		}
		_ = readBodyClose(t, resp)
		if got := modelsHits.Load(); got != 1 {
			t.Fatalf("models hits before ttl = %d, want 1", got)
		}

		clock.Advance(2 * time.Minute)
		resp = call("model-a")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("refreshed model-a status = %d, want 200", resp.StatusCode)
		}
		_ = readBodyClose(t, resp)
		if got := modelsHits.Load(); got != 2 {
			t.Fatalf("models hits after ttl = %d, want 2", got)
		}
		if got := messagesHits.Load(); got != 3 {
			t.Fatalf("messages hits after ttl = %d, want 3", got)
		}
	})

	t.Run("models fetch failures map to transient response without dialing messages", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name       string
			status     int
			body       string
			wantStatus int
		}{
			{name: "upstream non 200", status: http.StatusInternalServerError, body: "secret-error-body", wantStatus: http.StatusBadGateway},
			{name: "malformed json", status: http.StatusOK, body: "not-json-secret-body", wantStatus: http.StatusBadGateway},
			{name: "oversized body", status: http.StatusOK, body: strings.Repeat("x", maxModelsBodyBytes+1), wantStatus: http.StatusBadGateway},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				var messagesHits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/copilot_internal/user":
						writeJSON(w, `{"endpoints":{}}`)
					case "/models":
						w.WriteHeader(tc.status)
						_, _ = w.Write([]byte(tc.body))
					case "/v1/messages":
						messagesHits.Add(1)
					default:
						http.NotFound(w, r)
					}
				}))
				t.Cleanup(srv.Close)

				p, store := newDefaultProvider(t, srv, "github_pat_fetch_fail", nil)
				resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
					Model: "model-a",
					Body:  []byte(`{"model":"model-a","messages":[{"role":"user","content":"hi"}]}`),
				})
				if err != nil {
					t.Fatalf("Messages() error = %v", err)
				}
				if resp.StatusCode != tc.wantStatus {
					t.Errorf("status = %d, want %d", resp.StatusCode, tc.wantStatus)
				}
				if resp.Failure == nil || resp.Failure.Class != llmdomain.FailureTransient {
					t.Errorf("failure = %#v, want transient", resp.Failure)
				}
				if resp.Failure != nil && resp.Failure.Hint != "github copilot upstream request failed" {
					t.Errorf("failure hint = %q, want fixed transient hint", resp.Failure.Hint)
				}
				if body := readBodyClose(t, resp); body != "" {
					t.Errorf("response body = %q, want empty", body)
				}
				if got := messagesHits.Load(); got != 0 {
					t.Fatalf("messages hits = %d, want 0", got)
				}
				assertCleared(t, store.returnedSecret())
			})
		}

		t.Run("models transport error", func(t *testing.T) {
			t.Parallel()

			var messagesHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/copilot_internal/user":
					writeJSON(w, `{"endpoints":{}}`)
				case "/models":
					writeJSON(w, testModelsBody)
				case "/v1/messages":
					messagesHits.Add(1)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)

			client := newRewriteClient(t, srv, defaultUpstreamHosts...)
			p, err := New(Config{
				ID:           "copilot",
				Zone:         "work",
				SecretKey:    "api_key",
				SecretStore:  &fakeSecretStore{secret: []byte("github_pat_transport")},
				StreamClient: client,
				UnaryClient:  &http.Client{Transport: &failModelsTransport{next: client.Transport}},
				Now:          func() time.Time { return testInstant },
			})
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
				Model: "claude-sonnet",
				Body:  []byte(`{"model":"claude-sonnet","messages":[{"role":"user","content":"hi"}]}`),
			})
			if err != nil {
				t.Fatalf("Messages() error = %v", err)
			}
			if resp.StatusCode != http.StatusBadGateway {
				t.Errorf("status = %d, want 502", resp.StatusCode)
			}
			if resp.Failure == nil || resp.Failure.Class != llmdomain.FailureTransient {
				t.Errorf("failure = %#v, want transient", resp.Failure)
			}
			_ = readBodyClose(t, resp)
			if got := messagesHits.Load(); got != 0 {
				t.Fatalf("messages hits = %d, want 0", got)
			}
		})
	})
}

type failModelsTransport struct {
	next http.RoundTripper
}

func (t *failModelsTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path == "/models" {
		return nil, errors.New("models transport failed")
	}
	return t.next.RoundTrip(req)
}

func TestErrorClassification(t *testing.T) {
	t.Parallel()

	fixedNow := testInstant
	futureDate := fixedNow.Add(30 * time.Second).Format(http.TimeFormat)
	pastDate := fixedNow.Add(-time.Minute).Format(http.TimeFormat)
	resetFuture := strconv.FormatInt(fixedNow.Add(90*time.Second).Unix(), 10)
	resetPast := strconv.FormatInt(fixedNow.Add(-time.Minute).Unix(), 10)
	resetFar := strconv.FormatInt(fixedNow.Add(48*time.Hour).Unix(), 10)

	cases := []struct {
		name      string
		status    int
		body      string
		headers   map[string]string
		oauth     bool
		wantClass llmdomain.FailureClass
		wantRetry time.Duration
	}{
		{
			name:      "400 model not supported",
			status:    http.StatusBadRequest,
			body:      `{"type":"error","error":{"type":"invalid_request_error","message":"model_not_supported"}}`,
			wantClass: llmdomain.FailureModelUnsupported,
		},
		{
			name:      "400 other caller fault",
			status:    http.StatusBadRequest,
			body:      `{"type":"error","error":{"message":"bad request"}}`,
			wantClass: llmdomain.FailureCallerFault,
		},
		{
			name:      "403 resource not accessible with retry after seconds",
			status:    http.StatusForbidden,
			body:      `{"error":"Resource not accessible by integration"}`,
			headers:   map[string]string{"Retry-After": "45"},
			wantClass: llmdomain.FailureRestricted,
			wantRetry: 45 * time.Second,
		},
		{
			name:      "403 restricted with rate limit reset seconds",
			status:    http.StatusForbidden,
			body:      `{"error":"resource not accessible by integration"}`,
			headers:   map[string]string{"X-Ratelimit-Reset": resetFuture},
			wantClass: llmdomain.FailureRestricted,
			wantRetry: 90 * time.Second,
		},
		{
			name:      "403 policy with past reset clamped to zero",
			status:    http.StatusForbidden,
			body:      `{"error":"violates policy"}`,
			headers:   map[string]string{"X-RateLimit-Reset": resetPast},
			wantClass: llmdomain.FailureRestricted,
		},
		{
			name:      "403 scraping with far future reset clamped",
			status:    http.StatusForbidden,
			body:      `{"error":"scraping detected"}`,
			headers:   map[string]string{"X-Ratelimit-Reset": resetFar},
			wantClass: llmdomain.FailureRestricted,
			wantRetry: 24 * time.Hour,
		},
		{
			name:      "403 restricted with invalid reset header",
			status:    http.StatusForbidden,
			body:      `{"error":"violates policy"}`,
			headers:   map[string]string{"X-Ratelimit-Reset": "soon"},
			wantClass: llmdomain.FailureRestricted,
		},
		{
			name:      "429 terms of service with http date",
			status:    http.StatusTooManyRequests,
			body:      `{"error":"Terms Of Service violation"}`,
			headers:   map[string]string{"Retry-After": futureDate},
			wantClass: llmdomain.FailureRestricted,
			wantRetry: 30 * time.Second,
		},
		{
			name:      "429 abuse with retry after seconds",
			status:    http.StatusTooManyRequests,
			body:      `{"error":"abuse detected"}`,
			headers:   map[string]string{"Retry-After": "12"},
			wantClass: llmdomain.FailureRestricted,
			wantRetry: 12 * time.Second,
		},
		{
			name:      "429 suspended restricted",
			status:    http.StatusTooManyRequests,
			body:      `{"error":"account suspended"}`,
			wantClass: llmdomain.FailureRestricted,
		},
		{
			name:      "429 plain rate limit with retry after seconds",
			status:    http.StatusTooManyRequests,
			body:      `{"error":"rate limit exceeded"}`,
			headers:   map[string]string{"Retry-After": "120"},
			wantClass: llmdomain.FailureRateLimit,
			wantRetry: 120 * time.Second,
		},
		{
			name:      "429 plain rate limit clamps huge seconds",
			status:    http.StatusTooManyRequests,
			body:      `{"error":"rate limit exceeded"}`,
			headers:   map[string]string{"Retry-After": "10000000000"},
			wantClass: llmdomain.FailureRateLimit,
			wantRetry: 24 * time.Hour,
		},
		{
			name:      "429 plain rate limit clamps overflowing seconds",
			status:    http.StatusTooManyRequests,
			body:      `{"error":"rate limit exceeded"}`,
			headers:   map[string]string{"Retry-After": "99999999999999999999999999"},
			wantClass: llmdomain.FailureRateLimit,
			wantRetry: 24 * time.Hour,
		},
		{
			name:      "429 plain rate limit past date clamped to zero",
			status:    http.StatusTooManyRequests,
			body:      `{"error":"rate limit exceeded"}`,
			headers:   map[string]string{"Retry-After": pastDate},
			wantClass: llmdomain.FailureRateLimit,
		},
		{
			name:      "429 plain rate limit invalid header",
			status:    http.StatusTooManyRequests,
			body:      `{"error":"rate limit exceeded"}`,
			headers:   map[string]string{"Retry-After": "soon"},
			wantClass: llmdomain.FailureRateLimit,
		},
		{
			name:      "429 plain rate limit negative header",
			status:    http.StatusTooManyRequests,
			body:      `{"error":"rate limit exceeded"}`,
			headers:   map[string]string{"Retry-After": "-5"},
			wantClass: llmdomain.FailureRateLimit,
		},
		{
			name:      "401 oauth auth expired",
			status:    http.StatusUnauthorized,
			body:      `{}`,
			oauth:     true,
			wantClass: llmdomain.FailureAuthExpired,
		},
		{
			name:      "401 pat auth invalid",
			status:    http.StatusUnauthorized,
			body:      `{}`,
			wantClass: llmdomain.FailureAuthInvalid,
		},
		{
			name:      "403 plain auth invalid",
			status:    http.StatusForbidden,
			body:      `{"error":"forbidden"}`,
			wantClass: llmdomain.FailureAuthInvalid,
		},
		{
			name:      "408 timeout transient",
			status:    http.StatusRequestTimeout,
			wantClass: llmdomain.FailureTransient,
		},
		{
			name:      "500 server transient",
			status:    http.StatusInternalServerError,
			body:      `{"error":"boom"}`,
			wantClass: llmdomain.FailureTransient,
		},
		{
			name:      "529 overloaded transient",
			status:    529,
			wantClass: llmdomain.FailureTransient,
		},
		{
			name:      "422 caller fault",
			status:    http.StatusUnprocessableEntity,
			body:      `{"error":"invalid"}`,
			wantClass: llmdomain.FailureCallerFault,
		},
		{
			name:      "404 caller fault",
			status:    http.StatusNotFound,
			wantClass: llmdomain.FailureCallerFault,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/copilot_internal/user":
					writeJSON(w, `{"copilot_plan":"individual","access_type_sku":"copilot_pro","endpoints":{}}`)
				case "/copilot_internal/v2/token":
					writeJSON(w, `{"token":"exchanged-token","expires_at":`+
						strconv.FormatInt(fixedNow.Add(25*time.Minute).Unix(), 10)+`,"endpoints":{}}`)
				case "/models":
					writeJSON(w, `{"data":[{"id":"m","supported_endpoints":["/v1/messages"]}]}`)
				case "/v1/messages":
					w.Header().Set("Content-Type", "application/json")
					for name, value := range tc.headers {
						w.Header().Set(name, value)
					}
					w.Header().Set("Request-Id", "req-123")
					w.Header().Set("X-Request-Id", "xreq-123")
					w.Header().Set("Cache-Control", "no-store")
					w.Header().Set("X-Hidden", "drop-me")
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)

			secret := "github_pat_classify"
			mutate := func(c *Config) {
				c.Now = func() time.Time { return fixedNow }
			}
			if tc.oauth {
				secret = "ghu_classify"
				prev := mutate
				mutate = func(c *Config) {
					prev(c)
					c.OAuthClientID = "client-123"
				}
			}
			p, store := newDefaultProvider(t, srv, secret, mutate)
			resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
				Model: "m",
				Body:  []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`),
			})
			if err != nil {
				t.Fatalf("Messages() error = %v", err)
			}
			if resp.StatusCode != tc.status {
				t.Errorf("status = %d, want %d", resp.StatusCode, tc.status)
			}
			if resp.Failure == nil {
				t.Fatal("failure = nil, want classified failure")
			}
			if resp.Failure.Class != tc.wantClass {
				t.Errorf("failure class = %q, want %q", resp.Failure.Class, tc.wantClass)
			}
			if resp.Failure.RetryAfter != tc.wantRetry {
				t.Errorf("failure RetryAfter = %v, want %v", resp.Failure.RetryAfter, tc.wantRetry)
			}
			if resp.Failure.Hint != "" {
				t.Errorf("failure hint = %q, want empty", resp.Failure.Hint)
			}
			if got := resp.Header.Get("Content-Type"); got != "application/json" {
				t.Errorf("response Content-Type = %q, want application/json", got)
			}
			if got := resp.Header.Get("Request-Id"); got != "req-123" {
				t.Errorf("response Request-Id = %q, want req-123", got)
			}
			if got := resp.Header.Get("X-Request-Id"); got != "xreq-123" {
				t.Errorf("response X-Request-Id = %q, want xreq-123", got)
			}
			if got := resp.Header.Get("Cache-Control"); got != "no-store" {
				t.Errorf("response Cache-Control = %q, want no-store", got)
			}
			if got := resp.Header.Get("X-Hidden"); got != "" {
				t.Errorf("response X-Hidden = %q, want filtered", got)
			}
			if retryAfter, ok := tc.headers["Retry-After"]; ok {
				if got := resp.Header.Get("Retry-After"); got != retryAfter {
					t.Errorf("response Retry-After = %q, want %q", got, retryAfter)
				}
			}
			if reset, ok := tc.headers["X-Ratelimit-Reset"]; ok {
				if got := resp.Header.Get("X-Ratelimit-Reset"); got != reset {
					t.Errorf("response X-Ratelimit-Reset = %q, want %q", got, reset)
				}
			}
			if reset, ok := tc.headers["X-RateLimit-Reset"]; ok {
				if got := resp.Header.Get("X-RateLimit-Reset"); got != reset {
					t.Errorf("response X-RateLimit-Reset = %q, want %q", got, reset)
				}
			}
			if body := readBodyClose(t, resp); body != tc.body {
				t.Errorf("response body = %q, want %q", body, tc.body)
			}
			assertCleared(t, store.returnedSecret())
		})
	}

	t.Run("error body bounded to one MiB", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/copilot_internal/user":
				writeJSON(w, `{"endpoints":{}}`)
			case "/models":
				writeJSON(w, `{"data":[{"id":"m","supported_endpoints":["/v1/messages"]}]}`)
			case "/v1/messages":
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(strings.Repeat("x", maxErrorBodyBytes+2048)))
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		p, _ := newDefaultProvider(t, srv, "github_pat_bounded", nil)
		resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
			Model: "m",
			Body:  []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`),
		})
		if err != nil {
			t.Fatalf("Messages() error = %v", err)
		}
		if resp.Failure == nil || resp.Failure.Class != llmdomain.FailureTransient {
			t.Errorf("failure = %#v, want transient", resp.Failure)
		}
		if body := readBodyClose(t, resp); len(body) != maxErrorBodyBytes {
			t.Errorf("response body length = %d, want %d", len(body), maxErrorBodyBytes)
		}
	})
}

func TestPATAndOAuthExchangeFlows(t *testing.T) {
	t.Parallel()

	t.Run("pat exchange cached endpoint honored and refresh invalidates", func(t *testing.T) {
		t.Parallel()

		clock := newFakeClock(testInstant)
		var userHits, modelsHits, messagesHits atomic.Int32
		captured := make(chan capturedRequest, 8)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/copilot_internal/user":
				userHits.Add(1)
				captured <- captureRequest(r)
				writeJSON(w, `{"copilot_plan":"individual","access_type_sku":"copilot_pro","endpoints":{"api":"https://api.individual.githubcopilot.com"}}`)
			case "/models":
				modelsHits.Add(1)
				captured <- captureRequest(r)
				writeJSON(w, testModelsBody)
			case "/v1/messages":
				messagesHits.Add(1)
				captured <- captureRequest(r)
				writeJSON(w, `{"ok":true}`)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		const secret = "github_pat_flow_secret"
		hosts := []string{"api.github.com", "api.individual.githubcopilot.com"}
		p, store := newProviderWithHosts(t, srv, secret, hosts, func(c *Config) {
			c.Now = clock.Now
		})
		requestBody := `{"model":"claude-sonnet","messages":[{"role":"user","content":"hi"}]}`
		call := func() {
			t.Helper()
			resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
				Model: "claude-sonnet",
				Body:  []byte(requestBody),
			})
			if err != nil {
				t.Fatalf("Messages() error = %v", err)
			}
			if resp.StatusCode != http.StatusOK || resp.Failure != nil {
				t.Fatalf("Messages() = status %d failure %#v, want 200 nil", resp.StatusCode, resp.Failure)
			}
			_ = readBodyClose(t, resp)
		}
		call()
		call()
		if got := userHits.Load(); got != 1 {
			t.Errorf("user hits = %d, want 1", got)
		}
		if got := modelsHits.Load(); got != 1 {
			t.Errorf("models hits = %d, want 1", got)
		}
		if got := messagesHits.Load(); got != 2 {
			t.Errorf("messages hits = %d, want 2", got)
		}

		userReq := <-captured
		if userReq.method != http.MethodGet || userReq.path != "/copilot_internal/user" || userReq.host != "api.github.com" {
			t.Errorf("user request = %s %s host %q, want GET /copilot_internal/user host api.github.com",
				userReq.method, userReq.path, userReq.host)
		}
		assertProtectedHeaders(t, userReq, "agent", "", integrationIDPat, "Bearer "+secret)

		modelsReq := <-captured
		if modelsReq.method != http.MethodGet || modelsReq.path != "/models" || modelsReq.host != "api.individual.githubcopilot.com" {
			t.Errorf("models request = %s %s host %q, want GET /models host api.individual.githubcopilot.com",
				modelsReq.method, modelsReq.path, modelsReq.host)
		}
		assertProtectedHeaders(t, modelsReq, "agent", "", integrationIDPat, "Bearer "+secret)

		msgReq := <-captured
		if msgReq.method != http.MethodPost || msgReq.path != "/v1/messages" || msgReq.host != "api.individual.githubcopilot.com" {
			t.Errorf("messages request = %s %s host %q, want POST /v1/messages host api.individual.githubcopilot.com",
				msgReq.method, msgReq.path, msgReq.host)
		}
		if msgReq.body != requestBody {
			t.Errorf("messages body = %q, want %q", msgReq.body, requestBody)
		}
		assertProtectedHeaders(t, msgReq, "user", "", integrationIDPat, "Bearer "+secret)

		msgReq2 := <-captured
		if msgReq2.header.Get("X-Request-Id") == msgReq.header.Get("X-Request-Id") {
			t.Errorf("X-Request-Id reused across requests: %q", msgReq.header.Get("X-Request-Id"))
		}
		assertProtectedHeaders(t, msgReq2, "user", "", integrationIDPat, "Bearer "+secret)
		assertCleared(t, store.returnedSecret())

		digest, err := p.CredentialDigest(t.Context())
		if err != nil {
			t.Fatalf("CredentialDigest() error = %v", err)
		}
		if want := llmdomain.DigestToken([]byte(secret)); digest != want {
			t.Errorf("CredentialDigest() = %q, want %q", digest, want)
		}
		assertCleared(t, store.returnedSecret())

		if err := p.RefreshToken(t.Context()); err != nil {
			t.Fatalf("RefreshToken() error = %v", err)
		}
		assertCleared(t, store.returnedSecret())
		call()
		if got := userHits.Load(); got != 2 {
			t.Errorf("user hits after refresh = %d, want 2", got)
		}
		if got := modelsHits.Load(); got != 1 {
			t.Errorf("models hits after refresh = %d, want 1", got)
		}
		if got := messagesHits.Load(); got != 3 {
			t.Errorf("messages hits after refresh = %d, want 3", got)
		}
		userReq2 := <-captured
		if userReq2.path != "/copilot_internal/user" || userReq2.host != "api.github.com" {
			t.Errorf("refreshed user request = %s host %q, want /copilot_internal/user api.github.com", userReq2.path, userReq2.host)
		}
		msgReq3 := <-captured
		assertProtectedHeaders(t, msgReq3, "user", "", integrationIDPat, "Bearer "+secret)
	})

	t.Run("oauth exchange uses token auth custom app integration and exchanged bearer", func(t *testing.T) {
		t.Parallel()

		clock := newFakeClock(testInstant)
		var tokenHits, userHits, modelsHits, messagesHits atomic.Int32
		captured := make(chan capturedRequest, 8)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/copilot_internal/v2/token":
				tokenHits.Add(1)
				captured <- captureRequest(r)
				writeJSON(w, `{"token":"copilot-session-token","expires_at":`+
					strconv.FormatInt(testInstant.Add(25*time.Minute).Unix(), 10)+
					`,"endpoints":{"api":"https://api.individual.githubcopilot.com"}}`)
			case "/copilot_internal/user":
				userHits.Add(1)
				writeJSON(w, `{"endpoints":{}}`)
			case "/models":
				modelsHits.Add(1)
				captured <- captureRequest(r)
				writeJSON(w, testModelsBody)
			case "/v1/messages":
				messagesHits.Add(1)
				captured <- captureRequest(r)
				writeJSON(w, `{"ok":true}`)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		const secret = "ghu_oauth_secret"
		hosts := []string{"api.github.com", "api.individual.githubcopilot.com"}
		p, store := newProviderWithHosts(t, srv, secret, hosts, func(c *Config) {
			c.Now = clock.Now
			c.OAuthClientID = "client-123"
		})
		call := func() {
			t.Helper()
			resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
				Model: "claude-sonnet",
				Body:  []byte(`{"model":"claude-sonnet","messages":[{"role":"user","content":"hi"}]}`),
			})
			if err != nil {
				t.Fatalf("Messages() error = %v", err)
			}
			if resp.StatusCode != http.StatusOK || resp.Failure != nil {
				t.Fatalf("Messages() = status %d failure %#v, want 200 nil", resp.StatusCode, resp.Failure)
			}
			_ = readBodyClose(t, resp)
		}
		call()
		call()
		if got := tokenHits.Load(); got != 1 {
			t.Errorf("token exchange hits = %d, want 1", got)
		}
		if got := userHits.Load(); got != 0 {
			t.Errorf("user lookup hits = %d, want 0", got)
		}
		if got := modelsHits.Load(); got != 1 {
			t.Errorf("models hits = %d, want 1", got)
		}
		if got := messagesHits.Load(); got != 2 {
			t.Errorf("messages hits = %d, want 2", got)
		}

		tokenReq := <-captured
		if tokenReq.method != http.MethodGet || tokenReq.path != "/copilot_internal/v2/token" || tokenReq.host != "api.github.com" {
			t.Errorf("token request = %s %s host %q, want GET /copilot_internal/v2/token host api.github.com",
				tokenReq.method, tokenReq.path, tokenReq.host)
		}
		if got := tokenReq.header.Get("Authorization"); got != "token "+secret {
			t.Errorf("token Authorization = %q, want %q", got, "token "+secret)
		}
		if got := tokenReq.header.Get("Copilot-Integration-Id"); got != integrationIDCustomApp {
			t.Errorf("token Copilot-Integration-Id = %q, want %q", got, integrationIDCustomApp)
		}

		modelsReq := <-captured
		if modelsReq.host != "api.individual.githubcopilot.com" {
			t.Errorf("models host = %q, want api.individual.githubcopilot.com", modelsReq.host)
		}
		assertProtectedHeaders(t, modelsReq, "agent", "", integrationIDCustomApp, "Bearer copilot-session-token")

		msgReq := <-captured
		if msgReq.method != http.MethodPost || msgReq.path != "/v1/messages" || msgReq.host != "api.individual.githubcopilot.com" {
			t.Errorf("messages request = %s %s host %q, want POST /v1/messages host api.individual.githubcopilot.com",
				msgReq.method, msgReq.path, msgReq.host)
		}
		assertProtectedHeaders(t, msgReq, "user", "", integrationIDCustomApp, "Bearer copilot-session-token")
		msgReq2 := <-captured
		assertProtectedHeaders(t, msgReq2, "user", "", integrationIDCustomApp, "Bearer copilot-session-token")
		assertCleared(t, store.returnedSecret())

		if err := p.RefreshToken(t.Context()); err != nil {
			t.Fatalf("RefreshToken() error = %v", err)
		}
		call()
		if got := tokenHits.Load(); got != 2 {
			t.Errorf("token exchange hits after refresh = %d, want 2", got)
		}
		if got := messagesHits.Load(); got != 3 {
			t.Errorf("messages hits after refresh = %d, want 3", got)
		}
		if got := modelsHits.Load(); got != 1 {
			t.Errorf("models hits after refresh = %d, want 1", got)
		}
		tokenReq2 := <-captured
		if got := tokenReq2.header.Get("Authorization"); got != "token "+secret {
			t.Errorf("refreshed token Authorization = %q, want %q", got, "token "+secret)
		}
		msgReq3 := <-captured
		assertProtectedHeaders(t, msgReq3, "user", "", integrationIDCustomApp, "Bearer copilot-session-token")
	})

	t.Run("oauth without client id uses vscode integration", func(t *testing.T) {
		t.Parallel()

		tokenRequests := make(chan capturedRequest, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/copilot_internal/v2/token":
				tokenRequests <- captureRequest(r)
				writeJSON(w, `{"token":"tok","expires_at":`+
					strconv.FormatInt(testInstant.Add(25*time.Minute).Unix(), 10)+`,"endpoints":{}}`)
			case "/models":
				writeJSON(w, testModelsBody)
			case "/v1/messages":
				writeJSON(w, `{"ok":true}`)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		p, _ := newDefaultProvider(t, srv, "ghu_no_client", nil)
		resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
			Model: "claude-sonnet",
			Body:  []byte(`{"model":"claude-sonnet","messages":[{"role":"user","content":"hi"}]}`),
		})
		if err != nil {
			t.Fatalf("Messages() error = %v", err)
		}
		if resp.StatusCode != http.StatusOK || resp.Failure != nil {
			t.Fatalf("Messages() = status %d failure %#v, want 200 nil", resp.StatusCode, resp.Failure)
		}
		_ = readBodyClose(t, resp)
		tokenReq := <-tokenRequests
		if got := tokenReq.header.Get("Copilot-Integration-Id"); got != integrationIDVSCode {
			t.Errorf("Copilot-Integration-Id = %q, want %q", got, integrationIDVSCode)
		}
	})

	t.Run("ghe pat uses tenant api and default copilot endpoint", func(t *testing.T) {
		t.Parallel()

		clock := newFakeClock(testInstant)
		captured := make(chan capturedRequest, 4)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/copilot_internal/user":
				captured <- captureRequest(r)
				writeJSON(w, `{"copilot_plan":"business","access_type_sku":"copilot_business","endpoints":{}}`)
			case "/models":
				captured <- captureRequest(r)
				writeJSON(w, testModelsBody)
			case "/v1/messages":
				captured <- captureRequest(r)
				writeJSON(w, `{"ok":true}`)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		const secret = "github_pat_ghe_secret"
		hosts := []string{"api.acme.ghe.com", "copilot-api.acme.ghe.com"}
		p, store := newProviderWithHosts(t, srv, secret, hosts, func(c *Config) {
			c.Now = clock.Now
			c.GitHubHost = "acme.ghe.com"
		})
		resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
			Model: "claude-sonnet",
			Body:  []byte(`{"model":"claude-sonnet","messages":[{"role":"user","content":"hi"}]}`),
		})
		if err != nil {
			t.Fatalf("Messages() error = %v", err)
		}
		if resp.StatusCode != http.StatusOK || resp.Failure != nil {
			t.Fatalf("Messages() = status %d failure %#v, want 200 nil", resp.StatusCode, resp.Failure)
		}
		_ = readBodyClose(t, resp)

		userReq := <-captured
		if userReq.host != "api.acme.ghe.com" || userReq.path != "/copilot_internal/user" {
			t.Errorf("user request = host %q path %q, want api.acme.ghe.com /copilot_internal/user", userReq.host, userReq.path)
		}
		assertProtectedHeaders(t, userReq, "agent", "", integrationIDPat, "Bearer "+secret)
		modelsReq := <-captured
		if modelsReq.host != "copilot-api.acme.ghe.com" || modelsReq.path != "/models" {
			t.Errorf("models request = host %q path %q, want copilot-api.acme.ghe.com /models", modelsReq.host, modelsReq.path)
		}
		assertProtectedHeaders(t, modelsReq, "agent", "", integrationIDPat, "Bearer "+secret)
		msgReq := <-captured
		if msgReq.host != "copilot-api.acme.ghe.com" || msgReq.path != "/v1/messages" {
			t.Errorf("messages request = host %q path %q, want copilot-api.acme.ghe.com /v1/messages", msgReq.host, msgReq.path)
		}
		assertProtectedHeaders(t, msgReq, "user", "", integrationIDPat, "Bearer "+secret)
		assertCleared(t, store.returnedSecret())
	})

	t.Run("oauth token without expires_at defaults ttl", func(t *testing.T) {
		t.Parallel()

		clock := newFakeClock(testInstant)
		var tokenHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/copilot_internal/v2/token":
				tokenHits.Add(1)
				writeJSON(w, `{"token":"tok-no-expiry","endpoints":{}}`)
			case "/models":
				writeJSON(w, testModelsBody)
			case "/v1/messages":
				writeJSON(w, `{"ok":true}`)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		p, _ := newDefaultProvider(t, srv, "ghu_no_expiry", func(c *Config) {
			c.Now = clock.Now
		})
		call := func() {
			t.Helper()
			resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
				Model: "claude-sonnet",
				Body:  []byte(`{"model":"claude-sonnet","messages":[{"role":"user","content":"hi"}]}`),
			})
			if err != nil {
				t.Fatalf("Messages() error = %v", err)
			}
			if resp.StatusCode != http.StatusOK || resp.Failure != nil {
				t.Fatalf("Messages() = status %d failure %#v, want 200 nil", resp.StatusCode, resp.Failure)
			}
			_ = readBodyClose(t, resp)
		}
		call()
		if got := tokenHits.Load(); got != 1 {
			t.Fatalf("token hits = %d, want 1", got)
		}
		clock.Advance(29 * time.Minute)
		call()
		if got := tokenHits.Load(); got != 2 {
			t.Errorf("token hits after default ttl = %d, want 2", got)
		}
	})

	t.Run("exchange failures and disallowed endpoint rejected without dialing messages", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name       string
			secret     string
			oauth      bool
			path       string
			status     int
			body       string
			wantNoText string
		}{
			{
				name:   "pat non 200",
				secret: "github_pat_exchange_error",
				path:   "/copilot_internal/user",
				status: http.StatusInternalServerError,
				body:   "secret-error-body",
			},
			{
				name:   "pat malformed json",
				secret: "github_pat_exchange_json",
				path:   "/copilot_internal/user",
				status: http.StatusOK,
				body:   "not-json-secret",
			},
			{
				name:       "pat disallowed endpoint",
				secret:     "github_pat_exchange_endpoint",
				path:       "/copilot_internal/user",
				status:     http.StatusOK,
				body:       `{"endpoints":{"api":"https://evilgithubcopilot.com"}}`,
				wantNoText: "evilgithubcopilot.com",
			},
			{
				name:   "oauth non 200",
				secret: "ghu_exchange_error",
				oauth:  true,
				path:   "/copilot_internal/v2/token",
				status: http.StatusInternalServerError,
				body:   "secret-error-body",
			},
			{
				name:   "oauth malformed json",
				secret: "ghu_exchange_json",
				oauth:  true,
				path:   "/copilot_internal/v2/token",
				status: http.StatusOK,
				body:   "not-json-secret",
			},
			{
				name:   "oauth missing token",
				secret: "ghu_exchange_missing",
				oauth:  true,
				path:   "/copilot_internal/v2/token",
				status: http.StatusOK,
				body:   `{"endpoints":{}}`,
			},
			{
				name:       "oauth disallowed endpoint",
				secret:     "ghu_exchange_endpoint",
				oauth:      true,
				path:       "/copilot_internal/v2/token",
				status:     http.StatusOK,
				body:       `{"token":"tok","endpoints":{"api":"https://copilot-api.other.ghe.com"}}`,
				wantNoText: "copilot-api.other.ghe.com",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				var modelsHits, messagesHits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case tc.path:
						w.WriteHeader(tc.status)
						_, _ = w.Write([]byte(tc.body))
					case "/models":
						modelsHits.Add(1)
						writeJSON(w, testModelsBody)
					case "/v1/messages":
						messagesHits.Add(1)
						writeJSON(w, `{"ok":true}`)
					default:
						http.NotFound(w, r)
					}
				}))
				t.Cleanup(srv.Close)

				p, store := newDefaultProvider(t, srv, tc.secret, func(c *Config) {
					if tc.oauth {
						c.OAuthClientID = "client-123"
					}
				})
				resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
					Model: "claude-sonnet",
					Body:  []byte(`{"model":"claude-sonnet","messages":[{"role":"user","content":"hi"}]}`),
				})
				if err != nil {
					t.Fatalf("Messages() error = %v, want classified failure response", err)
				}
				if resp == nil {
					t.Fatal("Messages() response = nil, want classified failure response")
				}
				if resp.StatusCode != http.StatusBadGateway {
					t.Errorf("status = %d, want 502", resp.StatusCode)
				}
				if resp.Failure == nil || resp.Failure.Class != llmdomain.FailureTransient {
					t.Errorf("failure = %#v, want transient", resp.Failure)
				}
				if resp.Failure == nil || resp.Failure.Hint != "github copilot upstream request failed" {
					t.Errorf("failure hint = %q, want fixed transient hint", resp.Failure.Hint)
				}
				body := readBodyClose(t, resp)
				if body != "" {
					t.Errorf("response body = %q, want empty", body)
				}
				if tc.wantNoText != "" && resp.Failure != nil && strings.Contains(resp.Failure.Hint, tc.wantNoText) {
					t.Errorf("Messages() error echoed raw endpoint: %q", resp.Failure.Hint)
				}
				if resp.Failure != nil && (strings.Contains(resp.Failure.Hint, tc.secret) ||
					strings.Contains(resp.Failure.Hint, "secret-error-body") ||
					strings.Contains(resp.Failure.Hint, "not-json-secret")) {
					t.Errorf("Messages() failure leaked secret: %q", resp.Failure.Hint)
				}
				if got := modelsHits.Load(); got != 0 {
					t.Errorf("models hits = %d, want 0", got)
				}
				if got := messagesHits.Load(); got != 0 {
					t.Errorf("messages hits = %d, want 0", got)
				}
				assertCleared(t, store.returnedSecret())
			})
		}
	})
}

func TestListModelsFiltersSupportedEndpoints(t *testing.T) {
	t.Parallel()

	t.Run("filters and caches supported models", func(t *testing.T) {
		t.Parallel()

		var modelsHits atomic.Int32
		modelsCh := make(chan capturedRequest, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/copilot_internal/user":
				writeJSON(w, `{"endpoints":{}}`)
			case "/models":
				modelsHits.Add(1)
				modelsCh <- captureRequest(r)
				writeJSON(w, `{"data":[`+
					`{"id":"a","display_name":"Model A","supported_endpoints":["/v1/messages"]},`+
					`{"id":"b","display_name":"Model B","supported_endpoints":["/chat/completions"]},`+
					`{"id":"c","display_name":"Model C","supported_endpoints":["/v1/messages","/responses"]},`+
					`{"id":"","display_name":"Empty","supported_endpoints":["/v1/messages"]},`+
					`{"id":"d","display_name":"","supported_endpoints":["/v1/messages"]}]}`)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		const secret = "github_pat_list_secret"
		p, store := newDefaultProvider(t, srv, secret, nil)
		models, err := p.ListModels(t.Context())
		if err != nil {
			t.Fatalf("ListModels() error = %v", err)
		}
		want := []llmdomain.ModelInfo{
			{ID: "a", DisplayName: "Model A"},
			{ID: "c", DisplayName: "Model C"},
			{ID: "d", DisplayName: "d"},
		}
		if !slices.Equal(models, want) {
			t.Errorf("ListModels() = %#v, want %#v", models, want)
		}
		req := <-modelsCh
		if req.method != http.MethodGet || req.path != "/models" || req.host != "api.githubcopilot.com" {
			t.Errorf("models request = %s %s host %q, want GET /models host api.githubcopilot.com",
				req.method, req.path, req.host)
		}
		assertProtectedHeaders(t, req, "agent", "", integrationIDPat, "Bearer "+secret)
		assertCleared(t, store.returnedSecret())

		models2, err := p.ListModels(t.Context())
		if err != nil {
			t.Fatalf("second ListModels() error = %v", err)
		}
		if !slices.Equal(models2, want) {
			t.Errorf("second ListModels() = %#v, want %#v", models2, want)
		}
		if got := modelsHits.Load(); got != 1 {
			t.Errorf("models hits = %d, want 1", got)
		}
	})

	t.Run("errors do not leak bodies or secrets", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name   string
			status int
			body   string
		}{
			{name: "non 200", status: http.StatusInternalServerError, body: "secret-body"},
			{name: "malformed json", status: http.StatusOK, body: "not-json-secret-body"},
			{name: "oversized body", status: http.StatusOK, body: strings.Repeat("y", maxModelsBodyBytes+1)},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				const secret = "github_pat_list_error"
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/copilot_internal/user":
						writeJSON(w, `{"endpoints":{}}`)
					case "/models":
						w.WriteHeader(tc.status)
						_, _ = w.Write([]byte(tc.body))
					default:
						http.NotFound(w, r)
					}
				}))
				t.Cleanup(srv.Close)

				p, store := newDefaultProvider(t, srv, secret, nil)
				models, err := p.ListModels(t.Context())
				if err == nil {
					t.Fatalf("ListModels() = %#v, nil; want error", models)
				}
				if models != nil {
					t.Errorf("ListModels() models = %#v, want nil", models)
				}
				if !strings.Contains(err.Error(), "list models for provider copilot") {
					t.Errorf("ListModels() error = %q, want provider context", err.Error())
				}
				if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "secret-body") ||
					strings.Contains(err.Error(), "not-json-secret") || strings.Contains(err.Error(), "yyyy") {
					t.Errorf("ListModels() error leaked secret or body: %q", err.Error())
				}
				assertCleared(t, store.returnedSecret())
			})
		}
	})
}
