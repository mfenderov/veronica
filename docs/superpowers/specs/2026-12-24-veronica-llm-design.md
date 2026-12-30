# Veronica LLM Gateway Design

Date: 2026-12-24
Status: Draft v2 (revised after 7-lens scrutiny and builder check; awaiting final approval)
Repository: `/Users/mark.fenderov/dev/private/veronica` (`github.com/mfenderov/veronica`)
Dev branch / standalone port: `feat/veronica-llm` on `127.0.0.1:9092` (live `veronica` MCP on `127.0.0.1:9090` stays untouched)

## Decision and Outcome

Approve **Approach A** (modular in-repo Go packages under `veronica`, stdlib `net/http`, `modernc.org/sqlite` with envelope AEAD, separate `llm.yaml`, single-port outer mux in unified mode, loopback control API for TUI/Web UI, `darwin`/`linux` in v1) and the **6 preparatory seams** before writing product code.

The v1 outcome is a pure-Go local gateway that serves HelloFresh AI Model Router, OpenCode Go, and GitHub Copilot (Claude native `/v1/messages`) behind hard `work`/`personal` trust zones, with encrypted secret storage, a live attachable TUI, reference-only MCP meta-tools, and full `-race -shuffle=on` + `CRAP <= 10` CI — without modifying or restarting the live `:9090` MCP daemon during development.

---

## 1. Intent and Context

Coding harnesses (Claude Code, OpenCode, Codex, Pi, VS Code) each target one gateway endpoint and one active credential per session. Users who switch across HelloFresh AI Model Router (internal VPN), OpenCode Go (personal subscription), and GitHub Copilot have to manage overlapping config edits, stale tokens, and plaintext secrets on disk.

Three Go gateways were inspected read-only on `2026-12-24` as reference sources for known edge cases and regressions (not verified against live production workloads):

- `yetone/magpie` (1,003,160 non-test Go LOC, inspected via shallow clone): 16k-line `gateway.go`, 536 global mutex/map blocks, >10 min test suite with partial `-race` CI, and plaintext `0600` JSON credential files.
- `maximhq/bifrost` (commit `8353720`, 781,582 non-test Go LOC): enterprise multi-tenant stack (`fasthttp` aliasing/nil-deref bugs and `%2F` ARN corruption, GORM + CGO SQLite, Postgres/ClickHouse/S3), 58-method `Provider` interface, 454 context keys, and silent-plaintext crypto with fixed salts and no AAD.
- `docker/docker-agent` (commit `86097bf`, formerly `docker/cagent`, 361,281 non-test Go LOC): agent runtime monorepo, 97 direct dependencies, 4 conflicting vendor SDKs, 38.8k LOC of duplicated `v0..v15` config schemas, and plaintext LLM keys / ChatGPT OAuth tokens.

Two local repos on this machine were also inspected on `2026-12-24` to ground provider contracts:
- `hellofresh/ai-model-router` (`/Users/mark.fenderov/dev/hf/ai-model-router`): prod/stage base URLs, Bearer auth, `Fast`/`Smart`/`Heavy` tiers, `X-SESSION-AFFINITY`, empty-stream guard, no `[1m]` suffix.
- `vscode-opencode-copilot-sync` (`/Users/mark.fenderov/dev/private/vscode-opencode-copilot-sync`): OpenCode Go/Zen catalog overlaps, `x-opencode-session` chaining, `models.opencode.ai` / `models.dev` metadata join, and endpoint-shape mismatch failures.

---

## 2. Goals, Non-Goals, and Anti-Goals

### Goals (v1)

- **Reliability:** streaming-safe stdlib `net/http`, pre-byte-only retries, startup preamble buffering, per-read idle timeouts, and one explicit refusal taxonomy governing retry, fallback, and cooldowns.
- **Security for LLM credentials:** cross-platform encrypted secret storage (`modernc.org/sqlite` + envelope AEAD + OS `KeyStore`), fail-closed config/DB reads, SSRF/DNS-rebinding guards, header canonicalization/CR-LF stripping, log redaction, and reference-only MCP meta-tools.
- **Hard trust-zone isolation:** `work` and `personal` zones (plus user-defined zones) that strictly forbid cross-zone fallback or accidental routing.
- **v1 providers:** HelloFresh AI Model Router (`anthropiccompat`), OpenCode Go (`opencodego`), and GitHub Copilot Claude native `/v1/messages` (`githubcopilot`).
- **Modular packaging (`darwin` + `linux`):** one repo builds `veronica-mcp`, `veronica-llm`, and unified `veronica`, sharing the zero-downtime `SIGUSR2` supervisor and UI conventions.
- **Attachable control API:** authenticated loopback HTTP/SSE API (`/control/v1/...`) driving `veronica-llm tui` and reusable by a future Web UI.
- **Small, pure-Go codebase:** Go `1.27.5`, zero Python, zero CGO, zero vendor LLM SDKs, `CRAP <= 10` on every non-test function.

### Non-Goals (v1)

- **Migrating `veronica-mcp`'s `~/.config/veronica/auth.json`:** stays plaintext `0600` JSON in v1 to avoid disrupting the live `:9090` MCP daemon (scheduled for a future migration milestone). Unified `veronica` encrypts **LLM** secrets only in v1.
- **Windows runtime/release target:** `.goreleaser.yml` currently targets `[darwin, linux]` only, and `supervisor.go`/`main.go`/`upgrade.go`/`service.go` use Unix-only syscalls. Windows supervisor/service and `keystore_windows.go` are deferred to v2/v3.
- **Standalone MCP endpoint inside `veronica-llm`:** `veronica_llm_*` MCP meta-tools ship inside unified `cmd/veronica` via `internal/llmmeta`. Standalone `veronica-llm` is controlled via CLI, TUI, and `/control/v1/...`.
- Multi-tenant SaaS (no Postgres, Redis, ClickHouse, S3, or multi-user RBAC).
- Desktop GUI (Wails/Electron) or embedded JS plugin runtime.
- Live KEK re-wrap/rotation CLI (v1 supports one active KEK with fail-closed `key_id` mismatch rejection; rotation command deferred to v2/v3).
- Silent plaintext fallback when a secret store or OS keyring is unavailable.
- Consumer-subscription client impersonation beyond the documented OpenCode Go and GitHub Copilot API contracts.

### Anti-Goals

- Breaking or restarting the live Veronica MCP daemon on `:9090` during LLM gateway development.
- Allowing a `work`-zone request to fall back to a `personal`-zone provider on any error.
- Exposing raw API keys, OAuth tokens, credential headers, prompts, or responses in `llm.yaml`, logs, traces, error messages, or MCP meta-tool payloads.
- Introducing `fasthttp`, GORM, vendor LLM SDKs, untyped `map[string]any` provider configs, `context.WithValue` buses, or package-level mutable global state.

---

## 3. Terminology

Use these exact terms across the spec, code, and docs:

- **`gateway token`**: the single shared transport/admin secret loaded by existing `internal/auth.LoadGatewayToken` (`VERONICA_GATEWAY_TOKEN` env var or `auth_token_file`). Required on non-loopback binds and protects `/control/v1/...`.
- **`zone virtual token`**: an optional inference-only bearer credential created via CLI, stored as a SHA-256 hash in `llm.db` (`zone_tokens`), and bound to exactly one `zone`.
- **`LLM usage token counts`**: numeric counts in `request_logs` (`input_tokens`, `cached_input_tokens`, `cache_write_tokens`, `output_tokens`, `reasoning_tokens`). Never conflate with auth credentials.
- **`auth credential`**: an API key, OAuth token, PAT, or external-command output sent upstream to a provider.
- **`cooldown`**: a timed suppression stored in `cooldowns`, covering three distinct scopes/reasons: `rate_limit` (429), `model_unsupported` (400 on `(zone, provider, token_digest, model_id)`), `lapsed` (failed 401), and `restricted_hold` (Copilot ToS/policy 403/429).
- **`secret.Value`**: the non-printing wrapper around `[]byte` used for all plaintext auth credentials in memory.

---

## 4. Approaches Considered

| Approach | Meets v1 goals? | Distinguishing trade-off | Verdict |
|---|---|---|---|
| **A. Modular in-repo Veronica (`internal/llm*`, stdlib `net/http`, separate `llm.yaml`)** | **Yes** — small footprint, pure Go, encrypted LLM secrets, hard zones, unified MCP+LLM, attachable control API. | Higher upfront care on HTTP/SSE edge cases (mitigated by studying `magpie`, `bifrost`, and `docker-agent`). | **Selected** |
| **A-minimal (core proxy + CLI only, no TUI, no MCP meta-tools, no unified binary)** | Partial — delivers routing/security faster, omits unified MCP+LLM control plane and attachable TUI/Web UI API. | Smaller v1, but still requires the same storage, security, and HTTP core; we deliver it as **Slices 0–3** inside Approach A instead of dropping Slices 4–5. | Absorbed as intermediate milestones |
| **B. Embed `maximhq/bifrost/core`** | **No (rejected context)** — fails anti-goals: pulls in `fasthttp`, `sonic`, heavy deps, violates minimal-RAM and `goarch` goals, inherits OpenCode `/zen` drift and silent-plaintext fixed-salt crypto. | Fastest access to 43 providers, incompatible with stated constraints. | Rejected |
| **C. Standalone repo (`veronica-llm`), linked later via IPC** | Partial — meets LLM gateway goals with zero initial touch to Veronica. | Duplicates supervisor, HTTP/auth helpers, TUI shell, and CI; prevents clean single-repo unified builds without a painful merge later. | Rejected |

---

## 5. Constraints, Existing Repo Rules, and Preparatory Seams

### Existing repository constraints (`AGENTS.md`, `go.mod`, `.golangci.yml`, `.goreleaser.yml`)

- Go `1.27.5`, module `github.com/mfenderov/veronica`.
- `make test`: `go test -v -race -shuffle=on ./...`.
- `make crap`: `CRAP <= 10` for every non-test function (requires branch coverage).
- `make lint`: `golangci-lint/v2` (`forbidigo` enforces `t.Context()`, `t.TempDir()`, `t.Setenv()`, `t.Chdir()`, no `fmt.Print*`, no `time.Sleep` in `*_test.go`).
- `make tidy`: `go mod tidy --diff` must be empty.
- `.goreleaser.yml` builds `[darwin, linux]` (`amd64`/`arm64`). Zero CGO keeps cross-compilation simple; new dependency compatibility with Go `1.27.5` (`modernc.org/sqlite` + matching `modernc.org/libc`, `golang.org/x/crypto`, `lds.li/keychain`, `zalando/go-keyring`) is **unverified until Slice 1 `go get` + CI**.

### Six preparatory seams (Slice 0 — zero behavior change to `veronica-mcp`)

1. **Extract `internal/supervisor` (`stdlib + internal/httpkit` only):** move both the supervisor half (`cmd/veronica/{supervisor,conn_tracker}.go` + pidlock/signal helpers from `upgrade.go`) **and** the worker FD half (`readyFDEnv`, `listenerFDEnv`, `watchParentLoss`, `workerListener`, `markInheritedFDsCloseOnExec`, `notifyReady` from `cmd/veronica/main.go`). Keep Cobra `newUpgradeCmd` in `cmd/`. Pass resolved `listenAddr`, `pidPath`, and worker args explicitly — do not import `internal/config` or `internal/transport` or call `defaultPaths()`. **Preserve the existing FD contract verbatim:** `ExtraFiles[0]` (**fd 3**) = `VERONICA_READY_FD=3` ready pipe; `ExtraFiles[1]` (**fd 4**) = `VERONICA_LISTENER_FD=4` single shared listener (no multi-fd generalization in v1).
2. **Extract `internal/httpkit` (stdlib only, no `mcp-go`):** move `WithBearerAuth`, `ListenReusePort`, and `ListenerFromFD` out of `internal/transport` (re-export or call from `internal/transport` without changing callers). Add loopback `Host`/DNS-rebinding and `Origin` CSRF guards here.
3. **Reuse existing `internal/auth.LoadGatewayToken` and browser launcher:** do not duplicate gateway-token loading or OS browser-launch logic. `internal/auth` remains the MCP `FileAuthStore` owner (`auth.json`, plaintext `0600` in v1); move `LoadGatewayToken` and `browserCommand` into a tiny `mcp-go`-free helper package (or import `internal/auth` only for those stateless helpers — prefer moving them to `internal/osutil` / `internal/httpkit` so `veronica-llm` never imports `FileAuthStore`).
4. **Extract `internal/mcpapp`:** move MCP gateway wiring (`setupApp`, `runServer`, `registerMetaTools`, `populateDefaultModules`, `runDoctor`, `runTUI`) out of `cmd/veronica/main.go` (1,320 lines) so `cmd/veronica-mcp` and unified `cmd/veronica` share it without duplicating ~1,000 lines.
5. **Outer `http.ServeMux` in unified mode:** `internal/transport.UpstreamServer.Handler()` falls through to `streamable.ServeHTTP` for every unmatched path. Unified `cmd/veronica` mounts an outer `http.ServeMux` routing `/z/...`, `/v1/...`, `/control/v1/...`, `/healthz`, and `/readyz` before delegating `/sse`, `/message`, `/mcp` (and `/` fallback) to `UpstreamServer.Handler()`.
6. **Keep `llm.yaml` separate from `config.yaml`:** do not add `llm:` to `internal/config/config.go` (`Config.Save()` marshals the full struct, `cmd/veronica/main.go:114` calls `_ = cfg.Save(cfgPath)` unconditionally on startup, and `config.Load` uses non-strict `yaml.Unmarshal` + `DefaultConfig()` on missing file). A separate `llm.yaml` prevents rollback wipes, preserves `cmd/veronica-mcp` isolation, and keeps MCP configs backward-compatible.

---

## 6. Runtime Coexistence, Ports, and CLI Layout

| Mode | Config | PID file | DB file | Service unit / label | Default bind |
|---|---|---|---|---|---|
| `veronica-mcp` (existing) | `~/.config/veronica/config.yaml` | `veronica.pid` | none (`auth.json`) | `com.mfenderov.veronica` / `veronica.service` | `127.0.0.1:9090` |
| `veronica-llm` (standalone / dev) | `~/.config/veronica/llm.yaml` | `veronica-llm.pid` | `llm.db` | `com.mfenderov.veronica-llm` / `veronica-llm.service` | `127.0.0.1:9092` |
| `veronica` (unified) | `config.yaml` + optional `llm.yaml` | `veronica.pid` | `llm.db` (only if `llm.yaml` exists) | `com.mfenderov.veronica` / `veronica.service` | `127.0.0.1:9090` (single port, outer mux) |

Rules:
- **Unified `veronica` with missing `llm.yaml`:** runs **MCP-only** — zero LLM routes, zero SQLite open, zero `KeyStore`/Keychain touch.
- **Unified `veronica` with present `llm.yaml`:** mounts LLM routes on the same `:9090` listener (`fd 4`). If LLM startup fails (corrupt `llm.yaml`, locked keyring, corrupt `llm.db`, `key_id` mismatch), **MCP `:9090` keeps serving**; LLM routes fail closed with HTTP `503`, stderr logs the cause clearly, and `/readyz` reports `llm: degraded` (no crash-loop of `:9090`).
- **Standalone `veronica-llm` with missing `llm.yaml`:** fails closed on `serve` with setup instructions (never silently invents zones or providers).
- **Corrupt `llm.yaml`:** always errors (never falls back to defaults).
- **Unified subcommand layout:** existing `veronica serve|upgrade|list|doctor|tui|install-service|version` stay MCP; LLM commands live under `veronica llm serve|upgrade|list|doctor|tui|secret|login|token|cooldown`. Standalone `veronica-llm` exposes those commands at root.

---

## 7. Architecture and Package Boundaries

```text
AI Harnesses (Claude Code, OpenCode, Codex, Pi, VS Code)
        │  /z/<zone>/v1/messages  (or bare /v1/messages with default_zone / zone virtual token)
        ▼
┌──────────────────────────────────────────────────────────────────────┐
│ LLM HTTP Ingress (stdlib net/http, no WriteTimeout)                  │
│  1. Host / Origin DNS-rebinding & CSRF guard                         │
│  2. Auth & zone resolution (gateway token vs zone virtual token)     │
│  3. Route lookup (<provider>/<model> or zone alias) & policy check   │
└──────────────────────────┬───────────────────────────────────────────┘
                           ▼
┌──────────────────────────────────────────────────────────────────────┐
│ internal/llmengine (Engine + FailureClass policy + TokenCache)       │
│  - Single-zone fallback validation (load-time + dial-time)           │
│  - Unary client (timeouts) vs Streaming client (no total timeout,    │
│    DisableCompression, preamble buffer, per-read idle, AttemptAbort) │
│  - Content-free per-attempt RequestLog writer (counts write errors)  │
└───────┬──────────────────────────┬──────────────────────────┬────────┘
        ▼                          ▼                          ▼
  anthropiccompat            opencodego               githubcopilot
  (HF AI Model Router,       (x-opencode-session,     (OAuth / PAT,
   Bearer, VPN, tiers)        opt-in metadata join)    Claude /v1/messages)

Control Surfaces (metadata & credential refs only — NEVER raw secrets)
  - /control/v1/* HTTP+SSE API  ──▶ internal/llmclient ──▶ internal/llmtui (and future Web UI)
  - internal/llmmeta (veronica_llm_*) ──▶ unified cmd/veronica only
  - GET /healthz (liveness) & GET /readyz (readiness, content-free)
```

### Exact packages and import rules

1. **`internal/envclean`** (imports `modernc.org/libc` only, never `sqlite`): `WellFormed(env []string) []string` drops entries without `=`; `init()` calls `libc.SetEnviron(nil, WellFormed(os.Environ()))`. Blank-imported first in `internal/llmstore` so its `init()` runs before any `modernc.org/libc` call (modernc's `getenv` exits the process on entries without `=`).
2. **`internal/httpkit`** (stdlib only): `WithBearerAuth`, `ListenReusePort`, `ListenerFromFD`, loopback `Host` & `Origin` guards, canonical header sanitization (CR/LF strip), SSRF-safe dialer (dial-time IP check).
3. **`internal/supervisor`** (stdlib + `internal/httpkit`): supervisor loop, worker FD helpers (`fd 3` ready, `fd 4` single listener), `connTracker`, pidlock, configurable drain timeouts.
4. **`internal/secret`** (no `mcp-go`, no `sqlite`): `secret.Value`, `slog` redaction `ReplaceAttr`, `KeyStore` interface, OS adapters (`keystore_darwin.go`, `keystore_linux.go`, `keystore_other.go`), `--key-file` backend, `testing.Testing()` in-memory backend, envelope AEAD helpers, `os.OpenRoot` file reader.
5. **`internal/llmdomain`** (zero internal imports): pure types, errors, `FailureClass` + pure policy table, `Zone`, typed dialect configs, `Provider` + optional capability interfaces, repository interfaces (`SecretStore`, `CooldownStore`, `ModelCacheStore`, `RequestLogStore`, `ZoneTokenStore`, `RuntimeStateStore`), segregated service interfaces (`ReadService`, `ControlService`, `AuthFlowService`, `EventStream`).
6. **`internal/llmstore`** (sole importer of `modernc.org/sqlite`): imports `internal/envclean` (first), `internal/llmdomain`, `internal/secret`. Implements all repository interfaces with plain SQL migrations, backup-before-migrate, `WAL`, `secure_delete = ON`, `0600` sidecars, and `request_logs` retention pruning.
7. **`internal/llmconfig`** (`gopkg.in/yaml.v3` + `internal/llmdomain`): strict `KnownFields(true)` decoder for `llm.yaml`, zone/alias/fallback cross-validation, command-policy allowlist validation.
8. **`internal/llmprovider/{anthropiccompat,opencodego,githubcopilot}`**: dialect adapters; import `internal/llmdomain`, `internal/httpkit`, `internal/secret` only — **never** `internal/llmstore`.
9. **`internal/llmengine`**: routing, single-zone invariant enforcement, unary/streaming `net/http` clients, preamble buffer, idle reader, `AttemptAbort`, minimal single-flight `tokencache`, per-attempt logging, service implementations. Imports `internal/llmdomain`, `internal/httpkit`, `internal/secret` (uses `llmdomain` store interfaces, never concrete `internal/llmstore`).
10. **`internal/llmcontrol`**: `/control/v1/*` HTTP + SSE handlers (over `ReadService`, `ControlService`, `AuthFlowService`, `EventStream`). Imports `internal/llmdomain`, `internal/httpkit`.
11. **`internal/llmclient`**: typed loopback HTTP/SSE client implementing `ReadService`, `ControlService`, `AuthFlowService`, `EventStream`. Imports `internal/llmdomain` only.
12. **`internal/llmtui`**: Bubble Tea dashboard over `internal/llmclient` / segregated interfaces. Imports `internal/llmdomain` only.
13. **`internal/llmmeta`**: registers `veronica_llm_*` MCP tools over `ReadService` + `ControlService` **only** (never `AuthFlowService`, never `SecretStore`). Imports `internal/llmdomain`, `mark3labs/mcp-go`.
14. **Existing MCP packages unchanged in boundary:** `internal/transport` and `internal/client` already import `mark3labs/mcp-go`; `cmd/veronica/main.go` does not import it directly. `internal/mcpapp` hosts the extracted MCP wiring.
15. **Binaries:** `cmd/veronica-mcp` (no `internal/llm*`, no `internal/llmstore`, no `sqlite`), `cmd/veronica-llm` (no `mark3labs/mcp-go`, no `internal/llmmeta`, no `internal/mcpapp`), `cmd/veronica` (unified; composes both).

### Architecture enforcement (`architecture_test.go`)

`tools/goarch` currently ignores external imports (`tools/goarch/goarch.go:73-78,156-160`) and runs `packages.Load` without `Tests: true` (`goarch.go:140-145`). Keep `tools/goarch` for internal layer rules (using exact package lists, not `internal/llm/` wildcard inheritance), **and add a separate `TestExternalImports`** using `golang.org/x/tools/go/packages` (`Tests: true`) covering `./...` that asserts:
- only `internal/llmstore` imports `modernc.org/sqlite`; only `internal/envclean` and `internal/llmstore` import `modernc.org/libc`
- only `internal/transport`, `internal/client`, `internal/llmmeta`, and `internal/mcpapp` import `mark3labs/mcp-go` (so `internal/llmengine`, `internal/llmprovider/*`, `internal/llmtui`, `internal/llmclient`, `internal/llmcontrol`, `internal/llmstore`, `internal/llmconfig`, `internal/secret`, `internal/supervisor`, `internal/httpkit`, `cmd/veronica-llm` cannot pull in `mcp-go`).

---

## 8. Detailed v1 Subsystem Design

### 8.1 Provider Interfaces and Typed Config

- Core `Provider`: `ID() string`, `Dialect() string`, `Zone() string`, `Messages(ctx, req AttemptRequest) (*UpstreamResponse, error)`.
- Optional capability interfaces: `ModelsLister`, `CountTokensHandler`, `TokenRefresher`. (No `HealthChecker` until a concrete v1 health probe contract requires it.)
- Each dialect defines a typed YAML struct decoded with `yaml.Decoder.KnownFields(true)`. Unknown keys fail load.
- All dependencies (clock, HTTP transports, `KeyStore`, base URLs for tests, logger) are injected via constructors. Zero package-level mutable globals.
- One auth credential per configured provider entry in v1 (credential pools deferred to v2).

### 8.2 v1 Providers (Same-Protocol Anthropic Messages Pass-Through)

Note on verification: provider URLs, headers, and error envelopes below reflect `2026-12-24` inspections of `hellofresh/ai-model-router`, `vscode-opencode-copilot-sync`, `maximhq/bifrost` (`8353720`), and `yetone/magpie`; confirm live behavior during Slice 2/3 integration checks.

1. **`anthropiccompat` (HelloFresh AI Model Router):**
   - Base URL configurable (prod example: `https://ai-model-router-api.eu.foundations.prod.int.hellofresh.io`).
   - Auth: `Authorization: Bearer <credential>` (not `x-api-key`).
   - Routes: `/v1/messages`, `/v1/models`, optional `/v1/messages/count_tokens`.
   - Preserves `X-SESSION-AFFINITY`, `x-client-request-id`, W3C trace headers, and `Fast`/`Smart`/`Heavy` tier names as-is. Never appends `[1m]`.
   - Maps upstream errors to canonical `FailureClass` inside the adapter.
2. **`opencodego` (OpenCode Go):**
   - Base URL configurable (default: `https://opencode.ai/inference/go/anthropic`).
   - Auth: Bearer credential from encrypted `llm.db` **or** an explicit `credential_command` in `llm.yaml` (e.g. `<path-to-opencode-console> token`), executed directly via `exec.CommandContext` without a shell, gated by an explicit `allowed_credential_commands` allowlist in `llm.yaml`. Verify `opencode-console token` stdout format (plain trimmed text vs JSON) before coding.
   - `x-opencode-session`: resolved once per request in `AttemptRequest` (reused on retries and same-zone fallbacks). Precedence: incoming `x-opencode-session` → Claude Code `metadata.user_id` session ID → deterministic UUIDv5 derived from `SHA-256(zone || provider || first_user_message || system_hash)` (never includes secrets). Strips CR/LF/control chars, strips `x-opencode-session` on `/v1/models`, namespaces with escaped `zone` ID (never raw API key).
   - Sends `User-Agent: veronica-llm/<version>`.
   - Parses `{"type":"error","error":{"type":"...","message":"..."}}` and maps empty bare-400 JSON bodies (no error keys) to `Transient` (no cooldown).
   - Optional metadata join (`fetch_metadata: true`, **default `false`**): fetches `models.opencode.ai` / `models.dev` only for `opencodego` with default OpenCode host (never custom URLs), SSRF-guarded, 5s timeout, cached in `model_cache`. When off or unreachable, pass-through still works and non-Messages models are surfaced if known.
3. **`githubcopilot` (GitHub Copilot — Claude native `/v1/messages` in v1):**
   - Auth flows:
     - **OAuth device flow (`ghu_` / `gho_`):** requires user-supplied `oauth.client_id` in `llm.yaml` (same no-hardcoded-client-ID rule as `veronica-mcp`). Exchanges at `GET /copilot_internal/v2/token` (~30m TTL; refreshed 60–120s early via minimal single-flight `TokenCache` scoped to this adapter). Note: a custom GitHub OAuth App requires **Copilot Requests: Read-only** organization permission and `Copilot-Integration-Id: copilot-developer-cli`; individual personal accounts without an org app should use `github_pat_`.
     - **Fine-grained PAT (`github_pat_`):** stored via `secret set`, sent directly as Bearer with `Copilot-Integration-Id: copilot-sdk`; plan host resolved via `GET /copilot_internal/user` (1h cache).
     - Explicitly reject `ghp_` (classic PAT) and `ghs_` (unsupported app tokens).
   - Host allowlist: `github.com` or `<single-dns-label>.ghe.com` only. `endpoints.api` from token trade must be HTTPS, no userinfo, port 443, no IP literals, dot-prefixed suffix match (`.githubcopilot.com` or `copilot-api.<label>.ghe.com`), query/fragment dropped.
   - Dial-time SSRF guard (`internal/httpkit`): skip DNS at URL validation; resolve DNS once in `net.Dialer`, reject loopback/unspecified/link-local/private IPs, dial validated IP literal (blocks TOCTOU DNS rebinding).
   - Protected headers (explicit narrow exception to the client-impersonation non-goal, required by Copilot's current API contract and maintained as one versioned struct; operator `extra_headers` cannot override): `Copilot-Integration-Id`, `Editor-Version`, `Editor-Plugin-Version`, `User-Agent`, `Openai-Intent: conversation-panel`, `X-GitHub-Api-Version`, `X-Request-Id`, `X-Initiator` (`user` vs `agent` from last message role), and `Copilot-Vision-Request: true` only when image blocks exist.
   - Routes Claude native models to `/v1/messages` using `supported_endpoints` from `GET <endpoints.api>/models` (no `/v1` prefix). Non-Claude Copilot endpoints (`/responses`, `/chat/completions`, `reasoning_opaque` cache) are v2.
   - Entitlement & refusal handling: separate `copilot_plan` from `access_type_sku`. HTTP 403/429 ToS/scraping/policy phrases map directly to `Restricted` (never retried as expired auth, no fallback, hold duration from `Retry-After`/`X-Ratelimit-Reset` clamped `[1m, 24h]`, default `1h`). HTTP 400 `model_not_supported` maps to `ModelUnsupported` (6h cooldown on `(zone, provider, token_digest, model_id)`).

### 8.3 Trust Zones, Routing, and Bearer Auth Precedence

- Every provider entry has a unique `id` across `llm.yaml` and exactly one `zone` (missing/unknown zone fails load).
- **Routing inside a zone:** callers send explicit `<provider>/<model>` IDs, or a configured per-zone alias (defined in `llm.yaml` with `target` and optional same-zone `fallbacks`).
- `GET /z/<zone>/v1/models` returns aggregated `<provider>/<model>` entries for enabled providers in that zone plus configured zone aliases. On cold start with empty `model_cache` (or VPN drop), explicit `<provider>/<model>` requests still proceed without blocking on discovery; zone and provider validation still fail closed.
- **Zero cross-zone fallback invariant:** config load rejects any fallback targeting a provider in a different zone, and the engine re-checks `target.Zone() == req.Zone` immediately before every dial.
- **Bearer auth & zone selection precedence (evaluated in order):**
  1. **Zone virtual token** (accepted on inference routes via `Authorization: Bearer` or `x-api-key`, looked up by SHA-256 hash in `zone_tokens`):
     - If path is `/z/<zone>/...` and `path.zone != token.zone` → **HTTP `403`**.
     - If path is bare `/v1/...` → use `token.zone`.
  2. **Gateway token** (`VERONICA_GATEWAY_TOKEN` or `auth_token_file`, constant-time compare):
     - Required on all `/control/v1/*` calls on non-loopback binds (on loopback, if `VERONICA_GATEWAY_TOKEN` is unset, use an auto-generated `0600` control token file in the state dir read by `internal/llmclient`).
     - On inference routes with `gateway token`, path `/z/<zone>/...` selects `<zone>`, or bare `/v1/...` uses `default_zone` (else HTTP `400`).
  3. **No auth token:**
     - On non-loopback bind → **HTTP `401`**.
     - On loopback bind → `/z/<zone>/...` selects `<zone>`, or bare `/v1/...` uses `default_zone` (else HTTP `400`).
- **Policy checks run on every route** (`/v1/messages`, `/v1/messages/count_tokens`, `/v1/models`, and `/z/<zone>/...` equivalents).

### 8.4 HTTP Transport, Streaming, Retries, and Unified `FailureClass` Policy

- **Server (`net/http`):** `ReadHeaderTimeout: 30s`, `IdleTimeout: 5m`, no `WriteTimeout`. Default body cap `32 MiB` (configurable). Responses set `Cache-Control: no-store` and `X-Accel-Buffering: no`.
- **Two upstream clients (both stdlib `net/http`, `http.ErrUseLastResponse` on both to block credential-leaking redirects):**
  - Unary client (discovery, token trade, metadata): explicit total timeout (`15s`–`60s`), strict body cap (e.g. `64 KiB` for token trade).
  - Streaming client: `Client.Timeout = 0`, `DisableCompression: true`, `ForceAttemptHTTP2: true`, `ResponseHeaderTimeout` (initial default `90s`), per-read idle timeout reader (initial default `120s`, disabled while writing downstream), connection pool/age defaults (tuned only with real trace data).
- **Pre-byte retry & startup preamble buffer:**
  - Buffer SSE startup events until the first content delta (capped at initial default `64 events / 256 KiB`) to catch in-band overload/auth/budget errors and empty streams before sending HTTP `200` headers.
  - If preamble detects failure and retries/same-zone fallbacks are exhausted, return the upstream status (or `502`/`503` for empty/truncated/timeout) as standard Anthropic JSON `{"type":"error","error":{"type":"...","message":"..."}}`.
  - Once bytes commit downstream, **never replay**; emit the SSE error frame and end the stream.
  - Per-attempt `AttemptAbort` cancels one slow TTFT attempt without cancelling the caller context.
  - Require explicit stream termination (`message_stop` or `data: [DONE]`); bare EOF emits `StreamTruncated`.
- **Single source of truth for failure policy (`llmdomain.FailurePolicy` — no separate mutable `AllowFallbacks` flag):**

| `FailureClass` | Examples | Retry same? | Same-zone fallback? | Cooldown scope |
|---|---|---|---|---|
| `Transient` | 5xx, 529, pre-byte reset, empty stream, OpenCode bare-400 | Yes (bounded) | Yes | None |
| `RateLimit` | 429 (non-policy) | No | Yes (honor `Retry-After`) | `(zone, provider, token_digest, "")` |
| `ModelUnsupported` | 400 `model_not_supported` | No | Yes (alias fallback only) | `(zone, provider, token_digest, model_id)` (6h) |
| `AuthExpired` | 401 on refreshable credential | Once after refresh | If refresh fails, see `AuthInvalid` | None during refresh |
| `AuthInvalid` | 401 non-refreshable / failed refresh / config auth error | No | **No** | `(zone, provider, token_digest, "")` (`lapsed`) |
| `Restricted` | Copilot 403/429 ToS/scraping/policy phrases | No | **No** | `(zone, provider, token_digest, "")` (`[1m, 24h]`, default `1h`) |
| `CallerFault` | Other 4xx (validation, payload, media, budget) | No | **No** | None |
| `StreamTruncated` | Post-commit bare EOF | No | **No** | None |
| `IdleTimeout` | Post-commit per-read idle timeout | No | **No** | None |
| `ClientCanceled` | Caller disconnected | No | **No** | None |

*(Adapters translate vendor-specific status/body quirks into one `FailureClass` + optional `RetryAfter` + redacted `OperatorHint`; the engine alone applies this table.)*

### 8.5 Supervisor, `SIGUSR2` Upgrades, and SQLite Overlap

- Keep `fd 3` (`VERONICA_READY_FD=3`) and `fd 4` (`VERONICA_LISTENER_FD=4`) untouched.
- Set `supervisorReadyTimeout = 75s` (above the `60s` Linux D-Bus timeout).
- **Graceful SSE drain on `SIGTERM` / stdin EOF:** stop accepting new LLM requests, allow in-flight LLM streams a configurable drain grace (initial default `30s`, `supervisorDrainTimeout = 45s`; fast exit if zero streams active), then emit a clean SSE error frame (`overloaded_error`: server restarting), flush pending `request_logs`, and close. (Changing listener addresses requires a normal restart, not `SIGUSR2`.)
- **Overlapping `vN` / `vN+1` SQLite safety:**
  - `schema_migrations` uses **expand-and-contract forward-compatible migrations only** (add nullable columns/tables/indexes; never drop/rename columns `vN` writes).
  - Before applying any new migration, write an atomic `0600` backup `<db>.pre-v<N>.bak` and acquire `BEGIN IMMEDIATE`.
  - Run `wal_checkpoint(TRUNCATE)` **only** when no other worker holds the DB (standalone shutdown / supervisor final exit), never during `SIGUSR2` worker handoff.

### 8.6 Persistent State (`modernc.org/sqlite`) and Cross-Platform Secrets

- **Isolation & env sanitizer:** `internal/llmstore` is the sole importer of `modernc.org/sqlite` (pin matching `modernc.org/libc`) and imports `internal/envclean` first so malformed env entries lacking `=` cannot crash `libc` init (`os.Exit(1)`).
- **SQLite pragmas & permissions:** `WAL`, `busy_timeout(5000)`, `foreign_keys(1)`, `secure_delete = ON`, `temp_store = MEMORY`, `MaxOpenConns(1)`. Create state dir `0700`, pre-create `llm.db` `0600`, and explicitly `chmod 0600` on `llm.db`, `llm.db-wal`, `llm.db-shm`, and `llm.db-journal`. Plain numbered SQL migrations (no GORM).
- **Schema (`llm.db`):**
  - `schema_migrations(version, applied_at)`
  - `crypto_meta(id, format_version, key_id, wrapped_dek, created_at)` — **single** source of `key_id` (not duplicated on rows or blobs)
  - `secrets(provider, key_name, format_version, blob, updated_at)` — primary key `(provider, key_name)`; `blob = nonce(24B) || ciphertext || tag`
  - `zone_tokens(id, zone, token_hash, label, created_at, revoked_at)` — SHA-256 hash only, never raw token
  - `cooldowns(zone, provider, token_digest, model_id, kind, reason, until_ts, updated_at)` — `model_id = ""` for provider/credential-wide holds; `token_digest` is truncated SHA-256 (works for static, OAuth, and external-command credentials alike)
  - `runtime_state(scope_type, scope_id, enabled, updated_at)` — runtime toggle overrides for providers and models (does not overwrite `llm.yaml`)
  - `model_cache(provider, model_id, display_name, endpoints_json, context_limit, metadata_json, fetched_at)`
  - `request_logs(id, request_id, attempt_index, fallback_from, upstream_request_id, ts, zone, provider, model, status_code, failure_class, ttft_ms, duration_ms, input_tokens, cached_input_tokens, cache_write_tokens, output_tokens, reasoning_tokens, input_unreported, output_unreported, cost_usd)` — **one row per upstream attempt**, strictly content-free (no prompts, responses, headers, or auth credentials). Disjoint token counts: `input_tokens` excludes `cached_input_tokens` and `cache_write_tokens`; `output_tokens` excludes `reasoning_tokens`. `cost_usd` is nullable `REAL` (`NULL` = unpriced, `0.0` = free); in v1, stays `NULL` unless provided upstream or configured locally.
- **Retention & write-failure detection:** prune `request_logs` in batches beyond default `50,000` rows or `30` days (configurable). On insert error, increment atomic `log_write_failures` counter, emit rate-limited `slog.Error`, and expose it in `/healthz`, `doctor`, and TUI — never swallow silently, and never abort an active user inference stream.
- **Envelope AEAD:** one random 32-byte DEK per DB wrapped by the 32-byte master KEK from `KeyStore`. Encrypt row secrets with `XChaCha20-Poly1305` (`golang.org/x/crypto/chacha20poly1305.NewX`, 24-byte random nonce). Bind length-prefixed AAD `(format_version, table_name, provider, key_name)` to block cross-row swaps. Fail closed on missing KEK, `key_id` mismatch, or decrypt error.
- **Cross-platform `KeyStore` interface (build-tagged):**
  - **macOS (`keystore_darwin.go`):** default `lds.li/keychain` (`purego`, no CGO, per-binary ACL; unsigned local rebuilds prompt once per rebuild until Developer ID–signed). Explicit opt-in: `security-cli` (`zalando/go-keyring` — zero rebuild prompts, but any same-user process can read via `/usr/bin/security`), or `--key-file`.
  - **Linux (`keystore_linux.go`):** default D-Bus Secret Service (`zalando/go-keyring`) when `DBUS_SESSION_BUS_ADDRESS` is set (60s timeout; note `"plain"` D-Bus session means the secret crosses the user's local session bus unencrypted, though stored encrypted by the keyring daemon). Headless/SSH/containers fail closed with setup instructions; explicit opt-in `--key-file` / systemd `LoadCredential`.
  - **Other / Windows (`keystore_other.go`):** fails closed in v1 until Windows support ships in v2/v3 (or explicit `--key-file` for testing).
  - **Tests (`testing.Testing()`):** always use an in-memory `KeyStore`; never touch OS keychains. Opt-in real OS checks live behind `//go:build keychain_integration`.
- **Redaction, logging, and file safety:**
  - `secret.Value` wraps `[]byte` (with `clear()` on release) and returns `"[REDACTED]"` from `slog.LogValuer`, `String`, `GoString`, `MarshalText`, and `MarshalJSON`.
  - Install a global `slog` JSON/text handler with `ReplaceAttr` credential-key denylist (`authorization`, `token`, `secret`, `password`, `api_key`, `cookie`, `set-cookie`, `refresh_token`) in `veronica-llm` and unified `veronica` (replace `fmt.Printf` error prints on LLM paths).
  - Cap/rotate `daemon.log` with `0600` mode, and add stdout/stderr log paths to LaunchAgent rendering.
  - Prefix-preserving error-body scrubber (`Bearer `, `sk-`, `gh[opsur]_`, `eyJ`, `oc_sk_`, query secrets).
  - External key/token files read via `os.OpenRoot` (blocks `..` and symlink escape).
- **KEK-loss recovery:** `veronica-llm secret reset-db --confirm-delete` backs up the unreadable DB (`0600`) and creates a fresh DEK/DB with clear instructions to re-enter secrets.

### 8.7 Local HTTP Security, Health, Control API, TUI, CLI, and MCP Meta-Tools

- **Loopback security:** check `Host` against loopback IP/hostname allowlist (DNS-rebinding defense) and reject `Origin: null`, non-loopback `Origin`, and `*.localhost` (CSRF defense). Non-loopback bind requires `gateway token` or `zone virtual token` (refuse startup without `gateway token`).
- **Headers & subprocess safety:** canonicalize (`http.CanonicalHeaderKey`) and strip `\r`/`\n` from custom headers; block overrides of protected auth/session/Copilot headers. Execute external credential helpers and browser launcher via `exec.CommandContext` without a shell; reject browser URLs starting with `-`.
- **Health endpoints (content-free, loopback-only unless gateway auth provided):**
  - `GET /healthz`: HTTP `200` when the HTTP server is up.
  - `GET /readyz`: version, `llm` state (`ok`/`degraded`/`disabled`), `keystore` state (`unlocked`/`locked`/`error`), `db` state, `log_write_failures`, per-zone provider count (`200` when ready, `503` when degraded).
- **Control API (`/control/v1/*`, authenticated via `gateway token` or auto-generated `0600` loopback control token file):**
  - `GET /control/v1/{status,providers,models,zones,requests,doctor}`
  - `GET /control/v1/events` (SSE live content-free request events)
  - `POST /control/v1/providers/{id}/toggle`, `POST /control/v1/models/toggle`, `POST /control/v1/cooldowns/clear`, `POST /control/v1/login/copilot/{start,poll}`
  - Consumed via `internal/llmclient` by `internal/llmtui` (and reusable by a future Web UI).
- **CLI:** `serve`, `upgrade`, `tui`, `list`, `doctor`, `install-service`, `version`, `secret set|list|delete|reset-db` (`set` reads hidden TTY prompt or stdin, never argv), `login copilot`, `token create|list|revoke`, `cooldown list|clear <scope>`.
- **MCP meta-tools (`internal/llmmeta`, unified `cmd/veronica` only):**
  - Read (`ReadService`): `veronica_llm_status`, `veronica_llm_list_providers`, `veronica_llm_list_models`, `veronica_llm_list_zones`, `veronica_llm_recent_requests`, `veronica_llm_doctor`.
  - Control (`ControlService`): `veronica_llm_toggle_provider`, `veronica_llm_toggle_model`, `veronica_llm_clear_cooldown`, `veronica_llm_update_provider_metadata` (non-secret metadata only — **cannot** set `command`, raw secrets, arbitrary `base_url`, or cross-zone fallbacks; creating providers with credentials or commands happens in `llm.yaml` / `secret set`).
  - **Hard boundary:** `internal/llmmeta` cannot import `AuthFlowService`, `SecretStore`, or `internal/llmstore`.

---

## 9. Incremental v1 Landing Slices & Future Roadmap

Each slice is independently shippable and test-first (`make test`, `make crap`, `make lint`, `make tidy` green before the next):

- **Slice 0 (Seams & Guards, reversible via `git revert`):** add characterization tests for `veronica-mcp` startup/`Config.Save()`/`SIGUSR2`, add `TestExternalImports` (`go/packages`, `Tests: true`), extract `internal/envclean`, `internal/httpkit`, `internal/supervisor` (preserving fd 3/4), and `internal/mcpapp`.
- **Slice 1 (Secrets & Store — note: `llm.db` schema and AAD format become sticky once used):** `internal/llmdomain`, `internal/secret` (`darwin`/`linux`/`other`, `--key-file`, envelope AEAD, `secret.Value`), `internal/llmstore` (`modernc.org/sqlite`, migrations, backup-before-migrate, retention), `secret set|list|delete|reset-db`.
- **Slice 2 (Walking Skeleton):** `internal/llmconfig` (`llm.yaml`, strict `KnownFields`), `internal/llmengine` (basic pass-through, streaming client, `request_logs`), `internal/llmprovider/anthropiccompat` (HF AI Model Router), `/z/<zone>/v1/messages`, `/healthz`, `/readyz`, standalone `veronica-llm serve` on `:9092`.
- **Slice 3 (Reliability & Remaining v1 Providers):** `FailurePolicy` table, preamble buffer, per-read idle timeout, `AttemptAbort`, `cooldowns`, `zone_tokens`, `opencodego` (with opt-in `fetch_metadata`), `githubcopilot` (user-supplied `oauth.client_id` + `github_pat_`, SSRF dialer, `TokenCache`, ToS hold).
- **Slice 4 (Control API, TUI, & Recovery CLI):** `/control/v1/*`, `internal/llmclient`, `internal/llmtui`, `login copilot`, `token`, `cooldown`, `doctor`.
- **Slice 5 (Unified Binary & MCP Meta-Tools):** outer `http.ServeMux` in `cmd/veronica` (MCP-only when `llm.yaml` missing; degraded-LLM isolation when `llm.yaml` fails), `internal/llmmeta` (`veronica_llm_*`), `SIGUSR2` SSE-drain + overlapping-SQLite e2e tests.

### v2 (cross-protocol IR & more providers)

- Responses-like canonical IR with keyed opaque replay sidecar in SQLite (Anthropic thinking signatures, Copilot `reasoning_opaque`).
- Anthropic Messages ↔ OpenAI Chat/Responses translation (unlocking non-Claude Copilot & OpenCode models) and Claude 4.7+/5.x `adaptive` thinking normalization.
- OpenRouter adapter (nested `error.metadata.raw` unwrapping, `/v1/auth/key` check).
- AWS Bedrock (`bedrock-runtime` Converse + `bedrock-mantle` SSE, SigV4 `Few`/`Twice`, 4-`cachePoint` earliest-first clamping, parallel `tool_result` ordering, empty-content placeholder, `count_tokens` field stripping).
- Windows runtime port (`supervisor`, `service`, `keystore_windows.go`, `.goreleaser.yml`).

### v3 (polish & optional extras)

- `models.dev` embedded gzipped catalog sync with ETag caching and live pricing (`cost_usd`).
- Developer ID signing/notarization on macOS (eliminates Keychain rebuild prompts) and optional KEK rotation CLI.
- Web UI over `/control/v1/*` and optional per-zone/provider spend caps.

---

## 10. Concrete Test Specification (Slice-Gated, TDD)

All tests obey `.golangci.yml` (`t.Context()`, `t.TempDir()`, `t.Setenv()`, no `time.Sleep`, no `fmt.Print*`, fake clock, `httptest.Server`, never reusing freed ports as dead addresses).

| Area | Input / setup | Expected output / invariant protected |
|---|---|---|
| Architecture guards | `go test .` with deliberate temp leak / real repo scan | Fails if any non-`internal/llmstore` package (incl. `_test.go`) imports `modernc.org/sqlite` or `libc`, or if any forbidden package imports `mark3labs/mcp-go`. |
| `envclean` subprocess | Exec helper binary with malformed env entry `BROKEN_ENTRY` (no `=`) importing `internal/llmstore` | Opens SQLite cleanly without `libc` `os.Exit(1)`. |
| `llm.yaml` strictness | Unknown key `timout: 5` in `llm.yaml`; corrupt YAML; missing `llm.yaml` | Unknown key and corrupt YAML return error (never defaults). Missing `llm.yaml` = MCP-only in unified mode, explicit error in standalone mode. Old `veronica` `config.yaml` unaffected. |
| Envelope AEAD & AAD | Round-trip secret; swap blob bytes between `(p1, k1)` and `(p2, k2)`; flip `key_id` in `crypto_meta`; missing KEK | Valid round-trip matches; swapped row and `key_id` mismatch and missing KEK all fail closed with error. Sidecar files `-wal`/`-shm` checked `0600`. |
| `secret.Value` & `slog` | Log/format/JSON-marshal `secret.Value` and raw `authorization` attr | Output is `"[REDACTED]"`; zero secret bytes appear in logs or errors. |
| `os.OpenRoot` | `--key-file` path containing `../` or symlink outside root | Rejected before read. |
| Loopback & auth | Non-loopback bind without `gateway token`; `Host: evil.com`; `Origin: null`; `Origin: http://evil.com`; `*.localhost` | Startup refuses without token; rebinding/CSRF requests return `403`. |
| Zone & token precedence | `personal` virtual token → `/z/work/v1/messages`; bare `/v1/messages` with no `default_zone`; cross-zone fallback in `llm.yaml`; policy on `/v1/messages/count_tokens` and `/v1/models` | Mismatch returns `403`; bare path returns `400`; cross-zone fallback fails load; policy runs on all routes. |
| `anthropiccompat` | Bearer request + `X-SESSION-AFFINITY` + `Fast`/`Smart`/`Heavy` + SSE stream | Upstream receives `Authorization: Bearer` (not `x-api-key`), preserved headers/tier names, flushed deltas, exact `request_logs` attempt row with disjoint token counts and `cost_usd = NULL`. |
| `opencodego` | Retry after `503`; input session with `\r\n`; `GET /v1/models`; bare-400 `{}`; `fetch_metadata: false` | Same `x-opencode-session` across retry; control chars stripped; session header absent on `/v1/models`; bare-400 retried as `Transient` with no cooldown; zero outbound `models.dev` call when `false`. |
| `githubcopilot` | `ghp_`/`ghs_` token; `endpoints.api` with userinfo / IP literal / `evilgithubcopilot.com` / HTTP / DNS→`127.0.0.1`; `extra_headers` overriding `Editor-Version`; 403 ToS text; 400 `model_not_supported`; `TokenCache` concurrent cold misses | `ghp_`/`ghs_` rejected; SSRF URLs and private DNS rejected; protected header unchanged; 403 holds token `[1m,24h]` with no fallback/retry storm; 400 cools down `(zone,provider,digest,model)` only; single-flight mint fires once with `WithoutCancel`. |
| Streaming & retries | HTTP 200 preamble `overloaded_error` then fallback succeeds; exhausted fallback; post-commit EOF without `message_stop`; per-read idle > limit; TTFT `AttemptAbort`; caller cancel | Pre-commit error retries/falls back; exhausted returns Anthropic JSON error; post-commit never replays and logs `StreamTruncated`/`IdleTimeout`/`ClientCanceled`. |
| `request_logs` failure | Force DB read-only / failing insert during streaming `200` | Stream completes to client; `log_write_failures` increments and surfaces in `/readyz` and `doctor`. |
| `SIGUSR2` & SQLite overlap | Active LLM SSE stream during `veronica upgrade` v1→v2 with additive migration | Backup `.pre-v*.bak` (`0600`) created; stream finishes or emits clean SSE restart error within drain grace (never `SIGKILL` mid-grace); no `wal_checkpoint(TRUNCATE)` collision; unified MCP-only upgrade with missing `llm.yaml` never touches DB/keychain. |
| Control API & MCP meta-tools | `veronica_llm_*` schema & responses; attempt `update_provider_metadata` with `command`/secret/cross-zone fallback | Zero secret bytes returned; disallowed fields rejected; `/control/v1/events` streams live content-free events to `internal/llmclient`. |
| Real OS `KeyStore` (opt-in) | `go test -tags keychain_integration ./internal/secret/...` | Verifies round-trip and ACL behavior manually on developer macOS/Linux host (excluded from CI via `testing.Testing()`). |

---

## 11. Left to the Builder

- Exact SQL column types and indexes within the defined tables.
- Exact Bubble Tea layout, colors, and keybindings (matching Veronica's existing Lipgloss style).
- Exact backoff/jitter and preamble buffer constants (within stated bounds, tuned from real traces).
- Exact JSON field names for `/control/v1/*` and `veronica_llm_*` schemas (preserving metadata-only boundary).
- Exact `go.mod` versions for `modernc.org/sqlite` (+ matching `modernc.org/libc`), `golang.org/x/crypto`, `lds.li/keychain`, and `zalando/go-keyring`.
- Whether to put `LoadGatewayToken` and OS browser launch in `internal/httpkit` or a dedicated `internal/osutil`.
