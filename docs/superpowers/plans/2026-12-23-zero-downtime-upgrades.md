# Zero-Downtime Upgrades Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Make `veronica upgrade` swap the gateway worker with zero refused connections: `veronica serve` becomes a stable supervisor, workers bind the port with SO_REUSEPORT, and the old worker drains after the new one is ready.

**Architecture:** Supervisor process (under launchd/systemd, unchanged units) spawns hidden `serve --worker` children with a readiness pipe (`VERONICA_READY_FD=3`). Workers mount modules and bind the configured address with SO_REUSEPORT. `veronica upgrade` sends SIGUSR2 to the supervisor (PID from `veronica.pid`); supervisor starts a replacement worker, waits ready, then SIGTERMs the old worker to drain (10 s grace) and exits. Failed replacements keep the old worker.

**Tech Stack:** Go 1.26, stdlib only (`net.ListenConfig`, `syscall.RawConn`, `os/exec`, `os.Pipe`/`ExtraFiles`), mcp-go v1.3.0.

**Spec:** `docs/superpowers/specs/2026-12-23-zero-downtime-upgrades-design.md`

## Global Constraints

- Zero refused connections during upgrade; existing in-flight HTTP requests drain (10 s grace); long-lived SSE sessions reconnect.
- `serve --stdio` unchanged; non-unix platforms fall back to a plain listener.
- No new dependencies; no plist/unit changes; `domain` stays stdlib-only.
- Tests: no `time.Sleep` in `_test.go`; `t.Context()`; use channels/timers; injectable functions for signals/spawning; goroutines always cleaned up.
- Quality gates on every task: `make test` (race + shuffle), `make lint`, `make crap` (CRAP ≤ 10), `make tidy`. The final task also runs `make test-e2e` and `make bench`.

## Review Focus

- **SO_REUSEPORT listener semantics:** two listeners bind the same address, closing one leaves the other serving; non-unix fallback compiles and works.
- **Readiness protocol:** worker signals ready only after listener bound and serving; initial worker failure makes supervisor exit non-zero; failed upgrade worker leaves the old worker serving and is killed.
- **Drain behavior:** old worker closes listener, drains in-flight requests up to timeout, force-closes after, exits 0 (no `http: Server closed` error); timed-out worker is killed by supervisor.
- **Upgrade CLI:** missing/stale/invalid pidfile gives a clear error; `--config` affects pidfile path; tests inject signal sending (never signal test processes).
- **Real e2e:** subprocess supervisor + worker + `veronica upgrade` serves requests continuously across handoff with zero connection errors; cleanup leaves no child processes.

---

### Task 1: SO_REUSEPORT listener and `ServeListener`/`Close` (transport)

**Files:**
- Create: `internal/transport/listener_unix.go`
- Create: `internal/transport/listener_other.go`
- Modify: `internal/transport/upstream.go`
- Create: `internal/transport/listener_test.go`

**Interfaces:**
- Produces:
  - `func ListenReusePort(addr string) (net.Listener, error)`
  - `func (u *UpstreamServer) ServeListener(ln net.Listener, handler http.Handler) error`
  - `func (u *UpstreamServer) Close() error`

- [ ] **Step 1: Write the failing tests**

Create `internal/transport/listener_test.go` (package `transport_test`):

```go
package transport_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/registry"
	"github.com/mfenderov/veronica/internal/transport"
)

func TestListenReusePortSameAddress(t *testing.T) {
	t.Parallel()

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("probe listen failed: %v", err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()

	first, err := transport.ListenReusePort(addr)
	if err != nil {
		t.Fatalf("first ListenReusePort failed: %v", err)
	}
	t.Cleanup(func() { _ = first.Close() })

	second, err := transport.ListenReusePort(addr)
	if err != nil {
		t.Fatalf("second ListenReusePort on same address failed: %v", err)
	}
	t.Cleanup(func() { _ = second.Close() })

	if first.Addr().String() != second.Addr().String() {
		t.Fatalf("addresses differ: %s vs %s", first.Addr(), second.Addr())
	}
}

func TestServeListenerServesAndShutsDown(t *testing.T) {
	t.Parallel()

	upstream := transport.NewUpstreamServer(registry.New())
	ln, err := transport.ListenReusePort("127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenReusePort failed: %v", err)
	}

	var wg sync.WaitGroup
	var serveErr error
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		serveErr = upstream.ServeListener(ln, handler)
	}()

	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://" + ln.Addr().String() + "/")
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", resp.StatusCode)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := upstream.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}
	wg.Wait()
	if serveErr != nil {
		t.Fatalf("ServeListener returned %v, want nil after Shutdown", serveErr)
	}
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/transport/ -run 'TestListenReusePort|TestServeListener' -v`
Expected: FAIL — `transport.ListenReusePort`, `ServeListener` undefined.

- [ ] **Step 3: Implement the listener helpers**

`internal/transport/listener_unix.go`:

```go
//go:build unix

package transport

import (
	"context"
	"net"
	"syscall"
)

// ListenReusePort listens on addr with SO_REUSEADDR and SO_REUSEPORT so a new
// worker can bind the same address while the previous one drains.
func ListenReusePort(addr string) (net.Listener, error) {
	lc := net.ListenConfig{
		Control: func(_, _ string, c syscall.RawConn) error {
			var sockErr error
			if err := c.Control(func(fd uintptr) {
				if err := syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1); err != nil {
					sockErr = err
					return
				}
				sockErr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEPORT, 1)
			}); err != nil {
				return err
			}
			return sockErr
		},
	}
	return lc.Listen(context.Background(), "tcp", addr)
}
```

`internal/transport/listener_other.go`:

```go
//go:build !unix

package transport

import "net"

// ListenReusePort falls back to a plain listener on platforms without
// SO_REUSEPORT.
func ListenReusePort(addr string) (net.Listener, error) {
	return net.Listen("tcp", addr)
}
```

- [ ] **Step 4: Add `ServeListener` and `Close` to `UpstreamServer`**

In `internal/transport/upstream.go` (add `errors` import if missing):

```go
// ServeListener serves the gateway handler on the supplied listener and stores
// the server so Shutdown/Close can stop it. A server closed via Shutdown or
// Close returns nil.
func (u *UpstreamServer) ServeListener(ln net.Listener, handler http.Handler) error {
	u.mu.Lock()
	u.httpServer = &http.Server{Handler: handler}
	srv := u.httpServer
	u.mu.Unlock()

	err := srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Close force-closes the HTTP server and active SSE sessions.
func (u *UpstreamServer) Close() error {
	u.mu.RLock()
	srv := u.httpServer
	u.mu.RUnlock()

	u.sseServer.CloseSessions()
	if srv != nil {
		return srv.Close()
	}
	return nil
}
```

- [ ] **Step 5: Run tests to verify they pass**

Run: `go test -race ./internal/transport/...`
Expected: PASS.

- [ ] **Step 6: Commit**

```bash
git add internal/transport/listener_unix.go internal/transport/listener_other.go internal/transport/upstream.go internal/transport/listener_test.go
git commit -m "feat(transport): add SO_REUSEPORT listener and listener-based server start"
```

---

### Task 2: Worker mode: readiness signalling and graceful drain

**Files:**
- Modify: `cmd/veronica/main.go`
- Modify: `cmd/veronica/main_test.go`

**Interfaces:**
- Produces:
  - `const readyFDEnv = "VERONICA_READY_FD"`
  - `const workerDrainTimeout = 10 * time.Second`
  - `func notifyReady() error`
  - `func runHTTPServer(app *appContext, upstream *transport.UpstreamServer, cancel context.CancelFunc) error` (refactored to bind `transport.ListenReusePort`, signal ready, drain on signals)
  - hidden `--worker` flag on `serve`

- [ ] **Step 1: Write the failing tests**

Add to `cmd/veronica/main_test.go`:

```go
func TestNotifyReadyWritesToPipe(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("Pipe failed: %v", err)
	}
	defer func() { _ = r.Close() }()
	t.Setenv("VERONICA_READY_FD", strconv.Itoa(int(w.Fd())))

	if err := notifyReady(); err != nil {
		t.Fatalf("notifyReady failed: %v", err)
	}
	buf := make([]byte, 16)
	n, err := r.Read(buf)
	if err != nil {
		t.Fatalf("Read failed: %v", err)
	}
	if string(buf[:n]) != "ready\n" {
		t.Fatalf("ready payload = %q, want %q", buf[:n], "ready\n")
	}
}

func TestNotifyReadyNoOpsWithoutEnv(t *testing.T) {
	t.Setenv("VERONICA_READY_FD", "")
	if err := notifyReady(); err != nil {
		t.Fatalf("notifyReady without env failed: %v", err)
	}
}

func TestNotifyReadyRejectsInvalidFD(t *testing.T) {
	t.Setenv("VERONICA_READY_FD", "not-a-number")
	if err := notifyReady(); err == nil {
		t.Fatal("expected error for invalid ready fd")
	}
}

func TestServeCmd_WorkerFlagHidden(t *testing.T) {
	t.Parallel()
	cmd := newServeCmd()
	flag := cmd.Flag("worker")
	if flag == nil {
		t.Fatal("expected --worker flag on serve")
	}
	if !flag.Hidden {
		t.Fatal("expected --worker flag to be hidden")
	}
}
```

Add `strconv` to `main_test.go` imports if missing.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./cmd/veronica/ -run 'TestNotifyReady|TestServeCmd_WorkerFlagHidden' -v`
Expected: FAIL — `notifyReady` undefined, `--worker` flag missing.

- [ ] **Step 3: Implement readiness, worker flag, and drain**

In `cmd/veronica/main.go`:
- Add constants:
  ```go
  const readyFDEnv = "VERONICA_READY_FD"
  const workerDrainTimeout = 10 * time.Second
  ```
- Add `notifyReady`:

  ```go
  func notifyReady() error {
      raw := os.Getenv(readyFDEnv)
      if raw == "" {
          return nil
      }
      fd, err := strconv.Atoi(raw)
      if err != nil {
          return fmt.Errorf("invalid %s: %w", readyFDEnv, err)
      }
      f := os.NewFile(uintptr(fd), "ready-pipe")
      if f == nil {
          return fmt.Errorf("invalid ready fd %d", fd)
      }
      _, writeErr := f.WriteString("ready\n")
      closeErr := f.Close()
      if writeErr != nil {
          return writeErr
      }
      return closeErr
  }
  ```

- Change `newServeCmd` to add a hidden `--worker` bool flag (`cmd.Flags().BoolVar(&workerMode, "worker", false, "run as an internal worker process"); _ = cmd.Flags().MarkHidden("worker")`). RunE routing:
  ```go
  RunE: func(cmd *cobra.Command, args []string) error {
      if stdioMode {
          app, err := setupApp(cfgPath)
          if err != nil {
              return err
          }
          return runServer(app, true)
      }
      if workerMode {
          app, err := setupApp(cfgPath)
          if err != nil {
              return err
          }
          return runServer(app, false)
      }
      return runSupervisor(cfgPath)
  },
  ```
  (`runSupervisor` is added in Task 3; for this task keep a temporary placeholder? No — implement Task 2 before Task 3; to compile in this task, keep previous behavior for non-worker: `app, err := setupApp(cfgPath); ...; return runServer(app, false)` and Task 3 replaces it with `runSupervisor(cfgPath)`. Do that.)
- Refactor `runServer(app, stdioMode)` to keep stdio path unchanged and for HTTP call new `runHTTPServer(app, upstream, cancel)` which:
  - builds gateway handler, calls `transport.ListenReusePort(app.cfg.Server.Addr)`, starts `ServeListener` in a goroutine, prints the `[veronica] 🛰️ Veronica gateway listening on %s/sse` line, calls `notifyReady()`, then waits on signals (`os.Interrupt`, `syscall.SIGTERM`) or serve error.
  - On signal: print `\n[veronica] Shutting down...`; create `context.WithTimeout(context.Background(), workerDrainTimeout)`; call `upstream.Shutdown(shutdownCtx)`; if it errors call `upstream.Close()`; stop module clients via `app.reg.ListModules()` + `app.reg.GetClient(name)` + `client.Stop(shutdownCtx)` (ignore errors); cancel app context; return nil (ServeListener's nil result ignored).
  - `setupGracefulShutdown` previously used by `runHTTPServer` is removed if no longer referenced (check usages with grep).
- Keep `runServer` signature for stdio; HTTP branch now uses `app.cfg.Server`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test -race ./cmd/veronica/...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/veronica/main.go cmd/veronica/main_test.go
git commit -m "feat(cmd): add worker readiness signalling and graceful drain"
```

---

### Task 3: Supervisor process and pidfile

**Files:**
- Create: `cmd/veronica/supervisor.go`
- Create: `cmd/veronica/supervisor_test.go`
- Modify: `cmd/veronica/main.go` (`serve` daemon path calls `runSupervisor(cfgPath)`)

**Interfaces:**
- Produces:
  - `func pidFilePath(cfgPath string) (string, error)`
  - `func writePidFile(path string, pid int) error`
  - `func readPidFile(path string) (int, error)`
  - `type workerProc struct { pid int; ready <-chan struct{}; exited <-chan struct{}; signal func(os.Signal) error }` (exited is closed when the process exits)
  - `type supervisorConfig struct { cfgPath, execPath, pidPath string; readyTimeout, drainTimeout, restartDelay time.Duration; spawn func(cfgPath, execPath string) (*workerProc, error) }`
  - `func runSupervisorLoop(cfg supervisorConfig, signals <-chan os.Signal) error`
  - `func runSupervisor(cfgPath string) error`
  - `func spawnWorker(cfgPath, execPath string) (*workerProc, error)`

- [ ] **Step 1: Write the failing tests**

Create `cmd/veronica/supervisor_test.go` (package `main`):

```go
package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

type fakeWorker struct {
	proc    *workerProc
	signals chan os.Signal
	ready   chan struct{}
	exited  chan struct{}
}

func newFakeWorker(pid int) *fakeWorker {
	ready := make(chan struct{})
	exited := make(chan struct{})
	signals := make(chan os.Signal, 4)
	return &fakeWorker{
		proc: &workerProc{
			pid:    pid,
			ready:  ready,
			exited: exited,
			signal: func(sig os.Signal) error {
				signals <- sig
				return nil
			},
		},
		signals: signals,
		ready:   ready,
		exited:  exited,
	}
}

func TestPidFileRoundTrip(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "veronica.pid")
	if err := writePidFile(path, 4321); err != nil {
		t.Fatalf("writePidFile failed: %v", err)
	}
	pid, err := readPidFile(path)
	if err != nil {
		t.Fatalf("readPidFile failed: %v", err)
	}
	if pid != 4321 {
		t.Fatalf("pid = %d, want 4321", pid)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile failed: %v", err)
	}
	if strings.TrimSpace(string(raw)) != strconv.Itoa(4321) {
		t.Fatalf("unexpected pidfile contents %q", string(raw))
	}
}

func TestPidFilePathBesideConfig(t *testing.T) {
	t.Parallel()
	cfgPath := filepath.Join(t.TempDir(), "custom.yaml")
	pidPath, err := pidFilePath(cfgPath)
	if err != nil {
		t.Fatalf("pidFilePath failed: %v", err)
	}
	if pidPath != filepath.Join(filepath.Dir(cfgPath), "veronica.pid") {
		t.Fatalf("pidPath = %q", pidPath)
	}
}

func TestSupervisorLoopUpgradeHandsOffAfterReady(t *testing.T) {
	t.Parallel()

	oldWorker := newFakeWorker(100)
	newWorker := newFakeWorker(200)
	spawned := []*fakeWorker{oldWorker, newWorker}
	spawnCount := 0
	cfg := supervisorConfig{
		cfgPath:      "/tmp/config.yaml",
		execPath:     "/bin/veronica",
		readyTimeout: time.Second,
		drainTimeout: time.Second,
		restartDelay: 0,
		spawn: func(_, _ string) (*workerProc, error) {
			w := spawned[spawnCount]
			spawnCount++
			return w.proc, nil
		},
	}
	signals := make(chan os.Signal, 2)
	done := make(chan error, 1)
	go func() { done <- runSupervisorLoop(cfg, signals) }()

	close(oldWorker.ready)
	// Wait until old is active: send upgrade after a sync trick — send SIGUSR2 is
	// accepted only once loop is running; the buffered signal channel handles it.
	signals <- syscall.SIGUSR2

	// New worker must report ready before old receives SIGTERM.
	select {
	case sig := <-oldWorker.signals:
		t.Fatalf("old worker received %v before new worker became ready", sig)
	case <-time.After(50 * time.Millisecond):
	}
	close(newWorker.ready)

	select {
	case sig := <-oldWorker.signals:
		if sig != syscall.SIGTERM {
			t.Fatalf("old worker signal = %v, want SIGTERM", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("old worker was not asked to drain")
	}
	close(oldWorker.exited)

	// New worker is active; supervisor shutdown should signal it.
	signals <- syscall.SIGTERM
	select {
	case sig := <-newWorker.signals:
		if sig != syscall.SIGTERM {
			t.Fatalf("new worker signal = %v, want SIGTERM", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("new worker was not signaled on shutdown")
	}
	close(newWorker.exited)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runSupervisorLoop returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("supervisor loop did not finish")
	}
}

func TestSupervisorLoopFailedUpgradeKeepsOldWorker(t *testing.T) {
	t.Parallel()

	oldWorker := newFakeWorker(100)
	newWorker := newFakeWorker(200)
	spawned := []*fakeWorker{oldWorker, newWorker}
	spawnCount := 0
	cfg := supervisorConfig{
		cfgPath:      "/tmp/config.yaml",
		execPath:     "/bin/veronica",
		readyTimeout: 30 * time.Millisecond,
		drainTimeout: time.Second,
		spawn: func(_, _ string) (*workerProc, error) {
			w := spawned[spawnCount]
			spawnCount++
			return w.proc, nil
		},
	}
	signals := make(chan os.Signal, 2)
	done := make(chan error, 1)
	go func() { done <- runSupervisorLoop(cfg, signals) }()

	close(oldWorker.ready)
	signals <- syscall.SIGUSR2
	// New worker dies before ready.
	close(newWorker.exited)

	// Old worker must stay alive (no SIGTERM).
	select {
	case sig := <-oldWorker.signals:
		if sig != os.Kill {
			t.Fatalf("old worker unexpectedly signaled with %v", sig)
		}
	case <-time.After(100 * time.Millisecond):
	}

	signals <- syscall.SIGTERM
	select {
	case sig := <-oldWorker.signals:
		if sig != syscall.SIGTERM {
			t.Fatalf("old worker signal = %v, want SIGTERM", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("old worker was not signaled on shutdown")
	}
	close(oldWorker.exited)
	<-done
}

func TestSupervisorLoopRestartsCrashedWorker(t *testing.T) {
	t.Parallel()

	first := newFakeWorker(100)
	second := newFakeWorker(200)
	spawned := []*fakeWorker{first, second}
	spawnCount := 0
	spawnedCh := make(chan int, 2)
	cfg := supervisorConfig{
		cfgPath:      "/tmp/config.yaml",
		execPath:     "/bin/veronica",
		readyTimeout: time.Second,
		drainTimeout: time.Second,
		spawn: func(_, _ string) (*workerProc, error) {
			w := spawned[spawnCount]
			spawnCount++
			spawnedCh <- w.proc.pid
			return w.proc, nil
		},
	}
	signals := make(chan os.Signal, 2)
	done := make(chan error, 1)
	go func() { done <- runSupervisorLoop(cfg, signals) }()

	select {
	case pid := <-spawnedCh:
		if pid != 100 {
			t.Fatalf("initial worker pid = %d, want 100", pid)
		}
	case <-time.After(time.Second):
		t.Fatal("initial worker was not spawned")
	}
	close(first.ready)
	close(first.exited) // crash

	select {
	case pid := <-spawnedCh:
		if pid != 200 {
			t.Fatalf("replacement worker pid = %d, want 200", pid)
		}
	case <-time.After(time.Second):
		t.Fatal("replacement worker was not spawned")
	}
	close(second.ready)

	signals <- syscall.SIGTERM
	select {
	case sig := <-second.signals:
		if sig != syscall.SIGTERM {
			t.Fatalf("replacement signal = %v, want SIGTERM", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("replacement worker not signaled")
	}
	close(second.exited)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runSupervisorLoop returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("supervisor loop did not finish")
	}
}

func TestSupervisorLoopInitialWorkerFailureReturnsError(t *testing.T) {
	t.Parallel()

	failing := newFakeWorker(100)
	cfg := supervisorConfig{
		cfgPath:      "/tmp/config.yaml",
		execPath:     "/bin/veronica",
		readyTimeout: time.Second,
		drainTimeout: time.Second,
		spawn: func(_, _ string) (*workerProc, error) {
			return failing.proc, nil
		},
	}
	signals := make(chan os.Signal, 1)
	done := make(chan error, 1)
	go func() { done <- runSupervisorLoop(cfg, signals) }()
	close(failing.exited)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error from initial worker failure")
		}
	case <-time.After(time.Second):
		t.Fatal("supervisor loop did not return on initial failure")
	}
}
```

(If the concurrency test races with `spawnCount`, guard access or avoid parallel tests for these; keep these tests non-parallel if needed.)

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./cmd/veronica/ -run 'TestPidFile|TestSupervisorLoop' -v`
Expected: FAIL — new symbols undefined.

- [ ] **Step 3: Implement `cmd/veronica/supervisor.go`**

Implement:
- `pidFilePath(cfgPath)`: if `cfgPath == ""` use `defaultPaths()` config path; return `filepath.Join(filepath.Dir(resolved), "veronica.pid")`.
- `writePidFile`: `os.MkdirAll(dir, 0o700)` then `os.WriteFile(path, []byte(strconv.Itoa(pid)), 0o600)`. `readPidFile`: read/trim/`strconv.Atoi`, error on empty/invalid. `removePidFile`: `os.Remove` ignoring not-exist.
- `runSupervisorLoop(cfg, signals)`:
  - initial spawn worker; `waitReady` with `readyTimeout`; on spawn/ready error stop/kill worker and return error.
  - main select loop:
    - signal `syscall.SIGUSR2`: call `handoff` helper:
      - spawn new worker; if error log warn continue.
      - waitReady(new, readyTimeout); on failure: log warn, signal new `os.Kill`, wait for its exited channel with a bounded timer (ignore timeout), continue with old.
      - on success: `stopWorker(active, drainTimeout)` (signal SIGTERM, wait exited up to drainTimeout; on timeout signal os.Kill, wait exited, log warn); active = new; log `[veronica] upgrade complete (worker pid %d)`.
    - signal `os.Interrupt`/`syscall.SIGTERM`: `stopWorker(active, drainTimeout)`, return nil.
    - `<-active.exited`: log warn; wait `restartDelay` (timer; skip if <=0); spawn replacement; waitReady; on failure return fmt.Errorf(...); active = replacement; log `[veronica] worker ready (pid %d)`; continue.
  - waitReady helper: uses `time.NewTimer(timeout)`, select ready / exited / timer; exited before ready returns an error ("worker exited before ready").
  - stopWorker helper as above, returning error if forced kill.
- `spawnWorker(cfgPath, execPath)`: os.Pipe; `exec.Command(execPath, "serve", "--worker", "--config", cfgPath)`; inherit stdout/stderr (`os.Stdout`, `os.Stderr`); `ExtraFiles = []*os.File{w}`; `Env = append(os.Environ(), readyFDEnv+"=3")`; Start; close w; goroutine reads lines until `"ready"` → close ready; Wait goroutine closes exited; signal func `cmd.Process.Signal`.
- `runSupervisor(cfgPath)`:
  - resolve cfgPath via defaultPaths if empty; pidPath via pidFilePath; execPath via `resolveExecPath()` (`os.Args[0]`; if no path separator use `exec.LookPath`; `filepath.Abs`; do NOT `EvalSymlinks`).
  - `writePidFile`; defer `removePidFile`.
  - signal channel; `signal.Notify(ch, syscall.SIGUSR2, syscall.SIGINT, syscall.SIGTERM)`; defer `signal.Stop`.
  - call `runSupervisorLoop` with defaults: `readyTimeout: 60*time.Second`, `drainTimeout: 15*time.Second`, `restartDelay: time.Second`, `spawn: spawnWorker`. Return error. If initial worker fails, remove pidfile (defer) and return error.
  - Logs: `fmt.Printf("[veronica] worker ready (pid %d)\n", active.pid)` after initial and replacement ready; upgrade complete line above.
- Modify `newServeCmd` RunE daemon branch to `return runSupervisor(cfgPath)`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test -race ./cmd/veronica/...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/veronica/supervisor.go cmd/veronica/supervisor_test.go cmd/veronica/main.go
git commit -m "feat(cmd): supervise a worker process and hand off on SIGUSR2"
```

---

### Task 4: `veronica upgrade` CLI

**Files:**
- Create: `cmd/veronica/upgrade.go`
- Create: `cmd/veronica/upgrade_test.go`
- Modify: `cmd/veronica/main.go` (register command)
- Modify: `cmd/veronica/main_test.go` (`TestNewRootCmd_Subcommands` includes `upgrade`)

**Interfaces:**
- Produces:
  - `func newUpgradeCmd() *cobra.Command`
  - `func runUpgrade(cfgPath string, send func(pid int, sig os.Signal) error, out io.Writer) error`

- [ ] **Step 1: Write the failing tests**

Create `cmd/veronica/upgrade_test.go` (package `main`):

```go
package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestRunUpgradeSignalsSupervisor(t *testing.T) {
	t.Parallel()

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	pidPath, err := pidFilePath(cfgPath)
	if err != nil {
		t.Fatalf("pidFilePath failed: %v", err)
	}
	if err := writePidFile(pidPath, 4242); err != nil {
		t.Fatalf("writePidFile failed: %v", err)
	}

	var gotPID int
	var gotSig os.Signal
	var out bytes.Buffer
	err = runUpgrade(cfgPath, func(pid int, sig os.Signal) error {
		gotPID = pid
		gotSig = sig
		return nil
	}, &out)
	if err != nil {
		t.Fatalf("runUpgrade failed: %v", err)
	}
	if gotPID != 4242 || gotSig != syscall.SIGUSR2 {
		t.Fatalf("signaled pid=%d sig=%v, want 4242 SIGUSR2", gotPID, gotSig)
	}
	if !strings.Contains(out.String(), "4242") {
		t.Fatalf("output %q does not mention pid", out.String())
	}
}

func TestRunUpgradeErrors(t *testing.T) {
	t.Parallel()

	cfgPath := filepath.Join(t.TempDir(), "missing", "config.yaml")
	if err := runUpgrade(cfgPath, func(int, os.Signal) error { return nil }, &bytes.Buffer{}); err == nil {
		t.Fatal("expected error for missing pidfile")
	}

	badDir := t.TempDir()
	badCfg := filepath.Join(badDir, "config.yaml")
	pidPath, _ := pidFilePath(badCfg)
	if err := os.WriteFile(pidPath, []byte("not-a-pid"), 0o600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	if err := runUpgrade(badCfg, func(int, os.Signal) error { return nil }, &bytes.Buffer{}); err == nil {
		t.Fatal("expected error for invalid pidfile")
	}

	goodDir := t.TempDir()
	goodCfg := filepath.Join(goodDir, "config.yaml")
	goodPid, _ := pidFilePath(goodCfg)
	if err := writePidFile(goodPid, 999); err != nil {
		t.Fatalf("writePidFile failed: %v", err)
	}
	if err := runUpgrade(goodCfg, func(int, os.Signal) error { return errors.New("denied") }, &bytes.Buffer{}); err == nil {
		t.Fatal("expected signal error to propagate")
	}
}

func TestUpgradeCmdHasConfigFlag(t *testing.T) {
	t.Parallel()
	cmd := newUpgradeCmd()
	if cmd.Flag("config") == nil {
		t.Fatal("expected --config flag on upgrade command")
	}
}
```

Also add `"upgrade"` to the expected command names in `TestNewRootCmd_Subcommands`.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./cmd/veronica/ -run 'TestRunUpgrade|TestUpgradeCmd|TestNewRootCmd_Subcommands' -v`
Expected: FAIL — `newUpgradeCmd`/`runUpgrade` undefined.

- [ ] **Step 3: Implement `cmd/veronica/upgrade.go`**

```go
package main

import (
	"fmt"
	"io"
	"os"
	"syscall"

	"github.com/spf13/cobra"
)

func newUpgradeCmd() *cobra.Command {
	var cfgPath string
	cmd := &cobra.Command{
		Use:   "upgrade",
		Short: "Hand off the running gateway to the current binary without downtime",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runUpgrade(cfgPath, signalProcess, cmd.OutOrStdout())
		},
	}
	cmd.Flags().StringVarP(&cfgPath, "config", "c", "", "path to config file (default: ~/.config/veronica/config.yaml)")
	return cmd
}

func signalProcess(pid int, sig os.Signal) error {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return proc.Signal(sig)
}

func runUpgrade(cfgPath string, send func(pid int, sig os.Signal) error, out io.Writer) error {
	pidPath, err := pidFilePath(cfgPath)
	if err != nil {
		return err
	}
	pid, err := readPidFile(pidPath)
	if err != nil {
		return fmt.Errorf("no running supervisor found (%s): %w", pidPath, err)
	}
	if err := send(pid, syscall.SIGUSR2); err != nil {
		return fmt.Errorf("failed to signal supervisor pid %d: %w", pid, err)
	}
	fmt.Fprintf(out, "upgrade signal sent to supervisor pid %d\n", pid)
	return nil
}
```

Register `rootCmd.AddCommand(newUpgradeCmd())` in `newRootCmd`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test -race ./cmd/veronica/...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/veronica/upgrade.go cmd/veronica/upgrade_test.go cmd/veronica/main.go cmd/veronica/main_test.go
git commit -m "feat(cmd): add veronica upgrade command"
```

---

### Task 5: Docs, real subprocess e2e test, and full gates (bench + e2e)

**Files:**
- Modify: `README.md`
- Modify: `AGENTS.md`
- Create: `e2e/zero_downtime_e2e_test.go`

- [ ] **Step 1: Write the e2e test**

Create `e2e/zero_downtime_e2e_test.go` (package `e2e_test`). It builds the real binary, runs a supervisor with a minimal temp config (one disabled module, free loopback port, isolated `HOME`), hammers the gateway with HTTP requests while running `<bin> upgrade --config <cfg>`, waits for the supervisor's `upgrade complete` log line, and asserts zero connection errors; then SIGTERMs the supervisor and asserts exit 0 + pidfile removed. Use `t.Setenv("HOME", tempHome)` and do NOT mark the test `t.Parallel()`.

Key details:
- Build binary: `exec.Command("go", "build", "-o", binPath, "../cmd/veronica")` with `cmd.Dir` = current test dir (e2e); fail test on error.
- Temp config file with `server.addr` = free loopback addr (find via `net.Listen("tcp","127.0.0.1:0")`, capture, close) and `server.oauth_callback_addr` = another free loopback addr, `modules.dummy.disabled: true`.
- Start `exec.Command(binPath, "serve", "--config", cfgPath)` with `StdoutPipe()`; scan lines in goroutine sending to a channel; wait for line containing `worker ready` (timeout 15 s).
- Request loop: `http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 2 * time.Second}`; POST to `http://<addr>/mcp` with JSON initialize payload and `Content-Type: application/json`, `Accept: application/json, text/event-stream`; close body; increment atomic counter; on any error send to `errCh` and stop. Loop until a stop channel closes.
- Run `exec.Command(binPath, "upgrade", "--config", cfgPath)`; expect exit 0 and output containing `upgrade signal sent`.
- Wait on line channel for `upgrade complete` (timeout 30 s). Stop request loop; assert `errCh` empty and counter > 0.
- Send SIGTERM to supervisor; wait for `cmd.Wait()` with timeout (exit 0); assert pidfile (`filepath.Join(filepath.Dir(cfgPath), "veronica.pid")`) removed.
- `t.Cleanup` kills supervisor/process group on failure so no processes leak.

- [ ] **Step 2: Run the new e2e test to verify it fails before wiring / passes with implementation**

Run: `go test -race ./e2e/ -run TestZeroDowntimeUpgradeE2E -v`
Expected: PASS.

- [ ] **Step 3: Update docs**

`README.md`:
- CLI usage block: add
  ```bash
  # Hand off the running gateway to the current binary with zero refused connections
  veronica upgrade
  ```
- Add a short "Zero-downtime upgrades" subsection describing supervisor/worker, SO_REUSEPORT, `veronica upgrade`, 10 s drain (SSE sessions reconnect), and that the first install after this change needs one normal restart to start the supervisor.

`AGENTS.md`:
- Essential commands: add `veronica upgrade` context under CLI/runtime section (or architecture note).
- Architecture/runtime description: `serve` supervisor spawns hidden `serve --worker`; worker binds SO_REUSEPORT; readiness fd 3 env `VERONICA_READY_FD`; pidfile `~/.config/veronica/veronica.pid`; SIGUSR2 handoff; SIGTERM drain; `transport.ListenReusePort`/`ServeListener`/`Close`.
- Gotchas: upgrade only works when the running daemon is a supervisor (first version needs one normal restart); `serve --stdio` bypasses supervisor; ready fd 3 contract.

- [ ] **Step 4: Run all gates, benchmarks and e2e**

Run: `make test`, `make test-e2e`, `make bench`, `make lint`, `make crap`, `make tidy`
Expected: all green. Record outputs in your report (test/e2e counts, benchmark summary).

- [ ] **Step 5: Commit**

```bash
git add README.md AGENTS.md e2e/zero_downtime_e2e_test.go
git commit -m "docs: document zero-downtime upgrades and add e2e coverage"
```
