package e2e_test

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	_ "github.com/mfenderov/veronica/internal/llmstore"
)

const (
	llmV1BuildTags = "no_llm_v2"
	llmTestSecret  = "hf-secret"
	llmTestModel   = "hf/test"
	llmHeldModel   = "hf/hold"
)

const holdSSEPrefix = `event: message_start
data: {"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","content":[],"model":"hold"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}

`

const completeSSEBody = `event: message_start
data: {"type":"message_start","message":{"id":"m2","type":"message","role":"assistant","content":[],"model":"test","usage":{"input_tokens":10}}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}

event: message_delta
data: {"type":"message_delta","usage":{"output_tokens":3}}

event: message_stop
data: {"type":"message_stop"}

`

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type readinessResponse struct {
	Version string `json:"version"`
	LLM     string `json:"llm"`
}

type anthropicErrorResponse struct {
	Type  string `json:"type"`
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

type controlErrorResponse struct {
	Error string `json:"error"`
}

type requestLogEntry struct {
	RequestID  string `json:"request_id"`
	Model      string `json:"model"`
	StatusCode int    `json:"status_code"`
}

type llmStatusToolResponse struct {
	LLM string `json:"llm"`
}

type providerSummary struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
}

type streamReadResult struct {
	body string
	err  error
}

func waitForCondition(t *testing.T, timeout, interval time.Duration, description string, condition func() bool) {
	t.Helper()
	if condition() {
		return
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-timer.C:
			t.Fatalf("timed out after %s waiting for %s", timeout, description)
		case <-ticker.C:
			if condition() {
				return
			}
		}
	}
}

func waitForClosed(t *testing.T, ch <-chan struct{}, timeout time.Duration, description string) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
		t.Fatalf("timed out after %s waiting for %s", timeout, description)
	}
}

func writeLLMKeyFile(t *testing.T, dir string) string {
	t.Helper()
	keyPath := filepath.Join(dir, "key.bin")
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	if err := os.WriteFile(keyPath, key, 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}
	return keyPath
}

func writeLLMConfig(t *testing.T, dir, baseURL string) {
	t.Helper()
	content := fmt.Sprintf(`server:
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
`, baseURL)
	if err := os.WriteFile(filepath.Join(dir, "llm.yaml"), []byte(content), 0o600); err != nil {
		t.Fatalf("write llm.yaml: %v", err)
	}
}

func runSecretSet(t *testing.T, binPath, dir, keyPath, provider, keyName, secret string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binPath,
		"llm", "secret", "set", provider, keyName,
		"--config-dir", dir,
		"--keystore", "key-file",
		"--key-file", keyPath,
	)
	cmd.Stdin = strings.NewReader(secret + "\n")
	output, err := cmd.CombinedOutput()
	if strings.Contains(string(output), secret) {
		t.Fatal("secret value appeared in secret set output")
	}
	if err != nil {
		t.Fatalf("seed secret failed: %v, output: %s", err, output)
	}
	if !strings.Contains(string(output), "stored secret ") {
		t.Fatalf("secret set output = %q, want stored secret confirmation", output)
	}
}

func openSQLiteReadOnly(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatalf("open sqlite read-only %s: %v", path, err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func sqliteMaxSchemaVersion(t *testing.T, db *sql.DB) int {
	t.Helper()
	var version int
	if err := db.QueryRowContext(t.Context(), "SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&version); err != nil {
		t.Fatalf("query max schema version: %v", err)
	}
	return version
}

func sqliteSecretsCount(t *testing.T, db *sql.DB) int {
	t.Helper()
	var count int
	if err := db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM secrets").Scan(&count); err != nil {
		t.Fatalf("query secrets count: %v", err)
	}
	return count
}

func sqliteIntegrityOK(t *testing.T, db *sql.DB) bool {
	t.Helper()
	var result string
	if err := db.QueryRowContext(t.Context(), "PRAGMA integrity_check").Scan(&result); err != nil {
		t.Fatalf("query integrity_check: %v", err)
	}
	return result == "ok"
}

func assertFileMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if info.Mode().Perm() != want {
		t.Fatalf("%s mode = %o, want %o", path, info.Mode().Perm(), want)
	}
}

func assertLLMStateAbsent(t *testing.T, dir string) {
	t.Helper()
	for _, name := range []string{"llm.db", "llm.db-wal", "llm.db-shm", "llm.db.worker.lock", "control.token"} {
		path := filepath.Join(dir, name)
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s to be absent, stat err: %v", path, err)
		}
	}
}

func newE2EHTTPClient(t *testing.T) *http.Client {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	t.Cleanup(client.CloseIdleConnections)
	return client
}

func doHTTPRequest(t *testing.T, client *http.Client, method, url, body string, headers map[string]string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var payload io.Reader
	if body != "" {
		payload = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, payload)
	if err != nil {
		t.Fatalf("build %s %s request: %v", method, url, err)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s %s response: %v", method, url, err)
	}
	return resp.StatusCode, string(responseBody)
}

func getWithHostStatus(t *testing.T, client *http.Client, url, host string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		t.Fatalf("build request with Host %q: %v", host, err)
	}
	req.Host = host
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s with Host %q: %v", url, host, err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func postMCPInitialize(t *testing.T, client *http.Client, baseURL string) {
	t.Helper()
	status, body := doHTTPRequest(t, client, http.MethodPost, baseURL+"/mcp", initializePayload, map[string]string{
		"Content-Type": "application/json",
		"Accept":       "application/json, text/event-stream",
	})
	if status != http.StatusOK {
		t.Fatalf("POST /mcp initialize status = %d, want 200 (body %q)", status, body)
	}
	if !strings.Contains(body, `"result"`) {
		t.Fatalf("POST /mcp initialize body = %q, want JSON-RPC result", body)
	}
}

func decodeJSONResponse[T any](t *testing.T, body string) T {
	t.Helper()
	var value T
	if err := json.Unmarshal([]byte(body), &value); err != nil {
		t.Fatalf("decode JSON response %q: %v", body, err)
	}
	return value
}

func connectMCPClient(t *testing.T, baseURL string) (*mcpclient.Client, func()) {
	t.Helper()
	cli, err := mcpclient.NewSSEMCPClient(baseURL + "/sse")
	if err != nil {
		t.Fatalf("create SSE MCP client: %v", err)
	}
	streamCtx, cancelStream := context.WithCancel(t.Context())
	if err := cli.Start(streamCtx); err != nil {
		cancelStream()
		_ = cli.Close()
		t.Fatalf("start SSE MCP client: %v", err)
	}
	initCtx, cancelInit := context.WithTimeout(t.Context(), 10*time.Second)
	_, initErr := cli.Initialize(initCtx, mcp.InitializeRequest{
		Params: mcp.InitializeParams{
			ClientInfo: mcp.Implementation{Name: "unified-e2e", Version: "1.0.0"},
		},
	})
	cancelInit()
	if initErr != nil {
		cancelStream()
		_ = cli.Close()
		t.Fatalf("initialize SSE MCP client: %v", initErr)
	}
	var once sync.Once
	closeClient := func() {
		once.Do(func() {
			cancelStream()
			_ = cli.Close()
		})
	}
	t.Cleanup(closeClient)
	return cli, closeClient
}

func listMCPToolNames(t *testing.T, cli *mcpclient.Client) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	res, err := cli.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	names := make([]string, 0, len(res.Tools))
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	return names
}

func callMCPTool(t *testing.T, cli *mcpclient.Client, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	res, err := cli.CallTool(ctx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: name, Arguments: args},
	})
	if err != nil {
		t.Fatalf("CallTool %s failed: %v", name, err)
	}
	return res
}

func newSSEUpstream(t *testing.T) (*httptest.Server, <-chan struct{}) {
	t.Helper()
	committed := make(chan struct{})
	var commitOnce sync.Once
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+llmTestSecret {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var payload struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		if payload.Model == "hold" {
			_, _ = io.WriteString(w, holdSSEPrefix)
			if flusher != nil {
				flusher.Flush()
			}
			commitOnce.Do(func() { close(committed) })
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		_, _ = io.WriteString(w, completeSSEBody)
		if flusher != nil {
			flusher.Flush()
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	return server, committed
}

func postStreamingMessages(t *testing.T, client *http.Client, baseURL, model, requestID string) (int, string) {
	t.Helper()
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}],"stream":true}`, model)
	headers := map[string]string{"Content-Type": "application/json"}
	if requestID != "" {
		headers["X-Request-Id"] = requestID
	}
	return doHTTPRequest(t, client, http.MethodPost, baseURL+"/z/work/v1/messages", body, headers)
}

func hasRequestLog(entries []requestLogEntry, wantRequestID string) bool {
	for _, entry := range entries {
		if entry.RequestID == wantRequestID && entry.StatusCode == http.StatusOK && entry.Model == "test" {
			return true
		}
	}
	return false
}

func TestUnifiedMCPOnlyUpgradeNeverTouchesLLMState(t *testing.T) {
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "veronica")
	buildVersionedBinaryWithTags(t, "v1", binPath, llmV1BuildTags)
	v2Path := filepath.Join(binDir, "veronica.v2")
	buildVersionedBinary(t, "v2", v2Path)
	t.Setenv("HOME", t.TempDir())

	cfgDir := t.TempDir()
	cfgPath, addr := writeSupervisorConfig(t, cfgDir)
	pidPath := filepath.Join(cfgDir, "veronica.pid")
	missingKey := filepath.Join(cfgDir, "missing.key")
	stderr := &syncBuffer{}

	proc := startSupervisorWithOptions(t, binPath, cfgPath,
		[]string{"--keystore", "bogus", "--key-file", missingKey}, nil, stderr)
	proc.waitForLine("worker starting (version v1)", 15*time.Second)
	readyLine := proc.waitForLine("worker ready (pid ", 15*time.Second)
	oldWorkerPID, ok := parsePidAfter(readyLine, "worker ready (pid ")
	if !ok {
		t.Fatalf("could not parse initial worker pid from %q", readyLine)
	}
	if strings.Contains(stderr.String(), "LLM startup failed") {
		t.Fatalf("MCP-only worker logged LLM startup failure: %s", stderr.String())
	}

	client := newE2EHTTPClient(t)
	baseURL := "http://" + addr
	postMCPInitialize(t, client, baseURL)

	if err := os.Rename(v2Path, binPath); err != nil {
		t.Fatalf("install v2 binary at invocation path: %v", err)
	}
	runUpgradeCLI(t, binPath, cfgPath)
	proc.waitForLine("worker starting (version v2)", 30*time.Second)
	completeLine := proc.waitForLine("upgrade complete (worker pid ", 30*time.Second)
	newWorkerPID, ok := parsePidAfter(completeLine, "upgrade complete (worker pid ")
	if !ok {
		t.Fatalf("could not parse new worker pid from %q", completeLine)
	}
	if newWorkerPID == oldWorkerPID {
		t.Fatalf("worker pid did not change across upgrade: %d", newWorkerPID)
	}
	assertProcessGone(t, oldWorkerPID)
	if strings.Contains(stderr.String(), "LLM startup failed") {
		t.Fatalf("MCP-only upgrade logged LLM startup failure: %s", stderr.String())
	}

	postMCPInitialize(t, client, baseURL)
	assertLLMStateAbsent(t, cfgDir)

	if err := proc.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal supervisor SIGTERM: %v", err)
	}
	if err := proc.waitExit(15 * time.Second); err != nil {
		t.Fatalf("supervisor exited with error: %v", err)
	}
	assertPidfileRemoved(t, pidPath)
	assertProcessGone(t, newWorkerPID)
	assertLLMStateAbsent(t, cfgDir)
}

func TestUnifiedDegradedLLMIsolation(t *testing.T) {
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "veronica")
	buildVersionedBinary(t, "v2", binPath)
	t.Setenv("HOME", t.TempDir())

	cfgDir := t.TempDir()
	cfgPath, addr := writeSupervisorConfig(t, cfgDir)
	keyPath := writeLLMKeyFile(t, cfgDir)
	if err := os.WriteFile(filepath.Join(cfgDir, "llm.yaml"), []byte("zones: [unterminated"), 0o600); err != nil {
		t.Fatalf("write corrupt llm.yaml: %v", err)
	}
	pidPath := filepath.Join(cfgDir, "veronica.pid")
	stderr := &syncBuffer{}

	proc := startSupervisorWithOptions(t, binPath, cfgPath,
		[]string{"--keystore", "key-file", "--key-file", keyPath}, nil, stderr)
	proc.waitForLine("worker starting (version v2)", 15*time.Second)
	readyLine := proc.waitForLine("worker ready (pid ", 15*time.Second)
	workerPID, ok := parsePidAfter(readyLine, "worker ready (pid ")
	if !ok {
		t.Fatalf("could not parse worker pid from %q", readyLine)
	}

	client := newE2EHTTPClient(t)
	baseURL := "http://" + addr
	postMCPInitialize(t, client, baseURL)

	status, body := doHTTPRequest(t, client, http.MethodGet, baseURL+"/readyz", "", nil)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("GET /readyz status = %d, want 503 (body %q)", status, body)
	}
	ready := decodeJSONResponse[readinessResponse](t, body)
	if ready.LLM != "degraded" {
		t.Fatalf("GET /readyz llm = %q, want degraded (body %q)", ready.LLM, body)
	}

	status, body = doHTTPRequest(t, client, http.MethodGet, baseURL+"/healthz", "", nil)
	if status != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want 200 (body %q)", status, body)
	}

	status, body = doHTTPRequest(t, client, http.MethodPost, baseURL+"/v1/messages", `{"model":"hf/test"}`, map[string]string{
		"Content-Type": "application/json",
	})
	if status != http.StatusServiceUnavailable {
		t.Fatalf("POST /v1/messages status = %d, want 503 (body %q)", status, body)
	}
	llmErr := decodeJSONResponse[anthropicErrorResponse](t, body)
	if llmErr.Type != "error" || llmErr.Error.Type != "api_error" || llmErr.Error.Message == "" {
		t.Fatalf("POST /v1/messages body = %q, want Anthropic api_error", body)
	}

	status, body = doHTTPRequest(t, client, http.MethodGet, baseURL+"/control/v1/status", "", nil)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("GET /control/v1/status status = %d, want 503 (body %q)", status, body)
	}
	controlErr := decodeJSONResponse[controlErrorResponse](t, body)
	if controlErr.Error == "" {
		t.Fatalf("GET /control/v1/status body = %q, want error message", body)
	}

	cli, closeClient := connectMCPClient(t, baseURL)
	names := listMCPToolNames(t, cli)
	for _, name := range names {
		if strings.HasPrefix(name, "veronica_llm_") {
			t.Fatalf("degraded MCP tools/list includes %q, want no veronica_llm_* tools", name)
		}
	}
	closeClient()

	waitForCondition(t, 5*time.Second, 20*time.Millisecond, "LLM startup failure on stderr", func() bool {
		return strings.Contains(stderr.String(), "LLM startup failed")
	})
	if got := proc.workerReadyCount(); got != 1 {
		t.Fatalf("worker ready count = %d, want 1 (degraded worker must not restart-loop)", got)
	}

	if err := proc.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal supervisor SIGTERM: %v", err)
	}
	if err := proc.waitExit(10 * time.Second); err != nil {
		t.Fatalf("supervisor exited with error: %v", err)
	}
	assertPidfileRemoved(t, pidPath)
	assertProcessGone(t, workerPID)
}

func TestUnifiedLLMUpgradeDrainsSSEAndMigratesSQLite(t *testing.T) {
	binDir := t.TempDir()
	binPath := filepath.Join(binDir, "veronica")
	buildVersionedBinaryWithTags(t, "v1", binPath, llmV1BuildTags)
	v2Path := filepath.Join(binDir, "veronica.v2")
	buildVersionedBinary(t, "v2", v2Path)
	t.Setenv("HOME", t.TempDir())

	cfgDir := t.TempDir()
	cfgPath, addr := writeSupervisorConfig(t, cfgDir)
	pidPath := filepath.Join(cfgDir, "veronica.pid")
	keyPath := writeLLMKeyFile(t, cfgDir)
	upstream, committed := newSSEUpstream(t)
	writeLLMConfig(t, cfgDir, upstream.URL)

	runSecretSet(t, binPath, cfgDir, keyPath, "hf", "api_key", llmTestSecret)
	dbPath := filepath.Join(cfgDir, "llm.db")
	backupPath := filepath.Join(cfgDir, "llm.db.pre-v2.bak")
	preUpgradeDB := openSQLiteReadOnly(t, dbPath)
	if got := sqliteMaxSchemaVersion(t, preUpgradeDB); got != 1 {
		t.Fatalf("seeded database schema version = %d, want 1", got)
	}
	if got := sqliteSecretsCount(t, preUpgradeDB); got < 1 {
		t.Fatalf("seeded database secrets rows = %d, want >= 1", got)
	}
	if err := preUpgradeDB.Close(); err != nil {
		t.Fatalf("close pre-upgrade db: %v", err)
	}
	if _, err := os.Stat(backupPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no pre-v2 backup before upgrade, stat err: %v", err)
	}

	proc := startSupervisorWithOptions(t, binPath, cfgPath,
		[]string{"--keystore", "key-file", "--key-file", keyPath},
		[]string{"VERONICA_LLM_DRAIN_GRACE=500ms"},
		nil)
	proc.waitForLine("worker starting (version v1)", 15*time.Second)
	v1ReadyLine := proc.waitForLine("worker ready (pid ", 15*time.Second)
	v1WorkerPID, ok := parsePidAfter(v1ReadyLine, "worker ready (pid ")
	if !ok {
		t.Fatalf("could not parse v1 worker pid from %q", v1ReadyLine)
	}

	client := newE2EHTTPClient(t)
	baseURL := "http://" + addr
	postMCPInitialize(t, client, baseURL)

	status, streamBody := postStreamingMessages(t, client, baseURL, llmTestModel, "")
	if status != http.StatusOK || !strings.Contains(streamBody, "message_stop") {
		t.Fatalf("pre-upgrade streaming request: status=%d body=%q, want 200 with message_stop", status, streamBody)
	}

	heldBody := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}],"stream":true}`, llmHeldModel)
	heldCtx, cancelHeld := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancelHeld()
	heldReq, err := http.NewRequestWithContext(heldCtx, http.MethodPost, baseURL+"/z/work/v1/messages", strings.NewReader(heldBody))
	if err != nil {
		t.Fatalf("build held streaming request: %v", err)
	}
	heldReq.Header.Set("Content-Type", "application/json")
	heldResp, err := client.Do(heldReq)
	if err != nil {
		t.Fatalf("held streaming request: %v", err)
	}
	defer func() { _ = heldResp.Body.Close() }()
	if heldResp.StatusCode != http.StatusOK {
		t.Fatalf("held streaming request status = %d, want 200", heldResp.StatusCode)
	}
	waitForClosed(t, committed, 10*time.Second, "upstream committed held stream")
	heldReader := bufio.NewReader(heldResp.Body)
	for {
		line, readErr := heldReader.ReadString('\n')
		if readErr != nil {
			t.Fatalf("read held stream delta: %v (partial %q)", readErr, line)
		}
		if strings.Contains(line, "hello") {
			break
		}
	}
	restCh := make(chan streamReadResult, 1)
	go func() {
		data, readErr := io.ReadAll(heldReader)
		restCh <- streamReadResult{body: string(data), err: readErr}
	}()

	if err := os.Rename(v2Path, binPath); err != nil {
		t.Fatalf("install v2 binary at invocation path: %v", err)
	}
	runUpgradeCLI(t, binPath, cfgPath)
	proc.waitForLine("worker starting (version v2)", 30*time.Second)
	completeLine := proc.waitForLine("upgrade complete (worker pid ", 30*time.Second)
	v2WorkerPID, ok := parsePidAfter(completeLine, "upgrade complete (worker pid ")
	if !ok {
		t.Fatalf("could not parse v2 worker pid from %q", completeLine)
	}
	if v2WorkerPID == v1WorkerPID {
		t.Fatalf("worker pid did not change across upgrade: %d", v2WorkerPID)
	}
	assertProcessGone(t, v1WorkerPID)

	var rest streamReadResult
	restTimer := time.NewTimer(10 * time.Second)
	select {
	case rest = <-restCh:
	case <-restTimer.C:
		restTimer.Stop()
		t.Fatal("timed out waiting for held stream completion after upgrade")
	}
	restTimer.Stop()
	if rest.err != nil {
		t.Fatalf("read held stream remainder: %v (body %q)", rest.err, rest.body)
	}
	for _, want := range []string{"event: error", `"type":"overloaded_error"`, "server restarting"} {
		if !strings.Contains(rest.body, want) {
			t.Fatalf("held stream remainder = %q, want %q", rest.body, want)
		}
	}

	backupInfo, err := os.Stat(backupPath)
	if err != nil {
		t.Fatalf("stat pre-v2 backup: %v", err)
	}
	if backupInfo.Size() == 0 {
		t.Fatal("pre-v2 backup is empty")
	}
	assertFileMode(t, backupPath, 0o600)
	backupDB := openSQLiteReadOnly(t, backupPath)
	if got := sqliteMaxSchemaVersion(t, backupDB); got != 1 {
		t.Fatalf("pre-v2 backup schema version = %d, want 1", got)
	}
	if got := sqliteSecretsCount(t, backupDB); got < 1 {
		t.Fatalf("pre-v2 backup secrets rows = %d, want >= 1", got)
	}
	if !sqliteIntegrityOK(t, backupDB) {
		t.Fatal("pre-v2 backup integrity_check failed")
	}
	if err := backupDB.Close(); err != nil {
		t.Fatalf("close pre-v2 backup db: %v", err)
	}

	postMCPInitialize(t, client, baseURL)
	status, streamBody = postStreamingMessages(t, client, baseURL, llmTestModel, "e2e-post-upgrade")
	if status != http.StatusOK || !strings.Contains(streamBody, "message_stop") {
		t.Fatalf("post-upgrade streaming request: status=%d body=%q, want 200 with message_stop", status, streamBody)
	}

	status, body := doHTTPRequest(t, client, http.MethodGet, baseURL+"/readyz", "", nil)
	if status != http.StatusOK {
		t.Fatalf("GET /readyz status = %d, want 200 (body %q)", status, body)
	}
	ready := decodeJSONResponse[readinessResponse](t, body)
	if ready.LLM != "ok" {
		t.Fatalf("GET /readyz llm = %q, want ok (body %q)", ready.LLM, body)
	}
	if ready.Version != "v2" {
		t.Fatalf("GET /readyz version = %q, want v2", ready.Version)
	}
	if evilStatus := getWithHostStatus(t, client, baseURL+"/readyz", "evil.com"); evilStatus != http.StatusForbidden {
		t.Fatalf("GET /readyz with non-loopback Host status = %d, want 403", evilStatus)
	}

	tokenPath := filepath.Join(cfgDir, "control.token")
	assertFileMode(t, tokenPath, 0o600)
	tokenBytes, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatalf("read control token: %v", err)
	}
	token := strings.TrimSpace(string(tokenBytes))
	if token == "" {
		t.Fatal("control token file is empty")
	}
	authHeaders := map[string]string{"Authorization": "Bearer " + token}
	status, body = doHTTPRequest(t, client, http.MethodGet, baseURL+"/control/v1/status", "", authHeaders)
	if status != http.StatusOK {
		t.Fatalf("GET /control/v1/status status = %d, want 200 (body %q)", status, body)
	}
	controlStatus := decodeJSONResponse[llmStatusToolResponse](t, body)
	if controlStatus.LLM != "ok" {
		t.Fatalf("GET /control/v1/status llm = %q, want ok", controlStatus.LLM)
	}
	var requestEntries []requestLogEntry
	waitForCondition(t, 5*time.Second, 25*time.Millisecond, "post-upgrade request log", func() bool {
		reqStatus, reqBody := doHTTPRequest(t, client, http.MethodGet, baseURL+"/control/v1/requests?limit=10", "", authHeaders)
		if reqStatus != http.StatusOK {
			t.Fatalf("GET /control/v1/requests status = %d, want 200 (body %q)", reqStatus, reqBody)
		}
		requestEntries = decodeJSONResponse[[]requestLogEntry](t, reqBody)
		if len(requestEntries) == 0 {
			return false
		}
		return hasRequestLog(requestEntries, "e2e-post-upgrade")
	})

	cli, closeMCP := connectMCPClient(t, baseURL)
	names := listMCPToolNames(t, cli)
	for _, want := range []string{"veronica_llm_status", "veronica_llm_list_providers", "veronica_llm_update_provider_metadata"} {
		if !slices.Contains(names, want) {
			t.Fatalf("upgraded MCP tools/list missing %q, got %v", want, names)
		}
	}

	statusRes := callMCPTool(t, cli, "veronica_llm_status", map[string]any{})
	if statusRes.IsError {
		t.Fatalf("veronica_llm_status returned error: %q", e2eResultText(t, statusRes))
	}
	llmStatus := decodeJSONResponse[llmStatusToolResponse](t, e2eResultText(t, statusRes))
	if llmStatus.LLM != "ok" {
		t.Fatalf("veronica_llm_status llm = %q, want ok", llmStatus.LLM)
	}

	invalidRes := callMCPTool(t, cli, "veronica_llm_update_provider_metadata", map[string]any{
		"provider": "hf",
		"command":  "evil",
		"secret":   "leak-marker",
	})
	if !invalidRes.IsError {
		t.Fatal("invalid metadata update with secret/command arguments succeeded")
	}
	invalidText := e2eResultText(t, invalidRes)
	for i, leaked := range []string{"leak-marker", "evil"} {
		if strings.Contains(invalidText, leaked) {
			t.Fatalf("invalid metadata error echoed disallowed argument value %d", i)
		}
	}

	validRes := callMCPTool(t, cli, "veronica_llm_update_provider_metadata", map[string]any{
		"provider":     "hf",
		"display_name": "HF Router",
	})
	if validRes.IsError {
		t.Fatalf("valid metadata update returned error: %q", e2eResultText(t, validRes))
	}
	providersRes := callMCPTool(t, cli, "veronica_llm_list_providers", map[string]any{})
	if providersRes.IsError {
		t.Fatalf("veronica_llm_list_providers returned error: %q", e2eResultText(t, providersRes))
	}
	providersText := e2eResultText(t, providersRes)
	providers := decodeJSONResponse[[]providerSummary](t, providersText)
	foundProvider := false
	for _, provider := range providers {
		if provider.ID != "hf" {
			continue
		}
		foundProvider = true
		if provider.DisplayName != "HF Router" {
			t.Fatalf("provider hf display_name = %q, want HF Router", provider.DisplayName)
		}
	}
	if !foundProvider {
		t.Fatalf("veronica_llm_list_providers result = %q, want provider hf", providersText)
	}
	closeMCP()

	if err := proc.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal supervisor SIGTERM: %v", err)
	}
	if err := proc.waitExit(15 * time.Second); err != nil {
		t.Fatalf("supervisor exited with error: %v", err)
	}
	assertPidfileRemoved(t, pidPath)
	assertProcessGone(t, v2WorkerPID)

	walPath := dbPath + "-wal"
	waitForCondition(t, 5*time.Second, 25*time.Millisecond, "WAL checkpoint on final close", func() bool {
		info, statErr := os.Stat(walPath)
		if errors.Is(statErr, os.ErrNotExist) {
			return true
		}
		return statErr == nil && info.Size() == 0
	})
	finalDB := openSQLiteReadOnly(t, dbPath)
	if got := sqliteMaxSchemaVersion(t, finalDB); got != 2 {
		t.Fatalf("final database schema version = %d, want 2", got)
	}
	if got := sqliteSecretsCount(t, finalDB); got < 1 {
		t.Fatalf("final database secrets rows = %d, want >= 1", got)
	}
	if !sqliteIntegrityOK(t, finalDB) {
		t.Fatal("final database integrity_check failed")
	}
	if err := finalDB.Close(); err != nil {
		t.Fatalf("close final db: %v", err)
	}
}
