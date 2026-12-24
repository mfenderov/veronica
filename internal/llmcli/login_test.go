package llmcli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/llmconfig"
	"github.com/mfenderov/veronica/internal/llmdomain"
)

const singleCopilotLoginConfig = `server:
  addr: "127.0.0.1:9092"
zones:
  work: {}
providers:
  copilot:
    dialect: githubcopilot
    zone: work
    credential:
      secret: copilot_token
    oauth:
      client_id: client-123
`

const twoCopilotLoginConfig = `server:
  addr: "127.0.0.1:9092"
zones:
  work: {}
providers:
  copilot-a:
    dialect: githubcopilot
    zone: work
    credential:
      secret: copilot_token
    oauth:
      client_id: client-a
  copilot-b:
    dialect: githubcopilot
    zone: work
    credential:
      secret: copilot_token
    oauth:
      client_id: client-b
`

const copilotLoginWithoutOAuthConfig = `server:
  addr: "127.0.0.1:9092"
zones:
  work: {}
providers:
  copilot:
    dialect: githubcopilot
    zone: work
    credential:
      secret: copilot_token
`

const anthropicCompatProviderConfigYAML = `server:
  addr: "127.0.0.1:9092"
zones:
  work: {}
providers:
  compat:
    dialect: anthropiccompat
    zone: work
    base_url: https://example.com
    credential:
      secret: api_key
`

type scriptedOAuth struct {
	mu          sync.Mutex
	interval    int
	responses   []string
	pollIndex   int
	pollHits    int
	clientIDs   []string
	deviceCodes []string
}

func newScriptedOAuthServer(t *testing.T, interval int, responses ...string) (*scriptedOAuth, *httptest.Server) {
	t.Helper()
	stub := &scriptedOAuth{interval: interval, responses: responses}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /login/device/code", stub.handleDeviceCode)
	mux.HandleFunc("POST /login/oauth/access_token", stub.handleAccessToken)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return stub, srv
}

func (s *scriptedOAuth) handleDeviceCode(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	s.mu.Lock()
	s.clientIDs = append(s.clientIDs, r.PostForm.Get("client_id"))
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	body := fmt.Sprintf(
		`{"device_code":"dev-code-1","user_code":"ABCD-1234","verification_uri":"https://github.com/login/device","interval":%d,"expires_in":900}`,
		s.interval)
	_, _ = io.WriteString(w, body)
}

func (s *scriptedOAuth) handleAccessToken(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	s.mu.Lock()
	s.deviceCodes = append(s.deviceCodes, r.PostForm.Get("device_code"))
	s.pollHits++
	if s.pollIndex >= len(s.responses) {
		s.mu.Unlock()
		http.Error(w, "unexpected poll", http.StatusBadRequest)
		return
	}
	response := s.responses[s.pollIndex]
	s.pollIndex++
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, scriptedOAuthResponse(response))
}

func scriptedOAuthResponse(kind string) string {
	switch kind {
	case "pending":
		return `{"error":"authorization_pending"}`
	case "slow":
		return `{"error":"slow_down"}`
	case "expired":
		return `{"error":"expired_token"}`
	case "denied":
		return `{"error":"access_denied"}`
	case "complete":
		return `{"access_token":"` + testCopilotAccessToken + `"}`
	default:
		return `{"error":"server_error"}`
	}
}

func (s *scriptedOAuth) pollCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pollHits
}

func (s *scriptedOAuth) capturedClientIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.clientIDs...)
}

func (s *scriptedOAuth) capturedDeviceCodes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.deviceCodes...)
}

func scriptedLoginFlowFactory(srv *httptest.Server) func(*llmconfig.Config, llmdomain.SecretStore) *copilotAuthFlow {
	return func(cfg *llmconfig.Config, store llmdomain.SecretStore) *copilotAuthFlow {
		flow := newCopilotAuthFlow(cfg, store)
		flow.newFlow = githubFlowFactory(srv, nil)
		return flow
	}
}

func applyLoginSeams(
	t *testing.T,
	flowFactory func(*llmconfig.Config, llmdomain.SecretStore) *copilotAuthFlow,
	browser func(context.Context, string) error,
	wait func(context.Context, time.Duration) error,
) {
	t.Helper()
	origFlow, origBrowser, origWait := newLoginAuthFlow, openLoginBrowser, waitLoginPoll
	if flowFactory != nil {
		newLoginAuthFlow = flowFactory
	}
	if browser != nil {
		openLoginBrowser = browser
	}
	if wait != nil {
		waitLoginPoll = wait
	}
	t.Cleanup(func() {
		newLoginAuthFlow = origFlow
		openLoginBrowser = origBrowser
		waitLoginPoll = origWait
	})
}

func noopBrowser(context.Context, string) error {
	return nil
}

func recordingWait(durations *[]time.Duration) func(context.Context, time.Duration) error {
	return func(_ context.Context, d time.Duration) error {
		*durations = append(*durations, d)
		return nil
	}
}

func TestLoginCopilotHappyPath(t *testing.T) {
	dir := t.TempDir()
	writeLLMConfig(t, dir, singleCopilotLoginConfig)
	stub, srv := newScriptedOAuthServer(t, 5, "pending", "slow", "complete")
	var (
		waited      []time.Duration
		browserURLs []string
	)
	applyLoginSeams(t, scriptedLoginFlowFactory(srv),
		func(_ context.Context, targetURL string) error {
			browserURLs = append(browserURLs, targetURL)
			return errors.New("browser unavailable")
		},
		recordingWait(&waited),
	)

	stdout, stderr, err := runSplitCLI(t, dir, "login", "copilot", "--config-dir", dir)
	if err != nil {
		t.Fatalf("login copilot: %v (stdout=%q stderr=%q)", err, stdout, stderr)
	}
	if stderr != "" {
		t.Fatalf("login copilot stderr = %q, want empty", stderr)
	}
	wantWaits := []time.Duration{5 * time.Second, 5 * time.Second, 10 * time.Second}
	if !slices.Equal(waited, wantWaits) {
		t.Fatalf("waits = %v, want %v", waited, wantWaits)
	}
	if !slices.Equal(browserURLs, []string{"https://github.com/login/device"}) {
		t.Fatalf("browser URLs = %v, want verification URI", browserURLs)
	}
	for _, want := range []string{
		"Open https://github.com/login/device and enter code ABCD-1234\n",
		"copilot login complete for provider copilot\n",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("login output = %q, missing %q", stdout, want)
		}
	}
	for _, output := range []string{stdout, stderr} {
		if strings.Contains(output, testCopilotAccessToken) {
			t.Fatalf("raw token leaked in output: %q", output)
		}
	}
	if stub.pollCount() != 3 {
		t.Fatalf("poll count = %d, want 3", stub.pollCount())
	}
	if clientIDs := stub.capturedClientIDs(); len(clientIDs) == 0 || clientIDs[0] != "client-123" {
		t.Fatalf("captured client IDs = %v, want client-123", clientIDs)
	}
	for _, deviceCode := range stub.capturedDeviceCodes() {
		if deviceCode != "dev-code-1" {
			t.Fatalf("poll device_code = %q, want dev-code-1", deviceCode)
		}
	}
	stored, err := readStoredSecret(t, dir, "copilot", "copilot_token")
	if err != nil || string(stored) != testCopilotAccessToken {
		t.Fatalf("stored secret = %q, %v; want %q", stored, err, testCopilotAccessToken)
	}
}

func TestLoginCopilotDefaultInterval(t *testing.T) {
	dir := t.TempDir()
	writeLLMConfig(t, dir, singleCopilotLoginConfig)
	_, srv := newScriptedOAuthServer(t, 0, "complete")
	var waited []time.Duration
	applyLoginSeams(t, scriptedLoginFlowFactory(srv), noopBrowser, recordingWait(&waited))

	stdout, _, err := runSplitCLI(t, dir, "login", "copilot", "--config-dir", dir)
	if err != nil {
		t.Fatalf("login copilot: %v (stdout=%q)", err, stdout)
	}
	if !slices.Equal(waited, []time.Duration{5 * time.Second}) {
		t.Fatalf("waits = %v, want [5s] default interval", waited)
	}
}

func TestLoginCopilotProviderSelection(t *testing.T) {
	t.Run("no oauth client id errors with actionable message", func(t *testing.T) {
		dir := t.TempDir()
		writeLLMConfig(t, dir, copilotLoginWithoutOAuthConfig)
		stdout, _, err := runSplitCLI(t, dir, "login", "copilot", "--config-dir", dir)
		if err == nil {
			t.Fatalf("login without oauth succeeded: %q", stdout)
		}
		if !strings.Contains(err.Error(), "oauth.client_id") || !strings.Contains(err.Error(), "llm.yaml") {
			t.Fatalf("error = %v, want oauth.client_id in llm.yaml guidance", err)
		}
		if stdout != "" {
			t.Fatalf("stdout = %q, want empty on selection error", stdout)
		}
	})

	t.Run("multiple copilot providers require provider flag", func(t *testing.T) {
		dir := t.TempDir()
		writeLLMConfig(t, dir, twoCopilotLoginConfig)
		stdout, _, err := runSplitCLI(t, dir, "login", "copilot", "--config-dir", dir)
		if err == nil {
			t.Fatalf("login with multiple providers succeeded: %q", stdout)
		}
		for _, want := range []string{"copilot-a", "copilot-b", "--provider"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %v, missing %q", err, want)
			}
		}
		if stdout != "" {
			t.Fatalf("stdout = %q, want empty on selection error", stdout)
		}
	})

	t.Run("explicit provider selects and completes", func(t *testing.T) {
		dir := t.TempDir()
		writeLLMConfig(t, dir, twoCopilotLoginConfig)
		stub, srv := newScriptedOAuthServer(t, 5, "complete")
		var (
			waited      []time.Duration
			browserURLs []string
		)
		applyLoginSeams(t, scriptedLoginFlowFactory(srv),
			func(_ context.Context, targetURL string) error {
				browserURLs = append(browserURLs, targetURL)
				return nil
			},
			recordingWait(&waited),
		)

		stdout, stderr, err := runSplitCLI(t, dir, "login", "copilot", "--provider", "copilot-b", "--config-dir", dir)
		if err != nil {
			t.Fatalf("login copilot --provider copilot-b: %v (stdout=%q stderr=%q)", err, stdout, stderr)
		}
		if stderr != "" {
			t.Fatalf("stderr = %q, want empty", stderr)
		}
		if !strings.Contains(stdout, "copilot login complete for provider copilot-b\n") {
			t.Fatalf("stdout = %q, want completion for copilot-b", stdout)
		}
		if len(waited) != 1 || waited[0] != 5*time.Second {
			t.Fatalf("waits = %v, want [5s]", waited)
		}
		if len(browserURLs) != 1 {
			t.Fatalf("browser URLs = %v, want 1 call", browserURLs)
		}
		for _, clientID := range stub.capturedClientIDs() {
			if clientID != "client-b" {
				t.Fatalf("captured client IDs = %v, want client-b", stub.capturedClientIDs())
			}
		}
		stored, err := readStoredSecret(t, dir, "copilot-b", "copilot_token")
		if err != nil || string(stored) != testCopilotAccessToken {
			t.Fatalf("stored secret = %q, %v; want issued token", stored, err)
		}
		if _, getErr := readStoredSecret(t, dir, "copilot-a", "copilot_token"); getErr == nil {
			t.Fatal("secret stored for unselected provider copilot-a")
		}
	})

	t.Run("explicit provider on non-copilot errors", func(t *testing.T) {
		dir := t.TempDir()
		writeLLMConfig(t, dir, anthropicCompatProviderConfigYAML)
		stdout, _, err := runSplitCLI(t, dir, "login", "copilot", "--provider", "compat", "--config-dir", dir)
		if err == nil {
			t.Fatalf("login copilot on anthropiccompat succeeded: %q", stdout)
		}
		if !errors.Is(err, llmdomain.ErrCopilotLoginUnsupported) {
			t.Fatalf("error = %v, want ErrCopilotLoginUnsupported", err)
		}
		if stdout != "" {
			t.Fatalf("stdout = %q, want empty", stdout)
		}
	})

	t.Run("selectCopilotProvider validates explicit and implicit", func(t *testing.T) {
		cfg := copilotTestConfig("copilot", copilotProviderConfig("client-123"))
		if got, err := selectCopilotProvider(cfg, "copilot"); err != nil || got != "copilot" {
			t.Fatalf("selectCopilotProvider explicit = %q, %v; want copilot", got, err)
		}
		if got, err := selectCopilotProvider(cfg, ""); err != nil || got != "copilot" {
			t.Fatalf("selectCopilotProvider implicit = %q, %v; want copilot", got, err)
		}
		if _, err := selectCopilotProvider(cfg, "missing"); !errors.Is(err, llmdomain.ErrProviderNotFound) {
			t.Fatalf("selectCopilotProvider missing = %v, want ErrProviderNotFound", err)
		}
		compat := copilotTestConfig("compat", llmconfig.ProviderConfig{
			Dialect:    llmconfig.DialectAnthropicCompat,
			Zone:       "work",
			BaseURL:    "https://example.com",
			Credential: llmconfig.CredentialConfig{Secret: "api_key"},
			OAuth:      &llmconfig.OAuthConfig{ClientID: "client-123"},
		})
		if _, err := selectCopilotProvider(compat, "compat"); !errors.Is(err, llmdomain.ErrCopilotLoginUnsupported) {
			t.Fatalf("selectCopilotProvider compat = %v, want ErrCopilotLoginUnsupported", err)
		}
		if _, err := selectCopilotProvider(compat, ""); err == nil || !strings.Contains(err.Error(), "oauth.client_id") {
			t.Fatalf("selectCopilotProvider implicit without copilot = %v, want oauth.client_id error", err)
		}
	})
}

func TestLoginCopilotExpiredAndDenied(t *testing.T) {
	tests := []struct {
		name        string
		response    string
		wantErr     string
		exactErr    bool
		wantPollHit int
	}{
		{name: "expired", response: "expired", wantErr: "copilot login expired", exactErr: true, wantPollHit: 1},
		{name: "denied", response: "denied", wantErr: "copilot login denied", exactErr: true, wantPollHit: 1},
		{name: "poll error", response: "error", wantErr: "copilot login poll failed", wantPollHit: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeLLMConfig(t, dir, singleCopilotLoginConfig)
			stub, srv := newScriptedOAuthServer(t, 5, tt.response)
			applyLoginSeams(t, scriptedLoginFlowFactory(srv), noopBrowser, func(context.Context, time.Duration) error { return nil })

			stdout, stderr, err := runSplitCLI(t, dir, "login", "copilot", "--config-dir", dir)
			if err == nil {
				t.Fatalf("login copilot with %s succeeded: %q", tt.response, stdout)
			}
			if tt.exactErr {
				if err.Error() != tt.wantErr {
					t.Fatalf("error = %q, want %q", err, tt.wantErr)
				}
			} else if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want contains %q", err, tt.wantErr)
			}
			if !strings.Contains(stdout, "Open https://github.com/login/device and enter code ABCD-1234\n") {
				t.Fatalf("stdout = %q, want Open prompt", stdout)
			}
			if strings.Contains(stdout, "copilot login complete") {
				t.Fatalf("stdout = %q, must not print completion on failure", stdout)
			}
			if strings.Contains(stdout, testCopilotAccessToken) || strings.Contains(stderr, testCopilotAccessToken) {
				t.Fatalf("token leaked on failure: stdout=%q stderr=%q", stdout, stderr)
			}
			if stub.pollCount() != tt.wantPollHit {
				t.Fatalf("poll count = %d, want %d", stub.pollCount(), tt.wantPollHit)
			}
			if _, getErr := readStoredSecret(t, dir, "copilot", "copilot_token"); !errors.Is(getErr, llmdomain.ErrSecretNotFound) {
				t.Fatalf("GetSecret error = %v, want ErrSecretNotFound (no token stored)", getErr)
			}
		})
	}
}

func TestLoginCopilotContextCanceled(t *testing.T) {
	t.Run("canceled wait stops polling and stores no token", func(t *testing.T) {
		dir := t.TempDir()
		writeLLMConfig(t, dir, singleCopilotLoginConfig)
		stub, srv := newScriptedOAuthServer(t, 5, "complete")
		applyLoginSeams(t, scriptedLoginFlowFactory(srv), noopBrowser,
			func(context.Context, time.Duration) error { return context.Canceled })

		stdout, stderr, err := runSplitCLI(t, dir, "login", "copilot", "--config-dir", dir)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		if stub.pollCount() != 0 {
			t.Fatalf("poll count = %d, want 0 after canceled wait", stub.pollCount())
		}
		if !strings.Contains(stdout, "Open https://github.com/login/device and enter code ABCD-1234\n") {
			t.Fatalf("stdout = %q, want Open prompt", stdout)
		}
		if strings.Contains(stdout, "copilot login complete") {
			t.Fatalf("stdout = %q, must not print completion on cancellation", stdout)
		}
		if strings.Contains(stdout, testCopilotAccessToken) || strings.Contains(stderr, testCopilotAccessToken) {
			t.Fatalf("token leaked on cancellation: stdout=%q stderr=%q", stdout, stderr)
		}
		if _, getErr := readStoredSecret(t, dir, "copilot", "copilot_token"); !errors.Is(getErr, llmdomain.ErrSecretNotFound) {
			t.Fatalf("GetSecret error = %v, want ErrSecretNotFound (no token stored)", getErr)
		}
	})

	t.Run("default wait respects context cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := waitForLoginPoll(ctx, time.Hour); !errors.Is(err, context.Canceled) {
			t.Fatalf("waitForLoginPoll canceled = %v, want context.Canceled", err)
		}
	})

	t.Run("default wait completes after duration", func(t *testing.T) {
		if err := waitForLoginPoll(t.Context(), time.Nanosecond); err != nil {
			t.Fatalf("waitForLoginPoll = %v, want nil", err)
		}
	})

	t.Run("runCopilotLogin builds flow from deps when nil", func(t *testing.T) {
		dir := t.TempDir()
		_, srv := newScriptedOAuthServer(t, 5, "complete")
		store, err := openStore(t.Context(), runtimeTestOpts(t, dir))
		if err != nil {
			t.Fatalf("openStore: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		cfg := copilotTestConfig("copilot", copilotProviderConfig("client-123"))
		origFlow := newLoginAuthFlow
		newLoginAuthFlow = scriptedLoginFlowFactory(srv)
		t.Cleanup(func() { newLoginAuthFlow = origFlow })
		var waited []time.Duration
		var out strings.Builder
		deps := loginDeps{
			cfg:         cfg,
			store:       store,
			openBrowser: noopBrowser,
			wait:        recordingWait(&waited),
		}
		if err := runCopilotLogin(t.Context(), deps, "", &out); err != nil {
			t.Fatalf("runCopilotLogin: %v", err)
		}
		if !strings.Contains(out.String(), "copilot login complete for provider copilot\n") {
			t.Fatalf("output = %q, want completion line", out.String())
		}
		stored, err := store.GetSecret(t.Context(), "copilot", "copilot_token")
		if err != nil || string(stored) != testCopilotAccessToken {
			t.Fatalf("stored secret = %q, %v; want issued token", stored, err)
		}
	})
}

func TestNextLoginWaitStatuses(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		status       string
		wantInterval int
		wantDone     bool
		wantErr      string
	}{
		{name: "pending", status: llmdomain.CopilotLoginPending, wantInterval: 5},
		{name: "slow down", status: llmdomain.CopilotLoginSlowDown, wantInterval: 10},
		{name: "complete", status: llmdomain.CopilotLoginComplete, wantInterval: 5, wantDone: true},
		{name: "expired", status: llmdomain.CopilotLoginExpired, wantInterval: 5, wantErr: "copilot login expired"},
		{name: "denied", status: llmdomain.CopilotLoginDenied, wantInterval: 5, wantErr: "copilot login denied"},
		{name: "unexpected", status: "unexpected", wantInterval: 5, wantErr: `copilot login unexpected status "unexpected"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			interval, done, err := nextLoginWait(5, llmdomain.CopilotLoginPoll{Status: tt.status})
			if interval != tt.wantInterval || done != tt.wantDone {
				t.Fatalf("nextLoginWait(%q) = interval %d done %v, want %d %v", tt.status, interval, done, tt.wantInterval, tt.wantDone)
			}
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("nextLoginWait(%q) error = %v, want nil", tt.status, err)
				}
				return
			}
			if err == nil || err.Error() != tt.wantErr {
				t.Fatalf("nextLoginWait(%q) error = %v, want %q", tt.status, err, tt.wantErr)
			}
		})
	}
}
