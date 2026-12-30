package githubcopilot

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

const (
	exchangeSecretPAT   = "github_pat_exchange_secret"
	exchangeSecretOAuth = "ghu_exchange_secret"
)

var exchangeHintByClass = map[llmdomain.FailureClass]string{
	llmdomain.FailureAuthInvalid: "github credential is invalid",
	llmdomain.FailureAuthExpired: "github credential expired",
	llmdomain.FailureRestricted:  "github copilot access is restricted",
	llmdomain.FailureRateLimit:   "github copilot rate limited",
	llmdomain.FailureTransient:   "github copilot upstream request failed",
}

func readAndCloseBody(t *testing.T, resp *llmdomain.UpstreamResponse) string {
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

func TestAuthExchangeFailureClassification(t *testing.T) {
	t.Parallel()

	fixedNow := testInstant
	retryAfterDate := fixedNow.Add(30 * time.Second).Format(http.TimeFormat)
	resetFuture := strconv.FormatInt(fixedNow.Add(90*time.Second).Unix(), 10)
	resetFar := strconv.FormatInt(fixedNow.Add(48*time.Hour).Unix(), 10)
	const restrictedBody = `{"message":"Resource not accessible by integration secret-upstream-body"}`

	cases := []struct {
		name       string
		oauth      bool
		status     int
		body       string
		headers    map[string]string
		wantStatus int
		wantClass  llmdomain.FailureClass
		wantRetry  time.Duration
	}{
		{
			name:       "pat 401 auth invalid",
			status:     http.StatusUnauthorized,
			body:       `{"message":"bad-secret-token"}`,
			headers:    map[string]string{"Request-Id": "req-401", "X-Hidden": "drop"},
			wantStatus: http.StatusUnauthorized,
			wantClass:  llmdomain.FailureAuthInvalid,
		},
		{
			name:       "oauth 401 auth expired",
			oauth:      true,
			status:     http.StatusUnauthorized,
			body:       `{"message":"expired-secret"}`,
			wantStatus: http.StatusUnauthorized,
			wantClass:  llmdomain.FailureAuthExpired,
		},
		{
			name:       "pat 403 restricted retry after seconds",
			status:     http.StatusForbidden,
			body:       restrictedBody,
			headers:    map[string]string{"Retry-After": "45", "Request-Id": "req-403", "X-Hidden": "drop"},
			wantStatus: http.StatusForbidden,
			wantClass:  llmdomain.FailureRestricted,
			wantRetry:  45 * time.Second,
		},
		{
			name:       "pat 403 restricted reset header",
			status:     http.StatusForbidden,
			body:       `{"message":"Terms Of Service"}`,
			headers:    map[string]string{"X-Ratelimit-Reset": resetFuture},
			wantStatus: http.StatusForbidden,
			wantClass:  llmdomain.FailureRestricted,
			wantRetry:  90 * time.Second,
		},
		{
			name:       "pat 403 restricted far reset clamped",
			status:     http.StatusForbidden,
			body:       `{"message":"account suspended"}`,
			headers:    map[string]string{"X-RateLimit-Reset": resetFar},
			wantStatus: http.StatusForbidden,
			wantClass:  llmdomain.FailureRestricted,
			wantRetry:  24 * time.Hour,
		},
		{
			name:       "pat 403 plain auth invalid",
			status:     http.StatusForbidden,
			body:       `{"message":"forbidden"}`,
			wantStatus: http.StatusUnauthorized,
			wantClass:  llmdomain.FailureAuthInvalid,
		},
		{
			name:       "pat 429 rate limit retry after seconds",
			status:     http.StatusTooManyRequests,
			body:       `{"message":"slow down"}`,
			headers:    map[string]string{"Retry-After": "12", "Request-Id": "req-429"},
			wantStatus: http.StatusTooManyRequests,
			wantClass:  llmdomain.FailureRateLimit,
			wantRetry:  12 * time.Second,
		},
		{
			name:       "pat 429 rate limit http date",
			status:     http.StatusTooManyRequests,
			body:       `{"message":"slow down"}`,
			headers:    map[string]string{"Retry-After": retryAfterDate},
			wantStatus: http.StatusTooManyRequests,
			wantClass:  llmdomain.FailureRateLimit,
			wantRetry:  30 * time.Second,
		},
		{
			name:       "pat 429 rate limit reset fallback",
			status:     http.StatusTooManyRequests,
			body:       `{"message":"slow down"}`,
			headers:    map[string]string{"X-RateLimit-Reset": resetFuture},
			wantStatus: http.StatusTooManyRequests,
			wantClass:  llmdomain.FailureRateLimit,
			wantRetry:  90 * time.Second,
		},
		{
			name:       "pat 500 transient",
			status:     http.StatusInternalServerError,
			body:       "secret-error-body",
			wantStatus: http.StatusBadGateway,
			wantClass:  llmdomain.FailureTransient,
		},
		{
			name:       "pat 529 transient",
			status:     529,
			body:       "overloaded-secret",
			wantStatus: http.StatusBadGateway,
			wantClass:  llmdomain.FailureTransient,
		},
		{
			name:       "pat 408 transient",
			status:     http.StatusRequestTimeout,
			body:       "timeout-secret",
			wantStatus: http.StatusBadGateway,
			wantClass:  llmdomain.FailureTransient,
		},
		{
			name:       "pat 400 other client error auth invalid",
			status:     http.StatusBadRequest,
			body:       "bad-request-secret",
			wantStatus: http.StatusUnauthorized,
			wantClass:  llmdomain.FailureAuthInvalid,
		},
		{
			name:       "pat 200 malformed json transient",
			status:     http.StatusOK,
			body:       "not-json-secret",
			wantStatus: http.StatusBadGateway,
			wantClass:  llmdomain.FailureTransient,
		},
		{
			name:       "pat 200 null payload transient",
			status:     http.StatusOK,
			body:       "null",
			wantStatus: http.StatusBadGateway,
			wantClass:  llmdomain.FailureTransient,
		},
		{
			name:       "oauth 200 missing token transient",
			oauth:      true,
			status:     http.StatusOK,
			body:       `{"endpoints":{}}`,
			wantStatus: http.StatusBadGateway,
			wantClass:  llmdomain.FailureTransient,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var modelsHits, messagesHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/copilot_internal/user", "/copilot_internal/v2/token":
					for name, value := range tc.headers {
						w.Header().Set(name, value)
					}
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				case "/models":
					modelsHits.Add(1)
				case "/v1/messages":
					messagesHits.Add(1)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)

			secret := exchangeSecretPAT
			mutate := func(c *Config) { c.Now = func() time.Time { return fixedNow } }
			if tc.oauth {
				secret = exchangeSecretOAuth
				prev := mutate
				mutate = func(c *Config) {
					prev(c)
					c.OAuthClientID = "client-123"
				}
			}
			p, store := newDefaultProvider(t, srv, secret, mutate)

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
			if resp.StatusCode != tc.wantStatus {
				t.Errorf("status = %d, want %d", resp.StatusCode, tc.wantStatus)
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
			if want := exchangeHintByClass[tc.wantClass]; resp.Failure.Hint != want {
				t.Errorf("failure hint = %q, want fixed %q", resp.Failure.Hint, want)
			}
			body := readAndCloseBody(t, resp)
			if body != "" {
				t.Errorf("response body = %q, want empty", body)
			}
			if requestID, ok := tc.headers["Request-Id"]; ok {
				if got := resp.Header.Get("Request-Id"); got != requestID {
					t.Errorf("response Request-Id = %q, want %q", got, requestID)
				}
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
			for _, leaked := range []string{secret, tc.body, "secret-error-body", "resource not accessible"} {
				if leaked != "" && strings.Contains(resp.Failure.Hint, leaked) {
					t.Errorf("failure hint leaked %q: %q", leaked, resp.Failure.Hint)
				}
			}
			assertListModelsClassifiedFailure(t, p, tc.wantClass, secret, tc.body)
			if got := modelsHits.Load(); got != 0 {
				t.Errorf("models hits = %d, want 0", got)
			}
			if got := messagesHits.Load(); got != 0 {
				t.Errorf("messages hits = %d, want 0", got)
			}
			assertCleared(t, store.returnedSecret())
		})
	}
}

func assertListModelsClassifiedFailure(t *testing.T, p *Provider, class llmdomain.FailureClass, secret, body string) {
	t.Helper()
	models, err := p.ListModels(t.Context())
	if err == nil || models != nil {
		t.Errorf("ListModels() = (%v, %v), want nil models and error", models, err)
		return
	}
	if want := exchangeHintByClass[class]; !strings.Contains(err.Error(), want) {
		t.Errorf("ListModels() error = %q, want hint %q", err.Error(), want)
	}
	for _, leaked := range []string{secret, body} {
		if leaked != "" && strings.Contains(err.Error(), leaked) {
			t.Errorf("ListModels() error leaked %q: %q", leaked, err.Error())
		}
	}
}

func TestAuthExchangeTransportFailureIsTransient(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	p, store := newDefaultProvider(t, srv, exchangeSecretPAT, nil)
	srv.Close()

	resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
		Model: "claude-sonnet",
		Body:  []byte(`{"model":"claude-sonnet"}`),
	})
	if err != nil {
		t.Fatalf("Messages() error = %v, want classified failure response", err)
	}
	if resp == nil || resp.Failure == nil {
		t.Fatalf("Messages() response = %#v, want classified failure", resp)
	}
	if resp.StatusCode != http.StatusBadGateway || resp.Failure.Class != llmdomain.FailureTransient {
		t.Errorf("response = status %d class %q, want 502 transient", resp.StatusCode, resp.Failure.Class)
	}
	if want := exchangeHintByClass[llmdomain.FailureTransient]; resp.Failure.Hint != want {
		t.Errorf("failure hint = %q, want %q", resp.Failure.Hint, want)
	}
	if body := readAndCloseBody(t, resp); body != "" {
		t.Errorf("response body = %q, want empty", body)
	}
	assertCleared(t, store.returnedSecret())
}

func TestAuthExchangeNegativeCacheAndRefreshInvalidation(t *testing.T) {
	t.Parallel()

	t.Run("pat negative failure cached for 30s", func(t *testing.T) {
		t.Parallel()

		clock := newFakeClock(testInstant)
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/copilot_internal/user" {
				hits.Add(1)
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"message":"bad credential"}`))
				return
			}
			http.NotFound(w, r)
		}))
		t.Cleanup(srv.Close)

		p, _ := newDefaultProvider(t, srv, exchangeSecretPAT, func(c *Config) {
			c.Now = clock.Now
		})
		call := func() *llmdomain.UpstreamResponse {
			t.Helper()
			resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
				Model: "claude-sonnet",
				Body:  []byte(`{"model":"claude-sonnet"}`),
			})
			if err != nil {
				t.Fatalf("Messages() error = %v", err)
			}
			return resp
		}

		resp := call()
		if resp.Failure == nil || resp.Failure.Class != llmdomain.FailureAuthInvalid {
			t.Fatalf("first failure = %#v, want auth invalid", resp.Failure)
		}
		_ = readAndCloseBody(t, resp)
		resp = call()
		if resp.Failure == nil || resp.Failure.Class != llmdomain.FailureAuthInvalid {
			t.Fatalf("cached failure = %#v, want auth invalid", resp.Failure)
		}
		_ = readAndCloseBody(t, resp)
		if got := hits.Load(); got != 1 {
			t.Fatalf("exchange hits within negative backoff = %d, want 1", got)
		}

		clock.Advance(31 * time.Second)
		resp = call()
		if resp.Failure == nil || resp.Failure.Class != llmdomain.FailureAuthInvalid {
			t.Fatalf("post-backoff failure = %#v, want auth invalid", resp.Failure)
		}
		_ = readAndCloseBody(t, resp)
		if got := hits.Load(); got != 2 {
			t.Fatalf("exchange hits after backoff = %d, want 2", got)
		}
	})

	t.Run("oauth negative failure cached and RefreshToken invalidates", func(t *testing.T) {
		t.Parallel()

		var exchangeHits, modelsHits, messagesHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/copilot_internal/v2/token":
				exchangeHits.Add(1)
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"message":"expired"}`))
			case "/models":
				modelsHits.Add(1)
			case "/v1/messages":
				messagesHits.Add(1)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		p, _ := newDefaultProvider(t, srv, exchangeSecretOAuth, func(c *Config) {
			c.OAuthClientID = "client-123"
		})
		call := func() *llmdomain.UpstreamResponse {
			t.Helper()
			resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
				Model: "claude-sonnet",
				Body:  []byte(`{"model":"claude-sonnet"}`),
			})
			if err != nil {
				t.Fatalf("Messages() error = %v", err)
			}
			return resp
		}

		resp := call()
		if resp.Failure == nil || resp.Failure.Class != llmdomain.FailureAuthExpired {
			t.Fatalf("first failure = %#v, want auth expired", resp.Failure)
		}
		_ = readAndCloseBody(t, resp)
		resp = call()
		if resp.Failure == nil || resp.Failure.Class != llmdomain.FailureAuthExpired {
			t.Fatalf("cached failure = %#v, want auth expired", resp.Failure)
		}
		_ = readAndCloseBody(t, resp)
		if got := exchangeHits.Load(); got != 1 {
			t.Fatalf("exchange hits before refresh = %d, want 1", got)
		}

		if err := p.RefreshToken(t.Context()); err != nil {
			t.Fatalf("RefreshToken() error = %v", err)
		}
		if got := exchangeHits.Load(); got != 1 {
			t.Fatalf("exchange hits after RefreshToken = %d, want 1 (no dial)", got)
		}

		resp = call()
		if resp.Failure == nil || resp.Failure.Class != llmdomain.FailureAuthExpired {
			t.Fatalf("post-refresh failure = %#v, want auth expired", resp.Failure)
		}
		_ = readAndCloseBody(t, resp)
		if got := exchangeHits.Load(); got != 2 {
			t.Fatalf("exchange hits after RefreshToken retry = %d, want 2", got)
		}
		if got := modelsHits.Load(); got != 0 {
			t.Errorf("models hits = %d, want 0", got)
		}
		if got := messagesHits.Load(); got != 0 {
			t.Errorf("messages hits = %d, want 0", got)
		}
	})
}

func TestOAuthModels401CacheInvalidatedByRefresh(t *testing.T) {
	t.Parallel()

	var exchangeHits, modelsHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/copilot_internal/v2/token":
			exchangeHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"token":"bearer-1","expires_at":` + strconv.FormatInt(testInstant.Add(time.Hour).Unix(), 10) + `}`))
		case "/models":
			n := modelsHits.Add(1)
			if n == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"message":"expired"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"claude-sonnet","supported_endpoints":["/v1/messages"]}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	p, _ := newDefaultProvider(t, srv, exchangeSecretOAuth, func(c *Config) {
		c.OAuthClientID = "client-123"
	})

	if models, err := p.ListModels(t.Context()); err == nil || models != nil {
		t.Fatalf("first ListModels() = (%v, %v), want auth_expired error", models, err)
	}
	if _, err := p.ListModels(t.Context()); err == nil {
		t.Fatal("cached ListModels() error = nil, want cached auth_expired error")
	}
	if got := modelsHits.Load(); got != 1 {
		t.Fatalf("models hits before refresh = %d, want 1", got)
	}
	if err := p.RefreshToken(t.Context()); err != nil {
		t.Fatalf("RefreshToken() error = %v", err)
	}
	models, err := p.ListModels(t.Context())
	if err != nil {
		t.Fatalf("ListModels() after refresh error = %v", err)
	}
	if len(models) != 1 || models[0].ID != "claude-sonnet" {
		t.Fatalf("ListModels() after refresh = %+v, want claude-sonnet", models)
	}
	if got := modelsHits.Load(); got != 2 {
		t.Fatalf("models hits after refresh = %d, want 2", got)
	}
}

func TestModelFetchFailureClassification(t *testing.T) {
	t.Parallel()

	fixedNow := testInstant
	resetFuture := strconv.FormatInt(fixedNow.Add(90*time.Second).Unix(), 10)
	const restrictedBody = `{"message":"Resource not accessible by integration"}`

	cases := []struct {
		name       string
		oauth      bool
		status     int
		body       string
		headers    map[string]string
		wantStatus int
		wantClass  llmdomain.FailureClass
		wantRetry  time.Duration
	}{
		{
			name:       "pat models 401 auth invalid",
			status:     http.StatusUnauthorized,
			body:       "models-secret-body",
			wantStatus: http.StatusUnauthorized,
			wantClass:  llmdomain.FailureAuthInvalid,
		},
		{
			name:       "oauth models 401 auth expired",
			oauth:      true,
			status:     http.StatusUnauthorized,
			body:       "models-secret-body",
			wantStatus: http.StatusUnauthorized,
			wantClass:  llmdomain.FailureAuthExpired,
		},
		{
			name:       "models 403 restricted retry after",
			status:     http.StatusForbidden,
			body:       restrictedBody,
			headers:    map[string]string{"Retry-After": "45", "Request-Id": "models-403", "X-Hidden": "drop"},
			wantStatus: http.StatusForbidden,
			wantClass:  llmdomain.FailureRestricted,
			wantRetry:  45 * time.Second,
		},
		{
			name:       "models 403 restricted reset header",
			status:     http.StatusForbidden,
			body:       `{"message":"scraping detected"}`,
			headers:    map[string]string{"X-Ratelimit-Reset": resetFuture},
			wantStatus: http.StatusForbidden,
			wantClass:  llmdomain.FailureRestricted,
			wantRetry:  90 * time.Second,
		},
		{
			name:       "models 403 plain auth invalid",
			status:     http.StatusForbidden,
			body:       `{"message":"forbidden"}`,
			wantStatus: http.StatusUnauthorized,
			wantClass:  llmdomain.FailureAuthInvalid,
		},
		{
			name:       "models 429 rate limit retry after",
			status:     http.StatusTooManyRequests,
			body:       `{"message":"rate limited"}`,
			headers:    map[string]string{"Retry-After": "7"},
			wantStatus: http.StatusTooManyRequests,
			wantClass:  llmdomain.FailureRateLimit,
			wantRetry:  7 * time.Second,
		},
		{
			name:       "models 302 transient 502",
			status:     http.StatusFound,
			body:       "redirect-secret",
			wantStatus: http.StatusBadGateway,
			wantClass:  llmdomain.FailureTransient,
		},
		{
			name:       "models 404 transient 502",
			status:     http.StatusNotFound,
			body:       "not-found-secret",
			wantStatus: http.StatusBadGateway,
			wantClass:  llmdomain.FailureTransient,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var messagesHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/copilot_internal/user":
					writeJSON(w, `{"endpoints":{}}`)
				case "/copilot_internal/v2/token":
					writeJSON(w, `{"token":"exchanged-token","endpoints":{}}`)
				case "/models":
					for name, value := range tc.headers {
						w.Header().Set(name, value)
					}
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				case "/v1/messages":
					messagesHits.Add(1)
					writeJSON(w, `{"ok":true}`)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)

			secret := exchangeSecretPAT
			mutate := func(c *Config) { c.Now = func() time.Time { return fixedNow } }
			if tc.oauth {
				secret = exchangeSecretOAuth
				prev := mutate
				mutate = func(c *Config) {
					prev(c)
					c.OAuthClientID = "client-123"
				}
			}
			p, store := newDefaultProvider(t, srv, secret, mutate)
			resp, err := p.Messages(t.Context(), llmdomain.AttemptRequest{
				Model: "claude-sonnet",
				Body:  []byte(`{"model":"claude-sonnet"}`),
			})
			if err != nil {
				t.Fatalf("Messages() error = %v, want classified failure response", err)
			}
			if resp == nil || resp.Failure == nil {
				t.Fatalf("Messages() response = %#v, want classified failure", resp)
			}
			if resp.StatusCode != tc.wantStatus {
				t.Errorf("status = %d, want %d", resp.StatusCode, tc.wantStatus)
			}
			if resp.Failure.Class != tc.wantClass {
				t.Errorf("failure class = %q, want %q", resp.Failure.Class, tc.wantClass)
			}
			if resp.Failure.RetryAfter != tc.wantRetry {
				t.Errorf("failure RetryAfter = %v, want %v", resp.Failure.RetryAfter, tc.wantRetry)
			}
			if want := exchangeHintByClass[tc.wantClass]; resp.Failure.Hint != want {
				t.Errorf("failure hint = %q, want %q", resp.Failure.Hint, want)
			}
			if body := readAndCloseBody(t, resp); body != "" {
				t.Errorf("response body = %q, want empty", body)
			}
			if requestID, ok := tc.headers["Request-Id"]; ok {
				if got := resp.Header.Get("Request-Id"); got != requestID {
					t.Errorf("response Request-Id = %q, want %q", got, requestID)
				}
			}
			if got := resp.Header.Get("X-Hidden"); got != "" {
				t.Errorf("response X-Hidden = %q, want filtered", got)
			}
			assertListModelsClassifiedFailure(t, p, tc.wantClass, secret, tc.body)
			if got := messagesHits.Load(); got != 0 {
				t.Errorf("messages hits = %d, want 0", got)
			}
			assertCleared(t, store.returnedSecret())
		})
	}
}
