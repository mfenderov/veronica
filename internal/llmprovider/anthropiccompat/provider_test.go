package anthropiccompat

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

type fakeSecretStore struct {
	secret       []byte
	err          error
	gets         int
	lastReturned []byte
}

func (f *fakeSecretStore) PutSecret(context.Context, string, string, []byte) error { return nil }

func (f *fakeSecretStore) GetSecret(ctx context.Context, _ string, _ string) ([]byte, error) {
	f.gets++
	if err := ctx.Err(); err != nil {
		return nil, err
	}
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

func newTestProvider(t *testing.T, baseURL string, client *http.Client, store llmdomain.SecretStore) *Provider {
	t.Helper()
	p, err := New(Config{
		ID:           "hf",
		Zone:         "work",
		BaseURL:      baseURL,
		SecretKey:    "api_key",
		SecretStore:  store,
		StreamClient: client,
		UnaryClient:  client,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return p
}

func assertSecretCleared(t *testing.T, secret []byte) {
	t.Helper()
	for i, b := range secret {
		if b != 0 {
			t.Fatalf("secret byte %d not cleared: %d", i, b)
		}
	}
}

type capturedRequest struct {
	method string
	path   string
	header http.Header
	body   string
}

func TestCredentialDigestStableAndScopedToSecret(t *testing.T) {
	t.Parallel()

	store := &fakeSecretStore{secret: []byte("hf-token")}
	p := newTestProvider(t, "https://example.com", &http.Client{}, store)

	got, err := p.CredentialDigest(t.Context())
	if err != nil {
		t.Fatalf("CredentialDigest() error = %v", err)
	}
	if want := llmdomain.DigestToken([]byte("hf-token")); got != want {
		t.Fatalf("CredentialDigest() = %q, want %q", got, want)
	}
	if len(store.lastReturned) > 0 {
		assertSecretCleared(t, store.lastReturned)
	}

	store.secret = []byte("rotated-token")
	rotated, err := p.CredentialDigest(t.Context())
	if err != nil {
		t.Fatalf("CredentialDigest() after rotation error = %v", err)
	}
	if rotated == got {
		t.Fatalf("CredentialDigest() after rotation = %q, want different digest", rotated)
	}

	store.err = llmdomain.ErrSecretNotFound
	if _, err := p.CredentialDigest(t.Context()); !errors.Is(err, llmdomain.ErrSecretNotFound) {
		t.Fatalf("CredentialDigest() missing secret error = %v, want ErrSecretNotFound", err)
	}
}

func TestMessagesBearerAndHeaderPreservation(t *testing.T) {
	t.Parallel()

	captured := make(chan capturedRequest, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured <- capturedRequest{
			method: r.Method,
			path:   r.URL.Path,
			header: r.Header.Clone(),
			body:   string(body),
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Request-Id", "req-upstream-1")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Hidden", "drop-me")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: hello\n\n"))
	}))
	t.Cleanup(srv.Close)

	store := &fakeSecretStore{secret: []byte("hf-token")}
	p := newTestProvider(t, srv.URL, srv.Client(), store)

	reqHeader := http.Header{}
	reqHeader.Set("Content-Type", "application/json")
	reqHeader.Set("Accept", "text/event-stream")
	reqHeader.Set("Anthropic-Version", "2023-06-01")
	reqHeader.Set("Anthropic-Beta", "beta-1")
	reqHeader.Set("X-Session-Affinity", "s1")
	reqHeader.Set("X-Client-Request-Id", "cli\r\nent")
	reqHeader.Set("Traceparent", "00-abc-def-01")
	reqHeader.Set("Tracestate", "vendor=value")
	reqHeader.Set("B3", "abc-def-1")
	reqHeader.Set("X-B3-Traceid", "abc")
	reqHeader.Set("X-B3-Spanid", "def")
	reqHeader.Set("X-B3-Sampled", "1")
	reqHeader.Set("X-B3-Flags", "0")
	reqHeader.Set("User-Agent", "veronica-test")
	reqHeader.Set("Authorization", "Bearer client-secret")
	reqHeader.Set("X-Api-Key", "client-key")
	reqHeader.Set("X-Custom", "drop-me")

	resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
		ProviderID: "hf",
		Model:      "Smart",
		Zone:       "work",
		Method:     http.MethodPost,
		Path:       "/v1/messages",
		Header:     reqHeader,
		Body:       []byte(`{"model":"Smart"}`),
	})
	if err != nil {
		t.Fatalf("Messages() error = %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })

	got := <-captured
	if got.method != http.MethodPost {
		t.Errorf("upstream method = %q, want POST", got.method)
	}
	if got.path != "/v1/messages" {
		t.Errorf("upstream path = %q, want /v1/messages", got.path)
	}
	if auth := got.header.Get("Authorization"); auth != "Bearer hf-token" {
		t.Errorf("upstream Authorization = %q, want %q", auth, "Bearer hf-token")
	}
	if values := got.header.Values("Authorization"); len(values) != 1 {
		t.Errorf("upstream Authorization values = %v, want exactly 1", values)
	}
	if key := got.header.Get("X-Api-Key"); key != "" {
		t.Errorf("upstream X-Api-Key = %q, want empty", key)
	}
	if _, ok := got.header["X-Custom"]; ok {
		t.Errorf("upstream X-Custom = %q, want dropped", got.header.Get("X-Custom"))
	}
	wantHeaders := map[string]string{
		"Content-Type":        "application/json",
		"Accept":              "text/event-stream",
		"Anthropic-Version":   "2023-06-01",
		"Anthropic-Beta":      "beta-1",
		"X-Session-Affinity":  "s1",
		"X-Client-Request-Id": "client",
		"Traceparent":         "00-abc-def-01",
		"Tracestate":          "vendor=value",
		"B3":                  "abc-def-1",
		"X-B3-Traceid":        "abc",
		"X-B3-Spanid":         "def",
		"X-B3-Sampled":        "1",
		"X-B3-Flags":          "0",
		"User-Agent":          "veronica-test",
	}
	for name, want := range wantHeaders {
		if value := got.header.Get(name); value != want {
			t.Errorf("upstream %s = %q, want %q", name, value, want)
		}
	}

	var payload struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal([]byte(got.body), &payload); err != nil {
		t.Fatalf("upstream body is not JSON: %v", err)
	}
	if payload.Model != "Smart" {
		t.Errorf("upstream body model = %q, want Smart", payload.Model)
	}

	if resp.StatusCode != http.StatusOK {
		t.Errorf("Messages() status = %d, want 200", resp.StatusCode)
	}
	if resp.Failure != nil {
		t.Errorf("Messages() failure = %#v, want nil", resp.Failure)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("response Content-Type = %q, want text/event-stream", ct)
	}
	if rid := resp.Header.Get("Request-Id"); rid != "req-upstream-1" {
		t.Errorf("response Request-Id = %q, want req-upstream-1", rid)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-cache" {
		t.Errorf("response Cache-Control = %q, want no-cache", cc)
	}
	if hidden := resp.Header.Get("X-Hidden"); hidden != "" {
		t.Errorf("response X-Hidden = %q, want filtered", hidden)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	if string(body) != "data: hello\n\n" {
		t.Errorf("response body = %q, want %q", string(body), "data: hello\n\n")
	}

	assertSecretCleared(t, store.lastReturned)
}

func TestMessagesMissingSecretDoesNotDial(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		hits.Add(1)
	}))
	t.Cleanup(srv.Close)

	store := &fakeSecretStore{err: llmdomain.ErrSecretNotFound}
	p := newTestProvider(t, srv.URL, srv.Client(), store)

	resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
		ProviderID: "hf",
		Path:       "/v1/messages",
		Body:       []byte(`{"model":"Smart"}`),
	})
	if err != nil {
		t.Fatalf("Messages() error = %v", err)
	}
	if resp == nil {
		t.Fatal("Messages() response = nil, want failure response")
	}
	t.Cleanup(func() { _ = resp.Body.Close() })

	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("Messages() status = %d, want 401", resp.StatusCode)
	}
	if resp.Failure == nil {
		t.Fatal("Messages() failure = nil, want auth failure")
	}
	if resp.Failure.Class != llmdomain.FailureAuthInvalid {
		t.Errorf("failure class = %q, want %q", resp.Failure.Class, llmdomain.FailureAuthInvalid)
	}
	if resp.Failure.Hint != "credential missing for provider hf" {
		t.Errorf("failure hint = %q, want %q", resp.Failure.Hint, "credential missing for provider hf")
	}
	if len(resp.Header) != 0 {
		t.Errorf("response headers = %v, want empty", resp.Header)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	if len(body) != 0 {
		t.Errorf("response body = %q, want empty", string(body))
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("upstream hits = %d, want 0", got)
	}
}

func TestMessagesGenericSecretErrorReturnsError(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		hits.Add(1)
	}))
	t.Cleanup(srv.Close)

	store := &fakeSecretStore{err: errors.New("store closed")}
	p := newTestProvider(t, srv.URL, srv.Client(), store)

	resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
		ProviderID: "hf",
		Path:       "/v1/messages",
		Body:       []byte(`{"model":"Smart"}`),
	})
	if err == nil {
		t.Fatal("Messages() error = nil, want secret store error")
	}
	if resp != nil {
		t.Fatalf("Messages() response = %#v, want nil", resp)
	}
	if !strings.Contains(err.Error(), "load credential for provider hf") {
		t.Errorf("Messages() error = %q, want provider context", err.Error())
	}
	if !strings.Contains(err.Error(), "store closed") {
		t.Errorf("Messages() error = %q, want wrapped store error", err.Error())
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("upstream hits = %d, want 0", got)
	}
}

func TestMessagesCanceledContextWrapsContextError(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		hits.Add(1)
	}))
	t.Cleanup(srv.Close)

	store := &fakeSecretStore{secret: []byte("hf-token")}
	p := newTestProvider(t, srv.URL, srv.Client(), store)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	resp, err := p.Messages(ctx, llmdomain.AttemptRequest{
		ProviderID: "hf",
		Path:       "/v1/messages",
		Body:       []byte(`{"model":"Smart"}`),
	})
	if err == nil {
		t.Fatal("Messages() error = nil, want context cancellation error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Messages() error = %v, want context.Canceled", err)
	}
	if resp != nil {
		t.Fatalf("Messages() response = %#v, want nil", resp)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("upstream hits = %d, want 0", got)
	}
}

func TestClassifyStatuses(t *testing.T) {
	t.Parallel()

	fixedNow := time.Date(2030, 1, 2, 3, 0, 0, 0, time.UTC)
	futureDate := fixedNow.Add(time.Hour).Format(http.TimeFormat)
	pastDate := fixedNow.Add(-time.Hour).Format(http.TimeFormat)
	cases := []struct {
		name       string
		status     int
		body       string
		retryAfter string
		wantNil    bool
		wantClass  llmdomain.FailureClass
		wantRetry  time.Duration
	}{
		{name: "200", status: http.StatusOK, wantNil: true},
		{name: "400 plain", status: http.StatusBadRequest, body: `{"error":"bad"}`, wantClass: llmdomain.FailureCallerFault},
		{name: "400 model unsupported", status: http.StatusBadRequest, body: `{"error":{"message":"model_not_supported"}}`, wantClass: llmdomain.FailureModelUnsupported},
		{name: "401", status: http.StatusUnauthorized, wantClass: llmdomain.FailureAuthInvalid},
		{name: "403", status: http.StatusForbidden, wantClass: llmdomain.FailureAuthInvalid},
		{name: "429 seconds", status: http.StatusTooManyRequests, retryAfter: "5", wantClass: llmdomain.FailureRateLimit, wantRetry: 5 * time.Second},
		{name: "429 http date", status: http.StatusTooManyRequests, retryAfter: futureDate, wantClass: llmdomain.FailureRateLimit, wantRetry: time.Hour},
		{name: "429 invalid retry after", status: http.StatusTooManyRequests, retryAfter: "soon", wantClass: llmdomain.FailureRateLimit},
		{name: "429 negative retry after", status: http.StatusTooManyRequests, retryAfter: "-5", wantClass: llmdomain.FailureRateLimit},
		{name: "429 huge seconds", status: http.StatusTooManyRequests, retryAfter: "10000000000", wantClass: llmdomain.FailureRateLimit, wantRetry: maxRetryAfter},
		{name: "429 overflowing seconds", status: http.StatusTooManyRequests, retryAfter: "99999999999999999999999999", wantClass: llmdomain.FailureRateLimit, wantRetry: maxRetryAfter},
		{name: "429 far future http date", status: http.StatusTooManyRequests, retryAfter: fixedNow.Add(72 * time.Hour).Format(http.TimeFormat), wantClass: llmdomain.FailureRateLimit, wantRetry: maxRetryAfter},
		{name: "429 past http date", status: http.StatusTooManyRequests, retryAfter: pastDate, wantClass: llmdomain.FailureRateLimit},
		{name: "408", status: http.StatusRequestTimeout, retryAfter: "2", wantClass: llmdomain.FailureTransient, wantRetry: 2 * time.Second},
		{name: "500", status: http.StatusInternalServerError, wantClass: llmdomain.FailureTransient},
		{name: "529", status: 529, retryAfter: "3", wantClass: llmdomain.FailureTransient, wantRetry: 3 * time.Second},
		{name: "422", status: http.StatusUnprocessableEntity, wantClass: llmdomain.FailureCallerFault},
		{name: "404", status: http.StatusNotFound, wantClass: llmdomain.FailureCallerFault},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := classify(tc.status, []byte(tc.body), tc.retryAfter, fixedNow)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("classify() = %#v, want nil", got)
				}
				return
			}
			if got == nil {
				t.Fatal("classify() = nil, want failure")
			}
			if got.Class != tc.wantClass {
				t.Errorf("classify() class = %q, want %q", got.Class, tc.wantClass)
			}
			if got.RetryAfter != tc.wantRetry {
				t.Errorf("classify() RetryAfter = %v, want %v", got.RetryAfter, tc.wantRetry)
			}
		})
	}
}

func TestMessagesUpstream429PassesRetryAfter(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Request-Id", "req-429")
		w.Header().Set("Retry-After", "5")
		w.Header().Set("X-Hidden", "drop-me")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"type":"error"}`))
	}))
	t.Cleanup(srv.Close)

	store := &fakeSecretStore{secret: []byte("hf-token")}
	p := newTestProvider(t, srv.URL, srv.Client(), store)

	resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
		ProviderID: "hf",
		Path:       "/v1/messages",
		Body:       []byte(`{"model":"Smart"}`),
	})
	if err != nil {
		t.Fatalf("Messages() error = %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })

	if resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("Messages() status = %d, want 429", resp.StatusCode)
	}
	if resp.Failure == nil {
		t.Fatal("Messages() failure = nil, want rate limit failure")
	}
	if resp.Failure.Class != llmdomain.FailureRateLimit {
		t.Errorf("failure class = %q, want %q", resp.Failure.Class, llmdomain.FailureRateLimit)
	}
	if resp.Failure.RetryAfter != 5*time.Second {
		t.Errorf("failure RetryAfter = %v, want 5s", resp.Failure.RetryAfter)
	}
	if got := resp.Header.Get("Retry-After"); got != "5" {
		t.Errorf("response Retry-After = %q, want 5", got)
	}
	if got := resp.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("response Content-Type = %q, want application/json", got)
	}
	if got := resp.Header.Get("Request-Id"); got != "req-429" {
		t.Errorf("response Request-Id = %q, want req-429", got)
	}
	if got := resp.Header.Get("X-Hidden"); got != "" {
		t.Errorf("response X-Hidden = %q, want filtered", got)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	if string(body) != `{"type":"error"}` {
		t.Errorf("response body = %q, want %q", string(body), `{"type":"error"}`)
	}
	assertSecretCleared(t, store.lastReturned)
}

func TestMessagesHTTPDateRetryAfterUsesInjectedClock(t *testing.T) {
	t.Parallel()

	fixedNow := time.Date(2030, 1, 2, 3, 0, 0, 0, time.UTC)
	retryAt := fixedNow.Add(45 * time.Second).Format(http.TimeFormat)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", retryAt)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"type":"error"}`))
	}))
	t.Cleanup(srv.Close)

	store := &fakeSecretStore{secret: []byte("hf-token")}
	p, err := New(Config{
		ID:           "hf",
		Zone:         "work",
		BaseURL:      srv.URL,
		SecretKey:    "api_key",
		SecretStore:  store,
		StreamClient: srv.Client(),
		UnaryClient:  srv.Client(),
		Now:          func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
		Path: "/v1/messages",
		Body: []byte(`{"model":"Smart"}`),
	})
	if err != nil {
		t.Fatalf("Messages() error = %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.Failure == nil {
		t.Fatal("Messages() failure = nil, want rate limit failure")
	}
	if resp.Failure.Class != llmdomain.FailureRateLimit {
		t.Errorf("failure class = %q, want %q", resp.Failure.Class, llmdomain.FailureRateLimit)
	}
	if resp.Failure.RetryAfter != 45*time.Second {
		t.Errorf("failure RetryAfter = %v, want 45s", resp.Failure.RetryAfter)
	}
}

func TestListModelsAndCountTokens(t *testing.T) {
	t.Parallel()

	requests := make(chan capturedRequest, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests <- capturedRequest{
			method: r.Method,
			path:   r.URL.Path,
			header: r.Header.Clone(),
			body:   string(body),
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"Fast"},{"id":"Smart","display_name":"Smart Tier"}]}`))
		case "/v1/messages/count_tokens":
			_, _ = w.Write([]byte(`{"input_tokens":42}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	store := &fakeSecretStore{secret: []byte("hf-token")}
	p := newTestProvider(t, srv.URL, srv.Client(), store)

	models, err := p.ListModels(t.Context())
	if err != nil {
		t.Fatalf("ListModels() error = %v", err)
	}
	wantModels := []llmdomain.ModelInfo{
		{ID: "Fast", DisplayName: "Fast"},
		{ID: "Smart", DisplayName: "Smart Tier"},
	}
	if !slices.Equal(models, wantModels) {
		t.Errorf("ListModels() = %#v, want %#v", models, wantModels)
	}
	modelsReq := <-requests
	if modelsReq.method != http.MethodGet || modelsReq.path != "/v1/models" {
		t.Errorf("ListModels request = %s %s, want GET /v1/models", modelsReq.method, modelsReq.path)
	}
	if auth := modelsReq.header.Get("Authorization"); auth != "Bearer hf-token" {
		t.Errorf("ListModels Authorization = %q, want %q", auth, "Bearer hf-token")
	}
	assertSecretCleared(t, store.lastReturned)

	countBody := `{"model":"Smart","messages":[]}`
	out, err := p.CountTokens(t.Context(), []byte(countBody))
	if err != nil {
		t.Fatalf("CountTokens() error = %v", err)
	}
	if string(out) != `{"input_tokens":42}` {
		t.Errorf("CountTokens() = %q, want %q", string(out), `{"input_tokens":42}`)
	}
	countReq := <-requests
	if countReq.method != http.MethodPost || countReq.path != "/v1/messages/count_tokens" {
		t.Errorf("CountTokens request = %s %s, want POST /v1/messages/count_tokens", countReq.method, countReq.path)
	}
	if auth := countReq.header.Get("Authorization"); auth != "Bearer hf-token" {
		t.Errorf("CountTokens Authorization = %q, want %q", auth, "Bearer hf-token")
	}
	if countReq.body != countBody {
		t.Errorf("CountTokens body = %q, want %q", countReq.body, countBody)
	}
	assertSecretCleared(t, store.lastReturned)
}

func TestListModelsAndCountTokensUpstreamErrors(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"boom"}`))
		case "/v1/messages/count_tokens":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(strings.Repeat("x", 5000)))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	store := &fakeSecretStore{secret: []byte("hf-token")}
	p := newTestProvider(t, srv.URL, srv.Client(), store)

	_, err := p.ListModels(t.Context())
	if err == nil {
		t.Fatal("ListModels() error = nil, want upstream status error")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Errorf("ListModels() error = %q, want status 500", err.Error())
	}
	if strings.Contains(err.Error(), "hf-token") {
		t.Errorf("ListModels() error leaked secret: %q", err.Error())
	}

	_, err = p.CountTokens(t.Context(), []byte(`{}`))
	if err == nil {
		t.Fatal("CountTokens() error = nil, want upstream status error")
	}
	if !strings.Contains(err.Error(), "400") {
		t.Errorf("CountTokens() error = %q, want status 400", err.Error())
	}
	if strings.Contains(err.Error(), "hf-token") {
		t.Errorf("CountTokens() error leaked secret: %q", err.Error())
	}
	if len(err.Error()) > maxCountTokensErrorBodyBytes+200 {
		t.Errorf("CountTokens() error length = %d, want limited body", len(err.Error()))
	}

	store.err = llmdomain.ErrSecretNotFound
	if _, err := p.ListModels(t.Context()); err == nil {
		t.Error("ListModels() error = nil, want missing secret error")
	}
	if _, err := p.CountTokens(t.Context(), []byte(`{}`)); err == nil {
		t.Error("CountTokens() error = nil, want missing secret error")
	}
}

func TestListModelsAndCountTokensResponseTooLarge(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(strings.Repeat("x", maxModelsBodyBytes+1)))
		case "/v1/messages/count_tokens":
			_, _ = w.Write([]byte(strings.Repeat("y", maxCountTokensBodyBytes+1)))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	store := &fakeSecretStore{secret: []byte("hf-token")}
	p := newTestProvider(t, srv.URL, srv.Client(), store)

	_, err := p.ListModels(t.Context())
	if err == nil {
		t.Fatal("ListModels() error = nil, want response-too-large error")
	}
	if !strings.Contains(err.Error(), "exceeds limit") || !strings.Contains(err.Error(), "4194304") {
		t.Errorf("ListModels() error = %q, want limit detail", err.Error())
	}
	if strings.Contains(err.Error(), "hf-token") || strings.Contains(err.Error(), "xxxx") {
		t.Errorf("ListModels() error leaked secret or body: %q", err.Error())
	}

	_, err = p.CountTokens(t.Context(), []byte(`{}`))
	if err == nil {
		t.Fatal("CountTokens() error = nil, want response-too-large error")
	}
	if !strings.Contains(err.Error(), "exceeds limit") || !strings.Contains(err.Error(), "1048576") {
		t.Errorf("CountTokens() error = %q, want limit detail", err.Error())
	}
	if strings.Contains(err.Error(), "hf-token") || strings.Contains(err.Error(), "yyyy") {
		t.Errorf("CountTokens() error leaked secret or body: %q", err.Error())
	}
}

func TestListModelsInvalidJSON(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("not-json"))
	}))
	t.Cleanup(srv.Close)

	store := &fakeSecretStore{secret: []byte("hf-token")}
	p := newTestProvider(t, srv.URL, srv.Client(), store)

	if _, err := p.ListModels(t.Context()); err == nil {
		t.Fatal("ListModels() error = nil, want decode error")
	}
}

func TestTransportErrorsReturnError(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	baseURL := srv.URL
	client := srv.Client()
	srv.Close()

	store := &fakeSecretStore{secret: []byte("hf-token")}
	p := newTestProvider(t, baseURL, client, store)

	resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
		Path: "/v1/messages",
		Body: []byte(`{}`),
	})
	if err == nil {
		t.Fatal("Messages() error = nil, want transport error")
	}
	if resp != nil {
		t.Errorf("Messages() response = %#v, want nil", resp)
	}
	if _, err := p.ListModels(t.Context()); err == nil {
		t.Error("ListModels() error = nil, want transport error")
	}
	if _, err := p.CountTokens(t.Context(), []byte(`{}`)); err == nil {
		t.Error("CountTokens() error = nil, want transport error")
	}
}

func TestNewValidatesConfig(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)
	store := &fakeSecretStore{secret: []byte("hf-token")}
	valid := Config{
		ID:           "hf",
		Zone:         "work",
		BaseURL:      srv.URL,
		SecretKey:    "api_key",
		SecretStore:  store,
		StreamClient: srv.Client(),
		UnaryClient:  srv.Client(),
	}

	invalidCases := []struct {
		name   string
		mutate func(*Config)
	}{
		{name: "empty ID", mutate: func(c *Config) { c.ID = "" }},
		{name: "empty zone", mutate: func(c *Config) { c.Zone = "" }},
		{name: "invalid zone", mutate: func(c *Config) { c.Zone = "Work" }},
		{name: "empty BaseURL", mutate: func(c *Config) { c.BaseURL = "" }},
		{name: "relative BaseURL", mutate: func(c *Config) { c.BaseURL = "/v1/messages" }},
		{name: "http non-loopback", mutate: func(c *Config) { c.BaseURL = "http://example.com" }},
		{name: "http localhost lookalike", mutate: func(c *Config) { c.BaseURL = "http://evil.localhost" }},
		{name: "unsupported scheme", mutate: func(c *Config) { c.BaseURL = "ftp://example.com" }},
		{name: "empty host", mutate: func(c *Config) { c.BaseURL = "https://" }},
		{name: "base URL userinfo", mutate: func(c *Config) { c.BaseURL = "https://user:supersecret@example.com" }},
		{name: "base URL query", mutate: func(c *Config) { c.BaseURL = "https://example.com?token=supersecret" }},
		{name: "base URL fragment", mutate: func(c *Config) { c.BaseURL = "https://example.com#supersecret" }},
		{name: "base URL empty query", mutate: func(c *Config) { c.BaseURL = "https://example.com?" }},
		{name: "malformed BaseURL", mutate: func(c *Config) { c.BaseURL = "https://exa mple.com" }},
		{name: "empty SecretKey", mutate: func(c *Config) { c.SecretKey = "" }},
		{name: "nil SecretStore", mutate: func(c *Config) { c.SecretStore = nil }},
		{name: "nil StreamClient", mutate: func(c *Config) { c.StreamClient = nil }},
		{name: "nil UnaryClient", mutate: func(c *Config) { c.UnaryClient = nil }},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg := valid
			tc.mutate(&cfg)
			p, err := New(cfg)
			if err == nil {
				t.Fatal("New() error = nil, want validation error")
			}
			if p != nil {
				t.Fatalf("New() provider = %#v, want nil", p)
			}
			for _, leaked := range []string{"supersecret", "https://user:supersecret@example.com"} {
				if strings.Contains(err.Error(), leaked) {
					t.Fatalf("New() error %q leaked %q", err.Error(), leaked)
				}
			}
		})
	}

	validCases := []struct {
		name        string
		baseURL     string
		wantBaseURL string
	}{
		{name: "https trailing slash", baseURL: "https://example.com/", wantBaseURL: "https://example.com"},
		{name: "http localhost", baseURL: "http://localhost:8080", wantBaseURL: "http://localhost:8080"},
		{name: "http ipv4 loopback", baseURL: "http://127.0.0.1:8080/", wantBaseURL: "http://127.0.0.1:8080"},
		{name: "http ipv6 loopback", baseURL: "http://[::1]:8080", wantBaseURL: "http://[::1]:8080"},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg := valid
			cfg.BaseURL = tc.baseURL
			p, err := New(cfg)
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			if p.ID() != "hf" {
				t.Errorf("ID() = %q, want hf", p.ID())
			}
			if p.Dialect() != Dialect {
				t.Errorf("Dialect() = %q, want %q", p.Dialect(), Dialect)
			}
			if p.Zone() != "work" {
				t.Errorf("Zone() = %q, want work", p.Zone())
			}
			if p.baseURL != tc.wantBaseURL {
				t.Errorf("baseURL = %q, want %q", p.baseURL, tc.wantBaseURL)
			}
			if p.now == nil {
				t.Fatal("Now = nil, want default clock")
			}
		})
	}

	p, err := New(valid)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if got := p.now(); got.IsZero() {
		t.Errorf("default Now() = %v, want non-zero time", got)
	}

	fixed := time.Unix(123, 0)
	customCfg := valid
	customCfg.Now = func() time.Time { return fixed }
	custom, err := New(customCfg)
	if err != nil {
		t.Fatalf("New() with custom Now error = %v", err)
	}
	if got := custom.now(); !got.Equal(fixed) {
		t.Errorf("custom Now() = %v, want %v", got, fixed)
	}
}
