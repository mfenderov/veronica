package llmcli

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/llmclient"
	"github.com/mfenderov/veronica/internal/llmdomain"
	"github.com/mfenderov/veronica/internal/osutil"
)

const testProviderSecret = "hf-token"

const testSSEBody = `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":4,"cache_creation_input_tokens":2}}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}

event: message_delta
data: {"type":"message_delta","usage":{"output_tokens":7}}

event: message_stop
data: {"type":"message_stop"}

`

type fakeUpstream struct {
	mu            sync.Mutex
	auth          string
	model         string
	failureStatus int
	retryAfter    string
	failureBody   string
	messagesHit   atomic.Int64
	modelsHit     atomic.Int64
}

func (f *fakeUpstream) setFailure(status int, retryAfter, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failureStatus = status
	f.retryAfter = retryAfter
	f.failureBody = body
}

func newFakeUpstream(t *testing.T) (*fakeUpstream, *httptest.Server) {
	t.Helper()
	fake := &fakeUpstream{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/messages", fake.handleMessages)
	mux.HandleFunc("GET /v1/models", fake.handleModels)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return fake, srv
}

func (f *fakeUpstream) handleMessages(w http.ResponseWriter, r *http.Request) {
	f.messagesHit.Add(1)
	var payload struct {
		Model string `json:"model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.auth = r.Header.Get("Authorization")
	f.model = payload.Model
	f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+testProviderSecret {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	f.mu.Lock()
	status := f.failureStatus
	retryAfter := f.retryAfter
	failureBody := f.failureBody
	f.mu.Unlock()
	if status != 0 {
		w.Header().Set("Content-Type", "application/json")
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, failureBody)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, testSSEBody)
}

func (f *fakeUpstream) handleModels(w http.ResponseWriter, r *http.Request) {
	f.modelsHit.Add(1)
	if r.Header.Get("Authorization") != "Bearer "+testProviderSecret {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"data":[{"id":"Fast"},{"id":"Smart"}]}`)
}

func (f *fakeUpstream) lastMessageRequest() (string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.auth, f.model
}

func minimalLLMConfig(addr, baseURL string) string {
	return fmt.Sprintf(`server:
  addr: %q
zones:
  work: {}
providers:
  hf:
    dialect: anthropiccompat
    zone: work
    base_url: %s
    credential:
      secret: api_key
`, addr, baseURL)
}

func writeLLMConfig(t *testing.T, dir, content string) {
	t.Helper()
	writeTestFile(t, filepath.Join(dir, "llm.yaml"), content, 0o600)
}

func runtimeTestOpts(t *testing.T, dir string) globalOptions {
	t.Helper()
	return globalOptions{configDir: dir, keyFile: writeTestKeyFile(t, dir)}
}

func commitRuntimeToken(t *testing.T, rt *serveRuntime) {
	t.Helper()
	if rt.CommitToken == nil {
		t.Fatal("serve runtime CommitToken = nil, want token installer")
	}
	if err := rt.CommitToken(); err != nil {
		t.Fatalf("CommitToken: %v", err)
	}
}

type httpResult struct {
	status int
	header http.Header
	body   string
}

func doRequest(t *testing.T, method, url, body string, headers map[string]string) httpResult {
	t.Helper()
	var payload io.Reader
	if body != "" {
		payload = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, url, payload)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	return httpResult{status: resp.StatusCode, header: resp.Header, body: string(data)}
}

func assertNoDatabase(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("database %s created before validation: %v", path, err)
	}
}

func TestServeMissingLLMConfigFails(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	out, err := runCLI(t, dir, "", "serve", "--config-dir", dir)
	if err == nil {
		t.Fatalf("serve without llm.yaml succeeded: %q", out)
	}
	if !strings.Contains(err.Error(), "llm.yaml") {
		t.Fatalf("error = %v, want llm.yaml missing error", err)
	}
	paths, err := PathsForDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	assertNoDatabase(t, paths.DB)
}

func TestServeRefusesNonLoopbackWithoutGatewayToken(t *testing.T) {
	dir := t.TempDir()
	writeLLMConfig(t, dir, minimalLLMConfig("0.0.0.0:0", "https://example.com"))
	t.Setenv(osutil.GatewayTokenEnv, "")
	rt, err := buildServeRuntime(t.Context(), globalOptions{configDir: dir}, "test", "")
	if err == nil {
		_ = rt.Close()
		t.Fatal("buildServeRuntime on non-loopback without gateway token succeeded")
	}
	if !strings.Contains(err.Error(), "gateway token") {
		t.Fatalf("error = %v, want gateway token error", err)
	}
	paths, err := PathsForDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	assertNoDatabase(t, paths.DB)
}

func TestServeRuntimeServesMessagesHealthAndModels(t *testing.T) {
	t.Parallel()
	upstream, upstreamSrv := newFakeUpstream(t)
	dir := t.TempDir()
	opts := runtimeTestOpts(t, dir)
	writeLLMConfig(t, dir, fmt.Sprintf(`server:
  addr: "127.0.0.1:0"
zones:
  work: {}
providers:
  hf:
    dialect: anthropiccompat
    zone: work
    base_url: %s
    credential:
      secret: api_key
aliases:
  work:
    smart:
      target: hf/Smart
      fallbacks:
        - hf/Fast
`, upstreamSrv.URL))

	store, err := openStore(t.Context(), opts)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	if err := store.PutSecret(t.Context(), "hf", "api_key", []byte(testProviderSecret)); err != nil {
		t.Fatalf("PutSecret: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	rt, err := buildServeRuntime(t.Context(), opts, "test", "")
	if err != nil {
		t.Fatalf("buildServeRuntime: %v", err)
	}
	ts := httptest.NewServer(rt.Handler)
	t.Cleanup(func() {
		ts.Close()
		if err := rt.Close(); err != nil {
			t.Errorf("close runtime: %v", err)
		}
	})

	messages := doRequest(t, http.MethodPost, ts.URL+"/z/work/v1/messages",
		`{"model":"hf/Smart","stream":true,"messages":[]}`,
		map[string]string{"Content-Type": "application/json"})
	if messages.status != http.StatusOK {
		t.Fatalf("messages status = %d, want 200: %s", messages.status, messages.body)
	}
	if !strings.Contains(messages.body, "message_start") {
		t.Fatalf("messages body missing message_start: %q", messages.body)
	}
	if !strings.Contains(messages.header.Get("Cache-Control"), "no-store") {
		t.Fatalf("Cache-Control = %q, want no-store", messages.header.Get("Cache-Control"))
	}
	auth, model := upstream.lastMessageRequest()
	if auth != "Bearer "+testProviderSecret {
		t.Fatalf("upstream Authorization = %q, want Bearer token", auth)
	}
	if model != "Smart" {
		t.Fatalf("upstream model = %q, want Smart", model)
	}
	if upstream.messagesHit.Load() != 1 {
		t.Fatalf("upstream messages hits = %d, want 1", upstream.messagesHit.Load())
	}

	health := doRequest(t, http.MethodGet, ts.URL+"/healthz", "", nil)
	if health.status != http.StatusOK {
		t.Fatalf("healthz status = %d, want 200", health.status)
	}
	ready := doRequest(t, http.MethodGet, ts.URL+"/readyz", "", nil)
	if ready.status != http.StatusOK {
		t.Fatalf("readyz status = %d, want 200: %s", ready.status, ready.body)
	}
	if !strings.Contains(ready.body, `"llm":"ok"`) || !strings.Contains(ready.body, `"providers_by_zone":{"work":1}`) {
		t.Fatalf("readyz body = %q, want llm ok and work provider count 1", ready.body)
	}

	models := doRequest(t, http.MethodGet, ts.URL+"/z/work/v1/models", "", nil)
	if models.status != http.StatusOK {
		t.Fatalf("models status = %d, want 200: %s", models.status, models.body)
	}
	for _, want := range []string{"hf/Fast", "hf/Smart"} {
		if !strings.Contains(models.body, want) {
			t.Fatalf("models body %q missing %q", models.body, want)
		}
	}
	if upstream.modelsHit.Load() != 1 {
		t.Fatalf("upstream models hits = %d, want 1", upstream.modelsHit.Load())
	}
	modelsAgain := doRequest(t, http.MethodGet, ts.URL+"/z/work/v1/models", "", nil)
	if modelsAgain.status != http.StatusOK {
		t.Fatalf("second models status = %d, want 200: %s", modelsAgain.status, modelsAgain.body)
	}
	if upstream.modelsHit.Load() != 1 {
		t.Fatalf("upstream models hits after second call = %d, want 1", upstream.modelsHit.Load())
	}

	ts.Close()
	if err := rt.Close(); err != nil {
		t.Fatalf("close runtime before log read: %v", err)
	}
	readStore, err := openStore(t.Context(), opts)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer func() { _ = readStore.Close() }()
	logs, err := readStore.RecentRequestLogs(t.Context(), 10)
	if err != nil {
		t.Fatalf("RecentRequestLogs: %v", err)
	}
	if len(logs) != 1 {
		t.Fatalf("recent logs = %d, want 1: %+v", len(logs), logs)
	}
	row := logs[0]
	if row.Zone != llmdomain.Zone("work") || row.Provider != "hf" || row.Model != "Smart" {
		t.Fatalf("log target = %s/%s/%s, want work/hf/Smart", row.Zone, row.Provider, row.Model)
	}
	if row.StatusCode != http.StatusOK {
		t.Fatalf("log status = %d, want 200", row.StatusCode)
	}
	if row.InputTokens != 10 || row.CachedInputTokens != 4 || row.CacheWriteTokens != 2 || row.OutputTokens != 7 {
		t.Fatalf("log usage = in:%d cached:%d write:%d out:%d, want 10/4/2/7",
			row.InputTokens, row.CachedInputTokens, row.CacheWriteTokens, row.OutputTokens)
	}
	if row.CostUSD != nil {
		t.Fatalf("log CostUSD = %v, want nil", *row.CostUSD)
	}
}

func TestServeRuntimeMissingCredentialFailsClosed(t *testing.T) {
	t.Parallel()
	upstream, upstreamSrv := newFakeUpstream(t)
	dir := t.TempDir()
	opts := runtimeTestOpts(t, dir)
	writeLLMConfig(t, dir, minimalLLMConfig("127.0.0.1:0", upstreamSrv.URL))

	rt, err := buildServeRuntime(t.Context(), opts, "test", "")
	if err != nil {
		t.Fatalf("buildServeRuntime: %v", err)
	}
	ts := httptest.NewServer(rt.Handler)
	t.Cleanup(func() {
		ts.Close()
		_ = rt.Close()
	})

	resp := doRequest(t, http.MethodPost, ts.URL+"/z/work/v1/messages",
		`{"model":"hf/Smart","messages":[]}`,
		map[string]string{"Content-Type": "application/json"})
	if resp.status != http.StatusUnauthorized {
		t.Fatalf("messages status = %d, want 401: %s", resp.status, resp.body)
	}
	if !strings.Contains(resp.body, "authentication_error") {
		t.Fatalf("messages body = %q, want authentication_error", resp.body)
	}
	if upstream.messagesHit.Load() != 0 {
		t.Fatalf("upstream dialed %d times without stored credential", upstream.messagesHit.Load())
	}

	ts.Close()
	if err := rt.Close(); err != nil {
		t.Fatalf("close runtime before log read: %v", err)
	}
	readStore, err := openStore(t.Context(), opts)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer func() { _ = readStore.Close() }()
	logs, err := readStore.RecentRequestLogs(t.Context(), 10)
	if err != nil {
		t.Fatalf("RecentRequestLogs: %v", err)
	}
	if len(logs) != 1 {
		t.Fatalf("recent logs = %d, want 1: %+v", len(logs), logs)
	}
	row := logs[0]
	if row.Zone != llmdomain.Zone("work") || row.Provider != "hf" || row.Model != "Smart" {
		t.Fatalf("log target = %s/%s/%s, want work/hf/Smart", row.Zone, row.Provider, row.Model)
	}
	if row.StatusCode != http.StatusUnauthorized || row.FailureClass != llmdomain.FailureAuthInvalid {
		t.Fatalf("log status/class = %d/%s, want 401/%s", row.StatusCode, row.FailureClass, llmdomain.FailureAuthInvalid)
	}
}

func TestServeRuntimeAliasFallbackAndCooldownPersists(t *testing.T) {
	t.Parallel()
	primary, primarySrv := newFakeUpstream(t)
	secondary, secondarySrv := newFakeUpstream(t)
	primary.setFailure(http.StatusTooManyRequests, "60", `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`)
	dir := t.TempDir()
	opts := runtimeTestOpts(t, dir)
	writeLLMConfig(t, dir, fmt.Sprintf(`server:
  addr: "127.0.0.1:0"
zones:
  work: {}
providers:
  primary:
    dialect: anthropiccompat
    zone: work
    base_url: %s
    credential:
      secret: api_key
  secondary:
    dialect: anthropiccompat
    zone: work
    base_url: %s
    credential:
      secret: api_key
aliases:
  work:
    smart:
      target: primary/Smart
      fallbacks:
        - secondary/Smart
`, primarySrv.URL, secondarySrv.URL))
	seedRuntimeState(t, opts, map[string]string{
		"primary":   testProviderSecret,
		"secondary": testProviderSecret,
	}, nil)

	rt, err := buildServeRuntime(t.Context(), opts, "test", "")
	if err != nil {
		t.Fatalf("buildServeRuntime: %v", err)
	}
	ts := httptest.NewServer(rt.Handler)
	t.Cleanup(func() {
		ts.Close()
		if err := rt.Close(); err != nil {
			t.Errorf("close runtime: %v", err)
		}
	})

	first := jsonRequest(t, ts.URL+"/z/work/v1/messages", `{"model":"smart","stream":true,"messages":[]}`, nil)
	assertHTTPStatus(t, first, http.StatusOK)
	if !strings.Contains(first.body, "message_start") {
		t.Fatalf("first response body missing message_start: %q", first.body)
	}
	assertHitCount(t, primary, 1)
	assertHitCount(t, secondary, 1)

	second := jsonRequest(t, ts.URL+"/z/work/v1/messages", `{"model":"smart","stream":true,"messages":[]}`, nil)
	assertHTTPStatus(t, second, http.StatusOK)
	if !strings.Contains(second.body, "message_start") {
		t.Fatalf("second response body missing message_start: %q", second.body)
	}
	assertHitCount(t, primary, 1)
	assertHitCount(t, secondary, 2)

	ts.Close()
	if err := rt.Close(); err != nil {
		t.Fatalf("close runtime before store read: %v", err)
	}
	readStore, err := openStore(t.Context(), opts)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer func() { _ = readStore.Close() }()

	cooldowns, err := readStore.ListCooldowns(t.Context(), time.Now())
	if err != nil {
		t.Fatalf("ListCooldowns: %v", err)
	}
	if len(cooldowns) != 1 {
		t.Fatalf("cooldowns = %+v, want 1 row", cooldowns)
	}
	cd := cooldowns[0]
	wantDigest := llmdomain.DigestToken([]byte(testProviderSecret))
	if cd.Zone != "work" || cd.Provider != "primary" || cd.TokenDigest != wantDigest || cd.ModelID != "" ||
		cd.Kind != llmdomain.CooldownKindRateLimit || cd.Reason != string(llmdomain.FailureRateLimit) {
		t.Fatalf("cooldown row = %+v, want work/primary/%s/provider-wide/rate_limit", cd, wantDigest)
	}
	if !cd.Until.After(time.Now()) {
		t.Fatalf("cooldown Until = %v, want in the future", cd.Until)
	}

	logs, err := readStore.RecentRequestLogs(t.Context(), 10)
	if err != nil {
		t.Fatalf("RecentRequestLogs: %v", err)
	}
	if len(logs) != 3 {
		t.Fatalf("recent logs = %d, want 3: %+v", len(logs), logs)
	}
	primaryFailure := logs[2]
	if primaryFailure.Provider != "primary" || primaryFailure.Model != "Smart" ||
		primaryFailure.AttemptIndex != 0 || primaryFailure.FallbackFrom != "" ||
		primaryFailure.StatusCode != http.StatusTooManyRequests ||
		primaryFailure.FailureClass != llmdomain.FailureRateLimit {
		t.Fatalf("primary failure log = %+v, want attempt 0 rate_limit", primaryFailure)
	}
	fallback := logs[1]
	if fallback.Provider != "secondary" || fallback.Model != "Smart" ||
		fallback.AttemptIndex != 1 || fallback.FallbackFrom != "primary/Smart" ||
		fallback.StatusCode != http.StatusOK || fallback.FailureClass != "" {
		t.Fatalf("fallback log = %+v, want attempt 1 fallback from primary/Smart", fallback)
	}
	skippedPrimary := logs[0]
	if skippedPrimary.Provider != "secondary" || skippedPrimary.AttemptIndex != 0 ||
		skippedPrimary.FallbackFrom != "" || skippedPrimary.StatusCode != http.StatusOK {
		t.Fatalf("second request log = %+v, want secondary attempt 0 success", skippedPrimary)
	}
}

func seedProviderSecret(t *testing.T, opts globalOptions, provider, key, secret string) {
	t.Helper()
	store, err := openStore(t.Context(), opts)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	if err := store.PutSecret(t.Context(), provider, key, []byte(secret)); err != nil {
		_ = store.Close()
		t.Fatalf("PutSecret: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
}

func TestServeRuntimeSupportsOpenCodeGo(t *testing.T) {
	t.Parallel()
	var (
		mu      sync.Mutex
		auth    string
		session string
		agent   string
	)
	var hits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		auth = r.Header.Get("Authorization")
		session = r.Header.Get("x-opencode-session")
		agent = r.Header.Get("User-Agent")
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, testSSEBody)
	}))
	t.Cleanup(upstream.Close)

	dir := t.TempDir()
	opts := runtimeTestOpts(t, dir)
	writeLLMConfig(t, dir, fmt.Sprintf(`server:
  addr: "127.0.0.1:0"
zones:
  work: {}
providers:
  oc:
    dialect: opencodego
    zone: work
    base_url: %s
    credential:
      secret: token
`, upstream.URL))
	seedProviderSecret(t, opts, "oc", "token", "oc-secret")

	rt, err := buildServeRuntime(t.Context(), opts, "v9.9.9", "")
	if err != nil {
		t.Fatalf("buildServeRuntime: %v", err)
	}
	ts := httptest.NewServer(rt.Handler)
	t.Cleanup(func() {
		ts.Close()
		if err := rt.Close(); err != nil {
			t.Errorf("close runtime: %v", err)
		}
	})

	resp := jsonRequest(t, ts.URL+"/z/work/v1/messages",
		`{"model":"oc/Smart","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	assertHTTPStatus(t, resp, http.StatusOK)
	if !strings.Contains(resp.body, "message_start") {
		t.Fatalf("response body missing message_start: %q", resp.body)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream hits = %d, want 1", got)
	}
	mu.Lock()
	gotAuth, gotSession, gotAgent := auth, session, agent
	mu.Unlock()
	if gotAuth != "Bearer oc-secret" {
		t.Fatalf("upstream Authorization = %q, want Bearer oc-secret", gotAuth)
	}
	if gotSession == "" {
		t.Fatal("upstream x-opencode-session = empty, want non-empty")
	}
	if gotAgent != "veronica-llm/v9.9.9" {
		t.Fatalf("upstream User-Agent = %q, want veronica-llm/v9.9.9", gotAgent)
	}
}

func TestServeRuntimeSupportsGitHubCopilotProviderConfig(t *testing.T) {
	t.Parallel()
	t.Run("github.com missing secret fails closed", func(t *testing.T) {
		dir := t.TempDir()
		opts := runtimeTestOpts(t, dir)
		writeLLMConfig(t, dir, fmt.Sprintf(`server:
  addr: "127.0.0.1:0"
zones:
  work: {}
providers:
  copilot:
    dialect: githubcopilot
    zone: work
    base_url: %s
    credential:
      secret: copilot
`, "https://github.com"))
		rt, err := buildServeRuntime(t.Context(), opts, "test", "")
		if err != nil {
			t.Fatalf("buildServeRuntime: %v", err)
		}
		ts := httptest.NewServer(rt.Handler)
		t.Cleanup(func() {
			ts.Close()
			if err := rt.Close(); err != nil {
				t.Errorf("close runtime: %v", err)
			}
		})

		resp := jsonRequest(t, ts.URL+"/z/work/v1/messages",
			`{"model":"copilot/Smart","messages":[]}`, nil)
		assertHTTPStatus(t, resp, http.StatusUnauthorized)
		assertErrorBodyContains(t, resp, `"type":"error"`, "authentication_error")
	})
	t.Run("ghe host builds", func(t *testing.T) {
		dir := t.TempDir()
		opts := runtimeTestOpts(t, dir)
		writeLLMConfig(t, dir, `server:
  addr: "127.0.0.1:0"
zones:
  work: {}
providers:
  copilot:
    dialect: githubcopilot
    zone: work
    base_url: https://acme.ghe.com
    credential:
      secret: copilot
`)
		rt, err := buildServeRuntime(t.Context(), opts, "test", "")
		if err != nil {
			t.Fatalf("buildServeRuntime(ghe): %v", err)
		}
		if err := rt.Close(); err != nil {
			t.Fatalf("close runtime: %v", err)
		}
	})
}

func TestServeLoopbackGuardRejectsEvilHost(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeLLMConfig(t, dir, minimalLLMConfig("127.0.0.1:0", "https://example.com"))
	rt, err := buildServeRuntime(t.Context(), globalOptions{configDir: dir}, "test", "")
	if err != nil {
		t.Fatalf("buildServeRuntime: %v", err)
	}
	defer func() { _ = rt.Close() }()

	tests := []struct {
		name   string
		method string
		path   string
		host   string
		origin string
		want   int
	}{
		{name: "evil host", method: http.MethodPost, path: "/z/work/v1/messages", host: "evil.com", want: http.StatusForbidden},
		{name: "evil localhost host", method: http.MethodPost, path: "/z/work/v1/messages", host: "evil.localhost", want: http.StatusForbidden},
		{name: "null origin", method: http.MethodGet, path: "/healthz", origin: "null", want: http.StatusForbidden},
		{name: "evil origin", method: http.MethodGet, path: "/healthz", origin: "http://evil.com", want: http.StatusForbidden},
		{name: "evil localhost origin", method: http.MethodGet, path: "/healthz", origin: "http://foo.localhost", want: http.StatusForbidden},
		{name: "missing origin", method: http.MethodGet, path: "/healthz", want: http.StatusOK},
		{name: "loopback origin", method: http.MethodGet, path: "/healthz", origin: "http://127.0.0.1:3000", want: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var body io.Reader
			if tt.method == http.MethodPost {
				body = strings.NewReader(`{"model":"hf/Smart","messages":[]}`)
			}
			req := httptest.NewRequestWithContext(t.Context(), tt.method, "http://127.0.0.1"+tt.path, body)
			if tt.host != "" {
				req.Host = tt.host
			}
			if tt.origin != "" {
				req.Header.Set("Origin", tt.origin)
			}
			rec := httptest.NewRecorder()
			rt.Handler.ServeHTTP(rec, req)
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d (body=%q)", rec.Code, tt.want, rec.Body.String())
			}
		})
	}
}

func TestServeNonLoopbackRequiresBearerToken(t *testing.T) {
	dir := t.TempDir()
	writeLLMConfig(t, dir, minimalLLMConfig("0.0.0.0:0", "https://example.com"))
	t.Setenv(osutil.GatewayTokenEnv, "gateway-secret")
	rt, err := buildServeRuntime(t.Context(), globalOptions{configDir: dir}, "test", "")
	if err != nil {
		t.Fatalf("buildServeRuntime: %v", err)
	}
	defer func() { _ = rt.Close() }()

	tests := []struct {
		name   string
		header string
		want   int
	}{
		{name: "missing token", want: http.StatusUnauthorized},
		{name: "wrong token", header: "Bearer wrong", want: http.StatusUnauthorized},
		{name: "valid token", header: "Bearer gateway-secret", want: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://127.0.0.1/healthz", nil)
			if tt.header != "" {
				req.Header.Set("Authorization", tt.header)
			}
			rec := httptest.NewRecorder()
			rt.Handler.ServeHTTP(rec, req)
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d", rec.Code, tt.want)
			}
		})
	}
}

func twoZoneLLMConfig(addr, defaultZone, upstreamURL string) string {
	defaultLine := ""
	if defaultZone != "" {
		defaultLine = fmt.Sprintf("default_zone: %s\n", defaultZone)
	}
	return fmt.Sprintf(`server:
  addr: %q
%szones:
  work: {}
  personal: {}
providers:
  hf:
    dialect: anthropiccompat
    zone: work
    base_url: %s
    credential:
      secret: api_key
  pers:
    dialect: anthropiccompat
    zone: personal
    base_url: %s
    credential:
      secret: api_key
`, addr, defaultLine, upstreamURL, upstreamURL)
}

func seedRuntimeState(t *testing.T, opts globalOptions, secrets, zoneTokens map[string]string) {
	t.Helper()
	store, err := openStore(t.Context(), opts)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	defer func() { _ = store.Close() }()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	for provider, secret := range secrets {
		if err := store.PutSecret(t.Context(), provider, "api_key", []byte(secret)); err != nil {
			t.Fatalf("PutSecret(%q): %v", provider, err)
		}
	}
	for zone, token := range zoneTokens {
		hash := sha256.Sum256([]byte(token))
		if _, err := store.CreateZoneToken(t.Context(), llmdomain.Zone(zone), hash[:], "test", now); err != nil {
			t.Fatalf("CreateZoneToken(%q): %v", zone, err)
		}
	}
}

func jsonRequest(t *testing.T, url, body string, extraHeaders map[string]string) httpResult {
	t.Helper()
	headers := map[string]string{"Content-Type": "application/json"}
	for name, value := range extraHeaders {
		headers[name] = value
	}
	return doRequest(t, http.MethodPost, url, body, headers)
}

func assertHTTPStatus(t *testing.T, result httpResult, want int) {
	t.Helper()
	if result.status != want {
		t.Fatalf("status = %d, want %d (body %s)", result.status, want, result.body)
	}
}

func assertErrorBodyContains(t *testing.T, result httpResult, want ...string) {
	t.Helper()
	for _, fragment := range want {
		if !strings.Contains(result.body, fragment) {
			t.Errorf("body %q missing %q", result.body, fragment)
		}
	}
}

func assertHitCount(t *testing.T, upstream *fakeUpstream, want int64) {
	t.Helper()
	if got := upstream.messagesHit.Load(); got != want {
		t.Fatalf("upstream messages hits = %d, want %d", got, want)
	}
}

func TestServeRuntimeLoopbackZoneTokens(t *testing.T) {
	upstream, upstreamSrv := newFakeUpstream(t)
	dir := t.TempDir()
	opts := runtimeTestOpts(t, dir)
	writeLLMConfig(t, dir, twoZoneLLMConfig("127.0.0.1:0", "personal", upstreamSrv.URL))
	t.Setenv(osutil.GatewayTokenEnv, "")
	seedRuntimeState(t, opts,
		map[string]string{"hf": testProviderSecret, "pers": testProviderSecret},
		map[string]string{"work": "work-token", "personal": "personal-token"},
	)
	rt, err := buildServeRuntime(t.Context(), opts, "test", "")
	if err != nil {
		t.Fatalf("buildServeRuntime: %v", err)
	}
	ts := httptest.NewServer(rt.Handler)
	t.Cleanup(func() {
		ts.Close()
		if err := rt.Close(); err != nil {
			t.Errorf("close runtime: %v", err)
		}
	})

	noToken := jsonRequest(t, ts.URL+"/z/work/v1/messages", `{"model":"hf/Smart"}`, nil)
	assertHTTPStatus(t, noToken, http.StatusOK)
	assertHitCount(t, upstream, 1)

	workToken := jsonRequest(t, ts.URL+"/z/work/v1/messages", `{"model":"hf/Smart"}`,
		map[string]string{"Authorization": "Bearer work-token"})
	assertHTTPStatus(t, workToken, http.StatusOK)
	assertHitCount(t, upstream, 2)

	personalMismatch := jsonRequest(t, ts.URL+"/z/work/v1/messages", `{"model":"hf/Smart"}`,
		map[string]string{"Authorization": "Bearer personal-token"})
	assertHTTPStatus(t, personalMismatch, http.StatusForbidden)
	assertErrorBodyContains(t, personalMismatch, "permission_error", "zone token does not match path zone")
	assertHitCount(t, upstream, 2)

	bareWork := jsonRequest(t, ts.URL+"/v1/messages", `{"model":"hf/Smart"}`,
		map[string]string{"Authorization": "Bearer work-token"})
	assertHTTPStatus(t, bareWork, http.StatusOK)
	assertHitCount(t, upstream, 3)

	barePersonal := jsonRequest(t, ts.URL+"/v1/messages", `{"model":"pers/Smart"}`,
		map[string]string{"Authorization": "Bearer personal-token"})
	assertHTTPStatus(t, barePersonal, http.StatusOK)
	assertHitCount(t, upstream, 4)

	unknown := jsonRequest(t, ts.URL+"/z/work/v1/messages", `{"model":"hf/Smart"}`,
		map[string]string{"Authorization": "Bearer unknown-token"})
	assertHTTPStatus(t, unknown, http.StatusUnauthorized)
	assertErrorBodyContains(t, unknown, "authentication_error", "invalid authentication token")
	assertHitCount(t, upstream, 4)

	apiKey := jsonRequest(t, ts.URL+"/z/work/v1/messages", `{"model":"hf/Smart"}`,
		map[string]string{"x-api-key": "work-token"})
	assertHTTPStatus(t, apiKey, http.StatusOK)
	assertHitCount(t, upstream, 5)
}

func TestServeRuntimeNonLoopbackGatewayAndZoneTokens(t *testing.T) {
	upstream, upstreamSrv := newFakeUpstream(t)
	dir := t.TempDir()
	opts := runtimeTestOpts(t, dir)
	writeLLMConfig(t, dir, twoZoneLLMConfig("0.0.0.0:0", "work", upstreamSrv.URL))
	t.Setenv(osutil.GatewayTokenEnv, "gw-token")
	seedRuntimeState(t, opts,
		map[string]string{"hf": testProviderSecret, "pers": testProviderSecret},
		map[string]string{"work": "work-token", "personal": "personal-token"},
	)
	rt, err := buildServeRuntime(t.Context(), opts, "test", "")
	if err != nil {
		t.Fatalf("buildServeRuntime: %v", err)
	}
	ts := httptest.NewServer(rt.Handler)
	t.Cleanup(func() {
		ts.Close()
		if err := rt.Close(); err != nil {
			t.Errorf("close runtime: %v", err)
		}
	})

	noToken := jsonRequest(t, ts.URL+"/v1/messages", `{"model":"hf/Smart"}`, nil)
	assertHTTPStatus(t, noToken, http.StatusUnauthorized)
	assertErrorBodyContains(t, noToken, "authentication_error", "authentication required")
	healthNoToken := doRequest(t, http.MethodGet, ts.URL+"/healthz", "", nil)
	assertHTTPStatus(t, healthNoToken, http.StatusUnauthorized)
	assertErrorBodyContains(t, healthNoToken, "authentication_error")
	assertHitCount(t, upstream, 0)

	gwMessages := jsonRequest(t, ts.URL+"/v1/messages", `{"model":"hf/Smart"}`,
		map[string]string{"Authorization": "Bearer gw-token"})
	assertHTTPStatus(t, gwMessages, http.StatusOK)
	assertHitCount(t, upstream, 1)

	gwHealth := doRequest(t, http.MethodGet, ts.URL+"/healthz", "", map[string]string{"Authorization": "Bearer gw-token"})
	assertHTTPStatus(t, gwHealth, http.StatusOK)
	gwReady := doRequest(t, http.MethodGet, ts.URL+"/readyz", "", map[string]string{"Authorization": "Bearer gw-token"})
	assertHTTPStatus(t, gwReady, http.StatusOK)
	zoneHealth := doRequest(t, http.MethodGet, ts.URL+"/healthz", "", map[string]string{"Authorization": "Bearer work-token"})
	assertHTTPStatus(t, zoneHealth, http.StatusUnauthorized)
	assertErrorBodyContains(t, zoneHealth, "authentication_error")

	workZone := jsonRequest(t, ts.URL+"/z/work/v1/messages", `{"model":"hf/Smart"}`,
		map[string]string{"Authorization": "Bearer work-token"})
	assertHTTPStatus(t, workZone, http.StatusOK)
	assertHitCount(t, upstream, 2)

	personalMismatch := jsonRequest(t, ts.URL+"/z/work/v1/messages", `{"model":"hf/Smart"}`,
		map[string]string{"Authorization": "Bearer personal-token"})
	assertHTTPStatus(t, personalMismatch, http.StatusForbidden)
	assertErrorBodyContains(t, personalMismatch, "permission_error", "zone token does not match path zone")
	assertHitCount(t, upstream, 2)

	barePersonal := jsonRequest(t, ts.URL+"/v1/messages", `{"model":"pers/Smart"}`,
		map[string]string{"Authorization": "Bearer personal-token"})
	assertHTTPStatus(t, barePersonal, http.StatusOK)
	assertHitCount(t, upstream, 3)

	unknown := jsonRequest(t, ts.URL+"/z/work/v1/messages", `{"model":"hf/Smart"}`,
		map[string]string{"Authorization": "Bearer unknown-token"})
	assertHTTPStatus(t, unknown, http.StatusUnauthorized)
	assertErrorBodyContains(t, unknown, "authentication_error", "invalid authentication token")
	assertHitCount(t, upstream, 3)
}

func TestServeBuildRuntimeRejectsCorruptConfig(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeLLMConfig(t, dir, "zones: [\n")
	rt, err := buildServeRuntime(t.Context(), globalOptions{configDir: dir}, "test", "")
	if err == nil {
		_ = rt.Close()
		t.Fatal("buildServeRuntime with corrupt config succeeded")
	}
	if !strings.Contains(err.Error(), "llm.yaml") {
		t.Fatalf("error = %v, want llm.yaml error", err)
	}
	paths, err := PathsForDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	assertNoDatabase(t, paths.DB)
}

func TestServeBuildRuntimeRejectsInvalidKeyStore(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeLLMConfig(t, dir, minimalLLMConfig("127.0.0.1:0", "https://example.com"))
	rt, err := buildServeRuntime(t.Context(), globalOptions{configDir: dir, keystore: "bogus"}, "test", "")
	if err == nil {
		_ = rt.Close()
		t.Fatal("buildServeRuntime with invalid keystore succeeded")
	}
	if !strings.Contains(err.Error(), "keystore") {
		t.Fatalf("error = %v, want keystore error", err)
	}
	paths, err := PathsForDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	assertNoDatabase(t, paths.DB)
}

func TestServeConfigPathOverride(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	customPath := filepath.Join(t.TempDir(), "custom.yaml")
	writeTestFile(t, customPath, minimalLLMConfig("127.0.0.1:0", "https://example.com"), 0o600)
	rt, err := buildServeRuntime(t.Context(), globalOptions{configDir: dir}, "test", customPath)
	if err != nil {
		t.Fatalf("buildServeRuntime with config override: %v", err)
	}
	if rt.Addr != "127.0.0.1:0" {
		_ = rt.Close()
		t.Fatalf("Addr = %q, want 127.0.0.1:0", rt.Addr)
	}
	if err := rt.Close(); err != nil {
		t.Fatalf("close runtime: %v", err)
	}
	_, err = runCLI(t, dir, "", "serve", "--config-dir", dir, "--config", filepath.Join(dir, "missing.yaml"))
	if err == nil {
		t.Fatal("serve with missing --config override succeeded")
	}
	if !strings.Contains(err.Error(), "missing.yaml") {
		t.Fatalf("error = %v, want missing.yaml path", err)
	}
}

func TestHTTPClientSettings(t *testing.T) {
	t.Parallel()
	streaming := newStreamingHTTPClient()
	if streaming.Timeout != 0 {
		t.Fatalf("streaming Timeout = %v, want 0", streaming.Timeout)
	}
	assertRejectsRedirects(t, streaming)
	assertTransportSettings(t, streaming)

	unary := newUnaryHTTPClient()
	if unary.Timeout != 15*time.Second {
		t.Fatalf("unary Timeout = %v, want 15s", unary.Timeout)
	}
	assertRejectsRedirects(t, unary)
	assertTransportSettings(t, unary)
}

func TestMetadataClientSettings(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		client      *http.Client
		wantTimeout time.Duration
	}{
		{name: "metadata", client: newMetadataHTTPClient(), wantTimeout: 5 * time.Second},
		{name: "copilot streaming", client: newCopilotStreamingHTTPClient(), wantTimeout: 0},
		{name: "copilot unary", client: newCopilotUnaryHTTPClient(), wantTimeout: unaryTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.client.Timeout != tt.wantTimeout {
				t.Fatalf("Timeout = %v, want %v", tt.client.Timeout, tt.wantTimeout)
			}
			if tt.client.CheckRedirect == nil {
				t.Fatal("CheckRedirect = nil, want redirect rejection")
			}
			assertRejectsRedirects(t, tt.client)
			assertPublicTransportSettings(t, tt.client)
		})
	}
}

func assertPublicTransportSettings(t *testing.T, client *http.Client) {
	t.Helper()
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport type = %T, want *http.Transport", client.Transport)
	}
	if tr.DialContext == nil {
		t.Fatal("DialContext = nil, want SSRF-safe public dialer")
	}
	if tr.Proxy != nil {
		t.Fatal("Proxy != nil, want nil (environment proxies bypass destination validation)")
	}
	if !tr.DisableCompression {
		t.Fatal("DisableCompression = false, want true")
	}
	if !tr.ForceAttemptHTTP2 {
		t.Fatal("ForceAttemptHTTP2 = false, want true")
	}
	if tr.ResponseHeaderTimeout != 90*time.Second {
		t.Fatalf("ResponseHeaderTimeout = %v, want 90s", tr.ResponseHeaderTimeout)
	}
}

func assertRejectsRedirects(t *testing.T, client *http.Client) {
	t.Helper()
	if client.CheckRedirect == nil {
		t.Fatal("CheckRedirect = nil, want redirect rejection")
	}
	req := httptest.NewRequest(http.MethodGet, "http://example.com/redirect", http.NoBody)
	if err := client.CheckRedirect(req, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("CheckRedirect = %v, want http.ErrUseLastResponse", err)
	}
}

func assertTransportSettings(t *testing.T, client *http.Client) {
	t.Helper()
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport type = %T, want *http.Transport", client.Transport)
	}
	if tr.Proxy == nil {
		t.Fatal("Proxy = nil, want ProxyFromEnvironment")
	}
	if !tr.DisableCompression {
		t.Fatal("DisableCompression = false, want true")
	}
	if !tr.ForceAttemptHTTP2 {
		t.Fatal("ForceAttemptHTTP2 = false, want true")
	}
	if tr.ResponseHeaderTimeout != 90*time.Second {
		t.Fatalf("ResponseHeaderTimeout = %v, want 90s", tr.ResponseHeaderTimeout)
	}
	if tr.MaxIdleConns != 100 {
		t.Fatalf("MaxIdleConns = %d, want 100", tr.MaxIdleConns)
	}
	if tr.MaxIdleConnsPerHost != 16 {
		t.Fatalf("MaxIdleConnsPerHost = %d, want 16", tr.MaxIdleConnsPerHost)
	}
	if tr.IdleConnTimeout != 90*time.Second {
		t.Fatalf("IdleConnTimeout = %v, want 90s", tr.IdleConnTimeout)
	}
}

func TestRootCmdIncludesServe(t *testing.T) {
	t.Parallel()
	root := NewRootCmd("x")
	found := false
	for _, cmd := range root.Commands() {
		if cmd.Name() != "serve" {
			continue
		}
		found = true
		if cmd.Flags().Lookup("config") == nil {
			t.Fatal("serve command missing --config flag")
		}
		if cmd.PersistentFlags().Lookup("config") != nil {
			t.Fatal("--config must be a local flag, not persistent on serve")
		}
	}
	if !found {
		t.Fatal("root command missing serve subcommand")
	}
	if root.PersistentFlags().Lookup("config") != nil {
		t.Fatal("--config must not be a root persistent flag")
	}
}

func TestRunServeReturnsListenError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	opts := runtimeTestOpts(t, dir)
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = occupied.Close() }()
	writeLLMConfig(t, dir, minimalLLMConfig(occupied.Addr().String(), "https://example.com"))
	err = runServe(t.Context(), opts, "test", "")
	if err == nil {
		t.Fatal("runServe on occupied address succeeded")
	}
	if !strings.Contains(err.Error(), "listen") {
		t.Fatalf("error = %v, want listen error", err)
	}
}

func TestFailedListenDoesNotOverwriteControlToken(t *testing.T) {
	t.Setenv(osutil.GatewayTokenEnv, "")
	dir := t.TempDir()
	opts := runtimeTestOpts(t, dir)
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = occupied.Close() })
	writeLLMConfig(t, dir, minimalLLMConfig(occupied.Addr().String(), "https://example.com"))
	paths, err := PathsForDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	const oldToken = "ct_running_server_token"
	writeTestFile(t, controlTokenPath(paths), oldToken+"\n", 0o600)

	err = runServe(t.Context(), opts, "test", "")
	if err == nil {
		t.Fatal("runServe on occupied address succeeded")
	}
	if !strings.Contains(err.Error(), "listen") {
		t.Fatalf("error = %v, want listen error", err)
	}
	data, readErr := os.ReadFile(controlTokenPath(paths))
	if readErr != nil {
		t.Fatalf("read control token: %v", readErr)
	}
	if got := strings.TrimSpace(string(data)); got != oldToken {
		t.Fatalf("control token = %q, want preserved %q", got, oldToken)
	}
}

func TestServeShutdownWithActiveControlSSEClient(t *testing.T) {
	t.Setenv(osutil.GatewayTokenEnv, "")
	_, upstreamSrv := newFakeUpstream(t)
	dir := t.TempDir()
	opts := runtimeTestOpts(t, dir)
	writeLLMConfig(t, dir, minimalLLMConfig("127.0.0.1:0", upstreamSrv.URL))
	seedProviderSecret(t, opts, "hf", "api_key", testProviderSecret)

	rt, err := buildServeRuntime(t.Context(), opts, "test", "")
	if err != nil {
		t.Fatalf("buildServeRuntime: %v", err)
	}
	t.Cleanup(func() {
		if err := rt.Close(); err != nil {
			t.Errorf("close runtime: %v", err)
		}
	})
	commitRuntimeToken(t, rt)
	paths, err := PathsForDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	tokenData, err := os.ReadFile(controlTokenPath(paths))
	if err != nil {
		t.Fatalf("read control token: %v", err)
	}
	token := strings.TrimSpace(string(tokenData))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serveCtx, cancelServe := context.WithCancel(t.Context())
	defer cancelServe()
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- serveListener(serveCtx, ln, rt.Handler, rt.Shutdown)
	}()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
		"http://"+ln.Addr().String()+"/control/v1/events", http.NoBody)
	if err != nil {
		t.Fatalf("new SSE request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("open SSE stream: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d, want 200", resp.StatusCode)
	}

	lines := make(chan string, 8)
	scanDone := make(chan struct{})
	go func() {
		defer close(scanDone)
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
	}()

	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case line := <-lines:
		if line != ": connected" {
			t.Fatalf("first SSE line = %q, want : connected", line)
		}
	case <-timer.C:
		t.Fatal("timed out waiting for SSE connected frame")
	}

	cancelServe()
	select {
	case err := <-serveErr:
		if err != nil {
			t.Fatalf("serveListener error = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("serveListener did not shut down promptly with active SSE client")
	}
	select {
	case <-scanDone:
	case <-time.After(2 * time.Second):
		t.Fatal("SSE response did not close after shutdown")
	}
}

func TestServeListenerShutsDownOnCancel(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- serveListener(ctx, ln, http.NotFoundHandler(), nil) }()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("serveListener = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveListener did not shut down after context cancellation")
	}
}

func TestRunPruneLoopPrunesOnTickAndStops(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	ticks := make(chan time.Time)
	pruned := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- runPruneLoop(ctx, ticks, func(context.Context) error {
			pruned <- struct{}{}
			return nil
		})
	}()

	ticks <- time.Now()
	select {
	case <-pruned:
	case <-time.After(5 * time.Second):
		t.Fatal("prune was not called on tick")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runPruneLoop = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runPruneLoop did not stop after context cancellation")
	}
}

func TestServeRuntimeCloseStopsPruneLoopIdempotently(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeLLMConfig(t, dir, minimalLLMConfig("127.0.0.1:0", "https://example.com"))
	rt, err := buildServeRuntime(t.Context(), globalOptions{configDir: dir}, "test", "")
	if err != nil {
		t.Fatalf("buildServeRuntime: %v", err)
	}
	if err := rt.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := rt.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestServeListenerReturnsServeError(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	if err := serveListener(t.Context(), ln, http.NotFoundHandler(), nil); err == nil {
		t.Fatal("serveListener on closed listener = nil, want error")
	}
}

func TestServeRuntimeControlAPIE2E(t *testing.T) {
	t.Setenv(osutil.GatewayTokenEnv, "")
	_, upstreamSrv := newFakeUpstream(t)
	dir := t.TempDir()
	opts := runtimeTestOpts(t, dir)
	writeLLMConfig(t, dir, fmt.Sprintf(`server:
  addr: "127.0.0.1:0"
default_zone: work
zones:
  work: {}
providers:
  hf:
    dialect: anthropiccompat
    zone: work
    base_url: %s
    credential:
      secret: api_key
`, upstreamSrv.URL))
	seedProviderSecret(t, opts, "hf", "api_key", testProviderSecret)

	rt, err := buildServeRuntime(t.Context(), opts, "test", "")
	if err != nil {
		t.Fatalf("buildServeRuntime: %v", err)
	}
	paths, err := PathsForDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(controlTokenPath(paths)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("control token file exists before CommitToken: %v", err)
	}
	commitRuntimeToken(t, rt)
	ts := httptest.NewServer(rt.Handler)
	t.Cleanup(func() {
		ts.Close()
		if err := rt.Close(); err != nil {
			t.Errorf("close runtime: %v", err)
		}
	})

	info, err := os.Stat(controlTokenPath(paths))
	if err != nil {
		t.Fatalf("stat control token: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("control token mode = %o, want 600", info.Mode().Perm())
	}
	tokenData, err := os.ReadFile(controlTokenPath(paths))
	if err != nil {
		t.Fatalf("read control token: %v", err)
	}
	token := strings.TrimSpace(string(tokenData))
	if !strings.HasPrefix(token, "ct_") {
		t.Fatalf("control token = %q, want ct_ prefix", token)
	}

	statusNoAuth := doRequest(t, http.MethodGet, ts.URL+"/control/v1/status", "", nil)
	assertHTTPStatus(t, statusNoAuth, http.StatusUnauthorized)

	authHeaders := map[string]string{"Authorization": "Bearer " + token}
	status := doRequest(t, http.MethodGet, ts.URL+"/control/v1/status", "", authHeaders)
	assertHTTPStatus(t, status, http.StatusOK)
	var snapshot llmdomain.StatusSnapshot
	if err := json.Unmarshal([]byte(status.body), &snapshot); err != nil {
		t.Fatalf("decode status: %v (body=%s)", err, status.body)
	}
	if snapshot.LLM != "ok" {
		t.Fatalf("status llm = %q, want ok", snapshot.LLM)
	}

	health := doRequest(t, http.MethodGet, ts.URL+"/healthz", "", nil)
	assertHTTPStatus(t, health, http.StatusOK)

	toggleOff := jsonRequest(t, ts.URL+"/control/v1/providers/hf/toggle", `{"enabled":false}`, authHeaders)
	assertHTTPStatus(t, toggleOff, http.StatusOK)
	modelsOff := doRequest(t, http.MethodGet, ts.URL+"/v1/models", "", nil)
	assertHTTPStatus(t, modelsOff, http.StatusOK)
	if strings.Contains(modelsOff.body, "hf/") {
		t.Fatalf("models body %q includes disabled provider", modelsOff.body)
	}
	if !strings.Contains(modelsOff.body, `"data":[]`) {
		t.Fatalf("models body = %q, want empty data", modelsOff.body)
	}

	toggleOn := jsonRequest(t, ts.URL+"/control/v1/providers/hf/toggle", `{"enabled":true}`, authHeaders)
	assertHTTPStatus(t, toggleOn, http.StatusOK)
	modelsOn := doRequest(t, http.MethodGet, ts.URL+"/v1/models", "", nil)
	assertHTTPStatus(t, modelsOn, http.StatusOK)
	for _, want := range []string{"hf/Fast", "hf/Smart"} {
		if !strings.Contains(modelsOn.body, want) {
			t.Fatalf("models body %q missing %q", modelsOn.body, want)
		}
	}

	client, err := llmclient.New(llmclient.Config{BaseURL: ts.URL, Token: token})
	if err != nil {
		t.Fatalf("llmclient.New: %v", err)
	}
	eventCtx, cancelEvents := context.WithCancel(t.Context())
	defer cancelEvents()
	events, err := client.SubscribeEvents(eventCtx)
	if err != nil {
		t.Fatalf("SubscribeEvents: %v", err)
	}

	const promptMarker = "secret-prompt-marker"
	messages := doRequest(t, http.MethodPost, ts.URL+"/v1/messages",
		fmt.Sprintf(`{"model":"hf/Smart","stream":true,"messages":[{"role":"user","content":%q}]}`, promptMarker),
		map[string]string{"Content-Type": "application/json"})
	assertHTTPStatus(t, messages, http.StatusOK)
	if !strings.Contains(messages.body, "message_start") {
		t.Fatalf("messages body missing message_start: %q", messages.body)
	}

	var event llmdomain.RequestEvent
	select {
	case ev, ok := <-events:
		if !ok {
			t.Fatal("event stream closed before event arrived")
		}
		event = ev
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for control event")
	}
	if event.Provider != "hf" || event.Model != "Smart" || event.Zone != "work" || event.StatusCode != http.StatusOK {
		t.Fatalf("event = %+v, want hf/Smart work 200", event)
	}
	eventJSON, err := json.Marshal(event)
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}
	if strings.Contains(string(eventJSON), promptMarker) {
		t.Fatalf("event leaked prompt content: %s", eventJSON)
	}

	evilReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://127.0.0.1/control/v1/status", nil)
	evilReq.Host = "evil.com"
	evilReq.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	rt.Handler.ServeHTTP(rec, evilReq)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("evil host status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}
}

func TestServeRuntimeNonLoopbackControlUsesGatewayToken(t *testing.T) {
	dir := t.TempDir()
	opts := runtimeTestOpts(t, dir)
	writeLLMConfig(t, dir, minimalLLMConfig("0.0.0.0:0", "https://example.com"))
	t.Setenv(osutil.GatewayTokenEnv, "gw-token")

	rt, err := buildServeRuntime(t.Context(), opts, "test", "")
	if err != nil {
		t.Fatalf("buildServeRuntime: %v", err)
	}
	if rt.CommitToken != nil {
		t.Fatal("CommitToken != nil on non-loopback runtime, want nil")
	}
	ts := httptest.NewServer(rt.Handler)
	t.Cleanup(func() {
		ts.Close()
		if err := rt.Close(); err != nil {
			t.Errorf("close runtime: %v", err)
		}
	})

	paths, err := PathsForDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(controlTokenPath(paths)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("control token file created on non-loopback: %v", err)
	}

	noAuth := doRequest(t, http.MethodGet, ts.URL+"/control/v1/status", "", nil)
	assertHTTPStatus(t, noAuth, http.StatusUnauthorized)
	wrongAuth := doRequest(t, http.MethodGet, ts.URL+"/control/v1/status", "", map[string]string{"Authorization": "Bearer wrong"})
	assertHTTPStatus(t, wrongAuth, http.StatusUnauthorized)
	authHeaders := map[string]string{"Authorization": "Bearer gw-token"}
	status := doRequest(t, http.MethodGet, ts.URL+"/control/v1/status", "", authHeaders)
	assertHTTPStatus(t, status, http.StatusOK)
	var snapshot llmdomain.StatusSnapshot
	if err := json.Unmarshal([]byte(status.body), &snapshot); err != nil {
		t.Fatalf("decode status: %v (body=%s)", err, status.body)
	}
	if snapshot.LLM != "ok" {
		t.Fatalf("status llm = %q, want ok", snapshot.LLM)
	}

	healthNoAuth := doRequest(t, http.MethodGet, ts.URL+"/healthz", "", nil)
	assertHTTPStatus(t, healthNoAuth, http.StatusUnauthorized)
	health := doRequest(t, http.MethodGet, ts.URL+"/healthz", "", authHeaders)
	assertHTTPStatus(t, health, http.StatusOK)
}

func TestServeDrainsActiveLLMStreamOnShutdown(t *testing.T) {
	t.Setenv(osutil.GatewayTokenEnv, "")
	t.Setenv(drainGraceEnv, "")
	const (
		prefixSSE = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":10}}}\n\n" +
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n"
		restartFrame = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"server restarting\"}}\n\n"
	)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, prefixSSE)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() {
		unblock()
		upstream.Close()
	})

	dir := t.TempDir()
	opts := runtimeTestOpts(t, dir)
	writeLLMConfig(t, dir, minimalLLMConfig("127.0.0.1:0", upstream.URL))
	seedProviderSecret(t, opts, "hf", "api_key", testProviderSecret)

	rt, err := BuildServeRuntime(t.Context(), ServeOptions{
		ConfigDir:  dir,
		Keystore:   "key-file",
		KeyFile:    opts.keyFile,
		Version:    "test",
		DrainGrace: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("BuildServeRuntime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	serveCtx, cancelServe := context.WithCancel(t.Context())
	t.Cleanup(cancelServe)
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- serveListenerWithDrain(serveCtx, ln, rt.Handler, rt.Shutdown, rt.Drain)
	}()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		"http://"+ln.Addr().String()+"/z/work/v1/messages",
		strings.NewReader(`{"model":"hf/Smart","stream":true,"messages":[{"role":"user","content":"hello"}]}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("stream status = %d, want 200 (body=%s)", resp.StatusCode, body)
	}

	lineCh := make(chan string, 32)
	readErrCh := make(chan error, 1)
	go func() {
		defer close(lineCh)
		reader := bufio.NewReader(resp.Body)
		for {
			line, readErr := reader.ReadString('\n')
			if line != "" {
				lineCh <- line
			}
			if readErr != nil {
				if !errors.Is(readErr, io.EOF) {
					readErrCh <- readErr
				}
				return
			}
		}
	}()

	var body strings.Builder
	canceled := false
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
reading:
	for {
		select {
		case line, ok := <-lineCh:
			if !ok {
				break reading
			}
			body.WriteString(line)
			if !canceled && strings.Contains(body.String(), `"text_delta"`) {
				cancelServe()
				canceled = true
			}
		case <-deadline.C:
			t.Fatal("timed out waiting for drained SSE stream to finish")
		}
	}
	if !canceled {
		t.Fatal("stream never committed a content delta before close")
	}
	select {
	case readErr := <-readErrCh:
		t.Fatalf("read SSE body: %v", readErr)
	default:
	}
	if !strings.Contains(body.String(), restartFrame) {
		t.Errorf("drained body missing restart frame: %q", body.String())
	}
	if strings.Count(body.String(), restartFrame) != 1 {
		t.Errorf("restart frame count = %d, want 1 (body=%q)", strings.Count(body.String(), restartFrame), body.String())
	}
	select {
	case err := <-serveErr:
		if err != nil {
			t.Fatalf("serveListenerWithDrain: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("serve did not return after cancellation")
	}
	entries, err := rt.Read.RecentRequests(t.Context(), 10)
	if err != nil {
		t.Fatalf("RecentRequests: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("request log not flushed after drain")
	}
	if entries[0].FailureClass != llmdomain.FailureStreamTruncated {
		t.Errorf("log failure_class = %q, want %q", entries[0].FailureClass, llmdomain.FailureStreamTruncated)
	}
}
