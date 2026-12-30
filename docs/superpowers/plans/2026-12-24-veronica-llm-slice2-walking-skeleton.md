# Veronica LLM Slice 2 (Walking Skeleton) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Deliver the standalone `veronica-llm` walking skeleton on `127.0.0.1:9092`: strict `llm.yaml`, loopback/CSRF guards, `anthropiccompat` pass-through (HelloFresh AI Model Router), `internal/llmengine` routing/streaming/content-free request logs/health endpoints, and scheduled Slice 1 hardening.

**Architecture:** Plan 2 of 6 for the `veronica-llm` spec (`Slice 2` + scheduled Slice 1 hardening). Pure stdlib `net/http` with strict `llm.yaml`, zone-scoped `<provider>/<model>` routing (or zone alias), streaming pass-through with usage parsing, `request_logs` persistence, and fail-closed startup. No retry/fallback execution (Slice 3), no Copilot/OpenCode Go (Slice 3), no control API/TUI (Slice 4), no unified binary/MCP meta-tools (Slice 5).

**Tech Stack:** Go `1.27.5`, stdlib `net/http`/`log/slog`/`encoding/json`, `gopkg.in/yaml.v3`, `spf13/cobra`, existing `internal/llmdomain`, `internal/llmstore` (`modernc.org/sqlite`), `internal/secret`, `internal/httpkit`.

**Spec:** `docs/superpowers/specs/2026-12-24-veronica-llm-design.md`

## Global Constraints

- Go `1.27.5` in `go.mod`; zero Python; zero CGO; zero vendor LLM SDKs.
- `make test` (`go test -v -race -shuffle=on ./...`), `make crap` (`CRAP <= 10` on every non-test function), `make lint`, `make tidy` (`go mod tidy --diff` empty) pass after every task.
- Tests follow `.golangci.yml`: `t.Context()`, `t.TempDir()`, `t.Setenv()`, `t.Chdir()`, no `time.Sleep`, no `fmt.Print*`; fake clocks/injected URLs/`httptest.Server`.
- Only `internal/llmstore` imports `modernc.org/sqlite`; only `internal/envclean` and `internal/llmstore` import `modernc.org/libc`; only `internal/transport`, `internal/client`, `internal/llmmeta`, `internal/mcpapp` import `mark3labs/mcp-go` (plus `e2e`).
- New production code in `internal/llm*`, `internal/osutil`, and new `httpkit` functions must not call `context.Background()`/`context.TODO()`; use request contexts / `context.WithoutCancel` where needed.
- Secrets never appear in argv, logs, errors, or outputs; `llm.db`/sidecars/key files/pidfiles stay `0600`, dirs `0700`. No plaintext fallback.
- Hard trust zones: no cross-zone routing, alias, or fallback; config load rejects cross-zone targets and the engine re-checks `provider.Zone() == request zone`.
- `veronica-mcp`/`:9090` behavior and `config.yaml`/`auth.json`/`veronica.pid` stay untouched.
- Do not add SQLite migration v2 in this plan (migration backup WAL-consistency deferred until v2 exists).
- Commit messages use Conventional Commits.

## Review Focus

1. **Malformed or oversized request bodies:** non-JSON, missing/empty `model`, or body larger than `server.max_body_bytes` must return a clear Anthropic-format 400/413 JSON error and never reach upstream. Tested in Task 6 (`TestMessagesMalformedBody`, `TestMessagesBodyTooLarge`).
2. **Cross-zone attempts:** `llm.yaml` with a cross-zone alias/fallback fails load; an explicit `personal/...` model requested under `/z/work/...` returns `403` and never dials the personal provider. Tested in Tasks 4 and 6.
3. **Unsafe `llm.yaml` values:** non-loopback `http://` base URL, unsupported dialect, unknown zone, or unknown YAML keys fail load with clear errors (never defaults). Tested in Task 4.
4. **Loopback DNS-rebinding / CSRF headers:** `Host: evil.com`, `Host: evil.localhost`, `Origin: null`, `Origin: http://evil.com`, and `Origin: http://foo.localhost` return `403`; missing `Origin` (non-browser clients) and loopback origins pass. Tested in Task 1 (`httpkit`) and Task 7 (serve runtime).
5. **Missing credential at request time:** if `secret set <provider> <key>` was never run, `/z/<zone>/v1/messages` fails closed with an Anthropic 401/error body and logs an `auth_invalid` attempt row; upstream is never dialed. Tested in Task 3 and Task 6/7.

---

### Task 1: `internal/osutil` Seam + `internal/httpkit` Loopback Guard & Header Safety

**Files:**
- Create: `internal/osutil/gateway_token.go`, `internal/osutil/browser.go`, `internal/osutil/gateway_token_test.go`, `internal/osutil/browser_test.go`
- Modify: `internal/auth/gateway_token.go`, `internal/auth/oauth.go` (delegate, keep public API/tests unchanged)
- Create: `internal/httpkit/loopback.go`, `internal/httpkit/headers.go`, `internal/httpkit/loopback_test.go`, `internal/httpkit/headers_test.go`
- Modify: `architecture_test.go`

**Interfaces:**
- Produces (`internal/osutil`, zero internal imports):
  - `const GatewayTokenEnv = "VERONICA_GATEWAY_TOKEN"`
  - `var ErrGatewayTokenMissing = errors.New("gateway token is missing")`
  - `func LoadGatewayToken(path string) (string, error)` (env first; trimmed env; file read error returns `"failed to read gateway token file"`; empty → `ErrGatewayTokenMissing`)
  - `func BrowserCommand(goos, targetURL string) (string, []string)` (darwin `open`, windows `rundll32 url.dll,FileProtocolHandler`, else `xdg-open`)
  - `func OpenBrowser(ctx context.Context, targetURL string) error` — rejects targetURL starting with `"-"` with an error, then launches `exec.CommandContext(ctx, bin, args...).Start()` without a shell
- `internal/auth` keeps `GatewayTokenEnv`, `ErrGatewayTokenMissing = osutil.ErrGatewayTokenMissing`, `LoadGatewayToken(path)` delegating to `osutil.LoadGatewayToken`; `defaultOpenBrowser` calls `osutil.OpenBrowser`; thin unexported `browserCommand` delegates to `osutil.BrowserCommand` so existing tests stay green.
- Produces (`internal/httpkit`):
  - `func IsLoopbackAddr(addr string) (bool, error)` — true only when host is `localhost` (case-insensitive) or `net.ParseIP(host).IsLoopback()`; empty host, non-loopback, or invalid addr/port returns false (invalid addr/port returns error). Empty host (`:9092`) is NOT loopback.
  - `func LoopbackGuard(next http.Handler) http.Handler` — checks `Host` (strip port; allow exact `localhost` or loopback IP; reject empty/evil/`*.localhost`), and if `Origin` header non-empty rejects `null` (case-insensitive), non-http(s) schemes, userinfo, and host not equal to `localhost`/loopback IP (reject `*.localhost`). Violations return `403` with `Content-Type: application/json` and `{"type":"error","error":{"type":"permission_error","message":"forbidden request origin"}}`. Missing/empty `Origin` passes.
  - `func SanitizeHeaderValue(v string) string` — removes `\r` and `\n` bytes.
- Layer rules in `architecture_test.go`: add `osutil` → `MayOnlyImport()`; update `auth` → `MayOnlyImport("internal/domain", "internal/osutil")`.

- [ ] **Step 1: Write failing `internal/osutil` tests**

`internal/osutil/gateway_token_test.go` (package `osutil`):

```go
package osutil

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadGatewayTokenEnvWins(t *testing.T) {
	t.Setenv(GatewayTokenEnv, "  env-tok  ")
	f := filepath.Join(t.TempDir(), "tok")
	if err := os.WriteFile(f, []byte("file-tok"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadGatewayToken(f)
	if err != nil || got != "env-tok" {
		t.Fatalf("LoadGatewayToken = %q, %v; want env-tok nil", got, err)
	}
}

func TestLoadGatewayTokenFileAndErrors(t *testing.T) {
	t.Setenv(GatewayTokenEnv, "")
	dir := t.TempDir()
	f := filepath.Join(dir, "tok")
	if err := os.WriteFile(f, []byte(" file-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadGatewayToken(f)
	if err != nil || got != "file-tok" {
		t.Fatalf("LoadGatewayToken = %q, %v; want file-tok nil", got, err)
	}
	if _, err := LoadGatewayToken(""); !errors.Is(err, ErrGatewayTokenMissing) {
		t.Fatalf("empty path = %v, want ErrGatewayTokenMissing", err)
	}
	if _, err := LoadGatewayToken(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing token file should error")
	}
}
```

`internal/osutil/browser_test.go`:

```go
package osutil

import "testing"

func TestBrowserCommand(t *testing.T) {
	t.Parallel()
	cases := []struct {
		goos    string
		wantBin string
	}{
		{"darwin", "open"},
		{"windows", "rundll32"},
		{"linux", "xdg-open"},
	}
	for _, tc := range cases {
		bin, args := BrowserCommand(tc.goos, "https://example.com")
		if bin != tc.wantBin || len(args) == 0 {
			t.Errorf("BrowserCommand(%s) = %q %v, want %q + args", tc.goos, bin, args, tc.wantBin)
		}
	}
}

func TestOpenBrowserRejectsDashURL(t *testing.T) {
	t.Parallel()
	if err := OpenBrowser(t.Context(), "--gpu-launcher=evil"); err == nil {
		t.Fatal("expected error for dash-prefixed URL")
	}
}
```

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./internal/osutil/...`
Expected: FAIL (no non-test Go files / undefined).

- [ ] **Step 3: Implement `internal/osutil` and delegate from `internal/auth`**

Create `internal/osutil/gateway_token.go` with `GatewayTokenEnv`, `ErrGatewayTokenMissing`, `LoadGatewayToken`; `internal/osutil/browser.go` with `BrowserCommand`, `OpenBrowser(ctx, targetURL)` (reject `strings.HasPrefix(targetURL, "-")` with error; `exec.CommandContext(ctx, bin, args...).Start()`). Update `internal/auth/gateway_token.go` to:

```go
package auth

import "github.com/mfenderov/veronica/internal/osutil"

const GatewayTokenEnv = osutil.GatewayTokenEnv

var ErrGatewayTokenMissing = osutil.ErrGatewayTokenMissing

// LoadGatewayToken delegates to osutil.LoadGatewayToken.
func LoadGatewayToken(path string) (string, error) {
	return osutil.LoadGatewayToken(path)
}
```

Update `internal/auth/oauth.go`: remove local `browserCommand` body/runtime import if unused; add
`func browserCommand(goos, targetURL string) (string, []string) { return osutil.BrowserCommand(goos, targetURL) }`
and `func defaultOpenBrowser(targetURL string) error { return osutil.OpenBrowser(context.Background(), targetURL) }` (pre-existing auth path; keep `context` import in `internal/auth/oauth.go` if already used elsewhere).

Update `architecture_test.go`: add `goarch.Layer("osutil", "internal/osutil").MayOnlyImport()` and change auth rule to `MayOnlyImport("internal/domain", "internal/osutil")`.

- [ ] **Step 4: Write failing `internal/httpkit` tests**

`internal/httpkit/loopback_test.go` (package `httpkit`):

```go
package httpkit

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestIsLoopbackAddr(t *testing.T) {
	t.Parallel()
	cases := []struct {
		addr string
		want bool
	}{
		{"127.0.0.1:9092", true},
		{"localhost:9092", true},
		{"[::1]:9092", true},
		{"0.0.0.0:9092", false},
		{":9092", false},
		{"example.com:9092", false},
	}
	for _, tc := range cases {
		got, err := IsLoopbackAddr(tc.addr)
		if err != nil || got != tc.want {
			t.Errorf("IsLoopbackAddr(%q) = %v, %v; want %v nil", tc.addr, got, err, tc.want)
		}
	}
	if _, err := IsLoopbackAddr("not-an-addr"); err == nil {
		t.Error("expected error for malformed addr")
	}
}

func TestLoopbackGuard(t *testing.T) {
	t.Parallel()
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	cases := []struct {
		name   string
		host   string
		origin string
		want   int
	}{
		{"loopback host no origin", "127.0.0.1:9092", "", http.StatusNoContent},
		{"localhost host", "localhost:9092", "", http.StatusNoContent},
		{"ipv6 host", "[::1]:9092", "", http.StatusNoContent},
		{"loopback origin", "127.0.0.1:9092", "http://localhost:3000", http.StatusNoContent},
		{"evil host", "evil.com", "", http.StatusForbidden},
		{"sub localhost", "evil.localhost:9092", "", http.StatusForbidden},
		{"empty host", "", "", http.StatusForbidden},
		{"null origin", "127.0.0.1:9092", "null", http.StatusForbidden},
		{"evil origin", "127.0.0.1:9092", "http://evil.com", http.StatusForbidden},
		{"subdomain localhost origin", "127.0.0.1:9092", "http://foo.localhost", http.StatusForbidden},
		{"userinfo origin", "127.0.0.1:9092", "https://user@localhost", http.StatusForbidden},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:9092/v1/messages", nil)
		req.Host = tc.host
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		rec := httptest.NewRecorder()
		LoopbackGuard(ok).ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s: status = %d, want %d", tc.name, rec.Code, tc.want)
		}
	}
}
```

`internal/httpkit/headers_test.go`:

```go
package httpkit

import "testing"

func TestSanitizeHeaderValue(t *testing.T) {
	t.Parallel()
	if got := SanitizeHeaderValue("Bearer a\r\nX-Injected: b\n"); got != "Bearer aX-Injected: b" {
		t.Fatalf("SanitizeHeaderValue = %q", got)
	}
}
```

- [ ] **Step 5: Run httpkit tests to verify failure**

Run: `go test ./internal/httpkit/...`
Expected: FAIL (undefined `IsLoopbackAddr`, `LoopbackGuard`, `SanitizeHeaderValue`).

- [ ] **Step 6: Implement `internal/httpkit/loopback.go` and `headers.go`**

Implement the exact rules from Interfaces: `IsLoopbackAddr`, `LoopbackGuard`, `SanitizeHeaderValue`. Use `net.SplitHostPort` when the Host has a port (`net.SplitHostPort` error with missing port → treat whole string as host; strip brackets for IPv6), compare `strings.EqualFold(host, "localhost")`, `ip := net.ParseIP(host); ip != nil && ip.IsLoopback()`. For Origin: `url.Parse`, scheme must be `http`/`https`, `u.User == nil`, host logic same. Reject with status `403` and Anthropic-style JSON error body.

- [ ] **Step 7: Run tests and gates**

Run: `go test -v -race ./internal/osutil/... ./internal/httpkit/... ./internal/auth/... ./internal/mcpapp/...`, `go test -run 'TestArchitecture|TestExternalImports' .`, `make lint`, `gofmt -l .`, `make tidy`. Expected: PASS; `go.mod` unchanged.

- [ ] **Step 8: Commit**

```bash
git add internal/osutil internal/auth internal/httpkit architecture_test.go
git commit -m "feat(httpkit): add loopback guards and mcp-go-free osutil helpers"
```

---

### Task 2: `internal/llmstore` Slice 2 Hardening (DSN Pragmas, Close Safety, Default Prune)

**Files:**
- Modify: `internal/llmstore/sqlite.go`, `internal/llmstore/secrets.go`, `internal/llmstore/request_logs.go`
- Modify tests: `internal/llmstore/sqlite_test.go`, `internal/llmstore/secrets_test.go`, `internal/llmstore/request_logs_test.go`

**Interfaces:**
- Produces:
  - `func dsn(path string) string` (unexported) producing `file:` URI with `_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=secure_delete(ON)&_pragma=temp_store(MEMORY)` (URL-escaped path).
  - `(*Store).PruneRequestLogsByAge(ctx context.Context) (int64, error)` — uses stored `s.now()`, `s.requestLogMaxAge`, `s.maxRequestLogRows` and calls `PruneRequestLogs(ctx, s.now().Add(-s.requestLogMaxAge), s.maxRequestLogRows)`.
  - `ErrStoreClosed = errors.New("llmstore: store closed")` (exported in `llmstore`); `PutSecret`/`GetSecret` return it after `Close`.
- `Store` gains `mu sync.RWMutex` + `closed bool`; `PutSecret`/`GetSecret` hold `RLock` for the whole operation (check `s.closed` → `ErrStoreClosed`); `Close` takes `Lock`, sets `closed = true`, closes DB, clears DEK. Other methods may remain lock-free against DEK (they do not touch it), but `Close` must not race with `PutSecret`/`GetSecret`.

- [ ] **Step 1: Write failing tests**

Add to `internal/llmstore/sqlite_test.go`:

```go
func TestDSNPragmasOnFreshConnection(t *testing.T) {
	t.Parallel()
	st, path := newTestStore(t)
	_ = st
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, tc := range []struct {
		pragma string
		want   string
	}{
		{"PRAGMA busy_timeout", "5000"},
		{"PRAGMA foreign_keys", "1"},
		{"PRAGMA secure_delete", "1"},
		{"PRAGMA temp_store", "2"},
		{"PRAGMA journal_mode", "wal"},
	} {
		var got string
		if err := db.QueryRow(tc.pragma).Scan(&got); err != nil {
			t.Fatalf("%s: %v", tc.pragma, err)
		}
		if !strings.EqualFold(got, tc.want) {
			t.Errorf("%s = %q, want %q", tc.pragma, got, tc.want)
		}
	}
}
```

(Ensure `database/sql` and `strings` imported.)

Add to `internal/llmstore/secrets_test.go`:

```go
func TestConcurrentCloseAndSecretOps(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			_ = st.PutSecret(t.Context(), "p", "k", []byte("v"))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			_, _ = st.GetSecret(t.Context(), "p", "k")
		}
	}()
	wg.Wait()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := st.PutSecret(t.Context(), "p", "k", []byte("v")); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("PutSecret after Close = %v, want ErrStoreClosed", err)
	}
	if _, err := st.GetSecret(t.Context(), "p", "k"); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("GetSecret after Close = %v, want ErrStoreClosed", err)
	}
}
```

(Note: the goal is race-safety; run the concurrent section with `-race`; add a concurrent variant where `Close` runs concurrently with loops too, forcing errors tolerated except race detector must stay clean. Add second goroutine calling `st.Close()` once while loops run.)

Add to `internal/llmstore/request_logs_test.go`:

```go
func TestPruneRequestLogsByAgeUsesOptions(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "llm.db")
	ks, _ := secret.NewKeyStore(secret.KeyStoreConfig{})
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	st, err := Open(t.Context(), Options{Path: path, KeyStore: ks, Now: func() time.Time { return now }, MaxRequestLogRows: 10, RequestLogMaxAge: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	old := llmdomain.RequestLog{RequestID: "old", Timestamp: now.Add(-3 * time.Hour), Zone: "work", Provider: "p", Model: "m"}
	recent := llmdomain.RequestLog{RequestID: "new", Timestamp: now.Add(-time.Hour), Zone: "work", Provider: "p", Model: "m"}
	if err := st.InsertRequestLog(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertRequestLog(t.Context(), recent); err != nil {
		t.Fatal(err)
	}
	deleted, err := st.PruneRequestLogsByAge(t.Context())
	if err != nil || deleted != 1 {
		t.Fatalf("PruneRequestLogsByAge = %d, %v; want 1 nil", deleted, err)
	}
	rows, _ := st.RecentRequestLogs(t.Context(), 10)
	if len(rows) != 1 || rows[0].RequestID != "new" {
		t.Fatalf("remaining rows = %+v", rows)
	}
}
```

(Add missing imports: `path/filepath`, `secret`, `time`, `llmdomain`.)

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./internal/llmstore/...`
Expected: FAIL (`dsn`, `PruneRequestLogsByAge`, `ErrStoreClosed` undefined).

- [ ] **Step 3: Implement hardening**

- `dsn(path string) string`: build `url.URL{Scheme: "file", Path: path}`; set `RawQuery` with escaped `_pragma` params in order (`busy_timeout(5000)`, `foreign_keys(1)`, `journal_mode(WAL)`, `secure_delete(ON)`, `temp_store(MEMORY)`); use in `sql.Open("sqlite", dsn(path))`; remove `execPragmas` (pragmas now applied per connection via DSN). Verify existing pragma assertions still pass.
- Add `mu sync.RWMutex`, `closed bool`, `ErrStoreClosed`; `PutSecret` and `GetSecret` lock `RLock`, check `closed`, operate; `Close` locks `Lock`, sets `closed=true`, closes db, clears DEK. Guard double-close (`if s.closed { return nil }`? Decide: second `Close` returns nil).
- Add `PruneRequestLogsByAge(ctx)`.

- [ ] **Step 4: Run tests and gates**

Run: `go test -v -race ./internal/llmstore/...`, `go test -run 'TestArchitecture|TestExternalImports' .`, `make lint`, `make crap`, `gofmt -l .`, `make tidy`. Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/llmstore
git commit -m "fix(llmstore): apply pragmas via DSN, guard Close, expose default prune"
```

---

### Task 3: `internal/llmdomain` Provider Interfaces & Target Parsing

**Files:**
- Create: `internal/llmdomain/provider.go`, `internal/llmdomain/provider_test.go`

**Interfaces:**
- Produces (pure types; stdlib imports only: `context`, `errors`, `fmt`, `io`, `net/http`, `strings`, `time`):
  - `var ErrInvalidTarget = errors.New("invalid provider/model target")`
  - `func ParseTarget(target string) (providerID, modelID string, err error)` — splits on the FIRST `/` (`strings.Cut`); rejects empty target, missing `/`, empty provider, empty model.
  - `type ModelInfo struct { ID string; DisplayName string }`
  - `type AttemptRequest struct { ProviderID string; Model string; Zone Zone; Method string; Path string; Header http.Header; Body []byte; RequestID string; AttemptIndex int }`
  - `type FailureInfo struct { Class FailureClass; RetryAfter time.Duration; Hint string }`
  - `type UpstreamResponse struct { StatusCode int; Header http.Header; Body io.ReadCloser; Failure *FailureInfo }`
  - `type Provider interface { ID() string; Dialect() string; Zone() Zone; Messages(ctx context.Context, req AttemptRequest) (*UpstreamResponse, error) }`
  - `type ModelsLister interface { ListModels(ctx context.Context) ([]ModelInfo, error) }`
  - `type CountTokensHandler interface { CountTokens(ctx context.Context, body []byte) ([]byte, error) }`

- [ ] **Step 1: Write failing tests**

`internal/llmdomain/provider_test.go`:

```go
package llmdomain

import (
	"context"
	"errors"
	"testing"
)

func TestParseTarget(t *testing.T) {
	t.Parallel()
	prov, model, err := ParseTarget("hf/Smart")
	if err != nil || prov != "hf" || model != "Smart" {
		t.Fatalf("ParseTarget = %q %q %v; want hf Smart nil", prov, model, err)
	}
	if prov, model, err := ParseTarget("hf/anthropic/claude-sonnet-5-5"); err != nil || prov != "hf" || model != "anthropic/claude-sonnet-5-5" {
		t.Fatalf("ParseTarget slashy model = %q %q %v", prov, model, err)
	}
	for _, bad := range []string{"", "hf", "/Smart", "hf/"} {
		if _, _, err := ParseTarget(bad); !errors.Is(err, ErrInvalidTarget) {
			t.Errorf("ParseTarget(%q) err = %v, want ErrInvalidTarget", bad, err)
		}
	}
}

type fakeProvider struct{}

func (fakeProvider) ID() string      { return "p" }
func (fakeProvider) Dialect() string { return "anthropiccompat" }
func (fakeProvider) Zone() Zone      { return "work" }
func (fakeProvider) Messages(context.Context, AttemptRequest) (*UpstreamResponse, error) {
	return &UpstreamResponse{StatusCode: 200}, nil
}
func (fakeProvider) ListModels(context.Context) ([]ModelInfo, error) { return nil, nil }
func (fakeProvider) CountTokens(context.Context, []byte) ([]byte, error) { return nil, nil }

func TestFakeProviderSatisfiesInterfaces(t *testing.T) {
	t.Parallel()
	var p Provider = fakeProvider{}
	if _, ok := p.(ModelsLister); !ok {
		t.Fatal("fakeProvider should satisfy ModelsLister")
	}
	if _, ok := p.(CountTokensHandler); !ok {
		t.Fatal("fakeProvider should satisfy CountTokensHandler")
	}
}
```

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./internal/llmdomain/...`
Expected: FAIL (undefined symbols).

- [ ] **Step 3: Implement `internal/llmdomain/provider.go`**

Add exact symbols from Interfaces with doc comments (revive requires comments on exported types/functions). `llmdomain` stays zero-internal-import.

- [ ] **Step 4: Run tests and gates**

Run: `go test -v -race ./internal/llmdomain/...`, `go test -run 'TestArchitecture|TestExternalImports' .`, `make lint`, `go build ./...`, `gofmt -l .`. Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/llmdomain
git commit -m "feat(llmdomain): add provider interfaces and target parsing"
```

---

### Task 4: `internal/llmconfig` Strict `llm.yaml` Loader

**Files:**
- Create: `internal/llmconfig/config.go`, `internal/llmconfig/config_test.go`
- Modify: `architecture_test.go`

**Interfaces:**
- Produces (package `llmconfig`, imports `internal/llmdomain` + `gopkg.in/yaml.v3` only):
  - Defaults: `DefaultAddr = "127.0.0.1:9092"`, `DefaultMaxBodyBytes int64 = 32 << 20`.
  - Types:
    ```go
    type Config struct {
        DefaultZone string                    `yaml:"default_zone,omitempty"`
        Server      ServerConfig              `yaml:"server,omitempty"`
        Zones       map[string]ZoneConfig     `yaml:"zones"`
        Providers   map[string]ProviderConfig `yaml:"providers"`
        Aliases     map[string]map[string]AliasConfig `yaml:"aliases,omitempty"`
    }
    type ServerConfig struct {
        Addr             string `yaml:"addr,omitempty"`
        MaxBodyBytes     int64  `yaml:"max_body_bytes,omitempty"`
        GatewayTokenFile string `yaml:"gateway_token_file,omitempty"`
    }
    type ZoneConfig struct{}
    type ProviderConfig struct {
        Dialect    string           `yaml:"dialect"`
        Zone       string           `yaml:"zone"`
        BaseURL    string           `yaml:"base_url"`
        Credential CredentialConfig `yaml:"credential"`
    }
    type CredentialConfig struct {
        Secret string `yaml:"secret"`
    }
    type AliasConfig struct {
        Target    string   `yaml:"target"`
        Fallbacks []string `yaml:"fallbacks,omitempty"`
    }
    ```
  - `func Decode(data []byte) (*Config, error)` — strict `yaml.Decoder.KnownFields(true)`, rejects a second YAML document/trailing content? (decode first doc, then ensure next decode returns `io.EOF`), applies defaults (`Addr`, `MaxBodyBytes` when zero), then `Validate`.
  - `func Load(path string) (*Config, error)` — missing file returns error containing `llm.yaml not found at`; other read errors wrapped; calls `Decode`.
  - `func (c *Config) Validate() error`
  - `func (c *Config) ZoneList() []llmdomain.Zone` (sorted by string), and `func (p ProviderConfig) DialectType() string`? Not needed.
  - Validation rules: at least one zone; every zone key valid via `llmdomain.Zone(k).Validate()`; `default_zone` if non-empty must be a defined zone; at least one provider; provider ID non-empty, contains no `/`; dialect must be `"anthropiccompat"` (otherwise error listing supported dialect); provider zone non-empty & defined; `base_url` must be a valid absolute URL: `https` allowed with non-empty host; `http` allowed only when host is loopback (`localhost`, `127.0.0.1`, `::1`); reject userinfo/null host/query? keep query allowed? Reject userinfo and empty host; `credential.secret` non-empty (valid secret key name: `[A-Za-z0-9_.-]+`? keep non-empty); aliases: zone key must be defined zone; alias name non-empty & no `/`; parse `Target`/each `Fallback` via `llmdomain.ParseTarget`; referenced provider must exist and its zone must equal alias zone (cross-zone error); aliases may be absent/empty.
- Layer rule in `architecture_test.go`: `goarch.Layer("llmconfig", "internal/llmconfig").MayOnlyImport("internal/llmdomain")`.

- [ ] **Step 1: Write failing tests**

`internal/llmconfig/config_test.go` (package `llmconfig`):

```go
package llmconfig

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const minimalYAML = `
zones:
  work: {}
providers:
  hf:
    dialect: anthropiccompat
    zone: work
    base_url: https://ai-model-router-api.example.internal
    credential:
      secret: api_key
`

func TestDecodeMinimalValidAndDefaults(t *testing.T) {
	t.Parallel()
	cfg, err := Decode([]byte(minimalYAML))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if cfg.Server.Addr != DefaultAddr || cfg.Server.MaxBodyBytes != DefaultMaxBodyBytes {
		t.Fatalf("defaults = %+v", cfg.Server)
	}
	if got := cfg.ZoneList(); len(got) != 1 || got[0] != "work" {
		t.Fatalf("ZoneList = %v", got)
	}
}

func TestDecodeRejectsUnknownKey(t *testing.T) {
	t.Parallel()
	_, err := Decode([]byte(strings.Replace(minimalYAML, "secret: api_key", "secret: api_key\ntimout: 5", 1)))
	if err == nil {
		t.Fatal("expected unknown key error")
	}
}

func TestDecodeRejectsUnknownDialect(t *testing.T) {
	t.Parallel()
	_, err := Decode([]byte(strings.Replace(minimalYAML, "anthropiccompat", "bogus", 1)))
	if err == nil || !strings.Contains(err.Error(), "anthropiccompat") {
		t.Fatalf("err = %v, want supported-dialect mention", err)
	}
}

func TestDecodeRejectsCrossZoneAliasAndFallback(t *testing.T) {
	t.Parallel()
	base := minimalYAML + `
  other:
    dialect: anthropiccompat
    zone: personal
    base_url: https://other.example
    credential:
      secret: api_key
aliases:
  work:
    smart:
      target: other/model-x
`
	_, err := Decode([]byte(base))
	if err == nil || !strings.Contains(err.Error(), "cross-zone") {
		t.Fatalf("cross-zone alias err = %v", err)
	}
	fallback := strings.Replace(base, "target: other/model-x", "target: hf/Smart\n      fallbacks: [other/model-x]", 1)
	if _, err := Decode([]byte(fallback)); err == nil || !strings.Contains(err.Error(), "cross-zone") {
		t.Fatalf("cross-zone fallback err = %v", err)
	}
}

func TestDecodeRejectsNonLoopbackHTTPBaseURL(t *testing.T) {
	t.Parallel()
	_, err := Decode([]byte(strings.Replace(minimalYAML, "https://ai-model-router-api.example.internal", "http://example.com", 1)))
	if err == nil {
		t.Fatal("expected error for non-loopback http base_url")
	}
}

func TestLoadMissingAndCorrupt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if _, err := Load(filepath.Join(dir, "llm.yaml")); err == nil || !strings.Contains(err.Error(), "llm.yaml not found") {
		t.Fatalf("missing err = %v", err)
	}
	bad := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(bad, []byte(":\n\tnot yaml"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(bad); err == nil {
		t.Fatal("corrupt yaml should error")
	}
}
```

(Note `zones: work: {}` and `personal` in cross-zone test: YAML structure needs `zones:` block with both; write the fixture carefully: `personal` provider zone `personal` requires `personal` zone defined. Include `personal: {}` under `zones` in that test fixture.)

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./internal/llmconfig/...`
Expected: FAIL (package missing).

- [ ] **Step 3: Implement `internal/llmconfig/config.go`**

Implement strict decode (`KnownFields(true)`), defaults, validation (all rules from Interfaces), and helpers (`ZoneList` sorted). Update `architecture_test.go` with `llmconfig` layer rule.

- [ ] **Step 4: Run tests and gates**

Run: `go test -v -race ./internal/llmconfig/...`, `go test -run 'TestArchitecture|TestExternalImports' .`, `make lint`, `gofmt -l .`, `make tidy`. Expected: PASS; `go.mod` unchanged.

- [ ] **Step 5: Commit**

```bash
git add internal/llmconfig architecture_test.go
git commit -m "feat(llmconfig): add strict llm.yaml loader and zone validation"
```

---

### Task 5: `internal/llmprovider/anthropiccompat` Pass-Through Adapter

**Files:**
- Create: `internal/llmprovider/anthropiccompat/provider.go`, `internal/llmprovider/anthropiccompat/provider_test.go`
- Modify: `architecture_test.go`

**Interfaces:**
- Produces (package `anthropiccompat`, imports `internal/llmdomain`, `internal/httpkit` only):
  - `const Dialect = "anthropiccompat"`
  - `type Config struct { ID string; Zone llmdomain.Zone; BaseURL string; SecretKey string; SecretStore llmdomain.SecretStore; StreamClient *http.Client; UnaryClient *http.Client; Now func() time.Time }`
  - `func New(cfg Config) (*Provider, error)` — validate ID/Zone (`Validate()`)/BaseURL (non-empty, valid https or loopback http — reuse simple validation), SecretKey/SecretStore/StreamClient/UnaryClient non-nil (default `Now = time.Now`); trim trailing `/` from BaseURL.
  - Methods: `ID() string`, `Dialect() string` (returns `Dialect`), `Zone() llmdomain.Zone`, `Messages(ctx, req) (*llmdomain.UpstreamResponse, error)`, `ListModels(ctx) ([]llmdomain.ModelInfo, error)`, `CountTokens(ctx, body []byte) ([]byte, error)`.
  - Behavior:
    - `Messages`: `secret, err := s.SecretStore.GetSecret(ctx, p.id, p.secretKey)`; if err → return `&llmdomain.UpstreamResponse{StatusCode: http.StatusUnauthorized, Failure: &llmdomain.FailureInfo{Class: llmdomain.FailureAuthInvalid, Hint: "credential missing for provider " + p.id}}` with empty body (`io.NopCloser(strings.NewReader(""))`) and `http.Header{}` (do NOT dial upstream). Build `POST <BaseURL><req.Path>` with `bytes.NewReader(req.Body)`; copy only allowlisted request headers from `req.Header` (`Content-Type`, `Accept`, `Anthropic-Version`, `Anthropic-Beta`, `X-Session-Affinity`, `X-Client-Request-Id`, `Traceparent`, `Tracestate`, `B3`, `X-B3-Traceid`, `X-B3-Spanid`, `X-B3-Sampled`, `X-B3-Flags`, `User-Agent`), each through `httpkit.SanitizeHeaderValue`; set `Authorization: Bearer <secret>`; clear secret slice after use. Use `StreamClient.Do`. On transport error return `(nil, err)` (caller checks `ctx.Err()`). Read status; if non-2xx read up to 1 MiB body, close original, return `&UpstreamResponse{StatusCode: status, Header: filteredResponseHeaders(resp.Header), Body: io.NopCloser(bytes.NewReader(limited)), Failure: classify(status, limited, resp.Header.Get("Retry-After"))}`. If 2xx return `&UpstreamResponse{StatusCode: status, Header: filteredResponseHeaders(resp.Header), Body: resp.Body}`.
    - `ListModels`: `GET <BaseURL>/v1/models` via `UnaryClient` with Bearer secret; parse `{"data":[{"id":"...","display_name":"..."}]}` (`display_name` fallback `id`); return `[]llmdomain.ModelInfo` sorted? Keep upstream order. Non-200 → error.
    - `CountTokens`: `POST <BaseURL>/v1/messages/count_tokens` via `UnaryClient` with body as-is & Bearer secret; non-200 → error containing status (limit body 4 KiB); return response body bytes.
    - `classify(status int, body []byte, retryAfterHeader string) *llmdomain.FailureInfo`: 2xx → nil; 400 with body containing `"model_not_supported"` → `FailureModelUnsupported`; 401/403 → `FailureAuthInvalid`; 429 → `FailureRateLimit` (parse `Retry-After`: integer seconds or HTTP-date via `http.ParseTime`; ignore parse error → 0); 408/5xx/529 → `FailureTransient`; other 4xx → `FailureCallerFault`. Return `RetryAfter` for 429/529 if parsed.
    - Response header filter: copy `Content-Type`, `Request-Id`, `X-Request-Id`, `Retry-After`, `Anthropic-Ratelimit-*`? Keep explicit allowlist: `Content-Type`, `Request-Id`, `X-Request-Id`, `Retry-After`, `Cache-Control`; strip hop-by-hop.
- Layer rule in `architecture_test.go`: `goarch.Layer("anthropiccompat", "internal/llmprovider/anthropiccompat").MayOnlyImport("internal/llmdomain", "internal/httpkit")`.

- [ ] **Step 1: Write failing tests**

`internal/llmprovider/anthropiccompat/provider_test.go` (package `anthropiccompat`, use `httptest.NewServer`, fake `llmdomain.SecretStore` implementing `GetSecret`/`PutSecret`/`ListSecrets`/`DeleteSecret`). Include:
  - `TestMessagesBearerAndHeaderPreservation`: server asserts `Authorization == "Bearer hf-token"`, `x-api-key` empty, `X-Session-Affinity == "s1"`, `Anthropic-Version == "2023-06-01"`, body model `Smart`; replies 200 `text/event-stream` `data: ...`; `Messages` returns 200 with body readable and `Failure == nil`.
  - `TestMessagesMissingSecretDoesNotDial`: fake store returns `llmdomain.ErrSecretNotFound`; `Messages` returns 401 response with `Failure.Class == FailureAuthInvalid`; server hit count 0.
  - `TestClassifyStatuses`: table covering 200→nil, 400 plain→CallerFault, 400 `{"error":{"message":"model_not_supported"}}`→ModelUnsupported, 401→AuthInvalid, 403→AuthInvalid, 429 + `Retry-After: 5`→RateLimit/5s, 429 + HTTP-date, 408/500/529→Transient, 422→CallerFault.
  - `TestMessagesUpstream429PassesRetryAfter`: server returns 429 `Retry-After: 5`, body `{"type":"error"}`; `Messages` returns status 429, Failure RateLimit RetryAfter 5s, filtered headers include Retry-After.
  - `TestListModelsAndCountTokens`: fake server handles `/v1/models` (`{"data":[{"id":"Fast"},{"id":"Smart","display_name":"Smart Tier"}]}`) and `/v1/messages/count_tokens` (returns `{"input_tokens":42}`); verify results and Bearer auth.
  - `TestNewValidatesConfig`: empty ID/Zone/bad BaseURL/missing SecretStore/client → error; valid config → ID/Dialect/Zone accessible.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./internal/llmprovider/anthropiccompat/...`
Expected: FAIL (package missing).

- [ ] **Step 3: Implement `provider.go`**

Implement exact types/methods from Interfaces. Clear secret slice after copying token into header string? Copy token into string, then `clear(secret)` after building request. Update `architecture_test.go`.

- [ ] **Step 4: Run tests and gates**

Run: `go test -v -race ./internal/llmprovider/anthropiccompat/...`, `go test -run 'TestArchitecture|TestExternalImports' .`, `make lint`, `gofmt -l .`, `make tidy`. Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/llmprovider/anthropiccompat architecture_test.go
git commit -m "feat(anthropiccompat): add helloFresh router pass-through adapter"
```

---

### Task 6: `internal/llmengine` Routing, Pass-Through, Streaming, Request Logs, Health

**Files:**
- Create: `internal/llmengine/engine.go`, `internal/llmengine/routing.go`, `internal/llmengine/stream.go`, `internal/llmengine/errors.go`, `internal/llmengine/health.go`
- Tests: `internal/llmengine/engine_test.go`, `internal/llmengine/routing_test.go`, `internal/llmengine/stream_test.go`
- Modify: `architecture_test.go`

**Interfaces:**
- Produces (package `llmengine`, imports `internal/llmdomain`, `internal/httpkit`, `log/slog`, `net/http`, stdlib only):
  - Types:
    ```go
    type Target struct { ProviderID string; Model string }
    type Alias struct { Target Target; Fallbacks []Target }
    type Readiness struct {
        Version         string            `json:"version"`
        LLM             string            `json:"llm"`
        KeyStore        string            `json:"keystore"`
        DB              string            `json:"db"`
        LogWriteFailures uint64           `json:"log_write_failures"`
        ProvidersByZone map[string]int    `json:"providers_by_zone"`
    }
    type Config struct {
        Version     string
        DefaultZone llmdomain.Zone
        Zones       []llmdomain.Zone
        Providers   []llmdomain.Provider
        Aliases     map[llmdomain.Zone]map[string]Alias
        Logs        llmdomain.RequestLogStore
        ModelCache  llmdomain.ModelCacheStore
        Now         func() time.Time
        MaxBodyBytes int64
        Readiness   func() Readiness // optional; nil builds default healthy snapshot
    }
    func New(cfg Config) (*Engine, error)
    func (e *Engine) Handler() http.Handler
    func (e *Engine) Readiness() Readiness
    ```
  - `New` validates: unique provider IDs, every provider Zone in configured zones, `Logs`/`ModelCache` non-nil, `MaxBodyBytes > 0` (default 32 MiB), default `Now = time.Now`; every alias target/fallback provider exists in the alias's zone (cross-zone → error containing `"cross-zone"` / unknown provider error). `Readiness` defaults to `{Version, LLM:"ok", KeyStore:"unlocked", DB:"ok", LogWriteFailures: e.logs.LogWriteFailures(), ProvidersByZone: counts}`.
  - `Handler()` returns `http.ServeMux` with:
    - `GET /healthz` → 200 JSON `{"status":"ok"}`
    - `GET /readyz` → 200 (or 503 if `LLM != "ok"` or `DB != "ok"`) JSON `Readiness`
    - `POST /v1/messages`, `POST /z/{zone}/v1/messages`
    - `POST /v1/messages/count_tokens`, `POST /z/{zone}/v1/messages/count_tokens`
    - `GET /v1/models`, `GET /z/{zone}/v1/models`
  - Request handling (Anthropic error JSON helper `writeAnthropicError(w, status, typ, msg)` sets `Content-Type: application/json`; body `{"type":"error","error":{"type":"...","message":"..."}}`):
    - Zone: from path value `{zone}` (validate defined zone, else 404 `not_found_error` "unknown zone"); bare paths use `DefaultZone`; if empty → 400 `invalid_request_error` "zone required: use /z/<zone>/v1/... or set default_zone".
    - Body: `http.MaxBytesReader(w, r.Body, e.maxBodyBytes)`; read all; `*http.MaxBytesError` → 413 `invalid_request_error` "request body too large"; other read error → 400 `invalid_request_error` "invalid request body".
    - Extract top-level JSON `{"model": string}`: invalid JSON/missing/empty model → 400 `invalid_request_error` "request body must contain a model string". Do not call upstream.
    - Resolve model in zone: alias map hit → `Target`; else `llmdomain.ParseTarget(model)` (invalid format → 400 `invalid_request_error`); provider lookup: missing → 404 `not_found_error` "unknown provider"; provider in other zone → 403 `permission_error` "provider is not in this zone" (never dial).
    - Rewrite top-level JSON `model` to target.Model preserving all other fields (`map[string]json.RawMessage`); marshal.
    - `AttemptRequest{ProviderID: target.ProviderID, Model: target.Model, Zone: zone, Method: "POST", Path: "/v1/messages" or "/v1/messages/count_tokens", Header: r.Header.Clone(), Body: rewritten, RequestID: requestID(r), AttemptIndex: 0}`. `requestID` = incoming `X-Request-Id` if non-empty else random `req_` + 16-byte hex.
    - Call `provider.Messages(ctx, attempt)`:
      - `err != nil`: if `r.Context().Err() != nil` → log row (`FailureClass: FailureClientCanceled`, StatusCode 499? Use 499 or 0? Define StatusCode 499, FailureClass `client_canceled`) and return (client gone). Else log row (`StatusCode: 502, FailureClass: FailureTransient`) via `InsertRequestLog`; write 502 `api_error` "upstream request failed".
      - `resp.Failure != nil`: drain/close body; write upstream status (`resp.StatusCode`) with `Content-Type: application/json`; write body if it is non-empty JSON; else write Anthropic error with message "upstream error" and type mapped by class (`caller_fault` → `invalid_request_error`; `auth_invalid` → `authentication_error`; `rate_limit` → `rate_limit_error`; else `api_error`). Set `Cache-Control: no-store`, `X-Accel-Buffering: no`. Log attempt row (status, failure class, upstream request ID header `X-Request-Id`/`Request-Id`, token counts zero + `InputUnreported: true`, `OutputUnreported: true`, DurationMs, TTFTMs=DurationMs).
      - `resp.Failure == nil`: set `Cache-Control: no-store`, `X-Accel-Buffering: no`, `Content-Type` from upstream (default `application/json`). If `Content-Type` contains `text/event-stream`: `streamSSE(w, resp.Body)` forwards chunks with `http.Flusher` after each write, parses usage, returns `usage` + `truncatedMeta`; log row with status 200, FailureClass "", TTFTMs (time to first chunk from start), DurationMs, token counts from usage, `InputUnreported`/`OutputUnreported` flags. Else: read full body, parse JSON `usage`, write status 200 + body, log row similarly with TTFTMs = DurationMs (non-streaming). Always close `resp.Body`.
      - Logging helper: `e.logAttempt(ctx, entry)` calls `e.logs.InsertRequestLog(context.WithoutCancel(ctx), entry)`; on error `slog.Error("llm request log write failed", "error", err)` and return (never fail response).
  - `count_tokens`: same zone/body/model resolution & rewrite; if provider implements `llmdomain.CountTokensHandler` call `CountTokens(ctx, rewrittenBody)`; on error → 502 `api_error`; else write 200 JSON bytes with `Content-Type: application/json`; if provider doesn't implement → 501 `api_error` "count_tokens not supported"; no request_logs row.
  - `models`: zone resolution (GET, no body); for each provider in zone sorted by ID: load `ModelCache.ListModelCache(ctx, id)`; if empty and provider implements `ModelsLister`, call `ListModels(ctx)` (on error → 502 `api_error`), store via `ReplaceModelCache`; append rows `{"type":"model","id":"<providerID>/<modelID>","display_name":"<displayName or modelID>"}`; append alias rows for zone sorted by alias name `{"type":"model","id":"<alias>","display_name":"<alias> -> <target>"}`; response `{"data":[...],"has_more":false}`. On cache hit never call `ListModels`.
  - Usage parsing (stream.go):
    - SSE parser consumes `data: <json>` lines: `message_start` → `message.usage.{input_tokens,cache_read_input_tokens,cache_creation_input_tokens}`; `message_delta` → `usage.output_tokens`. Store raw int64s + presence flags (`inputSeen`, `outputSeen`); `inputUnreported = !inputSeen`, `outputUnreported = !outputSeen`.
    - Non-streaming JSON: unmarshal `{"usage":{"input_tokens":N,"cache_read_input_tokens":N,"cache_creation_input_tokens":N,"output_tokens":N}}`; same presence rule.
    - `streamSSE(w http.ResponseWriter, body io.ReadCloser) (sseResult, error)`: copy with 32 KiB buffer; flush after each read; feed bytes to line/SSE parser; on read EOF returns meta with `Truncated`? Slice 2 basic: if EOF without any `message_stop` data line → still return counts; spec stream termination checks are Slice 3. Return `streamResult{usage, ttftMs, err}`.
  - Layer rule in `architecture_test.go`: `goarch.Layer("llmengine", "internal/llmengine").MayOnlyImport("internal/llmdomain", "internal/httpkit")`.

- [ ] **Step 1: Write failing tests**

Create `internal/llmengine/stream_test.go` (package `llmengine`):
- `TestSSEUsageParsing`: feed `event: message_start\ndata: {"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":4,"cache_creation_input_tokens":2}}}\n\nevent: message_delta\ndata: {"type":"message_delta","usage":{"output_tokens":7}}\n\n` in small chunks through `flushWriter`/parser; assert input=10, cached=4, cacheWrite=2, output=7, unreported flags false. `TestSSEUsageMissingFlags`: stream without message_start/delta → `InputUnreported && OutputUnreported`.
- `TestParseNonStreamingUsage`: JSON with usage → counts; `{}` → both unreported.
- `TestStreamSSEForwardsAndFlushes`: `httptest.NewRecorder` (Flusher) with body reader emitting 2 chunks; assert exact bytes written, status, flush called (custom flusher wrapper if needed), ttft recorded >0.

Create `internal/llmengine/engine_test.go` with fake `Provider` (implements `Messages`, `ModelsLister`, `CountTokensHandler`), fake `RequestLogStore`/`ModelCacheStore` (in-memory) — use `llmstore`? No (engine must not import store; tests can define fakes implementing interfaces; simple in-memory fake with mutex + `Insert` slice; also test `LogWriteFailures` error path via failing logger).
Tests:
- `TestMessagesRewritesModelAndReturnsStream`: fake provider records `AttemptRequest`; returns 200 SSE body with usage; POST `/z/work/v1/messages` body `{"model":"hf/Smart","max_tokens":5,"messages":[{"role":"user","content":"hi"}],"stream":true}`; assert provider got `Model == "Smart"`, rewritten body has `"model":"Smart"` and keeps messages; response 200 + SSE bytes; log row: Zone work, Provider hf, Model Smart, StatusCode 200, FailureClass "", InputTokens 10, CachedInputTokens 4, CacheWriteTokens 2, OutputTokens 7, CostUSD nil, AttemptIndex 0; response headers `Cache-Control: no-store`, `X-Accel-Buffering: no`.
- `TestMessagesBareRouteUsesDefaultZone` + `TestMessagesBareRouteWithoutDefaultZoneReturns400` + `TestMessagesUnknownZoneReturns404` + `TestMessagesCrossZoneProviderReturns403` (provider `personal` while request `/z/work/...`) + `TestMessagesInvalidTargetReturns400` + `TestMessagesMalformedBody` (not JSON, missing model, non-string model → 400, provider not called) + `TestMessagesBodyTooLarge` (`MaxBodyBytes: 16`, larger body → 413, provider not called).
- `TestMessagesAliasResolution`: engine config alias `smart` → `hf/Smart`; request model `smart` → provider gets `Model "Smart"`, rewritten body model `Smart`.
- `TestMessagesUpstreamFailureLogsAndPassesStatus`: fake returns 429 `Failure{RateLimit, RetryAfter 5s}` + body `{"type":"error",...}`; response status 429, header `Retry-After` preserved if in Header, body passed; log row failure_class `rate_limit`.
- `TestMessagesMissingCredentialFailure`: fake provider returns 401 AuthInvalid (simulating secret missing); response 401 Anthropic error; log row auth_invalid; never returns 200.
- `TestMessagesProviderTransportError`: fake returns `errors.New("boom")`; response 502 JSON Anthropic error; log row status 502 failure_class transient.
- `TestLogInsertFailureDoesNotFailRequest`: failing RequestLogStore returns error; response still 200; `slog` error emitted (can ignore assertion or use custom handler).
- `TestCountTokensRoute`, `TestCountTokensUnsupportedProviderReturns501`.
- `TestModelsAggregatesCacheAndAliases`: fake ModelsLister returns 2 models; first GET `/z/work/v1/models` calls lister (call count 1), returns provider-prefixed rows + alias; second GET uses `ModelCache` (call count stays 1).
- `TestHealthAndReadyz`: `/healthz` 200 `{"status":"ok"}`; `/readyz` 200 JSON includes version, llm "ok", keystore "unlocked", db "ok", log_write_failures, providers_by_zone {"work":1}; with `Config.Readiness` returning LLM "degraded" → 503.
- `TestNewRejectsCrossZoneAliasAndDuplicateProviders`.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./internal/llmengine/...`
Expected: FAIL (package/types missing).

- [ ] **Step 3: Implement `internal/llmengine/*.go`**

Implement according to Interfaces. Keep functions small (CRAP ≤ 10): split zone/route/body/model resolution, error writer, SSE parser, log insertion into focused helpers. Update `architecture_test.go` with `llmengine` layer rule.

- [ ] **Step 4: Run tests and gates**

Run: `go test -v -race ./internal/llmengine/...`, `go test -run 'TestArchitecture|TestExternalImports' .`, `make lint`, `make crap`, `gofmt -l .`, `make tidy`. Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/llmengine architecture_test.go
git commit -m "feat(llmengine): add zone routing, pass-through streaming, logs and health"
```

---

### Task 7: `internal/llmcli` `serve` Command & Standalone `veronica-llm` Runtime

**Files:**
- Create: `internal/llmcli/serve.go`, `internal/llmcli/serve_test.go`
- Modify: `internal/llmcli/root.go`, `architecture_test.go`

**Interfaces:**
- Produces (package `llmcli`, additional imports allowed: `internal/httpkit`, `internal/osutil`, `internal/llmconfig`, `internal/llmengine`, `internal/llmprovider/anthropiccompat`):
  - `func NewRootCmd(version string) *cobra.Command` adds `newServeCmd(opts, version)` (`serve` subcommand).
  - `serve` command: `veronica-llm serve [--config <path>]?` — resolves `--config-dir` via existing global flags; loads `llm.yaml` from `paths.LLMConfig` (or optional `--config` override); fails closed on missing/corrupt config.
  - `type serveRuntime struct { Handler http.Handler; Close func() error; Addr string }` (unexported); `func buildServeRuntime(ctx context.Context, opts globalOptions, version string, configPath string) (*serveRuntime, error)` (`configPath == ""` uses `paths.LLMConfig`):
    1. `paths := resolvePaths(opts)`; `cfgPath := paths.LLMConfig`; if `configPath != ""` use it; `cfg, err := llmconfig.Load(cfgPath)`.
    2. `isLoopback, err := httpkit.IsLoopbackAddr(cfg.Server.Addr)`; if `!isLoopback` → `token, err := osutil.LoadGatewayToken(cfg.Server.GatewayTokenFile)`; error → refuse startup with clear message (`non-loopback bind requires gateway token` wrapping).
    3. `ks, err := newKeyStore(opts)`; `store, err := llmstore.Open(ctx, llmstore.Options{Path: paths.DB, KeyStore: ks})`; call `store.PruneRequestLogsByAge(ctx)` (log error via `slog.Error`, do not fail startup); on later error close store.
    4. Build providers sorted by ID from `cfg.Providers`: only `anthropiccompat` → `anthropiccompat.New(anthropiccompat.Config{ID: id, Zone: llmdomain.Zone(pc.Zone), BaseURL: pc.BaseURL, SecretKey: pc.Credential.Secret, SecretStore: store, StreamClient: newStreamingHTTPClient(), UnaryClient: newUnaryHTTPClient(), Now: time.Now})`.
    5. Convert aliases to `map[llmdomain.Zone]map[string]llmengine.Alias` using `llmdomain.ParseTarget`.
    6. Build `engine, err := llmengine.New(llmengine.Config{Version: version, DefaultZone: llmdomain.Zone(cfg.DefaultZone), Zones: cfg.ZoneList(), Providers: providers, Aliases: aliases, Logs: store, ModelCache: store, Now: time.Now, MaxBodyBytes: cfg.Server.MaxBodyBytes})`.
    7. `var handler http.Handler = engine.Handler()`; if `isLoopback` → `handler = httpkit.LoopbackGuard(handler)` else → `handler = httpkit.WithBearerAuth(handler, token)`.
    8. Return runtime with `Handler`, `Addr: cfg.Server.Addr`, `Close: store.Close`.
  - HTTP clients: `newStreamingHTTPClient()` = `&http.Client{Timeout: 0, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true, DisableCompression: true, ResponseHeaderTimeout: 90 * time.Second, MaxIdleConns: 100, MaxIdleConnsPerHost: 16, IdleConnTimeout: 90 * time.Second}}`; `newUnaryHTTPClient()` same transport with `Timeout: 15 * time.Second` and same `CheckRedirect`. (Build transport fresh per client? helper `newTransport()` returning clone settings.)
  - `serve` execution: `runServe(ctx context.Context, opts globalOptions, version string, cfgPathOverride string) error`:
    - Build runtime; `ln, err := net.Listen("tcp", runtime.Addr)`; `srv := &http.Server{Handler: runtime.Handler, ReadHeaderTimeout: 30 * time.Second, IdleTimeout: 5 * time.Minute}`; serve in goroutine; wait for `ctx.Done()` (cobra `cmd.Context()` won't be canceled on SIGINT unless `signal.NotifyContext` in `main`? In `serve.go`, use `signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)`; on signal call `srv.Shutdown` with 10s timeout, wait for goroutine; `defer runtime.Close()`).
    - For tests: expose `runServe` (unexported, tests in package `llmcli`) or test `buildServeRuntime` + `httptest.NewServer(runtime.Handler)` for handler flows.
- `architecture_test.go`: extend `llmcli` rule to `MayOnlyImport("internal/llmdomain", "internal/llmstore", "internal/secret", "internal/httpkit", "internal/osutil", "internal/llmconfig", "internal/llmengine", "internal/llmprovider/anthropiccompat")`.

- [ ] **Step 1: Write failing tests**

Add `internal/llmcli/serve_test.go` (package `llmcli`):
- `TestServeMissingLLMConfigFails`: `runCLI(t, "", "serve", "--config-dir", t.TempDir())` → error containing `llm.yaml`.
- `TestServeRefusesNonLoopbackWithoutGatewayToken`: write `llm.yaml` in temp dir with `server: {addr: "0.0.0.0:0"}`, zones work, provider hf (BaseURL `https://example.com`), `t.Setenv(osutil.GatewayTokenEnv, "")`; call `buildServeRuntime(t.Context(), globalOptions{configDir: dir}, "test", "")` and assert error containing `gateway token`.
- `TestServeRuntimeServesMessagesHealthAndModels`: start fake upstream `httptest.NewServer` implementing `/v1/messages` (captures auth/body, responds SSE with usage), `/v1/models` (returns 2 models, counts hits). Write `llm.yaml` with `zones: {work: {}}`, provider `hf` zone work base_url upstream.URL `credential: {secret: api_key}`, `server: {addr: "127.0.0.1:0"}`; create store via `openStore` (memory key? under test `newKeyStore` returns memory per call — problem: `buildServeRuntime` calls `newKeyStore(opts)` once and opens store; then test needs to store secret in that same store. Pass `--key-file` temp key file in `globalOptions{configDir: dir, keyFile: keyFile}` so separate `openStore` in test uses same KEK! Prepare key file 32 bytes 0600 in t.TempDir; use `globalOptions{configDir: dir, keyFile: keyPath}`; `st, _ := openStore(...)`; `st.PutSecret(ctx, "hf", "api_key", []byte("hf-token")); st.Close()`. Then `rt, err := buildServeRuntime(ctx, opts, "test", "")`; `ts := httptest.NewServer(rt.Handler)`; `POST /z/work/v1/messages` with body `{"model":"hf/Smart","messages":[],"stream":true}`; assert 200, upstream saw Bearer hf-token and model `Smart`, body contains SSE data, `Cache-Control: no-store`; `GET /healthz` → 200; `GET /readyz` → 200 JSON has `"llm":"ok"`, `"providers_by_zone":{"work":1}`; `GET /z/work/v1/models` → 200 with `"hf/Fast"`/`"hf/Smart"`; second call hits upstream models only once; request log row exists via `openStore`? Re-open store (same key file) and check `RecentRequestLogs` has row with provider hf model Smart status 200.
  - `TestServeLoopbackGuardRejectsEvilHost`: using runtime handler `httptest.NewRequest` with `Host: evil.com` → 403.
- `TestServeBuildRuntimeRejectsCorruptConfig`: corrupt `llm.yaml` → error.
- `TestHTTPClientSettings`: `newStreamingHTTPClient()` has `Timeout == 0`, Redirect returns `http.ErrUseLastResponse`, transport `DisableCompression`, `ForceAttemptHTTP2`, `ResponseHeaderTimeout == 90*time.Second`; `newUnaryHTTPClient()` Timeout 15s.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./internal/llmcli/...`
Expected: FAIL (undefined serve symbols).

- [ ] **Step 3: Implement `internal/llmcli/serve.go` and wire `serve` into `NewRootCmd`**

Implement according to Interfaces. Keep functions small; use `slog.Error` for non-fatal prune/log-write errors. Update `architecture_test.go`.

- [ ] **Step 4: Run tests and gates**

Run: `go test -v -race ./internal/llmcli/... ./cmd/veronica-llm/...`, `go test -run 'TestArchitecture|TestExternalImports' .`, `make test`, `make crap`, `make lint`, `gofmt -l .`, `make tidy`. Expected: PASS; `go.mod` unchanged.

- [ ] **Step 5: Commit**

```bash
git add internal/llmcli architecture_test.go
git commit -m "feat(llmcli): add veronica-llm serve runtime on loopback"
```

---

### Task 8: Architecture Rules & Final Slice 2 Verification

**Files:**
- Verify/modify: `architecture_test.go`

**Interfaces:**
- Confirms layer rules for all new packages: `osutil` (`MayOnlyImport()`), `auth` (`domain`, `osutil`), `llmconfig` (`llmdomain`), `anthropiccompat` (`llmdomain`, `httpkit`), `llmengine` (`llmdomain`, `httpkit`), `llmcli` (existing + `httpkit`, `osutil`, `llmconfig`, `llmengine`, `llmprovider/anthropiccompat`).
- Confirms no new restricted external imports (`TestExternalImports`).

- [ ] **Step 1: Verify all layer rules are present** (they should have been added per task; add any missing rule only if absent, in this commit `test: add architecture layers for slice 2 packages`).
- [ ] **Step 2: Run full gates**
  - `go test -run 'TestArchitecture|TestExternalImports' .`
  - `make test`
  - `make crap`
  - `make lint`
  - `make tidy`
  - `gofmt -l .`
  Expected: all pass; if nothing changed, report verified no-op without an empty commit.
- [ ] **Step 3: Commit if modified** `test: add architecture layers for slice 2 packages`.

---

## Notes for Later Slices

- Slice 3 adds `FailurePolicy` execution (retries/fallbacks/cooldowns/zone tokens), preamble buffer, per-read idle timeout, `AttemptAbort`, OpenCode Go, GitHub Copilot, and SSRF-safe dialer in `httpkit`.
- Slice 4 adds `/control/v1/*` HTTP/SSE API, `internal/llmclient`, `internal/llmtui`, `login copilot`, `token`/`cooldown`/`doctor` CLI.
- Slice 5 adds unified `cmd/veronica` outer mux, `internal/llmmeta` (`veronica_llm_*`), `SIGUSR2` drain/SQLite overlap e2e, and switches `veronica-llm serve` / unified to `internal/supervisor`.
- Do not add a second SQLite migration before making migration backups WAL-consistent (deferred from final review).
