# Zero-Downtime Upgrades — Design (2026-12-23)

Status: **draft for review** — no code until approved.
Implementation follows via `writing-plans` + TDD.

## 1. Context

`veronica serve` currently runs as one process under launchd/systemd. A restart
(`launchctl kickstart -k`, `brew upgrade` + restart) kills the process before the
new one starts, so the port is closed for the whole startup window (~5 s after
the performance work). Long-lived client sessions also drop.

Goal: upgrades and restarts of the gateway binary should cause **no refused
connections** — new requests switch to the new worker with zero gap. Existing
in-flight requests drain gracefully; long-lived SSE/streamable sessions get a
grace period and reconnect to the new worker.

## 2. Goals / Non-goals

Goals:
- Zero refused connections during a binary upgrade: new connections are always
  accepted by the old or new worker.
- Keep launchd/systemd supervision intact across upgrades (no plist/unit changes).
- `veronica upgrade` CLI triggers a handoff for a running supervisor daemon.
- Existing in-flight HTTP requests finish (or hit the drain timeout); module
  children of the old worker shut down.
- No new dependencies; Linux + macOS supported.

Non-goals:
- Preserving long-lived MCP sessions across the handoff (they drain/reconnect
  after the grace period).
- Changing `serve --stdio` (single-client stdio mode stays one process).
- Zero-downtime for the very first deployment of this version (the current
  non-supervisor daemon needs one normal restart to become a supervisor).
- Reloading config on handoff; a worker reads config at start as today.
- Listen-before-mount: workers still mount modules before listening, but the old
  worker serves during that time.

## 3. Approaches considered

- A. **Supervisor + workers sharing one listening socket** (chosen).
  `veronica serve` becomes a stable supervisor under launchd/systemd. The
  supervisor binds the port once with SO_REUSEPORT and owns the listening socket
  for its lifetime; workers inherit a duplicate via fd 4
  (`VERONICA_LISTENER_FD=4`) and mount modules. SO_REUSEPORT remains on the
  supervisor-owned socket (and on the direct non-supervised fallback). Upgrade
  spawns a new worker, waits until it is ready on the shared socket while the
  old worker keeps serving, then drains the old one. Launchd/systemd never see
  the supervisor exit, so supervision stays intact and the plist/unit need no
  changes.
- B. Launchd socket activation — port stays open via launchd, but requests wait
  during mount and sessions drop; launchd-specific, doesn't help systemd equally.
- C. Listen-first startup without handoff — cuts gap to milliseconds but sessions
  drop and clients can briefly see a partial catalog; no supervisor needed.
- D. External reverse proxy / blue-green — true zero-downtime but adds infra and
  another process; overkill for a local gateway.

## 4. Process model

- `veronica serve` (daemon mode, no `--stdio`): **supervisor** process.
  - Resolves the worker binary path from its invocation path (`os.Args[0]` via
    `exec.LookPath`/`filepath.Abs`, without resolving symlinks) so a symlinked
    path such as `~/bin/veronica -> /opt/homebrew/bin/veronica` picks up the
    newly installed binary on the next spawn.
  - Spawns and monitors one active **worker**: the same binary with a hidden
    `--worker` flag plus the same `--config` argument.
  - Loads config for `Server.Addr` (resolved default config path; load errors
    propagate), binds once via `transport.ListenReusePort` (SO_REUSEPORT), and
    keeps the listener, plus a duplicated `*os.File`, open for its lifetime.
    Each worker receives the readiness pipe write end as `ExtraFiles[0]` (fd 3
    + `VERONICA_READY_FD=3`) and the shared listener duplicate as
    `ExtraFiles[1]` (fd 4 + `VERONICA_LISTENER_FD=4`). Worker writes `ready\n`
    and closes the fd once its listener is serving. Supervisor waits for
    readiness. The parent listener file is closed only on supervisor exit.
  - Handles:
    - `SIGUSR2` — **upgrade/handoff**: spawn replacement worker, wait ready
      (60 s timeout). On success, send `SIGTERM` to the old worker, wait for it
      to exit, and make the new worker active. On failure/timeout, stop the new
      worker and keep the old one serving (log why).
    - `SIGINT`/`SIGTERM` — shutdown: signal active worker, wait for graceful
      exit, remove pidfile, exit 0.
    - Unexpected worker exit — log and respawn the active worker (preserves
      launchd KeepAlive-like recovery; 1 s throttle).
  - Writes `~/.config/veronica/veronica.pid` (0600 in the config dir, or beside
    `--config` when given) on startup; removes it on clean exit.
  - First worker must become ready or the supervisor exits non-zero with the
    error (so launchd/systemd restart handling still works for config/start
    failures).
- `veronica serve --worker` (hidden flag): the **worker** process — existing
  daemon behavior (`mountAllModules` parallel, module supervisor goroutine,
  `UpstreamServer`, meta-tools). It inherits the shared listener via
  `VERONICA_LISTENER_FD` (`workerListener` -> `transport.ListenerFromFD`), or
  falls back to binding with `SO_REUSEPORT` when run directly, marks both
  inherited fds close-on-exec (`markInheritedFDsCloseOnExec`), writes readiness
  to fd 3 when serving, and on `SIGTERM` drains gracefully. The `--worker` flag
  is hidden from help. `serve --stdio` bypasses the supervisor entirely and keeps
  its current single-process path.

## 5. Listener and handoff mechanics

- `transport.ListenReusePort` (unix build tag; plain fallback for other
  platforms) creates a listener with `net.ListenConfig{Control: ...}` setting
  `SO_REUSEADDR` and `SO_REUSEPORT` before bind. The supervisor binds once and
  owns the socket; direct non-supervised runs use the same fallback.
  `transport.ListenerFromFD(fd int) (net.Listener, error)` creates a worker's
  listener from an inherited fd via `net.FileListener` and closes the original
  file wrapper; closing that worker duplicate does not close the shared socket
  while the supervisor or another worker holds a duplicate. `UpstreamServer`
  gains `ServeListener`/`ServeListenerWithConnState` and `CloseSSESessions`;
  `Start`/`StartWithHandler` remain for tests.
- Handoff sequence:
  1. Supervisor spawns worker B (new binary) with the shared listener fd 4.
     Worker B mounts modules in parallel (~5 s) while worker A keeps accepting
     and serving from the same socket.
  2. Worker B starts serving the inherited listener, signals ready. Both workers
     accept from the shared socket queue; brief overlap is harmless.
  3. Supervisor sends SIGTERM to worker A. Worker A closes its listener
     duplicate (stops accepting; supervisor and B keep the socket open, so
     pending accept-queue connections are accepted by B with no RST/EOF),
     closes legacy `/sse` sessions, and waits for accepted connections to finish
     (`connTracker` waits until no `StateNew`/`StateActive` connection remains,
     up to the 10 s drain timeout) before calling `http.Server.Shutdown`. The
     barrier prevents Go's `http.Server.Shutdown` from dropping requests read on
     connections accepted just before shutdown started. In-flight requests
     finish; long-lived SSE sessions get up to 10 s then reconnect to B.
  4. Supervisor marks B active. New connections never hit a closed port. On
     clean supervisor shutdown the supervisor closes the listener; on supervisor
     crash workers drain via the parent-liveness stdin EOF.
- Worker bind failure / listener inheritance failure / module mount failure
  before ready: worker exits non-zero without signalling ready; supervisor kills
  it and keeps A.

## 6. CLI: `veronica upgrade`

- Reads the pidfile (respecting `--config` path), verifies the process exists,
  sends `SIGUSR2`, prints the target PID. Missing/stale pidfile → clear error
  (“no running supervisor; restart the service once to migrate”).
- Signal sending is injected in tests (no real signals to test processes).

## 7. Testability and code placement

- `cmd/veronica/supervisor.go` (new): supervisor loop, supervisor-owned listener
  and worker spawning with injectable spawn/ready/signal hooks, pidfile
  read/write, handoff state machine, drain; `cmd/veronica/supervisor_test.go`:
  fake worker channels prove handoff waits for ready, failed replacement keeps
  old worker, old worker is drained after new ready, crash restart, initial
  failure exits non-zero, pidfile lifecycle, spawn passes listener fd 4.
  `SIGUSR2` triggers upgrade.
- `cmd/veronica/main.go`: `serve --worker` hidden flag and worker run path,
  `upgrade` command registration; `runServer`/`runHTTPServer` split so worker
  inherits the shared listener via `workerListener` (fallback `ListenReusePort`)
  and signals readiness; drain/shutdown path on SIGTERM closes the listener
  duplicate, waits for the Serve loop, closes SSE sessions, waits for accepted
  connections via `connTracker`, then runs graceful `Shutdown` with timeout.
- `cmd/veronica/main_test.go` / `conn_tracker_test.go` / `service_test.go`: CLI
  flags, inherited listener and close-on-exec tests, connTracker state/wait
  tests, upgrade pidfile tests with injected signal func, existing service
  rendering unchanged.
- `internal/transport/listener_unix.go` + fallback: `ListenReusePort`, and
  `listener_fd.go`: `ListenerFromFD`; tests verify two listeners can bind the
  same address with SO_REUSEPORT, closing one leaves the other serving, and an
  inherited fd listener serves while closing its duplicate keeps the shared
  socket serving.
- `README.md`/`AGENTS.md`: document `veronica upgrade`, supervisor/worker model,
  migration (first upgrade needs one normal restart), session drain behavior.
- Existing tests: `runServer` tests unaffected; e2e gateway tests bypass CLI
  process model and stay green.

## 8. Quality gates

- TDD; `make test` (race + shuffle), `make lint`, `make crap` (CRAP ≤ 10),
  `make tidy`, `make bench` green.
- A subprocess-level smoke test (test helper process or built binary) proves
  worker readiness signaling and SIGTERM drain; live verification after merge:
  start supervisor, run `veronica upgrade`, confirm continuous requests succeed
  with zero refused connections.
