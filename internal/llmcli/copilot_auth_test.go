package llmcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/llmconfig"
	"github.com/mfenderov/veronica/internal/llmdomain"
	"github.com/mfenderov/veronica/internal/llmprovider/githubcopilot"
)

const testCopilotAccessToken = "ghu_test_secret_token"

type fakeSecretStore struct {
	mu      sync.Mutex
	secrets map[string][]byte
	putErr  error
	lastPut []byte
}

func newFakeSecretStore() *fakeSecretStore {
	return &fakeSecretStore{secrets: make(map[string][]byte)}
}

func secretStoreKey(provider, keyName string) string {
	return provider + "/" + keyName
}

func (f *fakeSecretStore) PutSecret(_ context.Context, provider, keyName string, plaintext []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.putErr != nil {
		return f.putErr
	}
	f.lastPut = plaintext
	f.secrets[secretStoreKey(provider, keyName)] = append([]byte(nil), plaintext...)
	return nil
}

func (f *fakeSecretStore) GetSecret(_ context.Context, provider, keyName string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	value, ok := f.secrets[secretStoreKey(provider, keyName)]
	if !ok {
		return nil, fmt.Errorf("%w: %s/%s", llmdomain.ErrSecretNotFound, provider, keyName)
	}
	return append([]byte(nil), value...), nil
}

func (f *fakeSecretStore) ListSecrets(context.Context) ([]llmdomain.SecretMetadata, error) {
	return nil, nil
}

func (f *fakeSecretStore) DeleteSecret(_ context.Context, provider, keyName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.secrets, secretStoreKey(provider, keyName))
	return nil
}

func (f *fakeSecretStore) hasCopilotToken() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.secrets[secretStoreKey("copilot", "copilot_token")]
	return ok
}

func (f *fakeSecretStore) lastPutBytes() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastPut
}

func copilotProviderConfig(clientID string) llmconfig.ProviderConfig {
	return llmconfig.ProviderConfig{
		Dialect:    llmconfig.DialectGitHubCopilot,
		Zone:       "work",
		BaseURL:    llmconfig.DefaultGitHubBaseURL,
		Credential: llmconfig.CredentialConfig{Secret: "copilot_token"},
		OAuth:      &llmconfig.OAuthConfig{ClientID: clientID},
	}
}

func copilotTestConfig(providerID string, provider llmconfig.ProviderConfig) *llmconfig.Config {
	return &llmconfig.Config{
		Zones:     map[string]llmconfig.ZoneConfig{"work": {}},
		Providers: map[string]llmconfig.ProviderConfig{providerID: provider},
	}
}

func newFakeOAuthServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /login/device/code", handleFakeDeviceCode)
	mux.HandleFunc("POST /login/oauth/access_token", handleFakeAccessToken)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func handleFakeDeviceCode(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	if r.PostForm.Get("client_id") == "" {
		http.Error(w, "missing client_id", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"device_code":"dev-code-1","user_code":"ABCD-1234","verification_uri":"https://github.com/login/device","interval":5,"expires_in":900}`)
}

func handleFakeAccessToken(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	w.Header().Set("Content-Type", "application/json")
	switch r.PostForm.Get("device_code") {
	case "pending":
		_, _ = io.WriteString(w, `{"error":"authorization_pending"}`)
	case "slow":
		_, _ = io.WriteString(w, `{"error":"slow_down"}`)
	case "expired":
		_, _ = io.WriteString(w, `{"error":"expired_token"}`)
	case "denied":
		_, _ = io.WriteString(w, `{"error":"access_denied"}`)
	case "complete":
		_, _ = io.WriteString(w, `{"access_token":"`+testCopilotAccessToken+`"}`)
	case "bad-prefix":
		_, _ = io.WriteString(w, `{"access_token":"ghp_leaked_secret"}`)
	case "short-prefix":
		_, _ = io.WriteString(w, `{"access_token":"abc"}`)
	case "oauth-error":
		_, _ = io.WriteString(w, `{"error":"unsupported_grant_type","access_token":"ghu_leaked_token"}`)
	case "server-error":
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":"server_error","access_token":"ghu_leaked_token"}`)
	default:
		http.Error(w, "unknown device code", http.StatusBadRequest)
	}
}

func newStartFailureServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func githubFlowFactory(srv *httptest.Server, captured *[]string) func(string) githubcopilot.DeviceFlow {
	return func(clientID string) githubcopilot.DeviceFlow {
		if captured != nil {
			*captured = append(*captured, clientID)
		}
		return githubcopilot.DeviceFlow{
			ClientID:       clientID,
			HTTPClient:     srv.Client(),
			DeviceCodeURL:  srv.URL + "/login/device/code",
			AccessTokenURL: srv.URL + "/login/oauth/access_token",
		}
	}
}

func TestCopilotStartPollStatuses(t *testing.T) {
	t.Parallel()
	srv := newFakeOAuthServer(t)
	store := newFakeSecretStore()
	flow := newCopilotAuthFlow(copilotTestConfig("copilot", copilotProviderConfig("client-123")), store)
	flow.newFlow = githubFlowFactory(srv, nil)

	start, err := flow.StartCopilotLogin(t.Context(), "copilot")
	if err != nil {
		t.Fatalf("StartCopilotLogin: %v", err)
	}
	wantStart := llmdomain.CopilotLoginStart{
		Provider:        "copilot",
		DeviceCode:      "dev-code-1",
		UserCode:        "ABCD-1234",
		VerificationURI: "https://github.com/login/device",
		Interval:        5,
		ExpiresIn:       900,
	}
	if start != wantStart {
		t.Fatalf("start = %+v, want %+v", start, wantStart)
	}

	statuses := []struct {
		code string
		want string
	}{
		{code: "pending", want: llmdomain.CopilotLoginPending},
		{code: "slow", want: llmdomain.CopilotLoginSlowDown},
		{code: "expired", want: llmdomain.CopilotLoginExpired},
		{code: "denied", want: llmdomain.CopilotLoginDenied},
	}
	for _, tt := range statuses {
		poll, err := flow.PollCopilotLogin(t.Context(), "copilot", tt.code)
		if err != nil {
			t.Fatalf("PollCopilotLogin(%s) error: %v", tt.code, err)
		}
		if poll.Provider != "copilot" || poll.Status != tt.want || poll.KeyName != "" {
			t.Fatalf("PollCopilotLogin(%s) = %+v, want provider copilot status %s key empty", tt.code, poll, tt.want)
		}
		if store.hasCopilotToken() {
			t.Fatalf("secret stored for status %s", tt.want)
		}
	}

	poll, err := flow.PollCopilotLogin(t.Context(), "copilot", "complete")
	if err != nil {
		t.Fatalf("PollCopilotLogin(complete): %v", err)
	}
	if poll.Provider != "copilot" || poll.Status != llmdomain.CopilotLoginComplete || poll.KeyName != "copilot_token" {
		t.Fatalf("complete poll = %+v, want provider copilot status complete key copilot_token", poll)
	}
	stored, err := store.GetSecret(t.Context(), "copilot", "copilot_token")
	if err != nil {
		t.Fatalf("GetSecret: %v", err)
	}
	if string(stored) != testCopilotAccessToken {
		t.Fatalf("stored secret = %q, want %q", stored, testCopilotAccessToken)
	}
	payload, err := json.Marshal(poll)
	if err != nil {
		t.Fatalf("marshal poll: %v", err)
	}
	if strings.Contains(string(payload), testCopilotAccessToken) {
		t.Fatalf("poll DTO leaked token: %s", payload)
	}
	raw := store.lastPutBytes()
	if len(raw) != len(testCopilotAccessToken) {
		t.Fatalf("stored slice len = %d, want %d", len(raw), len(testCopilotAccessToken))
	}
	for i, b := range raw {
		if b != 0 {
			t.Fatalf("stored token slice not cleared at index %d: %q", i, raw)
		}
	}
}

func TestCopilotAuthValidation(t *testing.T) {
	t.Parallel()

	t.Run("provider validation", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name       string
			providerID string
			cfg        *llmconfig.Config
			want       error
		}{
			{
				name:       "unknown provider",
				providerID: "missing",
				cfg:        copilotTestConfig("copilot", copilotProviderConfig("client-123")),
				want:       llmdomain.ErrProviderNotFound,
			},
			{
				name:       "anthropiccompat provider",
				providerID: "compat",
				cfg: copilotTestConfig("compat", llmconfig.ProviderConfig{
					Dialect:    llmconfig.DialectAnthropicCompat,
					Zone:       "work",
					BaseURL:    "https://example.com",
					Credential: llmconfig.CredentialConfig{Secret: "api_key"},
					OAuth:      &llmconfig.OAuthConfig{ClientID: "client-123"},
				}),
				want: llmdomain.ErrCopilotLoginUnsupported,
			},
			{
				name:       "opencodego provider",
				providerID: "oc",
				cfg: copilotTestConfig("oc", llmconfig.ProviderConfig{
					Dialect:    llmconfig.DialectOpenCodeGo,
					Zone:       "work",
					BaseURL:    llmconfig.DefaultOpenCodeGoBaseURL,
					Credential: llmconfig.CredentialConfig{Secret: "token"},
				}),
				want: llmdomain.ErrCopilotLoginUnsupported,
			},
			{
				name:       "githubcopilot without oauth",
				providerID: "copilot",
				cfg: copilotTestConfig("copilot", llmconfig.ProviderConfig{
					Dialect:    llmconfig.DialectGitHubCopilot,
					Zone:       "work",
					BaseURL:    llmconfig.DefaultGitHubBaseURL,
					Credential: llmconfig.CredentialConfig{Secret: "copilot_token"},
				}),
				want: llmdomain.ErrCopilotLoginUnsupported,
			},
			{
				name:       "githubcopilot empty client id",
				providerID: "copilot",
				cfg:        copilotTestConfig("copilot", copilotProviderConfig("")),
				want:       llmdomain.ErrCopilotLoginUnsupported,
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				store := newFakeSecretStore()
				flow := newCopilotAuthFlow(tt.cfg, store)
				calls := 0
				flow.newFlow = func(string) githubcopilot.DeviceFlow {
					calls++
					return githubcopilot.DeviceFlow{}
				}
				if _, err := flow.StartCopilotLogin(t.Context(), tt.providerID); !errors.Is(err, tt.want) {
					t.Fatalf("StartCopilotLogin error = %v, want %v", err, tt.want)
				}
				if _, err := flow.PollCopilotLogin(t.Context(), tt.providerID, "device-code"); !errors.Is(err, tt.want) {
					t.Fatalf("PollCopilotLogin error = %v, want %v", err, tt.want)
				}
				if calls != 0 {
					t.Fatalf("flow factory called %d times for invalid provider, want 0", calls)
				}
			})
		}
	})

	t.Run("empty device code", func(t *testing.T) {
		t.Parallel()
		flow := newCopilotAuthFlow(copilotTestConfig("copilot", copilotProviderConfig("client-123")), newFakeSecretStore())
		calls := 0
		flow.newFlow = func(string) githubcopilot.DeviceFlow {
			calls++
			return githubcopilot.DeviceFlow{}
		}
		_, err := flow.PollCopilotLogin(t.Context(), "copilot", "")
		if !errors.Is(err, llmdomain.ErrInvalidControlRequest) {
			t.Fatalf("PollCopilotLogin error = %v, want ErrInvalidControlRequest", err)
		}
		if calls != 0 {
			t.Fatalf("flow factory called %d times for empty device code, want 0", calls)
		}
	})

	t.Run("unexpected token prefix rejected and not stored", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			code  string
			token string
		}{
			{code: "bad-prefix", token: "ghp_leaked_secret"},
			{code: "short-prefix", token: "abc"},
		}
		for _, tt := range tests {
			t.Run(tt.code, func(t *testing.T) {
				t.Parallel()
				srv := newFakeOAuthServer(t)
				store := newFakeSecretStore()
				flow := newCopilotAuthFlow(copilotTestConfig("copilot", copilotProviderConfig("client-123")), store)
				flow.newFlow = githubFlowFactory(srv, nil)
				_, err := flow.PollCopilotLogin(t.Context(), "copilot", tt.code)
				if err == nil {
					t.Fatal("PollCopilotLogin with unexpected token prefix succeeded")
				}
				if !strings.Contains(err.Error(), "unsupported GitHub token type") {
					t.Fatalf("error = %v, want unsupported GitHub token type", err)
				}
				if strings.Contains(err.Error(), tt.token) {
					t.Fatalf("error %q leaked token %q", err, tt.token)
				}
				if store.hasCopilotToken() {
					t.Fatal("secret stored for unsupported token prefix")
				}
				if _, getErr := store.GetSecret(t.Context(), "copilot", "copilot_token"); !errors.Is(getErr, llmdomain.ErrSecretNotFound) {
					t.Fatalf("GetSecret error = %v, want ErrSecretNotFound", getErr)
				}
			})
		}
	})

	t.Run("upstream failures produce fixed non-leaking errors", func(t *testing.T) {
		t.Parallel()
		t.Run("start non-2xx", func(t *testing.T) {
			t.Parallel()
			srv := newStartFailureServer(t, http.StatusInternalServerError, `{"error":"server_error","access_token":"ghu_leaked_token"}`)
			store := newFakeSecretStore()
			flow := newCopilotAuthFlow(copilotTestConfig("copilot", copilotProviderConfig("client-123")), store)
			flow.newFlow = githubFlowFactory(srv, nil)
			_, err := flow.StartCopilotLogin(t.Context(), "copilot")
			if err == nil {
				t.Fatal("StartCopilotLogin upstream failure succeeded")
			}
			if !strings.Contains(err.Error(), "copilot login start failed") {
				t.Fatalf("error = %v, want copilot login start failed", err)
			}
			if strings.Contains(err.Error(), "ghu_leaked_token") || strings.Contains(err.Error(), "server_error") {
				t.Fatalf("start error leaked upstream payload: %v", err)
			}
			if store.hasCopilotToken() {
				t.Fatal("secret stored on start failure")
			}
		})
		t.Run("start error payload", func(t *testing.T) {
			t.Parallel()
			srv := newStartFailureServer(t, http.StatusOK, `{"error":"leaked_start_error","access_token":"ghu_leaked_token"}`)
			store := newFakeSecretStore()
			flow := newCopilotAuthFlow(copilotTestConfig("copilot", copilotProviderConfig("client-123")), store)
			flow.newFlow = githubFlowFactory(srv, nil)
			_, err := flow.StartCopilotLogin(t.Context(), "copilot")
			if err == nil {
				t.Fatal("StartCopilotLogin error payload succeeded")
			}
			if !strings.Contains(err.Error(), "copilot login start failed") {
				t.Fatalf("error = %v, want copilot login start failed", err)
			}
			if strings.Contains(err.Error(), "ghu_leaked_token") || strings.Contains(err.Error(), "leaked_start_error") {
				t.Fatalf("start error leaked upstream payload: %v", err)
			}
		})
		t.Run("poll oauth error", func(t *testing.T) {
			t.Parallel()
			srv := newFakeOAuthServer(t)
			store := newFakeSecretStore()
			flow := newCopilotAuthFlow(copilotTestConfig("copilot", copilotProviderConfig("client-123")), store)
			flow.newFlow = githubFlowFactory(srv, nil)
			_, err := flow.PollCopilotLogin(t.Context(), "copilot", "oauth-error")
			if err == nil {
				t.Fatal("PollCopilotLogin oauth error succeeded")
			}
			if !strings.Contains(err.Error(), "copilot login poll failed") {
				t.Fatalf("error = %v, want copilot login poll failed", err)
			}
			if strings.Contains(err.Error(), "ghu_leaked_token") || strings.Contains(err.Error(), "unsupported_grant_type") {
				t.Fatalf("poll error leaked upstream payload: %v", err)
			}
			if store.hasCopilotToken() {
				t.Fatal("secret stored on poll failure")
			}
		})
		t.Run("poll server error", func(t *testing.T) {
			t.Parallel()
			srv := newFakeOAuthServer(t)
			store := newFakeSecretStore()
			flow := newCopilotAuthFlow(copilotTestConfig("copilot", copilotProviderConfig("client-123")), store)
			flow.newFlow = githubFlowFactory(srv, nil)
			_, err := flow.PollCopilotLogin(t.Context(), "copilot", "server-error")
			if err == nil {
				t.Fatal("PollCopilotLogin server error succeeded")
			}
			if !strings.Contains(err.Error(), "copilot login poll failed") {
				t.Fatalf("error = %v, want copilot login poll failed", err)
			}
			if strings.Contains(err.Error(), "ghu_leaked_token") || strings.Contains(err.Error(), "server_error") {
				t.Fatalf("poll error leaked upstream payload: %v", err)
			}
		})
	})

	t.Run("store error is wrapped and token not leaked", func(t *testing.T) {
		t.Parallel()
		srv := newFakeOAuthServer(t)
		store := newFakeSecretStore()
		storeErr := errors.New("store unavailable")
		store.putErr = storeErr
		flow := newCopilotAuthFlow(copilotTestConfig("copilot", copilotProviderConfig("client-123")), store)
		flow.newFlow = githubFlowFactory(srv, nil)
		_, err := flow.PollCopilotLogin(t.Context(), "copilot", "complete")
		if !errors.Is(err, storeErr) {
			t.Fatalf("error = %v, want wrapped store error", err)
		}
		if strings.Contains(err.Error(), testCopilotAccessToken) {
			t.Fatalf("store error leaked token: %v", err)
		}
		if store.hasCopilotToken() {
			t.Fatal("secret stored after store error")
		}
	})
}

func TestCopilotFlowUsesOAuthClientID(t *testing.T) {
	t.Parallel()
	cfg := copilotTestConfig("copilot", copilotProviderConfig("client-from-config"))
	store := newFakeSecretStore()
	flow := newCopilotAuthFlow(cfg, store)

	defaultFlow := flow.newFlow("default-client")
	if defaultFlow.ClientID != "default-client" {
		t.Fatalf("default flow ClientID = %q, want default-client", defaultFlow.ClientID)
	}
	if defaultFlow.HTTPClient == nil {
		t.Fatal("default flow HTTPClient = nil")
	}
	if defaultFlow.HTTPClient.Timeout != 15*time.Second {
		t.Fatalf("default flow timeout = %v, want 15s", defaultFlow.HTTPClient.Timeout)
	}
	assertRejectsRedirects(t, defaultFlow.HTTPClient)
	assertPublicTransportSettings(t, defaultFlow.HTTPClient)

	srv := newFakeOAuthServer(t)
	var captured []string
	flow.newFlow = githubFlowFactory(srv, &captured)

	if _, err := flow.StartCopilotLogin(t.Context(), "copilot"); err != nil {
		t.Fatalf("StartCopilotLogin: %v", err)
	}
	if _, err := flow.PollCopilotLogin(t.Context(), "copilot", "pending"); err != nil {
		t.Fatalf("PollCopilotLogin: %v", err)
	}
	if len(captured) != 2 {
		t.Fatalf("captured client IDs = %v, want 2 calls", captured)
	}
	for i, clientID := range captured {
		if clientID != "client-from-config" {
			t.Fatalf("captured client ID[%d] = %q, want client-from-config", i, clientID)
		}
	}
}
