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

- A. **Supervisor + worker with SO_REUSEPORT** (chosen). `veronica serve` becomes
  a stable supervisor under launchd/systemd. Workers own the port and mount
  modules. Upgrade spawns a new worker, waits until it is ready on the same port
  via SO_REUSEPORT while the old worker keeps serving, then drains the old one.
  Launchd/systemd never see the supervisor exit, so supervision stays intact and
  the plist/unit need no changes.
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
  - Creates an `os.Pipe` per worker; write end is passed as `ExtraFiles` fd 3
    with `VERONICA_READY_FD=3`. Worker writes `ready\n` and closes the fd once
    its listener is bound and serving. Supervisor waits for readiness.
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
  `UpstreamServer`, meta-tools). It binds the port with `SO_REUSEPORT` (see §5),
  writes readiness to fd 3 when bound and serving, and on `SIGTERM` drains
  gracefully. The `--worker` flag is hidden from help. `serve --stdio` bypasses
  the supervisor entirely and keeps its current single-process path.

## 5. Listener and handoff mechanics

- New `transport` helper (unix build tag; no-op fallback for other platforms)
  creates the listener with `net.ListenConfig{Control: ...}` setting
  `SO_REUSEADDR` and `SO_REUSEPORT` before bind. `UpstreamServer` gains
  `ServeListener(ln net.Listener, handler http.Handler) error` which stores the
  `http.Server` and runs `Serve(ln)`; `Start`/`StartWithHandler` remain for tests.
- Handoff sequence:
  1. Supervisor spawns worker B (new binary). Worker B mounts modules in parallel
     (~5 s) while worker A keeps accepting and serving.
  2. Worker B binds the same address with SO_REUSEPORT, starts serving, signals
     ready. Both workers can accept; brief overlap is harmless.
  3. Supervisor sends SIGTERM to worker A. Worker A closes its listener (stops
     accepting; B stays bound), calls `http.Server.Shutdown` with a drain grace
     timeout (10 s default constant), then closes remaining connections
     (`Close`) and exits 0. In-flight requests finish; long-lived SSE sessions
     get up to 10 s then reconnect to B.
  4. Supervisor marks B active. New connections never hit a closed port.
- Worker bind failure / module mount failure before ready: worker exits non-zero
  without signalling ready; supervisor kills it and keeps A.

## 6. CLI: `veronica upgrade`

- Reads the pidfile (respecting `--config` path), verifies the process exists,
  sends `SIGUSR2`, prints the target PID. Missing/stale pidfile → clear error
  (“no running supervisor; restart the service once to migrate”).
- Signal sending is injected in tests (no real signals to test processes).

## 7. Testability and code placement

- `cmd/veronica/supervisor.go` (new): supervisor loop, worker spawning with
  injectable spawn/ready/signal hooks, pidfile read/write, handoff state machine,
  drain; `cmd/veronica/supervisor_test.go`: fake worker channels prove handoff
  waits for ready, failed replacement keeps old worker, old worker is drained
  after new ready, crash restart, initial failure exits non-zero, pidfile
  lifecycle. `SIGUSR2` triggers upgrade.
- `cmd/veronica/main.go`: `serve --worker` hidden flag and worker run path,
  `upgrade` command registration; `runServer`/`runHTTPServer` split so worker
  binds via the SO_REUSEPORT listener and signals readiness; drain/shutdown path
  on SIGTERM (graceful `Shutdown` with timeout, no `http: Server closed` error
  path noise).
- `cmd/veronica/main_test.go` / `service_test.go`: CLI flags, upgrade pidfile
  tests with injected signal func, existing service rendering unchanged.
- `internal/transport/listener_unix.go` + fallback: `reusePortListener(addr)`
  and `ServeListener`; tests verify two listeners can bind the same address with
  SO_REUSEPORT and that closing one leaves the other serving.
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
