# Veronica LLM Foundation (Slice 0 + Slice 1) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Land the zero-behavior-change Veronica seams (`internal/httpkit`, `internal/supervisor`, `internal/mcpapp`, `internal/envclean`), external-import guards, encrypted cross-platform secrets (`internal/secret`), SQLite state (`internal/llmstore`), and the `veronica-llm secret` CLI so later slices build on a rock-solid, tested foundation.

**Architecture:** Plan 1 of 6 for the `veronica-llm` spec (`Slice 0` seams + `Slice 1` secrets/store). Everything uses stdlib `net/http`, `modernc.org/sqlite` isolated to `internal/llmstore`, envelope AEAD (`XChaCha20-Poly1305`) with a cross-platform `KeyStore`, and kept-strict YAML/DB boundaries without touching `config.yaml`, `auth.json`, or the live `:9090` MCP daemon.

**Tech Stack:** Go `1.26.1` (local toolchain `1.27.5` works), `modernc.org/sqlite` + `modernc.org/libc`, `golang.org/x/crypto/chacha20poly1305`, `golang.org/x/term`, `lds.li/keychain` (darwin), `zalando/go-keyring` (linux + darwin opt-in), `gopkg.in/yaml.v3`, `spf13/cobra`, `golang.org/x/tools/go/packages` (test-only guard).

**Spec:** `/Users/mark.fenderov/dev/private/veronica/docs/superpowers/specs/2026-12-24-veronica-llm-design.md`

## Global Constraints

- Go `1.26.1` in `go.mod`; zero Python; zero CGO; zero vendor LLM SDKs.
- `make test` (`go test -v -race -shuffle=on ./...`), `make crap` (`CRAP <= 10` on every non-test function), `make lint`, `make tidy` (`go mod tidy --diff` empty) must pass after every task.
- Tests follow `.golangci.yml`: `t.Context()`, `t.TempDir()`, `t.Setenv()`, `t.Chdir()`, no `time.Sleep`, no `fmt.Print*`, fake clocks/injected URLs instead of globals.
- `veronica-mcp` behavior and files (`config.yaml`, `auth.json`, `veronica.pid`, `:9090`, fd 3/4 contract) stay untouched; no live `:9090` daemon restarts.
- Only `internal/llmstore` imports `modernc.org/sqlite`; only `internal/envclean` and `internal/llmstore` import `modernc.org/libc`; only `internal/transport`, `internal/client`, `internal/llmmeta`, `internal/mcpapp` import `mark3labs/mcp-go`.
- `internal/llmdomain` has zero internal imports; `internal/llmstore` and `internal/llmengine` depend on `llmdomain` repository interfaces, never concrete types.
- Secrets are never passed in `argv`, never printed, never stored plaintext; `llm.db`, `llm.db-wal`, `llm.db-shm`, `llm.db-journal`, key files, and pidfiles are mode `0600`; directories are `0700`.
- No `context.Background()` in production code (`context.WithoutCancel` / request contexts only); no package-level mutable globals.
- Commit messages use Conventional Commits and include `[AI_Code]` only if targeting a PR (this repo uses Conventional Commits; see existing `git log`).

## Review Focus

1. **Malformed environment entry without `=` (DLP/launcher crash):** `env -i` / DLP tools can inject an env entry lacking `=`; importing `internal/envclean` before `modernc.org/sqlite` must prevent `modernc.org/libc`'s `os.Exit(1)` `TODOTODO`. Tested in Task 9 `TestSQLiteSurvivesMalformedEnv`.
2. **Wrong-AAD ciphertext swap between secret rows:** swapping `secrets.blob` between `(providerA, keyA)` and `(providerB, keyB)` or altering `crypto_meta.key_id` must fail closed on decrypt. Tested in Task 8 `TestSecretAADChangesWithRowIdentity` and Task 9 `TestSecretRowSwapFails`.
3. **`llm.db` SQLite sidecar permissions (`-wal`, `-shm`):** after opening in WAL mode, `llm.db-wal` and `llm.db-shm` must be `0600` (SQLite copies creation mode only at creation time). Tested in Task 9 `TestStoreSidecarsAre0600`.
4. **`secret.Value` leaking through `slog`, `fmt`, or `encoding/json`:** logging/formatting/marshaling the wrapper or a denylisted slog attr must never expose raw bytes. Tested in Task 8 `TestValueRedactsAllFormats` and `TestRedactAttrDenylist`.
5. **`--key-file` traversal / symlink escape / loose permissions:** `ReadKeyFile` must use `os.OpenRoot`, reject symlink escapes, reject wrong lengths, and reject group/world-readable files. Tested in Task 8 `TestReadKeyFileRejectsSymlinkEscape` and `TestReadKeyFileRejectsLooseMode`.

---

### Task 1: External Import Architecture Guard

**Files:**
- Create: `architecture_imports_test.go`

**Interfaces:**
- Consumes: `golang.org/x/tools/go/packages` (already in `go.mod`).
- Produces: `externalImportRules`, `TestExternalImports(t *testing.T)`, `checkExternalImports(pkgs []*packages.Package, allowed map[string][]string) []string`, `normalizePackagePath(pkgPath, pkgID string) string`.

- [ ] **Step 1: Write the failing tests**

Create `architecture_imports_test.go` (package `main`):

```go
package main

import (
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

var externalImportRules = map[string][]string{
	"modernc.org/sqlite": {"github.com/mfenderov/veronica/internal/llmstore"},
	"modernc.org/libc": {
		"github.com/mfenderov/veronica/internal/envclean",
		"github.com/mfenderov/veronica/internal/llmstore",
	},
	"github.com/mark3labs/mcp-go": {
		"github.com/mfenderov/veronica/internal/transport",
		"github.com/mfenderov/veronica/internal/client",
		"github.com/mfenderov/veronica/internal/llmmeta",
		"github.com/mfenderov/veronica/internal/mcpapp",
	},
}

func TestCheckExternalImportsFlagsViolation(t *testing.T) {
	t.Parallel()
	pkgs := []*packages.Package{{
		ID:      "github.com/mfenderov/veronica/internal/config",
		PkgPath: "github.com/mfenderov/veronica/internal/config",
		Imports: map[string]*packages.Package{"modernc.org/sqlite": {}},
	}}
	got := checkExternalImports(pkgs, externalImportRules)
	if len(got) != 1 || !strings.Contains(got[0], "modernc.org/sqlite") {
		t.Fatalf("violations = %v, want one modernc.org/sqlite violation", got)
	}
}

func TestCheckExternalImportsAllowsListedImporter(t *testing.T) {
	t.Parallel()
	pkgs := []*packages.Package{{
		ID:      "github.com/mfenderov/veronica/internal/llmstore",
		PkgPath: "github.com/mfenderov/veronica/internal/llmstore",
		Imports: map[string]*packages.Package{"modernc.org/sqlite": {}, "modernc.org/libc": {}},
	}}
	if got := checkExternalImports(pkgs, externalImportRules); len(got) != 0 {
		t.Fatalf("violations = %v, want none", got)
	}
}

func TestCheckExternalImportsNormalizesTestVariantIDs(t *testing.T) {
	t.Parallel()
	pkgs := []*packages.Package{{
		ID:      "github.com/mfenderov/veronica/internal/llmengine [github.com/mfenderov/veronica/internal/llmengine.test]",
		PkgPath: "github.com/mfenderov/veronica/internal/llmengine_test",
		Imports: map[string]*packages.Package{"github.com/mark3labs/mcp-go": {}},
	}}
	got := checkExternalImports(pkgs, externalImportRules)
	if len(got) != 1 || !strings.Contains(got[0], "mark3labs/mcp-go") {
		t.Fatalf("violations = %v, want one mcp-go violation", got)
	}
}

func TestExternalImports(t *testing.T) {
	t.Parallel()
	cfg := &packages.Config{
		Mode:  packages.NeedName | packages.NeedImports,
		Tests: true,
		Dir:   ".",
	}
	pkgs, err := packages.Load(cfg, "./...")
	if err != nil {
		t.Fatalf("packages.Load: %v", err)
	}
	if len(pkgs) == 0 {
		t.Fatal("packages.Load returned no packages")
	}
	for _, p := range pkgs {
		for _, e := range p.Errors {
			t.Errorf("package %s: %v", p.ID, e)
		}
	}
	for _, v := range checkExternalImports(pkgs, externalImportRules) {
		t.Error(v)
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test -run 'TestCheckExternalImports|TestExternalImports' .`
Expected: FAIL with `undefined: checkExternalImports`.

- [ ] **Step 3: Implement the guard helper**

Add to `architecture_imports_test.go`:

```go
func normalizePackagePath(pkgPath, pkgID string) string {
	if pkgPath != "" {
		return strings.TrimSuffix(pkgPath, "_test")
	}
	base, _, _ := strings.Cut(pkgID, " [")
	return strings.TrimSuffix(base, "_test")
}

func checkExternalImports(pkgs []*packages.Package, allowed map[string][]string) []string {
	var violations []string
	for _, p := range pkgs {
		importer := normalizePackagePath(p.PkgPath, p.ID)
		for imp := range p.Imports {
			allowList, restricted := allowed[imp]
			if !restricted {
				continue
			}
			if !slices.Contains(allowList, importer) {
				violations = append(violations, importer+" must not import "+imp)
			}
		}
	}
	return violations
}
```

Add `"slices"` to imports if not present. Keep `TestArchitecture` in `architecture_test.go` untouched for internal layers (new layers added in Task 11).

- [ ] **Step 4: Run test to verify it passes**

Run: `go test -run 'TestCheckExternalImports|TestExternalImports' .`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add architecture_imports_test.go
git commit -m "test: add external import architecture guard"
```

---

### Task 2: Characterization Tests for MCP Startup, `Config.Save()`, and `SIGUSR2`

**Files:**
- Modify: `internal/config/config_test.go`
- Create: `cmd/veronica/characterization_test.go`

**Interfaces:**
- Consumes: `config.Load`, `config.Config.Save`, `cmd/veronica.setupApp`, existing `TestSpawnWorkerReadyAndArgs`, `TestSpawnWorkerPassesSharedListenerFD`, `TestServeHTTPServesInheritedListenerAndKeepsSharedSocketOpen`, `TestPidFilePathBesideConfig`, and `e2e/zero_downtime_e2e_test.go`.
- Produces: characterization tests pinning current permissive `config.Load` / `Save` / startup behavior before refactoring.

- [ ] **Step 1: Write characterization tests**

Append to `internal/config/config_test.go`:

```go
func TestConfigLoadIgnoresUnknownKeys(t *testing.T) {
	t.Parallel()
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	data := []byte("unknown_top_key: 123\nserver:\n  addr: 127.0.0.1:9999\n")
	if err := os.WriteFile(cfgPath, data, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("Load with unknown key errored: %v", err)
	}
	if cfg.Server.Addr != "127.0.0.1:9999" {
		t.Fatalf("addr = %q, want 127.0.0.1:9999", cfg.Server.Addr)
	}
}

func TestConfigSaveIsAtomicAndPrivate(t *testing.T) {
	t.Parallel()
	cfgPath := filepath.Join(t.TempDir(), "nested", "config.yaml")
	if err := config.DefaultConfig().Save(cfgPath); err != nil {
		t.Fatalf("Save: %v", err)
	}
	info, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 600", info.Mode().Perm())
	}
	if _, err := os.Stat(cfgPath + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("tmp file remained after Save: %v", err)
	}
}
```

Create `cmd/veronica/characterization_test.go` (package `main`):

```go
package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mfenderov/veronica/internal/config"
)

func TestSetupAppPersistsDefaultConfig(t *testing.T) {
	t.Parallel()
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if _, err := setupApp(cfgPath); err != nil {
		t.Fatalf("setupApp: %v", err)
	}
	info, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatalf("Stat seeded config: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("seeded config mode = %o, want 600", info.Mode().Perm())
	}
	loaded, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("Load seeded config: %v", err)
	}
	if _, ok := loaded.GetModule("mark42"); !ok {
		t.Fatal("expected seeded mark42 module")
	}
}
```

Do not duplicate existing tests: `TestSpawnWorkerReadyAndArgs`, `TestSpawnWorkerPassesSharedListenerFD`, `TestServeHTTPServesInheritedListenerAndKeepsSharedSocketOpen`, `TestPidFilePathBesideConfig`, and `e2e/zero_downtime_e2e_test.go` already lock fd 3 (`VERONICA_READY_FD=3`), fd 4 (`VERONICA_LISTENER_FD=4`), and `SIGUSR2` handoff; keep them green in Tasks 4–6.

- [ ] **Step 2: Run tests**

Run: `go test ./internal/config/... ./cmd/veronica/...`
Expected: PASS (characterization tests pin existing behavior). If `TestSetupAppPersistsDefaultConfig` fails because `setupApp` does not persist, stop and report — do not change behavior.

- [ ] **Step 3: Commit**

```bash
git add internal/config/config_test.go cmd/veronica/characterization_test.go
git commit -m "test: characterize mcp config persistence and startup"
```

---

### Task 3: `internal/envclean`

**Files:**
- Create: `internal/envclean/envclean.go`, `internal/envclean/envclean_test.go`
- Modify: `go.mod`, `go.sum`

**Interfaces:**
- Consumes: `modernc.org/libc.SetEnviron`.
- Produces: `envclean.WellFormed(env []string) []string`; package `init()` calls `libc.SetEnviron(nil, WellFormed(os.Environ()))`.

- [ ] **Step 1: Add dependency**

Run: `go get modernc.org/libc@latest`
Expected: `go.mod` lists `modernc.org/libc` (Task 9 must align `modernc.org/sqlite` to the compatible version).

- [ ] **Step 2: Write failing tests**

Create `internal/envclean/envclean_test.go` (package `envclean`):

```go
package envclean

import (
	"slices"
	"testing"
)

func TestWellFormed(t *testing.T) {
	t.Parallel()
	in := []string{"PATH=/bin", "hains/MacSec/libesafenet.dylib", "", "=C:=C:\\x", "EMPTY=", "A=b=c"}
	want := []string{"PATH=/bin", "=C:=C:\\x", "EMPTY=", "A=b=c"}
	if got := WellFormed(in); !slices.Equal(got, want) {
		t.Fatalf("WellFormed(%q) = %q, want %q", in, got, want)
	}
}

func TestWellFormedDoesNotMutateInput(t *testing.T) {
	t.Parallel()
	in := []string{"BROKEN", "HOME=/tmp"}
	_ = WellFormed(in)
	if !slices.Equal(in, []string{"BROKEN", "HOME=/tmp"}) {
		t.Fatalf("input mutated: %q", in)
	}
}
```

- [ ] **Step 3: Run test to verify it fails**

Run: `go test ./internal/envclean/...`
Expected: FAIL (package does not exist / `undefined: WellFormed`).

- [ ] **Step 4: Implement `internal/envclean/envclean.go`**

```go
// Package envclean removes malformed entries (entries without "=") from the
// environment copy that modernc.org/libc reads, preventing libc's getenv from
// calling os.Exit(1) on macOS/Windows/BSD.
package envclean

import (
	"os"
	"strings"

	"modernc.org/libc"
)

// init runs before any caller uses modernc.org/libc and before any goroutine
// starts, so libc's environment copy is taken once here.
func init() {
	libc.SetEnviron(nil, WellFormed(os.Environ()))
}

// WellFormed returns env without entries that do not contain "=".
// Entries whose name is empty after a leading "=" (Windows' "=C:=C:\...")
// contain "=" and are kept.
func WellFormed(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if strings.Contains(kv, "=") {
			out = append(out, kv)
		}
	}
	return out
}
```

- [ ] **Step 5: Run test to verify it passes**

Run: `go test -v ./internal/envclean/...`
Expected: PASS.

- [ ] **Step 6: Commit**

```bash
git add internal/envclean go.mod go.sum
git commit -m "feat(envclean): sanitize malformed env before modernc libc init"
```

---

### Task 4: `internal/httpkit` (Shared Bearer Auth & Listener Helpers)

**Files:**
- Create: `internal/httpkit/bearer.go`, `internal/httpkit/listener_unix.go`, `internal/httpkit/listener_other.go`, `internal/httpkit/listener_fd.go`, `internal/httpkit/bearer_test.go`, `internal/httpkit/listener_test.go`
- Delete: `internal/transport/auth.go`, `internal/transport/listener_fd.go`, `internal/transport/listener_unix.go`, `internal/transport/listener_other.go`
- Create: `internal/transport/httpkit_aliases.go` (thin re-exports so existing `transport.*` callers and tests keep working)
- Modify: `go.mod`? No new deps.

**Interfaces:**
- Produces:
  - `httpkit.WithBearerAuth(next http.Handler, token string) http.Handler`
  - `httpkit.ListenReusePort(addr string) (net.Listener, error)`
  - `httpkit.ListenerFromFD(fd int) (net.Listener, error)`
- Consumes (by `internal/transport` aliases): all existing `transport.WithBearerAuth` / `transport.ListenReusePort` / `transport.ListenerFromFD` callers unchanged (including `e2e/gateway_e2e_test.go:433`).

- [ ] **Step 1: Write failing tests in `internal/httpkit`**

Copy `internal/transport/auth_test.go` into `internal/httpkit/bearer_test.go` (package `httpkit_test`, change `transport.WithBearerAuth` → `httpkit.WithBearerAuth`). Copy `TestListenerFromFDInvalidFD`, `TestListenerFromFDServes`, `TestListenerFromFDCloseKeepsSharedSocketServing`, `TestListenReusePortSameAddress`, `TestListenReusePortClosingOneLeavesOtherServing` from `internal/transport/listener_test.go` into `internal/httpkit/listener_test.go` (package `httpkit_test`, `transport.X` → `httpkit.X`). Add `TestListenReusePortBadAddrReturnsError`:

```go
func TestListenReusePortBadAddrReturnsError(t *testing.T) {
	t.Parallel()
	if _, err := httpkit.ListenReusePort("127.0.0.1:not-a-port"); err == nil {
		t.Fatal("expected error for invalid address")
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/httpkit/...`
Expected: FAIL (undefined `httpkit`).

- [ ] **Step 3: Implement `internal/httpkit` files**

Move contents of `internal/transport/auth.go`, `listener_fd.go`, `listener_unix.go`, `listener_other.go` into `internal/httpkit/` with `package httpkit` (comments preserved; `listener_unix.go` keeps `//go:build linux || darwin`; `listener_other.go` keeps its negation build tag). Check `internal/transport/listener_darwin.go` and `listener_linux.go` define `soReusePort` — move those constants into `internal/httpkit/listener_darwin.go` and `listener_linux.go` (package `httpkit`) and delete the originals.

Create `internal/transport/httpkit_aliases.go`:

```go
package transport

import (
	"net"
	"net/http"

	"github.com/mfenderov/veronica/internal/httpkit"
)

// WithBearerAuth delegates to httpkit.WithBearerAuth.
func WithBearerAuth(next http.Handler, token string) http.Handler {
	return httpkit.WithBearerAuth(next, token)
}

// ListenReusePort delegates to httpkit.ListenReusePort.
func ListenReusePort(addr string) (net.Listener, error) {
	return httpkit.ListenReusePort(addr)
}

// ListenerFromFD delegates to httpkit.ListenerFromFD.
func ListenerFromFD(fd int) (net.Listener, error) {
	return httpkit.ListenerFromFD(fd)
}
```

Delete the moved files from `internal/transport`. Keep `internal/transport/auth_test.go` and `listener_test.go` (they now exercise the thin delegates and `UpstreamServer`).

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test ./internal/httpkit/... ./internal/transport/...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/httpkit internal/transport go.mod go.sum
git commit -m "refactor(httpkit): extract mcp-go-free bearer and listener helpers"
```

---

### Task 5: `internal/supervisor` Extraction (Zero Behavior Change)

**Files:**
- Create: `internal/supervisor/supervisor.go`, `internal/supervisor/pidlock.go`, `internal/supervisor/worker.go`, `internal/supervisor/workerfd.go`, `internal/supervisor/conn_tracker.go`, `internal/supervisor/supervisor_test.go`, `internal/supervisor/conn_tracker_test.go`, `internal/supervisor/workerfd_test.go`
- Modify: `cmd/veronica/main.go`, `cmd/veronica/supervisor.go` (shrink), `cmd/veronica/upgrade.go`, `cmd/veronica/main_test.go`, `cmd/veronica/supervisor_test.go`
- Delete: `cmd/veronica/conn_tracker.go`

**Interfaces:**
- Produces (in `internal/supervisor`):
  - `const ReadyFDEnv = "VERONICA_READY_FD"`, `ListenerFDEnv = "VERONICA_LISTENER_FD"`
  - `type Config struct { ListenAddr string; PidPath string; ExecPath string; WorkerArgs []string; ReadyTimeout time.Duration; DrainTimeout time.Duration; RestartDelay time.Duration; Signals <-chan os.Signal }`
  - `func Run(cfg Config) error`
  - `func PidFilePath(configPath, pidFileName string) (string, error)`
  - `func AcquirePidLock(path string) (*PidLock, error)`, `(*PidLock).WritePID(pid int) error`, `(*PidLock).Release() error`
  - `func PidLockHeld(path string) (bool, error)`, `func ReadPID(path string) (int, error)`
  - `func ResolveWorkerExecPath() (string, error)`, `func ResolveExecutablePath(arg0 string, lookPath func(string) (string, error), abs func(string) (string, error)) (string, error)`
  - `type WorkerProc struct { PID int; Ready <-chan struct{}; ReadyDone <-chan struct{}; Exited <-chan struct{}; Signal func(os.Signal) error }`
  - `func SpawnWorker(execPath string, workerArgs []string, listener *os.File) (*WorkerProc, error)` (still passes `ExtraFiles[0]` fd 3 = ready pipe, `VERONICA_READY_FD=3`; `ExtraFiles[1]` fd 4 = listener, `VERONICA_LISTENER_FD=4`; own process group `Setpgid: true`)
  - `func MarkInheritedFDsCloseOnExec()`, `func WorkerListener(addr string) (net.Listener, error)`, `func NotifyReady() error`, `func WatchParentLoss() <-chan struct{}`
  - `type ConnTracker struct { ... }`, `func NewConnTracker() *ConnTracker`, `(*ConnTracker).ConnState(conn net.Conn, state http.ConnState)`, `(*ConnTracker).WaitIdle(ctx context.Context) error`
- `internal/supervisor` imports **only** stdlib + `internal/httpkit`.
- `cmd/veronica` keeps: `runSupervisor(cfgPath string)` loading config (to get `cfg.Server.Addr`), resolving `pidPath := supervisor.PidFilePath(cfgPath, "veronica.pid")`, `execPath := supervisor.ResolveWorkerExecPath()`, then calling `supervisor.Run(supervisor.Config{ListenAddr: cfg.Server.Addr, PidPath: pidPath, ExecPath: execPath, WorkerArgs: []string{"serve", "--worker", "--config", cfgPath}, ReadyTimeout: 60 * time.Second, DrainTimeout: 15 * time.Second, RestartDelay: time.Second})`.

- [ ] **Step 1: Write failing tests for the new package**

Move the existing `cmd/veronica/supervisor_test.go` and `cmd/veronica/conn_tracker_test.go` into `internal/supervisor/` (package `supervisor`), renaming symbols to their exported counterparts (`pidLock` → `PidLock`, `acquirePidLock` → `AcquirePidLock`, `pidLockHeld` → `PidLockHeld`, `readPidFile` → `ReadPID`, `pidFilePath` → `PidFilePath` with explicit `"veronica.pid"` arg, `spawnWorker` → `SpawnWorker` with `workerArgs` slice, `resolveExecutablePath` → `ResolveExecutablePath`, `connTracker` → `ConnTracker`, `newConnTracker` → `NewConnTracker`). Move `TestWorkerListener*`, `TestNotifyReady*`, `TestMarkInheritedFDsCloseOnExec*` from `cmd/veronica/main_test.go` into `internal/supervisor/workerfd_test.go` (calling `supervisor.*` equivalents, e.g. `WorkerListener`, `NotifyReady`, `MarkInheritedFDsCloseOnExec`), and `TestWatchParentLossNoopsWithoutReadyEnv` into `workerfd_test.go`.

Keep `TestPidFilePathBesideConfig` / `TestPidFilePathDefaultConfig` behavior by asserting `PidFilePath("/tmp/x/config.yaml", "veronica.pid") == "/tmp/x/veronica.pid"`.

Add a supervisor `Run` contract test `TestRunWritesPidfileReleasesOnShutdown` using a stub worker executable (reuse `writeWorkerScript` helper from moved tests): start `Run` in a goroutine with a free loopback listener address and temp pid path; wait for pidfile to contain a PID; send `syscall.SIGTERM` via `Signals` channel; assert `Run` returns `nil` and pidfile is removed.

- [ ] **Step 2: Run test to verify failure**

Run: `go test ./internal/supervisor/...`
Expected: FAIL (undefined package/symbols).

- [ ] **Step 3: Implement `internal/supervisor`**

Move and adapt:
- `pidlock.go`: `PidFilePath`, `PidLock`, `AcquirePidLock`, `flockExclusiveRetry`, `pidLockHeldError`, `WritePID`, `Release`, `PidLockHeld`, `ReadPID`.
- `worker.go`: `WorkerProc`, `SpawnWorker` (uses `exec.CommandContext`? keep `exec.Command(execPath, workerArgs...)` with `cmd.Stdin = lifeR`, stdout/stderr passthrough, `Setpgid: true`), `watchReady`, `resolveWorkerExecPath`, `resolveExecutablePath`, `killWorker`, `stopWorker`, `waitReady`, `readyAfterExit`, `waitExited`, `waitExitedFor`.
- `workerfd.go`: `ReadyFDEnv`, `ListenerFDEnv`, `MarkInheritedFDsCloseOnExec`, `inheritedFD`, `NotifyReady`, `WatchParentLoss`, `WorkerListener` (calls `httpkit.ListenerFromFD` / `httpkit.ListenReusePort`).
- `conn_tracker.go`: `ConnTracker`, `NewConnTracker`, `ConnState`, `isBusyConnState`, `WaitIdle`.
- `supervisor.go`: `Config`, `Run`, `duplicateListenerFile`, `runSupervisorLoop`, `signalRelay`, `superviseLoop`, `handoff`, `stopActiveOnShutdown`, `restartWorker`, `waitDelay`, `launchWorker`, `isClosed`, `logWorkerReady`, `isShutdownSignal`. `Run` acquires `PidLock` at `cfg.PidPath`, writes PID, binds `httpkit.ListenReusePort(cfg.ListenAddr)`, duplicates listener file, installs signal handler if `cfg.Signals == nil` (`signal.Notify(ch, syscall.SIGUSR2, syscall.SIGINT, syscall.SIGTERM)`), and runs loop. `launchWorker` calls `cfg.spawn` or default `SpawnWorker(cfg.ExecPath, cfg.WorkerArgs, listenerFile)`.
- Keep logs identical (`[veronica] ...` via `fmt.Printf`) to preserve behavior.

- [ ] **Step 4: Rewire `cmd/veronica`**

- `cmd/veronica/main.go`: remove moved helpers (`readyFDEnv`, `listenerFDEnv`, `watchParentLoss`, `workerListener`, `markInheritedFDsCloseOnExec`, `inheritedFD`, `notifyReady`); call `supervisor.MarkInheritedFDsCloseOnExec()` in `main()`, `supervisor.WatchParentLoss()` in `serveHTTP`, `supervisor.WorkerListener(addr)` and `supervisor.NotifyReady()` in `serveHTTP`, and use `supervisor.NewConnTracker()` in `runHTTPServer`/`serveHTTP`.
- `cmd/veronica/supervisor.go`: replace with only `runSupervisor(cfgPath string) error` that loads config, resolves pid path/exec path, and calls `supervisor.Run(...)` with the values above. Delete `cmd/veronica/conn_tracker.go`.
- `cmd/veronica/upgrade.go`: `runUpgrade` calls `supervisor.PidFilePath(cfgPath, "veronica.pid")`, `supervisor.PidLockHeld`, `supervisor.ReadPID`.
- Update `cmd/veronica/main_test.go` and `cmd/veronica/supervisor_test.go` to remove moved tests and use `supervisor.*` where still tested at HTTP layer.

- [ ] **Step 5: Run tests and e2e**

Run: `go test ./internal/supervisor/... ./cmd/veronica/... ./e2e/...`
Expected: PASS — especially `TestSpawnWorkerPassesSharedListenerFD`, `TestServeHTTPServesInheritedListenerAndKeepsSharedSocketOpen`, and `e2e/zero_downtime_e2e_test.go` (fd 3/4 contract and `SIGUSR2` handoff unchanged).

- [ ] **Step 6: Commit**

```bash
git add internal/supervisor cmd/veronica
git commit -m "refactor(supervisor): extract supervisor and worker fd helpers"
```

---

### Task 6: `internal/mcpapp` Extraction (Zero Behavior Change)

**Files:**
- Create: `internal/mcpapp/` (move almost all of `cmd/veronica/main.go`, `service.go`, `upgrade.go` and their tests here)
- Modify: `cmd/veronica/main.go` (thin entrypoint)
- Delete: `cmd/veronica/service.go`, `cmd/veronica/upgrade.go`, moved tests from `cmd/veronica/`

**Interfaces:**
- Produces (in `internal/mcpapp`):
  - `func NewRootCmd(version string) *cobra.Command` (existing MCP commands: `serve`, `upgrade`, `list`, `version`, `tui`, `doctor`, `install-service`; hidden `serve --worker` kept)
  - `func NewServeCmd() *cobra.Command`, `NewUpgradeCmd() *cobra.Command`, `NewListCmd() *cobra.Command`, `NewVersionCmd(version string) *cobra.Command`, `NewTUICmd() *cobra.Command`, `NewDoctorCmd() *cobra.Command`, `NewInstallServiceCmd() *cobra.Command` (exported so unified `cmd/veronica` can reuse them in Slice 5)
  - Internal helpers keep existing names (`setupApp`, `runServer`, `registerMetaTools`, `populateDefaultModules`, `runDoctor`, `runTUI`, etc.) with `Version` passed into `newServeCmd(version)` / `runServer` as needed.
- `cmd/veronica/main.go` becomes:

```go
package main

import (
	"fmt"
	"os"

	"github.com/mfenderov/veronica/internal/mcpapp"
	"github.com/mfenderov/veronica/internal/supervisor"
)

// Version is the current release version of Veronica.
var Version = "0.1.0"

func main() {
	supervisor.MarkInheritedFDsCloseOnExec()
	rootCmd := mcpapp.NewRootCmd(Version)
	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
```

- `-X main.Version=...` ldflags keep working because `main.Version` stays in `cmd/veronica/main.go`.

- [ ] **Step 1: Write failing test for exported command constructors**

Create `internal/mcpapp/cmd_test.go` (package `mcpapp`):

```go
package mcpapp

import "testing"

func TestNewRootCmdSubcommands(t *testing.T) {
	t.Parallel()
	root := NewRootCmd("test-version")
	names := map[string]bool{}
	for _, c := range root.Commands() {
		names[c.Name()] = true
	}
	for _, want := range []string{"serve", "upgrade", "list", "version", "tui", "doctor", "install-service"} {
		if !names[want] {
			t.Errorf("missing subcommand %q", want)
		}
	}
}
```

- [ ] **Step 2: Run test to verify failure**

Run: `go test ./internal/mcpapp/...`
Expected: FAIL (package does not exist).

- [ ] **Step 3: Move MCP wiring from `cmd/veronica` into `internal/mcpapp`**

- Move `cmd/veronica/main.go` (all functions except `main()`), `service.go`, `upgrade.go` → `internal/mcpapp/` (package `mcpapp`).
- Export `NewRootCmd(version string) *cobra.Command` and the seven command constructors (convert `newServeCmd` → `NewServeCmd`, pass `version` into `NewVersionCmd(version)` and `NewServeCmd(version)` for the worker `Version` log line; store `appVersion` or package var? No globals — pass `version` into `NewServeCmd(version)` and down to `runServer`).
- Update `runUpgrade` to call `supervisor.PidFilePath(cfgPath, "veronica.pid")`, `supervisor.PidLockHeld`, `supervisor.ReadPID` (from Task 5).
- Move `cmd/veronica/{main_test.go,service_test.go,upgrade_test.go,bench_test.go}` → `internal/mcpapp/` (package `mcpapp`), updating `newRootCmd()` calls to `NewRootCmd("0.1.0")` and `transport.ListenReusePort` etc. still work through `transport` aliases. Remove the old `TestNewRootCmd_Subcommands` duplicate from the moved `main_test.go` (superseded by `TestNewRootCmdSubcommands` in `cmd_test.go`). Remove `cmd/veronica/` tests that were already moved to `internal/supervisor` in Task 5.
- Rewrite `cmd/veronica/main.go` as the thin entrypoint above.

- [ ] **Step 4: Run full tests and gates**

Run: `go test -v -race -shuffle=on ./...`
Expected: PASS across `internal/mcpapp`, `internal/supervisor`, `internal/httpkit`, `internal/transport`, `e2e`.

- [ ] **Step 5: Commit**

```bash
git add internal/mcpapp cmd/veronica
git commit -m "refactor(mcpapp): extract mcp gateway wiring from cmd/veronica"
```

---

### Task 7: `internal/llmdomain` Types, Failure Policy, and Repository Interfaces

**Files:**
- Create: `internal/llmdomain/types.go`, `internal/llmdomain/failure.go`, `internal/llmdomain/repository.go`, `internal/llmdomain/failure_test.go`, `internal/llmdomain/types_test.go`

**Interfaces:**
- Produces:
  - `Zone` (`Validate() error`; lowercase `[a-z0-9_-]+`, non-empty), `FailureClass`, `CooldownKind`, `PolicyFor(class FailureClass) Policy`
  - `SecretMetadata`, `SecretStore`, `Cooldown`, `CooldownQuery`, `CooldownStore`, `ZoneToken`, `ZoneTokenStore`, `RuntimeStateStore`, `ModelCacheEntry`, `ModelCacheStore`, `RequestLog`, `RequestLogStore`
  - Errors: `ErrSecretNotFound`, `ErrTokenNotFound`, `ErrInvalidZone`.
- Deferred to later slices (do not define unused types now): `Provider`, `ModelsLister`, `CountTokensHandler`, `TokenRefresher` (Slice 2), `ReadService`, `ControlService`, `AuthFlowService`, `EventStream` (Slice 2/Slice 4 when consumers exist).

- [ ] **Step 1: Write failing tests**

`internal/llmdomain/failure_test.go` (package `llmdomain`):

```go
package llmdomain

import "testing"

func TestPolicyFor(t *testing.T) {
	t.Parallel()
	cases := []struct {
		class            FailureClass
		retrySame        bool
		sameZoneFallback bool
		cooldown         CooldownKind
		modelScoped      bool
	}{
		{FailureTransient, true, true, "", false},
		{FailureRateLimit, false, true, CooldownKindRateLimit, false},
		{FailureModelUnsupported, false, true, CooldownKindModelUnsupported, true},
		{FailureAuthExpired, true, false, "", false},
		{FailureAuthInvalid, false, false, CooldownKindLapsed, false},
		{FailureRestricted, false, false, CooldownKindRestrictedHold, false},
		{FailureCallerFault, false, false, "", false},
		{FailureStreamTruncated, false, false, "", false},
		{FailureIdleTimeout, false, false, "", false},
		{FailureClientCanceled, false, false, "", false},
	}
	for _, tc := range cases {
		got := PolicyFor(tc.class)
		if got.RetrySame != tc.retrySame || got.SameZoneFallback != tc.sameZoneFallback ||
			got.Cooldown != tc.cooldown || got.ModelScopedCooldown != tc.modelScoped {
			t.Errorf("PolicyFor(%q) = %+v, want retry=%v fallback=%v cooldown=%q model=%v",
				tc.class, got, tc.retrySame, tc.sameZoneFallback, tc.cooldown, tc.modelScoped)
		}
	}
}
```

`internal/llmdomain/types_test.go`:

```go
package llmdomain

import "testing"

func TestZoneValidate(t *testing.T) {
	t.Parallel()
	for _, ok := range []Zone{"work", "personal", "team-1", "a_b"} {
		if err := ok.Validate(); err != nil {
			t.Errorf("Zone(%q).Validate() = %v, want nil", ok, err)
		}
	}
	for _, bad := range []Zone{"", "Work", "bad zone", "../x"} {
		if err := bad.Validate(); err == nil {
			t.Errorf("Zone(%q).Validate() = nil, want error", bad)
		}
	}
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/llmdomain/...`
Expected: FAIL (package/types undefined).

- [ ] **Step 3: Implement `internal/llmdomain`**

- `types.go`: `Zone` validation using `regexp.MustCompile("^[a-z0-9_-]+$")`; `SecretMetadata`, `ZoneToken`, `ModelCacheEntry`, `RequestLog` structs matching Task 9 schema; sentinel errors (`ErrSecretNotFound`, `ErrTokenNotFound`, `ErrInvalidZone`).
- `failure.go`: constants (`FailureTransient`, `FailureRateLimit`, `FailureModelUnsupported`, `FailureAuthExpired`, `FailureAuthInvalid`, `FailureRestricted`, `FailureCallerFault`, `FailureStreamTruncated`, `FailureIdleTimeout`, `FailureClientCanceled`), `CooldownKind` constants (`CooldownKindRateLimit = "rate_limit"`, `CooldownKindModelUnsupported = "model_unsupported"`, `CooldownKindLapsed = "lapsed"`, `CooldownKindRestrictedHold = "restricted_hold"`), `Policy{RetrySame bool; SameZoneFallback bool; Cooldown CooldownKind; ModelScopedCooldown bool}`, and `PolicyFor` switch exactly matching the table above.
- `repository.go`: interfaces `SecretStore`, `CooldownStore`, `ZoneTokenStore`, `RuntimeStateStore`, `ModelCacheStore`, `RequestLogStore` with the exact method sets listed in the Interfaces block (use `[]byte` for secret plaintext/hash; `context.Context` first param; `ListSecrets` returns metadata only). `RequestLogStore` also declares `LogWriteFailures() uint64`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test -v ./internal/llmdomain/...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/llmdomain
git commit -m "feat(llmdomain): add failure policy and repository interfaces"
```

---

### Task 8: `internal/secret` (Redaction, Cross-Platform `KeyStore`, Key File, Envelope AEAD)

**Files:**
- Create: `internal/secret/value.go`, `internal/secret/log.go`, `internal/secret/aead.go`, `internal/secret/keystore.go`, `internal/secret/keystore_other.go`, `internal/secret/keystore_darwin.go`, `internal/secret/keystore_linux.go`, `internal/secret/keyfile.go`
- Tests: `internal/secret/value_test.go`, `internal/secret/log_test.go`, `internal/secret/aead_test.go`, `internal/secret/keystore_test.go`, `internal/secret/keyfile_test.go`, `internal/secret/keystore_darwin_integration_test.go` (`//go:build keychain_integration`)
- Modify: `go.mod`, `go.sum`

**Interfaces:**
- Consumes: `golang.org/x/crypto/chacha20poly1305`, `lds.li/keychain` (darwin build-tagged), `zalando/go-keyring` (linux + darwin opt-in), `testing.Testing()`.
- Produces:
  - `secret.Value` (`NewValue([]byte) Value`, `Bytes() []byte` returning a copy, `Clear()`, `String/String/GoString/LogValue/MarshalText/MarshalJSON` → `"[REDACTED]"`)
  - `secret.RedactAttr(groups []string, a slog.Attr) slog.Attr`
  - `secret.KeyStore` interface `{ Get(ctx, name) ([]byte, error); Set(ctx, name, value []byte) error; Delete(ctx, name) error }`, `ErrKeyNotFound`, `ErrKeyStoreUnavailable`
  - `secret.Backend` constants: `BackendAuto = ""`, `BackendKeychain = "keychain"`, `BackendSecurityCLI = "security-cli"`, `BackendSecretService = "secret-service"`, `BackendKeyFile = "key-file"`
  - `secret.KeyStoreConfig{Backend Backend; Service string; Name string; KeyFile string}` defaults `Service = "com.mfenderov.veronica.llm"`, `Name = "kek"`
  - `secret.NewKeyStore(cfg KeyStoreConfig) (KeyStore, error)`
  - `secret.ReadKeyFile(path string) ([]byte, error)`
  - `secret.WrappedDEK{FormatVersion uint32; KeyID string; Wrapped []byte}`, `secret.WrapDEK(kek, dek []byte, keyID string) (WrappedDEK, error)`, `secret.UnwrapDEK(kek []byte, wrapped WrappedDEK) ([]byte, error)`, `secret.SealSecret(dek, aad, plaintext []byte) ([]byte, error)`, `secret.OpenSecret(dek, aad, blob []byte) ([]byte, error)`, `secret.SecretAAD(formatVersion uint32, table, provider, keyName string) []byte`.

- [ ] **Step 1: Add dependencies**

Run: `go get golang.org/x/crypto@latest github.com/zalando/go-keyring@latest lds.li/keychain@v0.3.0`
Expected: `go.mod` updated; `go build ./...` still passes on darwin and `GOOS=linux go build ./...`.

- [ ] **Step 2: Write failing tests**

`internal/secret/value_test.go`:

```go
package secret

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestValueRedactsAllFormats(t *testing.T) {
	t.Parallel()
	v := NewValue([]byte("sk-super-secret"))
	cases := map[string]string{
		"fmt":  fmt.Sprintf("%v %s %#v", v, v, v),
		"log":  v.LogValue().String(),
		"text": mustText(t, v),
		"json": mustJSON(t, v),
	}
	for name, out := range cases {
		if !strings.Contains(out, "[REDACTED]") || strings.Contains(out, "sk-super-secret") {
			t.Errorf("%s = %q, want [REDACTED] without secret", name, out)
		}
	}
}

func mustText(t *testing.T, v Value) string {
	t.Helper()
	b, err := v.MarshalText()
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func mustJSON(t *testing.T, v Value) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestValueBytesReturnsCopyAndClearZeroes(t *testing.T) {
	t.Parallel()
	v := NewValue([]byte("abc"))
	got := v.Bytes()
	got[0] = 'z'
	if string(v.Bytes()) != "abc" {
		t.Fatal("Bytes() exposed internal buffer")
	}
	v.Clear()
	if len(v.Bytes()) != 0 {
		t.Fatal("Clear() did not zero value")
	}
}

var _ slog.LogValuer = Value{}
```

`internal/secret/log_test.go`:

```go
package secret

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestRedactAttrDenylist(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{ReplaceAttr: RedactAttr}))
	logger.Info("request", "authorization", "Bearer abc", "API_KEY", "sk-123", "path", "/z/work/v1/messages")
	out := buf.String()
	if strings.Contains(out, "Bearer abc") || strings.Contains(out, "sk-123") {
		t.Fatalf("secret leaked: %s", out)
	}
	if !strings.Contains(out, "/z/work/v1/messages") {
		t.Fatalf("non-secret attr was dropped: %s", out)
	}
}
```

`internal/secret/aead_test.go`:

```go
package secret

import (
	"bytes"
	"testing"
)

func TestWrapUnwrapDEKAndKeyIDMismatch(t *testing.T) {
	t.Parallel()
	kek := bytes.Repeat([]byte{1}, 32)
	dek := bytes.Repeat([]byte{2}, 32)
	wrapped, err := WrapDEK(kek, dek, "kid-1")
	if err != nil {
		t.Fatalf("WrapDEK: %v", err)
	}
	got, err := UnwrapDEK(kek, wrapped)
	if err != nil || !bytes.Equal(got, dek) {
		t.Fatalf("UnwrapDEK = %v, %v; want original dek", got, err)
	}
	bad := wrapped
	bad.KeyID = "kid-2"
	if _, err := UnwrapDEK(kek, bad); err == nil {
		t.Fatal("expected error on key_id mismatch")
	}
}

func TestSealOpenAndAADRowIdentity(t *testing.T) {
	t.Parallel()
	dek := bytes.Repeat([]byte{3}, 32)
	blob, err := SealSecret(dek, SecretAAD(1, "secrets", "work-router", "api_key"), []byte("secret-value"))
	if err != nil {
		t.Fatalf("SealSecret: %v", err)
	}
	got, err := OpenSecret(dek, SecretAAD(1, "secrets", "work-router", "api_key"), blob)
	if err != nil || string(got) != "secret-value" {
		t.Fatalf("OpenSecret = %q, %v", got, err)
	}
	if _, err := OpenSecret(dek, SecretAAD(1, "secrets", "personal-router", "api_key"), blob); err == nil {
		t.Fatal("expected error when opening with another row's AAD")
	}
}
```

`internal/secret/keystore_test.go`:

```go
package secret

import (
	"errors"
	"testing"
)

func TestNewKeyStoreUsesMemoryUnderTests(t *testing.T) {
	t.Parallel()
	ks, err := NewKeyStore(KeyStoreConfig{})
	if err != nil {
		t.Fatalf("NewKeyStore: %v", err)
	}
	if _, err := ks.Get(t.Context(), "kek"); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("Get missing = %v, want ErrKeyNotFound", err)
	}
	if err := ks.Set(t.Context(), "kek", []byte("value")); err != nil {
		t.Fatalf("Set: %v", err)
	}
	got, err := ks.Get(t.Context(), "kek")
	if err != nil || string(got) != "value" {
		t.Fatalf("Get = %q, %v", got, err)
	}
	if err := ks.Delete(t.Context(), "kek"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := ks.Get(t.Context(), "kek"); !errors.Is(err, ErrKeyNotFound) {
		t.Fatal("Get after Delete should be ErrKeyNotFound")
	}
}

func TestNewKeyStoreRejectsUnknownBackend(t *testing.T) {
	t.Parallel()
	if _, err := NewKeyStore(KeyStoreConfig{Backend: "bogus"}); err == nil {
		t.Fatal("expected error for unknown backend")
	}
}
```

`internal/secret/keyfile_test.go`:

```go
package secret

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadKeyFileValid(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "kek.bin")
	if err := os.WriteFile(path, make([]byte, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	key, err := ReadKeyFile(path)
	if err != nil || len(key) != 32 {
		t.Fatalf("ReadKeyFile = len %d, err %v; want 32 nil", len(key), err)
	}
}

func TestReadKeyFileRejectsSymlinkEscape(t *testing.T) {
	t.Parallel()
	outside := t.TempDir()
	target := filepath.Join(outside, "outside.bin")
	if err := os.WriteFile(target, make([]byte, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	link := filepath.Join(dir, "kek.bin")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadKeyFile(link); err == nil {
		t.Fatal("expected error for symlink escaping root")
	}
}

func TestReadKeyFileRejectsLooseMode(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "kek.bin")
	if err := os.WriteFile(path, make([]byte, 32), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadKeyFile(path); err == nil {
		t.Fatal("expected error for 0644 key file")
	}
}
```

Add `internal/secret/keystore_darwin_integration_test.go` with `//go:build darwin && keychain_integration` exercising `NewKeyStore(KeyStoreConfig{Backend: BackendKeychain})` Set/Get/Delete; it must not run in normal `go test`.

- [ ] **Step 3: Run tests to verify they fail**

Run: `go test ./internal/secret/...`
Expected: FAIL (undefined symbols / package).

- [ ] **Step 4: Implement `internal/secret`**

- `value.go`: `Value` wraps `[]byte` copy; `Bytes()` returns copy; `Clear()` `clear(v.b)` and `v.b = nil`; format/log methods return `"[REDACTED]"`.
- `log.go`: `RedactAttr` lowercases `a.Key`; if in denylist map (`authorization`, `token`, `secret`, `password`, `api_key`, `apikey`, `cookie`, `set-cookie`, `refresh_token`) returns `slog.String(a.Key, "[REDACTED]")`.
- `aead.go`: `xchacha = chacha20poly1305.NewX`; `WrapDEK` encrypts 32-byte DEK with XChaCha20-Poly1305 keyed by KEK, AAD = `"veronica-llm:dek:v1:" + keyID`, returns `WrappedDEK{FormatVersion: 1, KeyID: keyID, Wrapped: nonce || ciphertext}`; `UnwrapDEK` validates `FormatVersion == 1`, uses `wrapped.KeyID` in AAD (fails on mismatch), returns copy of DEK; `SealSecret`/`OpenSecret` use 24-byte random nonce (`crypto/rand`), blob = `nonce || ciphertext`, reject blob shorter than nonce+tag; `SecretAAD` length-prefixes `(formatVersion uint32 big-endian, table, provider, keyName)` as `uint32(len)` + bytes.
- `keyfile.go`: `ReadKeyFile(path)` → `filepath.Abs`, `os.OpenRoot(filepath.Dir(abs))`, `root.Open(filepath.Base(abs))`, `f.Stat()` reject non-regular, reject `mode.Perm()&0o077 != 0`, read all, require `len == 32`.
- `keystore.go`:
  - `KeyStore` interface + sentinels + config defaults.
  - `NewKeyStore(cfg)`:
    1. Validate `cfg.Backend` is one of `""`, `keychain`, `security-cli`, `secret-service`, `key-file`; else error.
    2. If `cfg.KeyFile != ""` or `cfg.Backend == BackendKeyFile`: return `keyFileStore{path: cfg.KeyFile}` (its `Get` calls `ReadKeyFile`; `Set`/`Delete` return `ErrKeyStoreUnavailable` so key-file remains read-only KEK).
    3. If `testing.Testing()`: return `memoryKeyStore{data: map[string][]byte{}}` guarded by mutex.
    4. Dispatch `newOSKeyStore(cfg)` (implemented per OS file).
  - `keyFileStore` returns `ErrKeyNotFound` when file missing.
- `keystore_other.go` (`//go:build !darwin && !linux`): returns `ErrKeyStoreUnavailable` with message to use `--key-file`.
- `keystore_darwin.go` (`//go:build darwin`):
  - `BackendAuto`/`BackendKeychain`: `keychain.NewPasswordStore(keychain.PasswordStoreOptions{Service: cfg.Service})`; `Get(name)` → `[]byte` or `ErrKeyNotFound` if `errors.Is(err, keychain.ErrItemNotFound)`; `Set(name, value)`; `Delete(name)` treating `keychain.ErrItemNotFound` as nil.
  - `BackendSecurityCLI`: `zalando/go-keyring` `keyring.Get/Set/Delete(cfg.Service, name, ...)`; `keyring.ErrNotFound` → `ErrKeyNotFound`.
  - `BackendSecretService` on darwin → error unsupported.
- `keystore_linux.go` (`//go:build linux`):
  - `BackendAuto`/`BackendSecretService`: require `os.Getenv("DBUS_SESSION_BUS_ADDRESS") != ""` else `ErrKeyStoreUnavailable` with headless instructions; use `zalando/go-keyring` with a 60-second per-call timeout (`keyringCallTimeout = 60 * time.Second`) via `ctx`; `keyring.ErrNotFound` → `ErrKeyNotFound`.
  - `BackendKeychain`/`BackendSecurityCLI` on linux → error unsupported.

- [ ] **Step 5: Run tests to verify they pass (darwin and linux cross-build)**

Run: `go test -v -race ./internal/secret/... && GOOS=linux GOARCH=arm64 go build ./internal/secret/... && GOOS=other go build ./...` (for unsupported OS check use `GOOS=freebsd go build ./internal/secret/...`).
Expected: PASS.

- [ ] **Step 6: Commit**

```bash
git add internal/secret go.mod go.sum
git commit -m "feat(secret): add redaction, cross-platform keystore and envelope AEAD"
```

---

### Task 9: `internal/llmstore` (`modernc.org/sqlite`, Migrations, Envelope AEAD CRUD, Retention)

**Files:**
- Create: `internal/llmstore/sqlite.go`, `internal/llmstore/migrations.go`, `internal/llmstore/secrets.go`, `internal/llmstore/zone_tokens.go`, `internal/llmstore/cooldowns.go`, `internal/llmstore/runtime_state.go`, `internal/llmstore/model_cache.go`, `internal/llmstore/request_logs.go`
- Tests: `internal/llmstore/sqlite_test.go`, `internal/llmstore/secrets_test.go`, `internal/llmstore/request_logs_test.go`, `internal/llmstore/cooldowns_test.go`, `internal/llmstore/env_test.go`
- Modify: `go.mod`, `go.sum`

**Interfaces:**
- Consumes: `internal/envclean` (blank import first in `sqlite.go`), `internal/llmdomain` interfaces, `internal/secret` (`KeyStore`, `WrapDEK`/`UnwrapDEK`, `SealSecret`/`OpenSecret`, `SecretAAD`, `NewValue`).
- Produces: `type Options struct { Path string; KeyStore secret.KeyStore; Now func() time.Time; MaxRequestLogRows int; RequestLogMaxAge time.Duration }`; `func Open(ctx context.Context, opts Options) (*Store, error)`; `func (s *Store) Close() error`; `(*Store).LogWriteFailures() uint64`; compile-time assertions `var _ llmdomain.SecretStore = (*Store)(nil)` etc. for all six repository interfaces.

- [ ] **Step 1: Add matching sqlite dependency**

Run: `go get modernc.org/sqlite@latest && go mod tidy`
Expected: `go.mod` has `modernc.org/sqlite` and a single `modernc.org/libc` version (must not downgrade/conflict with Task 3).

- [ ] **Step 2: Write failing tests**

`internal/llmstore/sqlite_test.go`:

```go
package llmstore

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mfenderov/veronica/internal/secret"
)

func newTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "llm.db")
	ks, err := secret.NewKeyStore(secret.KeyStoreConfig{})
	if err != nil {
		t.Fatalf("NewKeyStore: %v", err)
	}
	st, err := Open(t.Context(), Options{Path: path, KeyStore: ks})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, path
}

func TestOpenCreates0600FilesAndSidecars(t *testing.T) {
	t.Parallel()
	st, path := newTestStore(t)
	if err := st.PutSecret(t.Context(), "prov", "key", []byte("v")); err != nil {
		t.Fatalf("PutSecret: %v", err)
	}
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Stat(p)
		if err != nil {
			if os.IsNotExist(err) && (p == path+"-wal" || p == path+"-shm") {
				continue
			}
			t.Fatalf("Stat %s: %v", p, err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s mode = %o, want 600", p, info.Mode().Perm())
		}
	}
}

func TestOpenBacksUpBeforePendingMigration(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "llm.db")
	ks, _ := secret.NewKeyStore(secret.KeyStoreConfig{})
	st, err := Open(t.Context(), Options{Path: path, KeyStore: ks})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate an existing non-empty DB with a pending migration by removing the
	// recorded schema_migrations row; Open must back up the non-empty file before
	// applying migration 1 again.
	if err := st.db.Exec("DELETE FROM schema_migrations WHERE version = 1").Error; err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	st2, err := Open(t.Context(), Options{Path: path, KeyStore: ks})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()
	info, err := os.Stat(path + ".pre-v1.bak")
	if err != nil {
		t.Fatalf("backup missing: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("backup mode = %o, want 600", info.Mode().Perm())
	}
}
```

`internal/llmstore/secrets_test.go`:

```go
package llmstore

import (
	"errors"
	"testing"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

func TestSecretRoundTripMetadataAndDelete(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	if err := st.PutSecret(t.Context(), "hf-router", "api_key", []byte("tok-1")); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetSecret(t.Context(), "hf-router", "api_key")
	if err != nil || string(got) != "tok-1" {
		t.Fatalf("GetSecret = %q, %v", got, err)
	}
	meta, err := st.ListSecrets(t.Context())
	if err != nil || len(meta) != 1 || meta[0].Provider != "hf-router" {
		t.Fatalf("ListSecrets = %+v, %v", meta, err)
	}
	if err := st.DeleteSecret(t.Context(), "hf-router", "api_key"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetSecret(t.Context(), "hf-router", "api_key"); !errors.Is(err, llmdomain.ErrSecretNotFound) {
		t.Fatalf("GetSecret after delete = %v, want ErrSecretNotFound", err)
	}
}

func TestSecretRowSwapFails(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	if err := st.PutSecret(t.Context(), "a", "k1", []byte("one")); err != nil {
		t.Fatal(err)
	}
	if err := st.PutSecret(t.Context(), "b", "k2", []byte("two")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec("UPDATE secrets SET blob = (SELECT blob FROM secrets WHERE provider='a' AND key_name='k1') WHERE provider='b' AND key_name='k2'"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetSecret(t.Context(), "b", "k2"); err == nil {
		t.Fatal("expected decrypt error after swapping blob between rows")
	}
}
```

`internal/llmstore/request_logs_test.go`:

```go
package llmstore

import (
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

func TestRequestLogInsertRecentPruneAndFailureCounter(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	entry := llmdomain.RequestLog{
		RequestID: "req-1", AttemptIndex: 0, Timestamp: now, Zone: "work",
		Provider: "hf", Model: "hf/smart", StatusCode: 200, InputTokens: 10,
	}
	if err := st.InsertRequestLog(t.Context(), entry); err != nil {
		t.Fatal(err)
	}
	rows, err := st.RecentRequestLogs(t.Context(), 10)
	if err != nil || len(rows) != 1 || rows[0].RequestID != "req-1" || rows[0].CostUSD != nil {
		t.Fatalf("RecentRequestLogs = %+v, %v", rows, err)
	}
	if _, err := st.PruneRequestLogs(t.Context(), now.Add(time.Hour), 10); err != nil {
		t.Fatal(err)
	}
	rows, _ = st.RecentRequestLogs(t.Context(), 10)
	if len(rows) != 0 {
		t.Fatalf("expected pruned rows, got %d", len(rows))
	}
	_ = st.Close()
	if err := st.InsertRequestLog(t.Context(), entry); err == nil {
		t.Fatal("expected error inserting into closed store")
	}
	if st.LogWriteFailures() == 0 {
		t.Fatal("expected LogWriteFailures > 0 after failed insert")
	}
}
```

(Remove the duplicate `FailureClass` field line — use a single `FailureClass: ""` value.)

`internal/llmstore/env_test.go` (subprocess Review Focus #1):

```go
package llmstore

import (
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSQLiteSurvivesMalformedEnv(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "x.db")
	ctx := t.Context()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestOpenInChild$", "-test.count=1", "-test.v")
	child.Env = append([]string{"hains/MacSec/libesafenet.dylib"}, os.Environ()...)
	child.Env = append(child.Env, "LLMSTORE_CHILD_DB="+dbPath)
	out, err := child.CombinedOutput()
	if err != nil || strings.Contains(string(out), "TODOTODO") || !strings.Contains(string(out), "opened 1") {
		t.Fatalf("malformed env entry broke SQLite open: %v\n%s", err, out)
	}
}

func TestOpenInChild(t *testing.T) {
	path := os.Getenv("LLMSTORE_CHILD_DB")
	if path == "" {
		t.Skip("run by TestSQLiteSurvivesMalformedEnv")
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT 1").Scan(&n); err != nil {
		t.Fatal(err)
	}
	t.Log("opened 1")
}
```

`internal/llmstore/cooldowns_test.go`: test upsert/lookup/list/clear for `(work, hf, digest, "")` and model-scoped `(work, hf, digest, "model-x")`, plus expired lookup returns nil, and `RuntimeStateStore`/`ZoneTokenStore`/`ModelCacheStore` basic round-trips.

- [ ] **Step 3: Run tests to verify they fail**

Run: `go test ./internal/llmstore/...`
Expected: FAIL (undefined package/symbols).

- [ ] **Step 4: Implement `internal/llmstore`**

- `sqlite.go`:
  - `import _ "github.com/mfenderov/veronica/internal/envclean"` **first** among internal imports (Go runs its `init()` before any `libc` use); `import _ "modernc.org/sqlite"` driver registration, `modernc.org/libc` not imported directly here.
  - `Open(ctx, opts)`:
    - default `Now = time.Now`, `MaxRequestLogRows = 50000`, `RequestLogMaxAge = 30*24*time.Hour`.
    - `os.MkdirAll(filepath.Dir(path), 0o700)`; pre-create `path` with `os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)` + close + `os.Chmod(path, 0o600)`.
    - `sql.Open("sqlite", path)`, `db.SetMaxOpenConns(1)`.
    - Exec pragmas: `PRAGMA busy_timeout=5000`, `PRAGMA foreign_keys=ON`, `PRAGMA journal_mode=WAL`, `PRAGMA secure_delete=ON`, `PRAGMA temp_store=MEMORY`.
    - `chmod0600Sidecars(path)` for `-wal`, `-shm`, `-journal`.
    - Run `migrate(ctx, db, path)` (see `migrations.go`).
    - Load/create crypto meta: `KeyStore.Get(ctx, "kek")`; on `ErrKeyNotFound` generate 32 random bytes, `KeyStore.Set(ctx, "kek", kek)`; read `crypto_meta` row; if missing generate 32-byte random DEK + 8-byte random hex `key_id` + `secret.WrapDEK(kek, dek, keyID)` and insert; else `secret.UnwrapDEK(kek, WrappedDEK{...})` (fail closed on missing KEK or mismatch). Zero `kek` bytes after use. Store DEK in `Store` (`secret.NewValue(dek)`).
    - `Close()`: `db.Close()`, clear DEK, return joined errors.
    - `LogWriteFailures()`: `s.logWriteFailures.Load()`.
- `migrations.go`: `migrations = []struct{ Version int; SQL string }` containing version 1 DDL:
  - `schema_migrations(version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`
  - `crypto_meta(id INTEGER PRIMARY KEY CHECK (id = 1), format_version INTEGER NOT NULL, key_id TEXT NOT NULL, wrapped_dek BLOB NOT NULL, created_at TEXT NOT NULL)`
  - `secrets(provider TEXT NOT NULL, key_name TEXT NOT NULL, format_version INTEGER NOT NULL, blob BLOB NOT NULL, updated_at TEXT NOT NULL, PRIMARY KEY (provider, key_name))`
  - `zone_tokens(id TEXT PRIMARY KEY, zone TEXT NOT NULL, token_hash BLOB NOT NULL UNIQUE, label TEXT NOT NULL, created_at TEXT NOT NULL, revoked_at TEXT)`
  - `cooldowns(zone TEXT NOT NULL, provider TEXT NOT NULL, token_digest TEXT NOT NULL, model_id TEXT NOT NULL, kind TEXT NOT NULL, reason TEXT NOT NULL, until_ts TEXT NOT NULL, updated_at TEXT NOT NULL, PRIMARY KEY (zone, provider, token_digest, model_id))`
  - `runtime_state(scope_type TEXT NOT NULL, scope_id TEXT NOT NULL, enabled INTEGER NOT NULL, updated_at TEXT NOT NULL, PRIMARY KEY (scope_type, scope_id))`
  - `model_cache(provider TEXT NOT NULL, model_id TEXT NOT NULL, display_name TEXT NOT NULL, endpoints_json TEXT NOT NULL, context_limit INTEGER NOT NULL, metadata_json TEXT NOT NULL, fetched_at TEXT NOT NULL, PRIMARY KEY (provider, model_id))`
  - `request_logs(id INTEGER PRIMARY KEY AUTOINCREMENT, request_id TEXT NOT NULL, attempt_index INTEGER NOT NULL, fallback_from TEXT NOT NULL, upstream_request_id TEXT NOT NULL, ts TEXT NOT NULL, zone TEXT NOT NULL, provider TEXT NOT NULL, model TEXT NOT NULL, status_code INTEGER NOT NULL, failure_class TEXT NOT NULL, ttft_ms INTEGER NOT NULL, duration_ms INTEGER NOT NULL, input_tokens INTEGER NOT NULL, cached_input_tokens INTEGER NOT NULL, cache_write_tokens INTEGER NOT NULL, output_tokens INTEGER NOT NULL, reasoning_tokens INTEGER NOT NULL, input_unreported INTEGER NOT NULL, output_unreported INTEGER NOT NULL, cost_usd REAL)`
  - `CREATE INDEX IF NOT EXISTS idx_request_logs_ts ON request_logs(ts)`
  - `migrate`: before `sql.Open`, record `existedNonEmpty` from `os.Stat(path)` (exists and size > 0). Ensure `schema_migrations` exists; query max applied version; for each pending migration: if `existedNonEmpty` is true, write backup `path + ".pre-v<version>.bak"` via temp file (`0600`) + rename, `chmod 0600`; run each migration SQL + insert into `schema_migrations` in a `BEGIN IMMEDIATE` transaction. (Fresh empty DBs get no `.bak` file.)
- `secrets.go`: `PutSecret`/`GetSecret`/`ListSecrets`/`DeleteSecret` using `secret.SealSecret`/`secret.OpenSecret` with `secret.SecretAAD(formatVersion, "secrets", provider, keyName)`, storing `format_version = 1`; `ErrSecretNotFound` for missing/zero rows.
- `cooldowns.go`, `zone_tokens.go`, `runtime_state.go`, `model_cache.go`: plain SQL CRUD matching the interfaces from Task 7; store timestamps as RFC3339Nano UTC strings (`time.Format(time.RFC3339Nano)`).
- `request_logs.go`: `InsertRequestLog` (on error increment `s.logWriteFailures.Add(1)` and return error), `RecentRequestLogs` (order by `id DESC` limit), `PruneRequestLogs(olderThan, maxRows)` delete older rows and excess beyond newest `maxRows` (keep newest). Boolean fields stored as 0/1.

- [ ] **Step 5: Run tests to verify they pass**

Run: `go test -v -race ./internal/llmstore/...`
Expected: PASS (including `TestSQLiteSurvivesMalformedEnv`).

- [ ] **Step 6: Commit**

```bash
git add internal/llmstore go.mod go.sum
git commit -m "feat(llmstore): add encrypted sqlite store, migrations and retention"
```

---

### Task 10: `cmd/veronica-llm` CLI Skeleton + `secret set|list|delete|reset-db`

**Files:**
- Create: `internal/llmcli/root.go`, `internal/llmcli/paths.go`, `internal/llmcli/secret.go`, `internal/llmcli/secret_test.go`, `cmd/veronica-llm/main.go`

**Interfaces:**
- Consumes: `internal/llmstore.Open`, `internal/secret.NewKeyStore`, `spf13/cobra`, `golang.org/x/term`.
- Produces:
  - `llmcli.Paths{ConfigDir, LLMConfig, DB, PID}`; `llmcli.DefaultPaths() (Paths, error)` → `~/.config/veronica/{llm.yaml, llm.db, veronica-llm.pid}`
  - `llmcli.NewRootCmd(version string) *cobra.Command` with persistent flags `--config-dir`, `--keystore`, `--key-file`; commands `version`, `secret set|list|delete|reset-db`
  - `cmd/veronica-llm/main.go`: `var Version = "0.1.0"`; `main()` executes `llmcli.NewRootCmd(Version)`.

- [ ] **Step 1: Add dependency**

Run: `go get golang.org/x/term@latest`
Expected: `go.mod` updated.

- [ ] **Step 2: Write failing tests**

`internal/llmcli/secret_test.go` (package `llmcli`):

```go
package llmcli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runCLI(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	cmd := NewRootCmd("test")
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestSecretSetListDeleteCycle(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	out, err := runCLI(t, "tok-secret\n", "secret", "set", "hf-router", "api_key", "--config-dir", dir)
	if err != nil {
		t.Fatalf("secret set: %v (%s)", err, out)
	}
	if strings.Contains(out, "tok-secret") {
		t.Fatalf("secret leaked in output: %s", out)
	}
	out, err = runCLI(t, "", "secret", "list", "--config-dir", dir)
	if err != nil || !strings.Contains(out, "hf-router") || !strings.Contains(out, "api_key") {
		t.Fatalf("secret list = %q, %v", out, err)
	}
	out, err = runCLI(t, "", "secret", "delete", "hf-router", "api_key", "--config-dir", dir)
	if err != nil {
		t.Fatalf("secret delete: %v (%s)", err, out)
	}
}

func TestSecretSetRejectsArgSecret(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if _, err := runCLI(t, "", "secret", "set", "hf-router", "api_key", "plaintext-arg", "--config-dir", dir); err == nil {
		t.Fatal("expected error when secret is passed as argument")
	}
}

func TestSecretResetDBRequiresConfirmAndBacksUp(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	paths, err := PathsForDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.DB, []byte("corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runCLI(t, "", "secret", "reset-db", "--config-dir", dir); err == nil {
		t.Fatal("expected error without --confirm-delete")
	}
	out, err := runCLI(t, "", "secret", "reset-db", "--config-dir", dir, "--confirm-delete")
	if err != nil {
		t.Fatalf("reset-db: %v (%s)", err, out)
	}
	info, err := os.Stat(paths.DB + ".bak")
	if err != nil {
		t.Fatalf("backup missing: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("backup mode = %o, want 600", info.Mode().Perm())
	}
	if out, err := runCLI(t, "fresh\n", "secret", "set", "p", "k", "--config-dir", dir); err != nil {
		t.Fatalf("set on fresh DB: %v (%s)", err, out)
	}
}

func TestDefaultPathsUseVeronicaConfigDir(t *testing.T) {
	t.Parallel()
	paths, err := PathsForDir("/tmp/example")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(paths.LLMConfig) != "llm.yaml" || filepath.Base(paths.DB) != "llm.db" || filepath.Base(paths.PID) != "veronica-llm.pid" {
		t.Fatalf("unexpected paths: %+v", paths)
	}
}
```

- [ ] **Step 3: Run tests to verify they fail**

Run: `go test ./internal/llmcli/... ./cmd/veronica-llm/...`
Expected: FAIL (package missing).

- [ ] **Step 4: Implement `internal/llmcli` and `cmd/veronica-llm`**

- `paths.go`: `Paths{ConfigDir, LLMConfig, DB, PID}`; `DefaultPaths()` uses `os.UserHomeDir()` + `~/.config/veronica`; `PathsForDir(dir)` returns `dir/{llm.yaml, llm.db, veronica-llm.pid}`.
- `root.go`: `type globalOptions struct { configDir string; keystore string; keyFile string }`; `NewRootCmd(version string) *cobra.Command` with persistent flags bound to a fresh `globalOptions`, adds `version` command (`veronica-llm version <version>`), `secret` command group (returns NEW cmd instances per `NewRootCmd` call, never shared globals). Add helper `openStore(ctx context.Context, opts globalOptions) (*llmstore.Store, error)`: resolves `Paths`, creates `secret.NewKeyStore(secret.KeyStoreConfig{Backend: secret.Backend(opts.keystore), KeyFile: opts.keyFile})`, calls `llmstore.Open(ctx, llmstore.Options{Path: paths.DB, KeyStore: ks})`.
- `secret.go`:
  - `secret set <provider> <key_name>`: `cobra.ExactArgs(2)`; if `len(args) != 2` error; read plaintext via `readSecret(cmd.InOrStdin())` (reads all, trims trailing `\r\n`, rejects empty; when stdin is a TTY use `term.ReadPassword(int(os.Stdin.Fd()))` — implement `readSecret(in io.Reader, isTTY bool, fd int)` so tests use `isTTY=false`). Upserts via `store.PutSecret`; prints `stored secret <provider>/<key_name>` only. Never echo secret.
  - `secret list`: `store.ListSecrets`; prints `PROVIDER\tKEY_NAME\tUPDATED_AT` lines (empty list prints `no secrets`).
  - `secret delete <provider> <key_name>`: `cobra.ExactArgs(2)`; `store.DeleteSecret`.
  - `secret reset-db`: flags `--confirm-delete`; without flag returns error `refusing to reset without --confirm-delete` before touching disk; with flag: if `paths.DB` exists rename/copy to `paths.DB+".bak"` and `os.Chmod(..., 0o600)` (copy + rename so original readable if backup fails; overwrite old `.bak` atomically), remove `paths.DB`, `paths.DB+"-wal"`, `paths.DB+"-shm"`, `paths.DB+"-journal"`, then call `llmstore.Open` to create fresh DB and close; print re-enter-secrets instructions.
- `cmd/veronica-llm/main.go`:

```go
package main

import (
	"fmt"
	"os"

	"github.com/mfenderov/veronica/internal/llmcli"
)

// Version is the current release version of veronica-llm.
var Version = "0.1.0"

func main() {
	if err := llmcli.NewRootCmd(Version).Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
```

- [ ] **Step 5: Run tests to verify they pass**

Run: `go test -v ./internal/llmcli/... ./cmd/veronica-llm/... && go build ./cmd/veronica-llm`
Expected: PASS.

- [ ] **Step 6: Commit**

```bash
git add internal/llmcli cmd/veronica-llm go.mod go.sum
git commit -m "feat(llmcli): add veronica-llm secret commands and store-backed cli"
```

---

### Task 11: Architecture Layers and Final Quality Gates

**Files:**
- Modify: `architecture_test.go`

**Interfaces:**
- Consumes: `goarch.Check`, `TestExternalImports`.
- Produces: layer rules for new packages (`envclean`, `httpkit`, `supervisor`, `mcpapp`, `llmdomain`, `secret`, `llmstore`, `llmcli`).

- [ ] **Step 1: Add failing/target layer rules**

In `architecture_test.go`, add to `goarch.Check(t, ...)`:

```go
goarch.Layer("envclean", "internal/envclean").MayOnlyImport(),
goarch.Layer("httpkit", "internal/httpkit").MayOnlyImport(),
goarch.Layer("supervisor", "internal/supervisor").MayOnlyImport("internal/httpkit"),
goarch.Layer("mcpapp", "internal/mcpapp").MayOnlyImport(
	"internal/auth", "internal/client", "internal/config", "internal/domain",
	"internal/httpkit", "internal/meta", "internal/registry", "internal/supervisor",
	"internal/transport", "internal/tui",
),
goarch.Layer("llmdomain", "internal/llmdomain").MayOnlyImport(),
goarch.Layer("secret", "internal/secret").MayOnlyImport(),
goarch.Layer("llmstore", "internal/llmstore").MayOnlyImport("internal/envclean", "internal/llmdomain", "internal/secret"),
goarch.Layer("llmcli", "internal/llmcli").MayOnlyImport("internal/llmdomain", "internal/llmstore", "internal/secret"),
```

Also add `goarch.Layer("transport", ...)` existing rule stays `internal/domain`, `internal/registry`, `internal/auth` — but `transport/httpkit_aliases.go` now imports `internal/httpkit`! Update the `transport` layer rule to include `"internal/httpkit"`:

```go
goarch.Layer("transport", "internal/transport").
	MayOnlyImport("internal/domain", "internal/registry", "internal/auth", "internal/httpkit"),
```

- [ ] **Step 2: Run architecture tests**

Run: `go test -run 'TestArchitecture|TestExternalImports' .`
Expected: PASS after updating `transport` allowlist; fix any import violations by adjusting code or rules (never loosen unrelated rules).

- [ ] **Step 3: Run full quality gates**

Run:
```bash
make test
make crap
make lint
make tidy
```
Expected: all pass (100% of tests, `CRAP <= 10`, zero lint errors, no `go.mod`/`go.sum` drift). Keep refactored functions small with guard clauses to satisfy `CRAP <= 10`.

- [ ] **Step 4: Commit**

```bash
git add architecture_test.go
git commit -m "test: add architecture layers for veronica-llm foundation packages"
```

---

## Notes for Slice 2–5 Plans

Slice 2+ plans (not part of this document) will add `internal/llmconfig`, `internal/llmprovider/*`, `internal/llmengine`, `internal/llmcontrol`, `internal/llmclient`, `internal/llmtui`, `internal/llmmeta`, unified `cmd/veronica` outer mux, and `cmd/veronica-mcp`, reusing the interfaces this plan establishes. Keep `ReadService`/`ControlService`/`AuthFlowService`/`EventStream` and `Provider`/`ModelsLister`/`CountTokensHandler`/`TokenRefresher` definitions in those plans where their first consumers exist.

## Self-Review

- **Spec coverage:** Slice 0 seams 1–4 + `internal/envclean` + external import guard + characterization tests covered in Tasks 1–6; Slice 1 (`internal/llmdomain`, `internal/secret`, `internal/llmstore`, `veronica-llm secret` CLI) covered in Tasks 7–10; architecture layers + gates in Task 11. Slice 2–5 features are out of scope of this plan per spec §9.
- **Step scan:** Every step names exact test names/assertions, exact file paths, exact signatures, and exact commands.
- **Type consistency:** `Zone`, `FailureClass`, `CooldownKind`, repository method sets and `llmstore` schema/columns align across Tasks 7, 9, and 10; `secret.KeyStore` signatures align across Tasks 8 and 9.
- **Review Focus:** each of the 5 listed failure modes has a concrete test assigned to Tasks 8, 9.
- **Proportion:** plan is task-oriented and avoids pasting full implementations except where exact DDL/signatures/tests pin behavior.
