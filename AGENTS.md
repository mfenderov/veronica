# AGENTS.md

Autonomous agent guide and engineering instructions for Veronica.

`veronica` is a local Model Context Protocol (MCP) gateway and tool multiplexer in Go
(module `github.com/mfenderov/veronica`, Go 1.26+). It spawns/proxies downstream MCP
servers (local stdio processes, remote Streamable HTTP / legacy SSE) and re-exposes
their tools plus `veronica_*` meta-tools to upstream AI clients over a single endpoint.
Key libs: `mark3labs/mcp-go`, `spf13/cobra`, `charmbracelet/bubbletea+lipgloss`,
`gopkg.in/yaml.v3`, `stretchr/testify`.

## Essential commands

```bash
make build         # go build -o bin/veronica ./cmd/veronica (Version via -ldflags -X main.Version)
make test          # go test -v -race -shuffle=on ./...  (canonical; CI uses same)
make test-e2e      # go test -v -race -shuffle=on ./e2e/...
make test-coverage # coverprofile + HTML
make crap          # go test -coverprofile + `go tool gocrap -exclude '*_test.go' -max 10 ./...`
make lint          # go tool golangci-lint run  (NOT bare `golangci-lint`)
make bench         # Run gateway performance benchmarks with allocs (no unit tests)
make fmt           # go fmt ./...
make fix           # go fix ./...
make tidy          # go mod tidy && go mod tidy --diff  (CI fails if not tidy)
make clean         # rm -rf bin/ coverage.out coverage.html
make install       # build + atomic install (cp tmp + mv) to $BINDIR
# BINDIR defaults to ~/.local/bin only if dir exists AND is on PATH, else ~/bin.
# Override: make install BINDIR=/custom/bin
cog check --from-latest-tag  # Conventional Commits check (cog.toml: tag_prefix "v", main only)
```

Runtime CLI (`cmd/veronica/main.go`, `service.go`):

```bash
veronica serve                                   # supervisor daemon on 127.0.0.1:9090 (loopback by default)
veronica serve --config ~/.config/veronica/config.yaml
veronica upgrade                                 # SIGUSR2 handoff to current binary (needs running supervisor + pidfile)
veronica upgrade --config <path>                 # uses <config dir>/veronica.pid
veronica serve --stdio                           # single-client stdio mode, no TCP (quiet: suppresses mount logs)
veronica tui                                     # Bubble Tea dashboard (default endpoint http://localhost:9090/sse)
veronica tui --endpoint http://localhost:9090/sse
veronica list                                    # NAME/TRANSPORT/TARGET table from on-disk config (sorted)
veronica doctor                                  # read-only Diagnose over config+auth.json; exits non-zero on any error
veronica version
veronica install-service                         # systemd user unit (linux) or LaunchAgent plist (darwin), enable+start
veronica install-service --dry-run               # print unit without writing
veronica install-service --uninstall            # stop/disable/remove
```

LLM gateway commands (unified `veronica llm ...` mirrors standalone `veronica-llm`):

```bash
veronica-llm serve                               # standalone LLM gateway on llm.yaml server.addr (default 127.0.0.1:9092)
veronica-llm secret set|list|delete|reset-db     # encrypted SQLite secrets
veronica-llm token create|list|revoke            # zone virtual tokens (SHA-256 hash stored)
veronica-llm cooldown list|clear <scope>         # cooldown inspection/clearing
veronica-llm doctor                              # offline LLM health/config/store/keystore report
veronica-llm login copilot [--provider <id>]     # GitHub Copilot device-flow login
veronica-llm tui                                 # Bubble Tea LLM dashboard over /control/v1/*
veronica llm <same commands>                     # unified binary command group
```

Binaries: `cmd/veronica` (unified: MCP + optional LLM on one listener), `cmd/veronica-mcp` (MCP-only), `cmd/veronica-llm` (LLM-only). `veronica-mcp`/`veronica-llm` must not import the other subsystem.

## LLM gateway (veronica-llm / unified veronica)

- **Unified routing:** when `llm.yaml` exists beside the active `config.yaml` (or `--config` path directory), `veronica serve` mounts the LLM runtime on the same listener: `/v1/*`, `/z/*`, `/control/v1/*`, `/healthz`, `/readyz` go to the LLM handler; `/sse`, `/message`, `/mcp`, `/` stay MCP. Missing `llm.yaml` = MCP-only with zero SQLite/KeyStore/`control.token` touch.
- **Degraded isolation:** if LLM startup fails (corrupt `llm.yaml`, locked keystore, corrupt `llm.db`, missing gateway token on non-loopback), MCP keeps serving; `/healthz` stays 200, `/readyz` returns 503 with `llm:"degraded"`, `/v1/*`/`/z/*`/`/control/v1/*` return 503, stderr logs `[veronica] LLM startup failed: <cause>`, and no `veronica_llm_*` tools register.
- **Auth ownership:** unified mode uses `config.yaml` `server.addr` for loopback determination and gateway token from `VERONICA_GATEWAY_TOKEN`/`server.auth_token_file`; `llm.yaml server.addr`/`gateway_token_file` are ignored in unified mode. Standalone `veronica-llm serve` uses `llm.yaml` server settings. Inference zone tokens (`Authorization: Bearer` or `x-api-key`) take precedence over gateway token; control API requires gateway/control token.
- **State:** `<config dir>/llm.db` (WAL, 0600), `control.token` (loopback auto-generated, 0600, when no gateway token), `llm.db.worker.lock` (shared flock; exclusive upgrade on final close gates `wal_checkpoint(TRUNCATE)`). Migration v2 adds `provider_metadata`; pending migrations snapshot with `VACUUM INTO` to `<db>.pre-v<N>.bak` (0600, no-clobber).
- **Control & meta-tools:** `/control/v1/{status,providers,models,zones,requests,doctor,events}` plus provider/model toggles, cooldown clear, provider metadata (`POST /control/v1/providers/{id}/metadata`), and Copilot login start/poll. `internal/llmclient` implements the typed client; `internal/llmtui` renders 7 views; `internal/llmmeta` registers `veronica_llm_*` tools in unified mode only over `ReadService`/`ControlService` (never secrets/AuthFlow); metadata updates accept only `display_name`/`notes`.
- **Drain/upgrade:** supervisor ready timeout 75 s, drain timeout 45 s. Worker drain lets committed LLM SSE streams finish or emits clean `overloaded_error: server restarting` frames within `VERONICA_LLM_DRAIN_GRACE` (default and max 30 s; +2 s abort wait), then runs the 10 s MCP connection barrier, then closes the store with a 2 s checkpoint budget (44 s worst case < 45 s). `make test`/`make crap`/`make lint`/`make tidy` stay green; `-tags no_llm_v2` builds a schema-v1 binary only for the overlap e2e.

## Architecture and data flow

```text
AI clients (Copilot/OpenCode/Pi/Claude/Cursor)
  -> UpstreamServer (:9090): GET /sse + POST /message (legacy SSE) else Streamable HTTP (/mcp, POST /sse, POST /)
  -> Registry (namespaced catalog + raw aliases + toolRoutes)
  -> DownstreamAdapter per module: stdio child OR remote HTTP/SSE (mcp-go client)
Meta-tools (veronica_*) -> meta.Handler (domain.PodService) -> Registry + AuthStore + ClientFactory + config.yaml
Supervisor goroutine (started in runServer) -> probes auto_restart modules + hotswaps changed binaries
TUI / doctor -> domain.PodService (local Handler or RemotePodClient over SSE)
```

Upstream multiplexing (`internal/transport/upstream.go:Handler`): exactly
`GET /sse` -> SSE handler, any path `/message` -> SSE message handler, everything
else -> StreamableHTTP server. Every catalog rebuild calls
`SendNotificationToAllClients(tools/list_changed)`. Daemon mode serves both HTTP
transports on one port; `--stdio` serves one client over stdin/stdout.

Process model (daemon mode): `veronica serve` is a supervisor process, not the
HTTP server. It loads the config (resolved default config path when `--config`
is empty; load errors propagate), installs `signal.Notify`
(SIGUSR2/SIGINT/SIGTERM, buffered channel), resolves the worker binary, acquires
an exclusive non-blocking `flock` on `veronica.pid` beside the config file
(default `~/.config/veronica/veronica.pid`, 0600), writes its PID, and holds the
lock for its lifetime; on contention it returns `another supervisor is already
running (pid N)` without spawning a worker, and releasing the lock removes the
pidfile. Then it binds `Server.Addr` once with `transport.ListenReusePort`
(SO_REUSEPORT on unix, plain listener fallback on other platforms) and owns that
listening socket for its lifetime. It duplicates the socket with
`TCPListener.File()` and keeps the parent file open until supervisor exit. It spawns a hidden worker (`veronica serve --worker --config
<path>`) from the same binary resolved from its invocation path (`os.Args[0]`,
symlinks not resolved, so the new binary must be installed at that path, e.g. a
brew symlink), in its own process group (`Setpgid: true`), with: a ready pipe
(`ExtraFiles[0]` fd 3 + `VERONICA_READY_FD=3`; worker writes `ready\n` and
closes the fd only after its listener is serving), the shared listener duplicate
(`ExtraFiles[1]` fd 4 + `VERONICA_LISTENER_FD=4`), and a parent-liveness pipe
passed as worker stdin (supervisor keeps the write end for the worker lifetime
and closes it in the Wait goroutine; the worker watches stdin for EOF when
`VERONICA_READY_FD` is set and runs the same graceful drain as SIGTERM).
Workers inherit the listener via `workerListener`/`transport.ListenerFromFD`
(duplicates with `net.FileListener` and closes the original fd wrapper); a direct
non-supervised run without `VERONICA_LISTENER_FD` falls back to
`transport.ListenReusePort`. `markInheritedFDsCloseOnExec` marks both inherited
fds close-on-exec before modules mount so stdio module children never inherit
them. Force-kill signals the worker process group (`-pid` SIGKILL, also stopping
module children); graceful stops send SIGTERM to the worker PID. Workers serve
through `UpstreamServer.ServeListenerWithConnState`; `Close` and `Shutdown` stop
the stored `http.Server`. On `SIGUSR2` the supervisor spawns a replacement
worker, waits ready (75 s timeout), sends `SIGTERM` to the old worker, waits for
it to exit (45 s drain timeout, then group SIGKILL with a 5 s wait), logs
`[veronica] upgrade complete (worker pid N)`, and makes the new worker active.
A failed replacement is killed and the old worker keeps serving. On
`SIGINT`/`SIGTERM` the supervisor stops the active worker, releases the lock
(removing the pidfile), closes listener fds, and exits 0. All waits (`waitReady`,
`waitDelay`, `waitExited`, `launchWorker`, `handoff`, `restartWorker`,
`stopWorker`) are signal-aware: a shutdown signal during a ready wait or restart
delay kills the pending worker, stops the active worker, and returns nil
promptly; SIGUSR2 during a wait is coalesced. Unexpected worker exit logs a
warning and respawns after 1 s unless shutdown is pending. Worker drain closes
its listener duplicate first (the supervisor and new worker keep the shared
socket open; pending accept-queue connections are served by the new worker with
no RST/EOF), waits for the Serve loop to exit, closes legacy `/sse` sessions at
drain start, then waits via `connTracker` until no accepted connection is
`StateNew`/`StateActive` (up to 10 s `workerDrainTimeout`) before calling
`http.Server.Shutdown`. When a unified LLM runtime is present, LLM SSE drain
runs before the MCP barrier (30 s grace + 2 s abort wait), the store closes with
a 2 s checkpoint budget after MCP shutdown, and the LLM runtime's shared worker
lock makes only the final worker run `wal_checkpoint(TRUNCATE)`. This barrier
avoids Go's `http.Server.Shutdown` dropping requests that are read on
connections accepted just before shutdown started; accepted requests finish
normally. `serve --stdio` bypasses the supervisor entirely.

Layer import rules (enforced by `architecture_test.go` via `tools/goarch`):

| Layer (`goarch.Layer`) | Path | May only import |
|---|---|---|
| `domain` | `internal/domain` | nothing (zero internal deps) |
| `registry` | `internal/registry` | `internal/domain` |
| `auth` | `internal/auth` | `internal/domain` |
| `client` | `internal/client` | `internal/domain` |
| `tui` | `internal/tui` | `internal/domain` |
| `meta` | `internal/meta` | `domain`, `registry`, `auth` |
| `transport` | `internal/transport` | `domain`, `registry`, `auth` |
| `config` | `internal/config` | `domain`, `registry`, `auth` |

`cmd/veronica` wires everything (`setupApp`: Load config -> seed defaults ->
`NewCommandPolicy` -> `NewFileStore` + `ImportFromOpenCode` -> `NewOAuthManager` ->
`registry.New` + `downstreamFactory` + `meta.NewHandler`). `tools/goarch` itself is a
test-only helper (`Check`, `Layer(...).MayOnlyImport/MustNotImport`), not runtime code.

## Code organization

- `cmd/veronica/main.go`: Cobra root (`serve/upgrade/list/version/tui/doctor/install-service`),
  `setupApp`, `mountAllModules/mountSingleModule` (`mountAllModules` mounts enabled
  modules concurrently via `sync.WaitGroup.Go` and logs sorted module outcomes),
  `registerMetaTools`, `populateDefaultModules`, gateway-auth wrapping
  (`buildGatewayHandler`), hidden `serve --worker` flag (`worker starting
  (version %s)` log line), `notifyReady` (writes `ready\n` to
  `VERONICA_READY_FD`, rejects fd < 3), `markInheritedFDsCloseOnExec` (both
  ready and listener fds), `workerListener` (inherited `VERONICA_LISTENER_FD`
  via `transport.ListenerFromFD`, fallback `transport.ListenReusePort`),
  `serveHTTP`/`drainGateway`/`drainAndServeHTTP` (listener close first, wait
  Serve loop, CloseSSESessions, connTracker idle barrier, 10 s drain on SIGTERM
  or parent stdin EOF via `watchParentLoss`).
- `cmd/veronica/conn_tracker.go`: `connTracker` tracks `http.ConnState` per
  connection and reports when all accepted connections are idle/closed
  (`waitIdle`), so drain delays `http.Server.Shutdown` until accepted requests
  finish.
- `cmd/veronica/supervisor.go`: `runSupervisor`/`runSupervisorLoop` (supervisor
  owns `transport.ListenReusePort` listener, duplicates listener file, worker
  spawn with ready pipe fd 3 + listener fd 4 + parent-liveness stdin pipe + own
  process group, pidfile exclusive flock via `acquirePidLock`), signal-aware
  waits, `handoff` on SIGUSR2, `restartWorker`, `stopWorker`/`killWorker`, group
  SIGKILL in `spawnWorker`; `resolveWorkerExecPath`/`resolveExecutablePath`
  (`os.Args[0]`); `pidLockHeld` liveness probe.
- `cmd/veronica/upgrade.go`: `veronica upgrade` (reads pidfile respecting
  `--config`, verifies the pidfile flock is held via `pidLockHeld`, sends
  SIGUSR2 via injectable `signalProcess`, prints target PID; missing/stale
  pidfile returns migration hint).
- `cmd/veronica/service.go`: `install-service` rendering (`renderSystemdUnit`,
  `renderLaunchAgent`), `resolveExecPath` (`os.Executable`, install-service),
  `quotePath`, `serviceFilePath` (linux
  `~/.config/systemd/user/veronica.service`, darwin
  `~/Library/LaunchAgents/com.mfenderov.veronica.plist`).
- `internal/domain/`: pure types, no internal imports. `module.go` (ModuleConfig,
  Module + `MarkStarting/MarkActive/MarkError/MarkInactive`, sentinel errors),
  `auth.go` (AuthToken `IsExpired/WillExpireSoon`, OAuthClientConfig with `AuthParams`),
  `interfaces.go` (DownstreamClient, AuthStore, TokenProvider, content types
  `text/image/audio/resource_link/resource`), `service.go` (DeployParams/Result,
  Recall/Toggle/Reauth/Restart results, ModuleSummary, GatewayStatus, PodService iface),
  `trace.go` (ToolTrace, TraceRecorder).
- `internal/registry/registry.go`: `Registry` (`modules/clients/toolRoutes/aggregated/listeners`),
  `Register/RegisterError/Unregister/Deactivate`, `rebuildCatalogLocked`,
  `FormatExposedToolName/FormatExposedDescription`, `OnToolsChanged`.
- `internal/registry/traces.go`: `RingBufferTraceRecorder(100)`.
- `internal/transport/downstream.go`: `DownstreamAdapter`, `NewDownstreamClient`
  (validates only, no connection), `Start/Stop/ListTools/CallTool`.
- `internal/transport/upstream.go`: `UpstreamServer`, `RegisterCustomTool`, `syncTools`,
  `SetToolDiscovery` (hides/removes downstream tools from the MCP server when enabled),
  `ServeListener`/`ServeListenerWithConnState`/`CloseSSESessions`/`Shutdown`/`Close`
  (listener-based start, connection-state hook, and graceful drain).
- `internal/transport/listener_unix.go` + `listener_other.go`: `ListenReusePort`
  (SO_REUSEADDR + SO_REUSEPORT via `net.ListenConfig.Control` on unix, plain
  listener fallback on other platforms). `listener_fd.go`: `ListenerFromFD`
  (duplicates inherited socket fd with `net.FileListener` and closes wrapper).
- `internal/transport/auth.go`: `WithBearerAuth` (constant-time compare, `WWW-Authenticate: Bearer`).
- `internal/transport/retry.go`: `RetryRoundTripper` + `DefaultRetryConfig`.
- `internal/auth/`: `oauth.go` (OAuthManager: Get/EnsureValid/Refresh/StartInteractiveFlow,
  PKCE S256, DCR, browser open via `open`/`xdg-open`/`rundll32`), `callback.go`
  (local callback listener), `store.go` (FileAuthStore + `ImportFromOpenCode`),
  `gateway_token.go` (`LoadGatewayToken`, `VERONICA_GATEWAY_TOKEN`).
- `internal/config/config.go`: `ServerConfig` (`Addr`, `OAuthCallbackAddr`,
  `AuthTokenFile`, `AllowedCommands`, `ToolDiscovery`), `Config` (mutex + `Modules` map),
  `Load/Save/AddModule/RemoveModule/GetModule`, `RequiresGatewayAuth`,
  `DefaultConfig` (`127.0.0.1:9090`, `127.0.0.1:9091`).
- `internal/meta/tools.go`: `Handler` (implements `domain.PodService`),
  `DeployModule/RecallModule/ToggleModule/ReauthModule/RestartDaemon/Status/ListModules/RecentTraces/SetWatchBinary`.
- `internal/meta/discovery.go`: tool discovery mode. `SearchTools(ctx, query, limit)`
  ranks active tools with BM25 (k1=1.2, b=0.75; weights name ×3, module ×2,
  description ×1, arguments ×1; exact 1.0, symmetric prefix ≥4 chars 0.6; exact
  full-name boost; default limit 5, max 20) over a lazily built in-memory index
  cached on `Handler` (`searchMu`/`searchIndex`) and cleared by the
  `registry.OnToolsChanged` listener. `InvokeTool(ctx, name, arguments)` forwards
  through `registry.CallTool`. `ToolSearchResult` is `{query,total,tools}` with
  non-nil `tools`.
- `internal/meta/policy.go`: `CommandPolicy` allowlist. `supervisor.go`: health+hotswap
  loop (`DefaultSupervisorInterval 30s`, `ProbeTimeout 5s`, `RestartTimeout 30s`).
  `fingerprint.go`: `resolveModuleBinary/hashFile`, `shimCommands`.
  `diagnose.go`: `Diagnose` + `HasErrors`, `Diagnostic{Module,Check,Severity,Message}`.
- `internal/client/client.go`: `RemotePodClient` (SSE + `VERONICA_GATEWAY_TOKEN` header func).
- `internal/tui/`: Bubble Tea `Model` over `domain.PodService`
  (`model.go/update.go/views.go/styles.go/live.go`); bottom pane events/traces.
- `e2e/gateway_e2e_test.go`: full lifecycle (mock stdio binary built with `go build`,
  mock remote enforcing `Bearer valid-token`, mock OAuth server). `TestToolDiscoveryE2E`
  covers discovery mode over streamable HTTP: hidden downstream tools, search, proxied
  call, direct-call failure, and deploy/recall reflected in search.
- `tools/goarch/`: architecture-test helper only.
- `.github/workflows/ci.yml`: jobs `lint` (golangci + tidy check) -> `test`
  (race+shuffle + `make crap`) -> `build`; `release` job on main push does
  `cog bump --auto` (falls back to `--patch` if no feat/fix detected), pushes tag,
  triggers `release.yml` (goreleaser, exact-tag check).
- Runtime files: `~/.config/veronica/config.yaml`, `~/.config/veronica/auth.json`
  (both 0600 files / 0700 dirs, atomic tmp+rename writes).

## Conventions and patterns

- Errors: sentinel vars in `domain` (`ErrEmptyModuleName`, `ErrInvalidTransport`,
  `ErrMissingCommand/URL`, `ErrModuleNotFound`, `ErrToolNotFound`,
  `ErrToolExecutionFail`, `ErrTokenNotFound`); wrap with `%w`, match with `errors.Is`.
  `auth.ErrTokenNotFound` is an alias of `domain.ErrTokenNotFound` so either matches.
- Validation: `ModuleConfig.Validate()` (stdio needs `command`, sse/http needs `url`);
  `NewDownstreamClient` validates but does not connect; `Start` connects.
- Tool namespacing (`FormatExposedToolName`): exposed name is `<module>_<tool>`
  unless tool already starts with `<module>_` or `<module>-` (then unchanged).
  The raw downstream name is also registered as a convenience alias; on collision
  the first module in sort order wins deterministically, others stay reachable only
  via namespaced names, collision logged via `slog.Warn`. Descriptions get a
  `[module]` prefix unless already present. `toolRoutes` maps both names to
  `{moduleName, downstreamName}`; `CallTool` rewrites to `downstreamName`.
- Config/auth persistence: `Load` returns `DefaultConfig()` when file is missing
  (never errors); `Save`/token-store save do `MkdirAll(dir, 0700)` + write tmp file
  `0600` + `os.Rename`. `Config` methods are mutex-guarded; `AddModule` upserts.
- `WatchBinary *bool` is nil-means-enabled (`WatchBinaryEnabled()` false only when
  explicitly false). It is runtime-only: `veronica_set_watch_binary` flips it via
  `SetWatchBinary` without touching config.yaml; deploy/toggle/recall persist to yaml.
- Gateway auth: `RequiresGatewayAuth(addr)` returns false for loopback
  (`localhost`, `127.x`, `::1`, empty host means loopback-wildcard) and true for
  non-loopback hostnames/IPs; invalid addr/port errors. When required,
  `LoadGatewayToken` prefers env `VERONICA_GATEWAY_TOKEN` over
  `ServerConfig.AuthTokenFile`; missing/empty is `ErrGatewayTokenMissing`.
- OAuth resolution in `DownstreamAdapter.resolveToken`: if `OAuth != nil`,
  default empty `ServerName` to module name and call `EnsureValidToken` (auto
  refresh near expiry); else `GetToken(moduleName)`. Failure returns nil (no token),
  headers still sent. `setupApp` imports OpenCode tokens from
  `~/.local/share/opencode/mcp-auth.json` (best-effort, error ignored).
- `diagnoseAuth` checks `client_id` first (error naming `oauth.client_id` in
  config.yaml), then the token store; the missing-token hint points at the TUI
  (`A`) / `veronica_reauth_module` meta-tool, never a CLI subcommand.
- Stdio: env = `os.Environ()` + `cfg.Env`; client built with
  `NewStdioWithOptions(command, env, args)` + `WithLegacyProtocolOnly()` (required
  for Python FastMCP servers that reject `server/discover`; keep the existing
  `//nolint:staticcheck` on that call).
- HTTP: `http.Client{Transport: RetryRoundTripper(sharedDownstreamTransport), Timeout: 30s}`.
  `DefaultRetryConfig`: MaxRetries 2, 100ms initial, 1s max, factor 2.0 + jitter.
  Retries only transient network errors (not `Canceled`/`DeadlineExceeded`) and
  statuses 429/502/503/504; request body buffered/rewound via `GetBody`.
- Registry threading: `Register` calls `client.ListTools(context.Background())`
  (not the caller ctx) before taking the lock; `notifyListeners()` (which triggers
  `UpstreamServer.syncTools`) runs after unlock. `RegisterError` keeps the module
  visible with error status and stops+drops any still-registered client so failed
  restarts cannot orphan it. `rebuildCatalogLocked` aggregates only `StatusActive`
  modules, sorted by module name.
- Meta-tools registered in `registerMetaTools` (9 always): `veronica_status`,
  `veronica_list_modules`, `veronica_deploy_module`, `veronica_recall_module`,
  `veronica_toggle_module`, `veronica_set_watch_binary`, `veronica_reauth_module`,
  `veronica_restart_daemon`, `veronica_traces`. With `server.tool_discovery: true`
  (`ServerConfig.ToolDiscovery`, default off) two more are registered —
  `veronica_search_tools` (schema `query` required, `limit` optional) and
  `veronica_call_tool` (schema `name` required, `arguments` optional) — for 11
  visible tools total, and `runServer` calls
  `upstream.SetToolDiscovery(app.cfg.Server.ToolDiscovery)` so downstream tools are
  not registered on the MCP server. Without the flag behavior is unchanged.
  Discovery handlers in `main.go` wrap `domain.ErrToolNotFound` as
  `tool %q not found; call veronica_search_tools to find the exact name`; other
  errors pass through. Deploy/toggle/recall handlers in
  `main.go` persist to config.yaml (`AddModule` / `RemoveModule` / flip `Disabled`)
  and `Save` (error ignored with `_ =`). `parseTracesLimit` defaults to 20.
- `CommandPolicy`: empty `AllowedCommands` means allow-all (`allowed == nil`).
  Non-empty resolves each entry via `exec.LookPath` at construction (unknown command
  fails setup) and `Validate` compares resolved paths exactly. `setupApp` fails fast
  on bad policy.
- Supervisor: `Run` ticks `Interval`, `CheckOnce` hotswaps first (binary fingerprint
  changed, including error-state modules) then health-probes `auto_restart` modules.
  `resolveModuleBinary` returns not-ok for non-stdio, empty command, shim basenames
  (`npx bunx npm uvx pnpm yarn deno` — shims never watched), unresolvable paths,
  dirs. `Diagnose` is read-only (mutates no state); disabled modules short-circuit to
  a single `ok` diagnostic; token-expiry warning window is 15m (`DiagnosticExpiryWindow`).
- First-run: `populateDefaultModules` seeds mark42/markitdown/honeycomb(disabled)/
  context7 plus atlassian/slack endpoint+scaffold OAuth metadata (auth/token URLs,
  redirect, scopes, auth params) only when `len(cfg.Modules) == 0`, then `Save`
  (error ignored). Defaults contain NO credentials: `client_id`/`client_secret`
  are empty and the user fills them in config.yaml (`doctor` errors on missing
  client_id; `StartInteractiveFlow` refuses without one).
  `runServer` warns to stderr (never fails) for enabled stdio modules whose command
  is not in `PATH`, with install hint; `veronica doctor` re-checks on demand.
- TUI/remote: `RemotePodClient` defaults empty endpoint to `http://localhost:9090/sse`,
  injects `Authorization: Bearer $VERONICA_GATEWAY_TOKEN` only when env non-empty,
  and `Connect` uses `context.Background()` for the session lifetime (values kept,
  cancel on `Close`). Dashboard keys: `↑/↓` or `j/k` navigate, `Space` toggle,
  `e` edit, `A`/`Ctrl+A` re-auth, `a` deploy, `d` recall, `r` refresh, `q`/`Ctrl+C`
  quit; modal: `Tab` field, `Ctrl+T` transport, `Enter` submit, `Esc` cancel.
  `interactiveAuthTimeout` is 3m. Trace ring holds 100 entries.

## Testing approach

- Unit tests live next to code (`*_test.go`); e2e in `e2e/` (package `e2e_test`).
  Always run `make test` (or `go test -v -race -shuffle=on ./...`) and `make crap`
  after changes; run `make test-e2e` for transport/registry/meta changes.
- Test style enforced by `.golangci.yml` `forbidigo` (applies to `_test.go` only
  via path-except inversion — i.e. these are *required* in tests): use `t.Context()`
  (never `context.Background()/TODO()`), `t.TempDir()` (never `os.MkdirTemp`),
  `t.Setenv()` (never `os.Setenv`), `t.Chdir()` (never `os.Chdir`); no
  `fmt.Print*`, no `time.Sleep` — synchronize on channels/events. `t.Parallel()`
  is used (see `TestArchitecture`).
- Mocks: hand-written fakes (`mockClient`, `testClientFactory`,
  `supervisedClient`) implementing `domain.DownstreamClient` / `ClientFactory`;
  `SetOpenBrowserFnForTesting` to stub browser launch. E2e builds a real mock stdio
  MCP binary (`go build -o tmp mock main.go` using `server.ServeStdio`) and a mock
  remote behind `httptest.Server` that rejects anything but `Bearer valid-token`.
- Architecture: `TestArchitecture` fails the build on layer violations — check it
  before adding imports across `internal/` packages.
- Quality gates: CRAP ≤ 10 for every non-test function (`make crap` needs coverage,
  so untested branches fail the gate); `errcheck` with `check-type-assertions: false`,
  `check-blank: false`, `Close`/`ResponseWriter.Write` excluded; `revive exported`
  with `checkPrivateReceivers`; full `staticcheck all`.

## Gotchas (non-obvious, do not re-derive)

- `DownstreamAdapter.Start` must spawn with `context.WithoutCancel(ctx)`: mcp-go
  stdio uses `exec.CommandContext`, so passing the request ctx kills the child when
  the RPC returns. On handshake failure `Start` closes the client itself because
  callers (deploy/toggle) do not `Stop` a failed `Start` — skipping the `Close`
  leaks the child process (see `spawn_lifetime_test.go`).
- `Register` ignores the caller ctx for tool discovery (`context.Background()`),
  so cancellation during deploy does not abort `ListTools`.
- `syncToolsLocked` re-registers custom tools before downstream tools and always
  broadcasts `tools/list_changed`, even when the catalog is empty.
- In tool discovery mode downstream tools are absent from `tools/list` and a direct
  `tools/call` to them fails with tool-not-found; `veronica_call_tool` is the only
  route (it still calls `registry.CallTool`, so traces record the real module/tool).
  A search racing a catalog change may briefly reuse the pre-change cached snapshot;
  the `OnToolsChanged` listener clears it for later calls. Search schemas are
  indexed from top-level `properties` (names, descriptions, enums) and `required`.
- `NewDownstreamClient` never dials; forgetting `Start` yields `ErrModuleNotFound`
  from `ListTools`/`CallTool` (nil `mcpClient`), which is misleading.
- `updateConfigModuleDisabled` silently no-ops if the name is absent from yaml;
  toggle of an unpersisted module changes runtime only.
- `config.Load` on corrupt yaml returns an error, but on missing file returns
  defaults — do not treat "no config" as failure.
- `RequiresGatewayAuth`: empty host (`:9090`, i.e. wildcard bind) returns
  `requiresAuth=true` (not exempt); `localhost`/loopback IPs are exempt; any
  unparseable hostname (not an IP) counts as remote (auth required).
- `LoadGatewayToken` trims whitespace; env wins even when a file path is set.
- `RetryRoundTripper` with `MaxRetries <= 0` silently becomes 2; `BackoffFactor <= 1`
  becomes 2.0 — passing 0 does not disable retries.
- Hotswap never fires for `npx/uvx/...` shims or remote transports by design;
  to watch those you must change the module to point at a real binary.
- `veronica doctor` uses a throwaway `registry.New()` + `Handler` with nil factory:
  it reports config/credential problems but cannot probe unmounted modules' liveness.
- `install-service` on unsupported `GOOS` errors; systemd unit embeds current `$PATH`
  at install time (`Environment=PATH=...`, `Restart=on-failure RestartSec=2`).
- `veronica upgrade` only works when the running daemon is a supervisor that
  holds the pidfile flock. A missing or stale (unlocked) pidfile returns the
  migration hint (`no running supervisor found; ... restart the service once to
  migrate`) and never signals a recorded PID; a daemon started by an older
  single-process binary has no pidfile and cannot hand off, so run one normal
  service restart after upgrading to migrate. The replacement worker binary is
  resolved from the supervisor's invocation path (`os.Args[0]`), so install the
  new binary there (e.g. the Homebrew symlink). `serve --stdio` bypasses the
  supervisor and writes no pidfile.
- Worker parent lifetime and isolation: supervisor passes a pipe read end as
  worker stdin and holds the write end until the worker exits; a supervised
  worker (`VERONICA_READY_FD` set) closes legacy SSE sessions and drains on
  stdin EOF just like SIGTERM, so a killed supervisor does not leak module
  children. Workers run in their own process group (`Setpgid: true`); force
  kill uses `syscall.Kill(-pid, SIGKILL)` so stdio module children in the group
  die too. Both inherited fds (ready pipe and shared listener) are marked
  close-on-exec before module mount, so module children never keep them open.
- Worker readiness contract: supervisor passes the pipe write end as
  `ExtraFiles[0]` (fd 3) with `VERONICA_READY_FD=3` and the shared listener
  duplicate as `ExtraFiles[1]` (fd 4) with `VERONICA_LISTENER_FD=4`; the worker
  writes `ready\n` and closes the ready fd after its listener is serving (the
  inherited shared listener or its own SO_REUSEPORT fallback). Closing a
  worker's listener dup does not close the shared socket while the supervisor or
  another worker still holds a duplicate, so pending accept-queue connections
  are served by the new worker without RST/EOF. `waitReady` waits for the
  ready-pipe reader to settle (`readyDone`) before treating an immediate exit as
  failure, so a worker that signals ready and exits is still accepted. A worker
  that exits before writing ready fails readiness: the first worker makes the
  supervisor exit non-zero, while a failed upgrade replacement is killed and the
  old worker keeps serving. Change both sides together if this contract moves.
- `e2e/zero_downtime_e2e_test.go` builds a `v1` binary at a temp invocation
  path, starts a supervisor with a temp HOME/config on a free loopback port,
  installs a `v2` binary at that same path, hammers `POST /mcp` initialize
  requests while running `veronica upgrade`, asserts zero request errors
  across the handoff, the new worker logs `worker starting (version v2)`, old
  worker pid exits and worker PID changes, exit 0 on SIGTERM, and pidfile
  removal. It is not parallel (`t.Setenv("HOME")`).
- CI release quirk: `cog bump --auto` on main falls back to `--patch` when no
  feat/fix is detected, then pushes main + tag and dispatches `release.yml`, which
  requires HEAD to be exactly the tag.
- `ToolContent.Native` (`json:"-"`) is an opaque transport fast-path field set by
  `toToolContent` and consumed by `toMCPContent`; Raw/flattened fallback remains
  authoritative when Native is absent or not an `mcp.Content`. Trace IDs are atomic
  in-process sequences (not crypto-random). Downstream HTTP uses
  `sharedDownstreamTransport` (cloned DefaultTransport, 200 idle / 64 per host).
- No `fmt.Print*` in tests, no `time.Sleep` in tests, no `context.Background()` in
  tests — all are lint errors, not suggestions.
