package opencodego

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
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

func (f *fakeSecretStore) GetSecret(ctx context.Context, _, _ string) ([]byte, error) {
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

type capturedRequest struct {
	method string
	path   string
	host   string
	header http.Header
	body   string
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func assertSecretCleared(t *testing.T, secret []byte) {
	t.Helper()
	for i, b := range secret {
		if b != 0 {
			t.Fatalf("secret byte %d not cleared: %d", i, b)
		}
	}
}

func readResponseBody(t *testing.T, resp *llmdomain.UpstreamResponse) string {
	t.Helper()
	if resp == nil || resp.Body == nil {
		return ""
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	_ = resp.Body.Close()
	return string(body)
}

func assertAuthFailure(t *testing.T, resp *llmdomain.UpstreamResponse, hint string) {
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
	if body := readResponseBody(t, resp); body != "" {
		t.Errorf("response body = %q, want empty", body)
	}
}

func newTestProvider(t *testing.T, baseURL string, client *http.Client, store llmdomain.SecretStore) *Provider {
	t.Helper()
	p, err := New(Config{
		ID:           "oc",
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

func rewriteClient(srv *httptest.Server) *http.Client {
	base := srv.Client().Transport
	return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		clone := req.Clone(req.Context())
		clone.Host = req.URL.Host
		clone.URL.Scheme = "http"
		clone.URL.Host = strings.TrimPrefix(srv.URL, "http://")
		return base.RoundTrip(clone)
	})}
}

func TestMessagesAuthHeaderSessionUserAgentAndErrorEnvelope(t *testing.T) {
	t.Parallel()

	t.Run("success forwards allowlisted headers session and user agent", func(t *testing.T) {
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
			w.Header().Set("Request-Id", "req-1")
			w.Header().Set("X-Request-Id", "xreq-1")
			w.Header().Set("Retry-After", "7")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("X-Hidden", "drop-me")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: hello\n\n"))
		}))
		t.Cleanup(srv.Close)

		store := &fakeSecretStore{secret: []byte("oc-secret")}
		p, err := New(Config{
			ID:           "oc",
			Zone:         "work",
			BaseURL:      srv.URL + "/",
			SecretKey:    "api_key",
			SecretStore:  store,
			StreamClient: srv.Client(),
			UnaryClient:  srv.Client(),
			Version:      "1.2.3",
		})
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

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
		reqHeader.Set("User-Agent", "spoofed-agent")
		reqHeader.Set("Authorization", "Bearer incoming")
		reqHeader.Set("X-Api-Key", "client-key")
		reqHeader.Set("X-Custom", "drop-me")
		reqHeader.Set("x-opencode-session", "  hdr\r\n\x01sess  ")

		requestBody := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
		resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
			ProviderID: "oc",
			Model:      "m",
			Zone:       "work",
			Method:     http.MethodPost,
			Path:       "/v1/messages",
			Header:     reqHeader,
			Body:       []byte(requestBody),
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
		if got.body != requestBody {
			t.Errorf("upstream body = %q, want %q", got.body, requestBody)
		}
		if auth := got.header.Get("Authorization"); auth != "Bearer oc-secret" {
			t.Errorf("upstream Authorization = %q, want %q", auth, "Bearer oc-secret")
		}
		if values := got.header.Values("Authorization"); len(values) != 1 {
			t.Errorf("upstream Authorization values = %v, want exactly 1", values)
		}
		if ua := got.header.Get("User-Agent"); ua != "veronica-llm/1.2.3" {
			t.Errorf("upstream User-Agent = %q, want %q", ua, "veronica-llm/1.2.3")
		}
		if session := got.header.Get("x-opencode-session"); session != "work:hdrsess" {
			t.Errorf("upstream x-opencode-session = %q, want %q", session, "work:hdrsess")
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
		}
		for name, want := range wantHeaders {
			if value := got.header.Get(name); value != want {
				t.Errorf("upstream %s = %q, want %q", name, value, want)
			}
		}
		if key := got.header.Get("X-Api-Key"); key != "" {
			t.Errorf("upstream X-Api-Key = %q, want empty", key)
		}
		if _, ok := got.header["X-Custom"]; ok {
			t.Errorf("upstream X-Custom present, want dropped")
		}

		if resp.StatusCode != http.StatusOK {
			t.Errorf("Messages() status = %d, want 200", resp.StatusCode)
		}
		if resp.Failure != nil {
			t.Errorf("Messages() failure = %#v, want nil", resp.Failure)
		}
		for name, want := range map[string]string{
			"Content-Type":  "text/event-stream",
			"Request-Id":    "req-1",
			"X-Request-Id":  "xreq-1",
			"Retry-After":   "7",
			"Cache-Control": "no-cache",
		} {
			if value := resp.Header.Get(name); value != want {
				t.Errorf("response %s = %q, want %q", name, value, want)
			}
		}
		if hidden := resp.Header.Get("X-Hidden"); hidden != "" {
			t.Errorf("response X-Hidden = %q, want filtered", hidden)
		}
		if body := readResponseBody(t, resp); body != "data: hello\n\n" {
			t.Errorf("response body = %q, want %q", body, "data: hello\n\n")
		}
		assertSecretCleared(t, store.lastReturned)
	})

	t.Run("error envelope classified and response filtered", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Request-Id", "req-err")
			w.Header().Set("X-Request-Id", "xreq-err")
			w.Header().Set("Retry-After", "3")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Hidden", "drop-me")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"bad request"}}`))
		}))
		t.Cleanup(srv.Close)

		store := &fakeSecretStore{secret: []byte("oc-secret")}
		p := newTestProvider(t, srv.URL, srv.Client(), store)

		resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
			Path: "/v1/messages",
			Body: []byte(`{"messages":[]}`),
		})
		if err != nil {
			t.Fatalf("Messages() error = %v", err)
		}
		if resp == nil {
			t.Fatal("Messages() response = nil")
		}
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", resp.StatusCode)
		}
		if resp.Failure == nil {
			t.Fatal("failure = nil, want caller fault")
		}
		if resp.Failure.Class != llmdomain.FailureCallerFault {
			t.Errorf("failure class = %q, want %q", resp.Failure.Class, llmdomain.FailureCallerFault)
		}
		if resp.Failure.RetryAfter != 0 {
			t.Errorf("failure RetryAfter = %v, want 0", resp.Failure.RetryAfter)
		}
		if got := resp.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("response Content-Type = %q, want application/json", got)
		}
		if got := resp.Header.Get("Request-Id"); got != "req-err" {
			t.Errorf("response Request-Id = %q, want req-err", got)
		}
		if got := resp.Header.Get("X-Request-Id"); got != "xreq-err" {
			t.Errorf("response X-Request-Id = %q, want xreq-err", got)
		}
		if got := resp.Header.Get("Retry-After"); got != "3" {
			t.Errorf("response Retry-After = %q, want 3", got)
		}
		if got := resp.Header.Get("Cache-Control"); got != "no-store" {
			t.Errorf("response Cache-Control = %q, want no-store", got)
		}
		if got := resp.Header.Get("X-Hidden"); got != "" {
			t.Errorf("response X-Hidden = %q, want filtered", got)
		}
		wantBody := `{"type":"error","error":{"type":"invalid_request_error","message":"bad request"}}`
		if body := readResponseBody(t, resp); body != wantBody {
			t.Errorf("response body = %q, want %q", body, wantBody)
		}
		assertSecretCleared(t, store.lastReturned)
	})

	t.Run("empty path defaults to messages path", func(t *testing.T) {
		t.Parallel()

		captured := make(chan capturedRequest, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			captured <- capturedRequest{method: r.Method, path: r.URL.Path, header: r.Header.Clone()}
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)

		store := &fakeSecretStore{secret: []byte("oc-secret")}
		p := newTestProvider(t, srv.URL, srv.Client(), store)
		resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{Body: []byte(`{}`)})
		if err != nil {
			t.Fatalf("Messages() error = %v", err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		got := <-captured
		if got.path != "/v1/messages" || got.method != http.MethodPost {
			t.Errorf("upstream request = %s %s, want POST /v1/messages", got.method, got.path)
		}
		if got := got.header.Get("Content-Type"); got != "application/json" {
			t.Errorf("upstream Content-Type = %q, want application/json default", got)
		}
	})

	t.Run("preserves explicit content type", func(t *testing.T) {
		t.Parallel()

		captured := make(chan capturedRequest, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			captured <- capturedRequest{method: r.Method, path: r.URL.Path, header: r.Header.Clone()}
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)

		store := &fakeSecretStore{secret: []byte("oc-secret")}
		p := newTestProvider(t, srv.URL, srv.Client(), store)
		header := http.Header{}
		header.Set("Content-Type", "application/json; charset=utf-8")
		resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{Header: header, Body: []byte(`{}`)})
		if err != nil {
			t.Fatalf("Messages() error = %v", err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		got := <-captured
		if value := got.header.Get("Content-Type"); value != "application/json; charset=utf-8" {
			t.Errorf("upstream Content-Type = %q, want preserved client value", value)
		}
	})

	t.Run("invalid path returns error and clears credential", func(t *testing.T) {
		t.Parallel()

		store := &fakeSecretStore{secret: []byte("oc-secret")}
		p := newTestProvider(t, "http://127.0.0.1:1", http.DefaultClient, store)
		resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
			Path: "/v1/messages\x7f",
			Body: []byte(`{}`),
		})
		if err == nil {
			t.Fatal("Messages() error = nil, want request build error")
		}
		if resp != nil {
			t.Errorf("Messages() response = %#v, want nil", resp)
		}
		if strings.Contains(err.Error(), "oc-secret") {
			t.Errorf("Messages() error leaked secret: %q", err.Error())
		}
		assertSecretCleared(t, store.lastReturned)
	})
}

func TestMessagesErrorBodyBounded(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(strings.Repeat("x", maxErrorBodyBytes+2048)))
	}))
	t.Cleanup(srv.Close)

	store := &fakeSecretStore{secret: []byte("oc-secret")}
	p := newTestProvider(t, srv.URL, srv.Client(), store)

	resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
		Path: "/v1/messages",
		Body: []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("Messages() error = %v", err)
	}
	body := readResponseBody(t, resp)
	if len(body) != maxErrorBodyBytes {
		t.Errorf("response body length = %d, want %d", len(body), maxErrorBodyBytes)
	}
	if resp.Failure == nil || resp.Failure.Class != llmdomain.FailureTransient {
		t.Errorf("failure = %#v, want transient", resp.Failure)
	}
}

func TestMissingSecret401NoDial(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		hits.Add(1)
	}))
	t.Cleanup(srv.Close)

	t.Run("missing secret returns 401 without dial", func(t *testing.T) {
		t.Parallel()

		store := &fakeSecretStore{err: llmdomain.ErrSecretNotFound}
		p := newTestProvider(t, srv.URL, srv.Client(), store)

		resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
			Path: "/v1/messages",
			Body: []byte(`{}`),
		})
		if err != nil {
			t.Fatalf("Messages() error = %v", err)
		}
		assertAuthFailure(t, resp, "credential missing for provider oc")

		if _, err := p.ListModels(t.Context()); err == nil {
			t.Error("ListModels() error = nil, want missing credential error")
		}
		if _, err := p.CountTokens(t.Context(), []byte(`{}`)); err == nil {
			t.Error("CountTokens() error = nil, want missing credential error")
		}
		if _, err := p.CredentialDigest(t.Context()); err == nil {
			t.Error("CredentialDigest() error = nil, want missing credential error")
		}
		if got := hits.Load(); got != 0 {
			t.Fatalf("upstream hits = %d, want 0", got)
		}
	})

	t.Run("empty secret returns 401 without dial", func(t *testing.T) {
		t.Parallel()

		store := &fakeSecretStore{}
		p := newTestProvider(t, srv.URL, srv.Client(), store)

		resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
			Path: "/v1/messages",
			Body: []byte(`{}`),
		})
		if err != nil {
			t.Fatalf("Messages() error = %v", err)
		}
		assertAuthFailure(t, resp, "credential missing for provider oc")
		if got := hits.Load(); got != 0 {
			t.Fatalf("upstream hits = %d, want 0", got)
		}
	})

	t.Run("generic secret store error returns error without dial", func(t *testing.T) {
		t.Parallel()

		store := &fakeSecretStore{err: errors.New("store closed")}
		p := newTestProvider(t, srv.URL, srv.Client(), store)

		resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
			Path: "/v1/messages",
			Body: []byte(`{}`),
		})
		if err == nil {
			t.Fatal("Messages() error = nil, want secret store error")
		}
		if resp != nil {
			t.Fatalf("Messages() response = %#v, want nil", resp)
		}
		if !strings.Contains(err.Error(), "load credential for provider oc") ||
			!strings.Contains(err.Error(), "store closed") {
			t.Errorf("Messages() error = %q, want provider context and wrapped store error", err.Error())
		}
		if _, err := p.ListModels(t.Context()); err == nil {
			t.Error("ListModels() error = nil, want secret store error")
		}
		if _, err := p.CountTokens(t.Context(), []byte(`{}`)); err == nil {
			t.Error("CountTokens() error = nil, want secret store error")
		}
		if _, err := p.CredentialDigest(t.Context()); err == nil {
			t.Error("CredentialDigest() error = nil, want secret store error")
		}
		if got := hits.Load(); got != 0 {
			t.Fatalf("upstream hits = %d, want 0", got)
		}
	})

	t.Run("canceled context wraps context error without dial", func(t *testing.T) {
		t.Parallel()

		store := &fakeSecretStore{secret: []byte("oc-secret")}
		p := newTestProvider(t, srv.URL, srv.Client(), store)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		resp, err := p.Messages(ctx, llmdomain.AttemptRequest{
			Path: "/v1/messages",
			Body: []byte(`{}`),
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
	})
}

func TestCredentialCommandRunsWithoutShellAndDigest(t *testing.T) {
	t.Parallel()

	captured := make(chan capturedRequest, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured <- capturedRequest{method: r.Method, path: r.URL.Path, header: r.Header.Clone(), body: string(body)}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	argv := []string{"/usr/local/bin/oc-console", "token", "--flag;echo pwn"}
	calls := 0
	var gotArgv []string
	var returned []byte
	run := func(ctx context.Context, args []string) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		calls++
		gotArgv = slices.Clone(args)
		returned = []byte("  command-token \n")
		return returned, nil
	}

	store := &fakeSecretStore{}
	p, err := New(Config{
		ID:                "oc",
		Zone:              "work",
		BaseURL:           srv.URL,
		CredentialCommand: argv,
		SecretStore:       store,
		StreamClient:      srv.Client(),
		UnaryClient:       srv.Client(),
		Version:           "cmd-1",
		RunCommand:        run,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
		Path: "/v1/messages",
		Body: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
	})
	if err != nil {
		t.Fatalf("Messages() error = %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })

	got := <-captured
	if auth := got.header.Get("Authorization"); auth != "Bearer command-token" {
		t.Errorf("Authorization = %q, want %q", auth, "Bearer command-token")
	}
	if ua := got.header.Get("User-Agent"); ua != "veronica-llm/cmd-1" {
		t.Errorf("User-Agent = %q, want %q", ua, "veronica-llm/cmd-1")
	}
	if session := got.header.Get("x-opencode-session"); !strings.HasPrefix(session, "work:") {
		t.Errorf("x-opencode-session = %q, want work: prefix", session)
	}
	if calls != 1 {
		t.Errorf("RunCommand calls = %d, want 1", calls)
	}
	if !slices.Equal(gotArgv, argv) {
		t.Errorf("RunCommand argv = %q, want %q", gotArgv, argv)
	}
	if store.gets != 0 {
		t.Errorf("SecretStore.GetSecret calls = %d, want 0 in command mode", store.gets)
	}
	assertSecretCleared(t, returned)

	digest1, err := p.CredentialDigest(t.Context())
	if err != nil {
		t.Fatalf("CredentialDigest() error = %v", err)
	}
	digest2, err := p.CredentialDigest(t.Context())
	if err != nil {
		t.Fatalf("CredentialDigest() error = %v", err)
	}
	wantDigest := llmdomain.DigestToken([]byte("command-token"))
	if digest1 != wantDigest || digest2 != wantDigest {
		t.Errorf("CredentialDigest() = %q, %q, want %q", digest1, digest2, wantDigest)
	}
	if calls != 3 {
		t.Errorf("RunCommand calls = %d, want 3 (re-resolved per request)", calls)
	}
	assertSecretCleared(t, returned)

	if err := p.RefreshToken(t.Context()); err != nil {
		t.Errorf("RefreshToken() error = %v, want nil", err)
	}

	authFailureCases := []struct {
		name string
		run  func(context.Context, []string) ([]byte, error)
	}{
		{
			name: "empty output",
			run:  func(context.Context, []string) ([]byte, error) { return []byte(" \r\n\t"), nil },
		},
		{
			name: "control characters in output",
			run:  func(context.Context, []string) ([]byte, error) { return []byte("tok\r\nen"), nil },
		},
		{
			name: "command error",
			run: func(context.Context, []string) ([]byte, error) {
				return []byte("stdout-secret"), errors.New("stderr-secret")
			},
		},
	}
	for _, tc := range authFailureCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var failHits atomic.Int32
			failSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				failHits.Add(1)
			}))
			t.Cleanup(failSrv.Close)

			var localReturned []byte
			failRun := func(ctx context.Context, args []string) ([]byte, error) {
				raw, err := tc.run(ctx, args)
				localReturned = raw
				return raw, err
			}
			failStore := &fakeSecretStore{}
			failProvider, err := New(Config{
				ID:                "oc",
				Zone:              "work",
				BaseURL:           failSrv.URL,
				CredentialCommand: []string{"/bin/oc", "token"},
				SecretStore:       failStore,
				StreamClient:      failSrv.Client(),
				UnaryClient:       failSrv.Client(),
				RunCommand:        failRun,
			})
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}

			failResp, err := failProvider.Messages(t.Context(), llmdomain.AttemptRequest{
				Path: "/v1/messages",
				Body: []byte(`{}`),
			})
			if err != nil {
				t.Fatalf("Messages() error = %v", err)
			}
			assertAuthFailure(t, failResp, "credential command failed for provider oc")
			if got := failHits.Load(); got != 0 {
				t.Fatalf("upstream hits = %d, want 0", got)
			}
			assertSecretCleared(t, localReturned)
		})
	}
}

func TestDefaultRunCommand(t *testing.T) {
	// Not parallel: t.Setenv applies to the child process environment.
	helper := []string{os.Args[0], "-test.run=^TestCredentialCommandHelperProcess$"}

	t.Run("trims helper output", func(t *testing.T) {
		t.Setenv("OPENCODEGO_HELPER_MODE", "token")

		captured := make(chan capturedRequest, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			captured <- capturedRequest{header: r.Header.Clone()}
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)

		store := &fakeSecretStore{}
		p, err := New(Config{
			ID:                "oc",
			Zone:              "work",
			BaseURL:           srv.URL,
			CredentialCommand: helper,
			SecretStore:       store,
			StreamClient:      srv.Client(),
			UnaryClient:       srv.Client(),
		})
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
			Path: "/v1/messages",
			Body: []byte(`{}`),
		})
		if err != nil {
			t.Fatalf("Messages() error = %v", err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		got := <-captured
		if auth := got.header.Get("Authorization"); auth != "Bearer helper-token" {
			t.Errorf("Authorization = %q, want %q", auth, "Bearer helper-token")
		}
		if ua := got.header.Get("User-Agent"); ua != "veronica-llm/dev" {
			t.Errorf("User-Agent = %q, want %q", ua, "veronica-llm/dev")
		}
	})

	failureModes := []struct {
		mode string
	}{
		{mode: "fail"},
		{mode: "oversize"},
		{mode: "empty"},
	}
	for _, tc := range failureModes {
		t.Run("helper "+tc.mode+" rejected without dial", func(t *testing.T) {
			t.Setenv("OPENCODEGO_HELPER_MODE", tc.mode)

			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				hits.Add(1)
			}))
			t.Cleanup(srv.Close)

			store := &fakeSecretStore{}
			p, err := New(Config{
				ID:                "oc",
				Zone:              "work",
				BaseURL:           srv.URL,
				CredentialCommand: helper,
				SecretStore:       store,
				StreamClient:      srv.Client(),
				UnaryClient:       srv.Client(),
			})
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
				Path: "/v1/messages",
				Body: []byte(`{}`),
			})
			if err != nil {
				t.Fatalf("Messages() error = %v", err)
			}
			assertAuthFailure(t, resp, "credential command failed for provider oc")
			if strings.Contains(resp.Failure.Hint, "secret") || strings.Contains(resp.Failure.Hint, "zzzz") {
				t.Errorf("failure hint leaked command output: %q", resp.Failure.Hint)
			}
			if got := hits.Load(); got != 0 {
				t.Fatalf("upstream hits = %d, want 0", got)
			}
		})
	}

	t.Run("grandchild holding stdout does not block past WaitDelay", func(t *testing.T) {
		pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
		t.Setenv("OPENCODEGO_HELPER_MODE", "grandchild")
		t.Setenv("OPENCODEGO_GRANDCHILD_PIDFILE", pidFile)

		stdout := cappedBuffer{limit: maxCommandOutputBytes}
		start := time.Now()
		err := runCredentialCommand(t.Context(), helper, &stdout, 50*time.Millisecond)
		elapsed := time.Since(start)
		if !errors.Is(err, exec.ErrWaitDelay) {
			t.Fatalf("runCredentialCommand() error = %v, want exec.ErrWaitDelay", err)
		}
		if elapsed > 2*time.Second {
			t.Errorf("elapsed = %v, want bounded by WaitDelay", elapsed)
		}
		pidBytes, readErr := os.ReadFile(pidFile)
		if readErr != nil {
			t.Fatalf("read grandchild pid file: %v", readErr)
		}
		pid, convErr := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
		if convErr != nil {
			t.Fatalf("parse grandchild pid: %v", convErr)
		}
		t.Cleanup(func() {
			if proc, findErr := os.FindProcess(pid); findErr == nil {
				_ = proc.Kill()
			}
		})
	})

	t.Run("direct validation errors", func(t *testing.T) {
		if _, err := defaultRunCommand(t.Context(), nil); err == nil {
			t.Error("defaultRunCommand(nil) error = nil, want error")
		}
		if _, err := defaultRunCommand(t.Context(), []string{""}); err == nil {
			t.Error("defaultRunCommand empty program error = nil, want error")
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := defaultRunCommand(ctx, helper); err == nil {
			t.Error("defaultRunCommand canceled context error = nil, want error")
		}
		if commandWaitDelay != 5*time.Second {
			t.Errorf("commandWaitDelay = %v, want 5s", commandWaitDelay)
		}
	})
}

func TestCredentialCommandHelperProcess(t *testing.T) {
	mode := os.Getenv("OPENCODEGO_HELPER_MODE")
	if mode == "" {
		return
	}
	switch mode {
	case "token":
		_, _ = os.Stdout.WriteString("  helper-token \n")
		os.Exit(0)
	case "fail":
		_, _ = os.Stdout.WriteString("stdout-secret-value")
		_, _ = os.Stderr.WriteString("stderr-secret-value")
		os.Exit(3)
	case "oversize":
		_, _ = os.Stdout.WriteString(strings.Repeat("z", maxCommandOutputBytes+16))
		os.Exit(0)
	case "empty":
		os.Exit(0)
	case "grandchild":
		child := exec.Command(os.Args[0], "-test.run=^TestCredentialCommandHelperProcess$")
		child.Env = append(os.Environ(), "OPENCODEGO_HELPER_MODE=holdstdout")
		child.Stdout = os.Stdout
		if err := child.Start(); err != nil {
			os.Exit(4)
		}
		pidFile := os.Getenv("OPENCODEGO_GRANDCHILD_PIDFILE")
		if pidFile != "" {
			_ = os.WriteFile(pidFile, []byte(strconv.Itoa(child.Process.Pid)), 0o600)
		}
		os.Exit(0)
	case "holdstdout":
		<-time.After(30 * time.Second)
		os.Exit(0)
	}
	os.Exit(0)
}

func TestBare400MapsTransient(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		body string
	}{
		{name: "empty body", body: ""},
		{name: "whitespace body", body: " \n\t "},
		{name: "empty object", body: "{}"},
		{name: "type only", body: `{"type":"error"}`},
		{name: "message only", body: `{"message":"no error key"}`},
		{name: "null error", body: `{"error":null}`},
		{name: "non json", body: "not-json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(srv.Close)

			store := &fakeSecretStore{secret: []byte("oc-secret")}
			p := newTestProvider(t, srv.URL, srv.Client(), store)

			resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
				Path: "/v1/messages",
				Body: []byte(`{"messages":[]}`),
			})
			if err != nil {
				t.Fatalf("Messages() error = %v", err)
			}
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", resp.StatusCode)
			}
			if resp.Failure == nil {
				t.Fatal("failure = nil, want transient failure")
			}
			if resp.Failure.Class != llmdomain.FailureTransient {
				t.Errorf("failure class = %q, want %q", resp.Failure.Class, llmdomain.FailureTransient)
			}
			if resp.Failure.RetryAfter != 0 {
				t.Errorf("failure RetryAfter = %v, want 0", resp.Failure.RetryAfter)
			}
			policy := llmdomain.PolicyFor(resp.Failure.Class)
			if !policy.RetrySame || !policy.SameZoneFallback {
				t.Errorf("transient policy = %#v, want retry and same-zone fallback", policy)
			}
			if policy.Cooldown != "" {
				t.Errorf("transient cooldown = %q, want none", policy.Cooldown)
			}
			if body := readResponseBody(t, resp); body != tc.body {
				t.Errorf("response body = %q, want %q", body, tc.body)
			}
		})
	}

	t.Run("error envelope is caller fault", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"bad request"}}`))
		}))
		t.Cleanup(srv.Close)

		store := &fakeSecretStore{secret: []byte("oc-secret")}
		p := newTestProvider(t, srv.URL, srv.Client(), store)

		resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
			Path: "/v1/messages",
			Body: []byte(`{}`),
		})
		if err != nil {
			t.Fatalf("Messages() error = %v", err)
		}
		if resp.Failure == nil || resp.Failure.Class != llmdomain.FailureCallerFault {
			t.Fatalf("failure = %#v, want caller fault", resp.Failure)
		}
	})
}

func TestModelNotSupportedAndAuthClassification(t *testing.T) {
	t.Parallel()

	fixedNow := time.Date(2031, 5, 6, 7, 8, 9, 0, time.UTC)
	futureDate := fixedNow.Add(30 * time.Second).Format(http.TimeFormat)
	pastDate := fixedNow.Add(-time.Minute).Format(http.TimeFormat)
	farFutureDate := fixedNow.Add(72 * time.Hour).Format(http.TimeFormat)

	cases := []struct {
		name        string
		status      int
		body        string
		retryAfter  string
		commandMode bool
		wantClass   llmdomain.FailureClass
		wantRetry   time.Duration
	}{
		{
			name:      "400 model not supported envelope",
			status:    http.StatusBadRequest,
			body:      `{"type":"error","error":{"type":"invalid_request_error","message":"model_not_supported"}}`,
			wantClass: llmdomain.FailureModelUnsupported,
		},
		{
			name:      "400 model not supported plain",
			status:    http.StatusBadRequest,
			body:      `{"error":{"message":"model_not_supported: nope"}}`,
			wantClass: llmdomain.FailureModelUnsupported,
		},
		{name: "401 secret mode invalid", status: http.StatusUnauthorized, body: `{"type":"error"}`, wantClass: llmdomain.FailureAuthInvalid},
		{name: "401 command mode expired", status: http.StatusUnauthorized, body: `{"type":"error"}`, commandMode: true, wantClass: llmdomain.FailureAuthExpired},
		{name: "403 forbidden", status: http.StatusForbidden, body: `{"type":"error"}`, wantClass: llmdomain.FailureAuthInvalid},
		{name: "429 seconds", status: http.StatusTooManyRequests, retryAfter: "5", wantClass: llmdomain.FailureRateLimit, wantRetry: 5 * time.Second},
		{name: "429 huge seconds clamped", status: http.StatusTooManyRequests, retryAfter: "10000000000", wantClass: llmdomain.FailureRateLimit, wantRetry: 24 * time.Hour},
		{name: "429 overflowing seconds clamped", status: http.StatusTooManyRequests, retryAfter: "99999999999999999999999999", wantClass: llmdomain.FailureRateLimit, wantRetry: 24 * time.Hour},
		{name: "429 http date", status: http.StatusTooManyRequests, retryAfter: futureDate, wantClass: llmdomain.FailureRateLimit, wantRetry: 30 * time.Second},
		{name: "429 far future date clamped", status: http.StatusTooManyRequests, retryAfter: farFutureDate, wantClass: llmdomain.FailureRateLimit, wantRetry: 24 * time.Hour},
		{name: "429 past date", status: http.StatusTooManyRequests, retryAfter: pastDate, wantClass: llmdomain.FailureRateLimit},
		{name: "429 invalid retry after", status: http.StatusTooManyRequests, retryAfter: "soon", wantClass: llmdomain.FailureRateLimit},
		{name: "429 negative retry after", status: http.StatusTooManyRequests, retryAfter: "-5", wantClass: llmdomain.FailureRateLimit},
		{name: "408 timeout", status: http.StatusRequestTimeout, retryAfter: "2", wantClass: llmdomain.FailureTransient},
		{name: "500 server error", status: http.StatusInternalServerError, wantClass: llmdomain.FailureTransient},
		{name: "529 overloaded", status: 529, retryAfter: "3", wantClass: llmdomain.FailureTransient},
		{name: "422 unprocessable", status: http.StatusUnprocessableEntity, wantClass: llmdomain.FailureCallerFault},
		{name: "404 not found", status: http.StatusNotFound, wantClass: llmdomain.FailureCallerFault},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(srv.Close)

			cfg := Config{
				ID:           "oc",
				Zone:         "work",
				BaseURL:      srv.URL,
				SecretStore:  &fakeSecretStore{secret: []byte("oc-secret")},
				StreamClient: srv.Client(),
				UnaryClient:  srv.Client(),
				Now:          func() time.Time { return fixedNow },
			}
			if tc.commandMode {
				cfg.CredentialCommand = []string{"/usr/local/bin/oc-console", "token"}
				cfg.RunCommand = func(context.Context, []string) ([]byte, error) {
					return []byte("command-token"), nil
				}
			} else {
				cfg.SecretKey = "api_key"
			}
			p, err := New(cfg)
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}

			resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
				Path: "/v1/messages",
				Body: []byte(`{}`),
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
			if got := resp.Failure.Hint; got != "" {
				t.Errorf("failure hint = %q, want empty", got)
			}
		})
	}
}

func TestListModelsStripsSessionHeaderAndMetadataOffByDefault(t *testing.T) {
	t.Parallel()

	captured := make(chan capturedRequest, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		captured <- capturedRequest{method: r.Method, path: r.URL.Path, header: r.Header.Clone()}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"Fast"},{"id":"Smart","display_name":"Smart Tier"}]}`))
	}))
	t.Cleanup(srv.Close)

	var metadataHits atomic.Int32
	metadataClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		metadataHits.Add(1)
		return nil, errors.New("metadata must not be called")
	})}
	store := &fakeSecretStore{secret: []byte("oc-token")}
	p, err := New(Config{
		ID:             "oc",
		Zone:           "work",
		BaseURL:        srv.URL,
		SecretKey:      "api_key",
		SecretStore:    store,
		StreamClient:   srv.Client(),
		UnaryClient:    srv.Client(),
		MetadataClient: metadataClient,
		Version:        "2.0.0",
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	models, err := p.ListModels(t.Context())
	if err != nil {
		t.Fatalf("ListModels() error = %v", err)
	}
	want := []llmdomain.ModelInfo{
		{ID: "Fast", DisplayName: "Fast"},
		{ID: "Smart", DisplayName: "Smart Tier"},
	}
	if !slices.Equal(models, want) {
		t.Errorf("ListModels() = %#v, want %#v", models, want)
	}

	got := <-captured
	if got.method != http.MethodGet || got.path != "/v1/models" {
		t.Errorf("ListModels request = %s %s, want GET /v1/models", got.method, got.path)
	}
	if auth := got.header.Get("Authorization"); auth != "Bearer oc-token" {
		t.Errorf("ListModels Authorization = %q, want %q", auth, "Bearer oc-token")
	}
	if ua := got.header.Get("User-Agent"); ua != "veronica-llm/2.0.0" {
		t.Errorf("ListModels User-Agent = %q, want %q", ua, "veronica-llm/2.0.0")
	}
	if values := got.header.Values("x-opencode-session"); len(values) != 0 {
		t.Errorf("ListModels x-opencode-session = %v, want absent", values)
	}
	if _, ok := got.header["X-Opencode-Session"]; ok {
		t.Error("ListModels sent X-Opencode-Session header, want absent")
	}
	if hits := metadataHits.Load(); hits != 0 {
		t.Errorf("metadata requests = %d, want 0 when FetchMetadata is false", hits)
	}
	assertSecretCleared(t, store.lastReturned)
}

func TestListModelsAndCountTokensUpstreamErrors(t *testing.T) {
	t.Parallel()

	t.Run("list models status malformed and oversized", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name       string
			status     int
			body       string
			wantSubstr string
		}{
			{name: "non 200", status: http.StatusInternalServerError, body: "boom-secret", wantSubstr: "500"},
			{name: "invalid json", status: http.StatusOK, body: "not-json", wantSubstr: "decode models response"},
			{name: "too large", status: http.StatusOK, body: strings.Repeat("x", maxModelsBodyBytes+1), wantSubstr: "exceeds limit"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				}))
				t.Cleanup(srv.Close)

				store := &fakeSecretStore{secret: []byte("oc-token")}
				p := newTestProvider(t, srv.URL, srv.Client(), store)
				_, err := p.ListModels(t.Context())
				if err == nil {
					t.Fatal("ListModels() error = nil, want error")
				}
				if !strings.Contains(err.Error(), tc.wantSubstr) {
					t.Errorf("ListModels() error = %q, want substring %q", err.Error(), tc.wantSubstr)
				}
				if strings.Contains(err.Error(), "oc-token") || strings.Contains(err.Error(), "boom-secret") {
					t.Errorf("ListModels() error leaked secret or body: %q", err.Error())
				}
				assertSecretCleared(t, store.lastReturned)
			})
		}
	})

	t.Run("transport error", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		baseURL, client := srv.URL, srv.Client()
		srv.Close()

		store := &fakeSecretStore{secret: []byte("oc-token")}
		p := newTestProvider(t, baseURL, client, store)
		if _, err := p.ListModels(t.Context()); err == nil {
			t.Error("ListModels() error = nil, want transport error")
		}
		if _, err := p.CountTokens(t.Context(), []byte(`{}`)); err == nil {
			t.Error("CountTokens() error = nil, want transport error")
		}
	})

	t.Run("credential command failure", func(t *testing.T) {
		t.Parallel()

		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			hits.Add(1)
		}))
		t.Cleanup(srv.Close)

		p, err := New(Config{
			ID:                "oc",
			Zone:              "work",
			BaseURL:           srv.URL,
			CredentialCommand: []string{"/bin/oc", "token"},
			SecretStore:       &fakeSecretStore{},
			StreamClient:      srv.Client(),
			UnaryClient:       srv.Client(),
			RunCommand: func(context.Context, []string) ([]byte, error) {
				return nil, errors.New("command failed secret-out")
			},
		})
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		if _, err := p.ListModels(t.Context()); err == nil {
			t.Error("ListModels() error = nil, want credential command error")
		} else if strings.Contains(err.Error(), "secret-out") {
			t.Errorf("ListModels() error leaked command output: %q", err.Error())
		}
		if _, err := p.CountTokens(t.Context(), []byte(`{}`)); err == nil {
			t.Error("CountTokens() error = nil, want credential command error")
		}
		if got := hits.Load(); got != 0 {
			t.Fatalf("upstream hits = %d, want 0", got)
		}
	})
}

func TestFetchMetadataMergesAndSurvivesFailure(t *testing.T) {
	t.Parallel()

	t.Run("merges names from primary metadata catalog", func(t *testing.T) {
		t.Parallel()

		var baseHits, primaryHits, fallbackHits atomic.Int32
		metaCaptured := make(chan capturedRequest, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/inference/go/anthropic/v1/models":
				baseHits.Add(1)
				_, _ = w.Write([]byte(`{"data":[{"id":"m1"},{"id":"m2","display_name":"Base Two"},{"id":"m3"},{"id":"m4"}]}`))
			case r.URL.Path == "/api.json" && r.Host == "models.opencode.ai":
				primaryHits.Add(1)
				metaCaptured <- capturedRequest{method: r.Method, path: r.URL.Path, host: r.Host, header: r.Header.Clone()}
				_, _ = w.Write([]byte(`{
					"opencode": {"models": {
						"m1": {"name": "OpenCode M1"},
						"m2": {"name": "OpenCode M2"},
						"m3": {"name": "OpenCode M3"}
					}},
					"opencode-go": {"models": {
						"m1": {"name": "  Go M1\r\n ", "limit": {"context": 200000}}
					}},
					"other": {"models": {
						"m4": {"name": "Other M4"},
						"ghost": {"name": "Ghost"}
					}},
					"broken": "not-an-object",
					"weird": {"models": {"m4": "not-an-object"}}
				}`))
			case r.URL.Path == "/api.json" && r.Host == "models.dev":
				fallbackHits.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		store := &fakeSecretStore{secret: []byte("oc-token")}
		client := rewriteClient(srv)
		p, err := New(Config{
			ID:             "oc",
			Zone:           "work",
			SecretKey:      "api_key",
			SecretStore:    store,
			StreamClient:   client,
			UnaryClient:    client,
			MetadataClient: client,
			FetchMetadata:  true,
			Version:        "meta-1",
		})
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		models, err := p.ListModels(t.Context())
		if err != nil {
			t.Fatalf("ListModels() error = %v", err)
		}
		want := []llmdomain.ModelInfo{
			{ID: "m1", DisplayName: "Go M1"},
			{ID: "m2", DisplayName: "Base Two"},
			{ID: "m3", DisplayName: "OpenCode M3"},
			{ID: "m4", DisplayName: "Other M4"},
		}
		if !slices.Equal(models, want) {
			t.Errorf("ListModels() = %#v, want %#v", models, want)
		}
		if baseHits.Load() != 1 || primaryHits.Load() != 1 || fallbackHits.Load() != 0 {
			t.Errorf("hits base=%d primary=%d fallback=%d, want 1/1/0",
				baseHits.Load(), primaryHits.Load(), fallbackHits.Load())
		}
		meta := <-metaCaptured
		if auth := meta.header.Get("Authorization"); auth != "" {
			t.Errorf("metadata Authorization = %q, want empty", auth)
		}
		if values := meta.header.Values("x-opencode-session"); len(values) != 0 {
			t.Errorf("metadata x-opencode-session = %v, want absent", values)
		}
		if ua := meta.header.Get("User-Agent"); ua != "veronica-llm/meta-1" {
			t.Errorf("metadata User-Agent = %q, want %q", ua, "veronica-llm/meta-1")
		}
		assertSecretCleared(t, store.lastReturned)
	})

	t.Run("falls back to secondary metadata through unary client", func(t *testing.T) {
		t.Parallel()

		var primaryHits, fallbackHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/inference/go/anthropic/v1/models":
				_, _ = w.Write([]byte(`{"data":[{"id":"m1"},{"id":"m2"}]}`))
			case r.URL.Path == "/api.json" && r.Host == "models.opencode.ai":
				primaryHits.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			case r.URL.Path == "/api.json" && r.Host == "models.dev":
				fallbackHits.Add(1)
				_, _ = w.Write([]byte(`{"opencode-go":{"models":{"m1":{"name":"Fallback M1"}}}}`))
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		store := &fakeSecretStore{secret: []byte("oc-token")}
		client := rewriteClient(srv)
		p, err := New(Config{
			ID:            "oc",
			Zone:          "work",
			BaseURL:       DefaultBaseURL + "/",
			SecretKey:     "api_key",
			SecretStore:   store,
			StreamClient:  client,
			UnaryClient:   client,
			FetchMetadata: true,
		})
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		if p.metadataClient != p.unaryClient {
			t.Fatal("MetadataClient did not fall back to UnaryClient")
		}

		models, err := p.ListModels(t.Context())
		if err != nil {
			t.Fatalf("ListModels() error = %v", err)
		}
		want := []llmdomain.ModelInfo{
			{ID: "m1", DisplayName: "Fallback M1"},
			{ID: "m2", DisplayName: "m2"},
		}
		if !slices.Equal(models, want) {
			t.Errorf("ListModels() = %#v, want %#v", models, want)
		}
		if primaryHits.Load() != 1 || fallbackHits.Load() != 1 {
			t.Errorf("metadata hits primary=%d fallback=%d, want 1/1", primaryHits.Load(), fallbackHits.Load())
		}
	})

	t.Run("survives invalid and failed metadata", func(t *testing.T) {
		t.Parallel()

		var primaryHits, fallbackHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/inference/go/anthropic/v1/models":
				_, _ = w.Write([]byte(`{"data":[{"id":"m1"},{"id":"m2","display_name":"Base Two"}]}`))
			case r.URL.Path == "/api.json" && r.Host == "models.opencode.ai":
				primaryHits.Add(1)
				_, _ = w.Write([]byte("not-json"))
			case r.URL.Path == "/api.json" && r.Host == "models.dev":
				fallbackHits.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		store := &fakeSecretStore{secret: []byte("oc-token")}
		client := rewriteClient(srv)
		p, err := New(Config{
			ID:             "oc",
			Zone:           "work",
			SecretKey:      "api_key",
			SecretStore:    store,
			StreamClient:   client,
			UnaryClient:    client,
			MetadataClient: client,
			FetchMetadata:  true,
		})
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		models, err := p.ListModels(t.Context())
		if err != nil {
			t.Fatalf("ListModels() error = %v", err)
		}
		want := []llmdomain.ModelInfo{
			{ID: "m1", DisplayName: "m1"},
			{ID: "m2", DisplayName: "Base Two"},
		}
		if !slices.Equal(models, want) {
			t.Errorf("ListModels() = %#v, want %#v", models, want)
		}
		if primaryHits.Load() != 1 || fallbackHits.Load() != 1 {
			t.Errorf("metadata hits primary=%d fallback=%d, want 1/1", primaryHits.Load(), fallbackHits.Load())
		}
	})

	t.Run("survives metadata transport errors", func(t *testing.T) {
		t.Parallel()

		var baseHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/inference/go/anthropic/v1/models" {
				baseHits.Add(1)
				_, _ = w.Write([]byte(`{"data":[{"id":"m1"}]}`))
				return
			}
			http.NotFound(w, r)
		}))
		t.Cleanup(srv.Close)

		var metadataAttempts atomic.Int32
		metadataClient := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			metadataAttempts.Add(1)
			return nil, errors.New("metadata down")
		})}
		store := &fakeSecretStore{secret: []byte("oc-token")}
		p, err := New(Config{
			ID:             "oc",
			Zone:           "work",
			SecretKey:      "api_key",
			SecretStore:    store,
			StreamClient:   rewriteClient(srv),
			UnaryClient:    rewriteClient(srv),
			MetadataClient: metadataClient,
			FetchMetadata:  true,
		})
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		models, err := p.ListModels(t.Context())
		if err != nil {
			t.Fatalf("ListModels() error = %v", err)
		}
		want := []llmdomain.ModelInfo{{ID: "m1", DisplayName: "m1"}}
		if !slices.Equal(models, want) {
			t.Errorf("ListModels() = %#v, want %#v", models, want)
		}
		if baseHits.Load() != 1 || metadataAttempts.Load() != 2 {
			t.Errorf("hits base=%d metadata attempts=%d, want 1/2", baseHits.Load(), metadataAttempts.Load())
		}
	})
}

func TestParseMetadataNamesRejectsNullCatalog(t *testing.T) {
	t.Parallel()

	if _, err := parseMetadataNames([]byte("null")); err == nil {
		t.Fatal("parseMetadataNames(null) error = nil, want error")
	}
	if _, err := parseMetadataNames([]byte("[]")); err == nil {
		t.Fatal("parseMetadataNames(array) error = nil, want error")
	}
}

func TestCountTokens(t *testing.T) {
	t.Parallel()

	t.Run("posts body with auth user agent and session", func(t *testing.T) {
		t.Parallel()

		captured := make(chan capturedRequest, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			captured <- capturedRequest{method: r.Method, path: r.URL.Path, header: r.Header.Clone(), body: string(body)}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"input_tokens":42}`))
		}))
		t.Cleanup(srv.Close)

		store := &fakeSecretStore{secret: []byte("oc-token")}
		p, err := New(Config{
			ID:           "oc",
			Zone:         "work",
			BaseURL:      srv.URL,
			SecretKey:    "api_key",
			SecretStore:  store,
			StreamClient: srv.Client(),
			UnaryClient:  srv.Client(),
			Version:      "3.0.0",
		})
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		body := `{"model":"m","metadata":{"session_id":"ct-session"},"messages":[]}`
		out, err := p.CountTokens(t.Context(), []byte(body))
		if err != nil {
			t.Fatalf("CountTokens() error = %v", err)
		}
		if string(out) != `{"input_tokens":42}` {
			t.Errorf("CountTokens() = %q, want %q", string(out), `{"input_tokens":42}`)
		}
		got := <-captured
		if got.method != http.MethodPost || got.path != "/v1/messages/count_tokens" {
			t.Errorf("CountTokens request = %s %s, want POST /v1/messages/count_tokens", got.method, got.path)
		}
		if auth := got.header.Get("Authorization"); auth != "Bearer oc-token" {
			t.Errorf("CountTokens Authorization = %q, want %q", auth, "Bearer oc-token")
		}
		if ua := got.header.Get("User-Agent"); ua != "veronica-llm/3.0.0" {
			t.Errorf("CountTokens User-Agent = %q, want %q", ua, "veronica-llm/3.0.0")
		}
		if ct := got.header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("CountTokens Content-Type = %q, want application/json", ct)
		}
		if session := got.header.Get("x-opencode-session"); session != "work:ct-session" {
			t.Errorf("CountTokens x-opencode-session = %q, want %q", session, "work:ct-session")
		}
		if got.body != body {
			t.Errorf("CountTokens body = %q, want %q", got.body, body)
		}
		assertSecretCleared(t, store.lastReturned)
	})

	t.Run("non 200 error contains status only", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(strings.Repeat("secret-body-", 1000)))
		}))
		t.Cleanup(srv.Close)

		store := &fakeSecretStore{secret: []byte("oc-token")}
		p := newTestProvider(t, srv.URL, srv.Client(), store)

		_, err := p.CountTokens(t.Context(), []byte(`{}`))
		if err == nil {
			t.Fatal("CountTokens() error = nil, want status error")
		}
		if !strings.Contains(err.Error(), "400") {
			t.Errorf("CountTokens() error = %q, want status 400", err.Error())
		}
		if strings.Contains(err.Error(), "secret-body") || strings.Contains(err.Error(), "oc-token") {
			t.Errorf("CountTokens() error leaked body or secret: %q", err.Error())
		}
		assertSecretCleared(t, store.lastReturned)
	})

	t.Run("response body bounded", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(strings.Repeat("y", maxCountTokensBodyBytes+1)))
		}))
		t.Cleanup(srv.Close)

		store := &fakeSecretStore{secret: []byte("oc-token")}
		p := newTestProvider(t, srv.URL, srv.Client(), store)

		_, err := p.CountTokens(t.Context(), []byte(`{}`))
		if err == nil {
			t.Fatal("CountTokens() error = nil, want response-too-large error")
		}
		if !strings.Contains(err.Error(), "exceeds limit") || !strings.Contains(err.Error(), "1048576") {
			t.Errorf("CountTokens() error = %q, want limit detail", err.Error())
		}
		if strings.Contains(err.Error(), "yyyy") || strings.Contains(err.Error(), "oc-token") {
			t.Errorf("CountTokens() error leaked body or secret: %q", err.Error())
		}
	})
}

func TestNewValidatesConfig(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)
	store := &fakeSecretStore{secret: []byte("oc-secret")}
	valid := Config{
		ID:           "oc",
		Zone:         "work",
		BaseURL:      srv.URL,
		SecretKey:    "api_key",
		SecretStore:  store,
		StreamClient: srv.Client(),
		UnaryClient:  srv.Client(),
	}

	if Dialect != "opencodego" {
		t.Fatalf("Dialect = %q, want opencodego", Dialect)
	}
	if DefaultBaseURL != "https://opencode.ai/inference/go/anthropic" {
		t.Fatalf("DefaultBaseURL = %q", DefaultBaseURL)
	}

	invalidCases := []struct {
		name   string
		mutate func(*Config)
	}{
		{name: "empty ID", mutate: func(c *Config) { c.ID = "" }},
		{name: "empty zone", mutate: func(c *Config) { c.Zone = "" }},
		{name: "invalid zone", mutate: func(c *Config) { c.Zone = "Work" }},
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
		{name: "secret and command both set", mutate: func(c *Config) {
			c.CredentialCommand = []string{"/bin/oc", "token"}
		}},
		{name: "credential command empty program", mutate: func(c *Config) {
			c.SecretKey = ""
			c.CredentialCommand = []string{""}
		}},
		{name: "credential command CRLF arg", mutate: func(c *Config) {
			c.SecretKey = ""
			c.CredentialCommand = []string{"/bin/oc", "tok\r\nen"}
		}},
		{name: "credential command NUL arg", mutate: func(c *Config) {
			c.SecretKey = ""
			c.CredentialCommand = []string{"/bin/oc", "tok\x00en"}
		}},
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

	commandValid := valid
	commandValid.SecretKey = ""
	commandValid.CredentialCommand = []string{"/bin/oc", "token"}
	commandProvider, err := New(commandValid)
	if err != nil {
		t.Fatalf("New() command config error = %v", err)
	}
	commandValid.CredentialCommand[0] = "/mutated"
	if commandProvider.credentialCommand[0] != "/bin/oc" {
		t.Errorf("credentialCommand = %q, want cloned value", commandProvider.credentialCommand)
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
			if p.ID() != "oc" {
				t.Errorf("ID() = %q, want oc", p.ID())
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
		})
	}
}

func TestNewDefaults(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)
	store := &fakeSecretStore{secret: []byte("oc-secret")}

	p, err := New(Config{
		ID:           "oc",
		Zone:         "work",
		SecretKey:    "api_key",
		SecretStore:  store,
		StreamClient: srv.Client(),
		UnaryClient:  srv.Client(),
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if p.baseURL != DefaultBaseURL {
		t.Errorf("default baseURL = %q, want %q", p.baseURL, DefaultBaseURL)
	}
	if p.metadataClient != p.unaryClient {
		t.Error("MetadataClient = nil fallback not applied")
	}
	if p.runCommand == nil {
		t.Error("runCommand = nil, want default command runner")
	}
	if p.now == nil || p.now().IsZero() {
		t.Error("Now = nil or zero, want default clock")
	}
	if p.userAgent() != "veronica-llm/dev" {
		t.Errorf("userAgent() = %q, want %q", p.userAgent(), "veronica-llm/dev")
	}

	fixed := time.Unix(123, 0)
	customMetadata := &http.Client{}
	customRun := func(context.Context, []string) ([]byte, error) { return []byte("tok"), nil }
	custom, err := New(Config{
		ID:             "oc",
		Zone:           "work",
		BaseURL:        srv.URL,
		SecretKey:      "api_key",
		SecretStore:    store,
		StreamClient:   srv.Client(),
		UnaryClient:    srv.Client(),
		MetadataClient: customMetadata,
		Now:            func() time.Time { return fixed },
		Version:        " 9.9.9\r\n",
		RunCommand:     customRun,
	})
	if err != nil {
		t.Fatalf("New() custom error = %v", err)
	}
	if custom.metadataClient != customMetadata {
		t.Error("custom MetadataClient not preserved")
	}
	if got := custom.now(); !got.Equal(fixed) {
		t.Errorf("custom Now() = %v, want %v", got, fixed)
	}
	if custom.version != "9.9.9" {
		t.Errorf("version = %q, want %q", custom.version, "9.9.9")
	}
	if custom.userAgent() != "veronica-llm/9.9.9" {
		t.Errorf("userAgent() = %q, want %q", custom.userAgent(), "veronica-llm/9.9.9")
	}
}

func TestNewFetchMetadataGate(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)
	store := &fakeSecretStore{secret: []byte("oc-secret")}
	base := Config{
		ID:             "oc",
		Zone:           "work",
		SecretKey:      "api_key",
		SecretStore:    store,
		StreamClient:   srv.Client(),
		UnaryClient:    srv.Client(),
		FetchMetadata:  true,
		MetadataClient: srv.Client(),
	}

	customCases := []Config{
		func() Config { c := base; c.BaseURL = srv.URL; return c }(),
		func() Config {
			c := base
			c.BaseURL = srv.URL + "/inference/go/anthropic"
			return c
		}(),
		func() Config { c := base; c.BaseURL = "https://opencode.ai/inference/go/anthropic/extra"; return c }(),
	}
	for i, cfg := range customCases {
		if p, err := New(cfg); err == nil {
			t.Errorf("case %d: New() error = nil, want fetch metadata base URL error", i)
		} else if p != nil {
			t.Errorf("case %d: New() provider = %#v, want nil", i, p)
		}
	}

	for _, allowedBase := range []string{"", DefaultBaseURL, DefaultBaseURL + "/"} {
		cfg := base
		cfg.BaseURL = allowedBase
		p, err := New(cfg)
		if err != nil {
			t.Fatalf("New() with base %q error = %v", allowedBase, err)
		}
		if p.baseURL != DefaultBaseURL {
			t.Errorf("baseURL = %q, want %q", p.baseURL, DefaultBaseURL)
		}
		if !p.fetchMetadata {
			t.Error("fetchMetadata = false, want true")
		}
	}
}

func TestMissingSecretOnCanceledListModels(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		hits.Add(1)
	}))
	t.Cleanup(srv.Close)

	store := &fakeSecretStore{secret: []byte("oc-token")}
	p := newTestProvider(t, srv.URL, srv.Client(), store)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := p.ListModels(ctx); err == nil {
		t.Error("ListModels() error = nil, want context error")
	}
	if _, err := p.CountTokens(ctx, []byte(`{}`)); err == nil {
		t.Error("CountTokens() error = nil, want context error")
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("upstream hits = %d, want 0", got)
	}
}
