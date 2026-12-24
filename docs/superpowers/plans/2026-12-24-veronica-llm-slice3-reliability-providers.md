# Veronica LLM Slice 3 (Reliability & Remaining v1 Providers) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Execute the `FailurePolicy` table (retries, same-zone fallbacks, cooldowns, `AttemptAbort`), add streaming preamble buffering/per-read idle timeouts/termination checks, enforce zone-token + gateway-token auth precedence, and add the OpenCode Go and GitHub Copilot (Claude `/v1/messages`) providers.

**Architecture:** Plan 3 of 6 for the `veronica-llm` spec (Slice 3). Builds on Slice 2's `llmengine`/`llmconfig`/`llmprovider`/`llmstore` seams: auth + cooldowns + attempt loop live in `llmengine`; new providers implement `llmdomain.Provider` (+ optional `ModelsLister`, `CountTokensHandler`, `CredentialDigester`, `TokenRefresher`); SSRF-safe dialing lives in `httpkit`. No control API/TUI/MCP/unified binary (Slice 4/5), no canonical cross-protocol IR (v2).

**Tech Stack:** Go `1.27.5`, stdlib `net/http`/`log/slog`/`crypto/sha256`/`net`/`os/exec`, `gopkg.in/yaml.v3`, `spf13/cobra`, existing `internal/llmdomain`, `internal/llmstore`, `internal/secret`, `internal/httpkit`.

**Spec:** `docs/superpowers/specs/2026-12-24-veronica-llm-design.md`

## Global Constraints

- Go `1.27.5` in `go.mod`; zero Python; zero CGO; zero vendor LLM SDKs.
- `make test` (`go test -v -race -shuffle=on ./...`), `make crap` (`CRAP <= 10` on every non-test function), `make lint`, `make tidy` (`go mod tidy --diff` empty) pass after every task.
- Tests follow `.golangci.yml`: `t.Context()`, `t.TempDir()`, `t.Setenv()`, `t.Chdir()`, no `time.Sleep`, no `fmt.Print*`; fake clocks/injected URLs/`httptest.Server`/channels.
- Only `internal/llmstore` imports `modernc.org/sqlite`; only `internal/envclean` and `internal/llmstore` import `modernc.org/libc`; only `internal/transport`, `internal/client`, `internal/llmmeta`, `internal/mcpapp` import `mark3labs/mcp-go` (plus `e2e`).
- New production code in `internal/llm*`, `internal/httpkit` must not call `context.Background()`/`context.TODO()`; use request contexts / `context.WithoutCancel` where needed.
- Secrets never appear in argv/logs/errors/outputs; credentials only via `SecretStore` or allowlisted `credential.command` (`exec.CommandContext`, no shell); never echo raw URLs/credentials in errors.
- Hard trust zones: no cross-zone routing, alias, or fallback; config load rejects cross-zone targets and the engine re-checks provider zone before every dial. Zone virtual tokens are hashed (SHA-256) at rest.
- `veronica-mcp`/`:9090` behavior and `config.yaml`/`auth.json`/`veronica.pid` stay untouched.
- Do not add SQLite migration v2 in this plan (migration backup WAL-consistency remains deferred until v2 exists).
- Commit messages use Conventional Commits.

## Review Focus

1. **Cross-zone zone-token misuse:** a `personal` zone token used on `/z/work/v1/messages` returns `403` and never dials; bare `/v1/messages` with a zone token selects the token's zone; unknown/revoked tokens return `401`; non-loopback without token returns `401`; auth-store errors fail closed `503`. Tested in Task 2 and Task 8.
2. **Cooldown scope isolation:** rate-limit/auth-invalid/restricted cooldowns block the provider+credential scope; `model_not_supported` cooldown blocks only that `(zone, provider, token_digest, model_id)` and leaves sibling models usable; a changed credential digest is not blocked by an old digest's cooldown. Tested in Task 3.
3. **Pre-commit vs post-commit streaming:** an in-band `overloaded_error` or empty 200 SSE stream before any content delta must retry/fallback before any byte reaches the client; after first content delta is committed, errors must never replay and must emit an SSE error frame + log `stream_truncated`/`idle_timeout`/`client_canceled`. Tested in Task 4.
4. **SSRF/endpoint hijack:** Copilot `endpoints.api` with userinfo, IP literal, non-443 port, non-https, `evilgithubcopilot.com`, wrong GHE tenant, query/fragment, or DNS resolving to `127.0.0.1`/`10.x`/`169.254.x`/`::1` is rejected before dialing; only `.githubcopilot.com`/`copilot-api.<tenant>.ghe.com` (or tenant API host) pass. Tested in Tasks 1 and 7.
5. **Credential command safety:** `credential.command` requires exact `allowed_credential_commands` allowlist membership at config load; it executes without a shell via `exec.CommandContext`, never logs stdout/stderr, rejects empty output, and `fetch_metadata` stays off unless explicitly enabled on the default OpenCode host (zero outbound metadata calls when false). Tested in Tasks 5 and 6.

---

### Task 1: `httpkit` SSRF-Safe Public Dialer + `llmdomain` Digest/Refresh Interfaces

**Files:**
- Create: `internal/httpkit/ssrf.go`, `internal/httpkit/ssrf_test.go`
- Modify: `internal/llmdomain/provider.go`, `internal/llmdomain/provider_test.go`

**Interfaces:**
- Produces (`internal/httpkit`, stdlib only):
  - `func IsPublicIP(ip net.IP) bool` — false for nil, loopback, unspecified, link-local (v4/v6), private (`ip.IsPrivate()`), multicast, `100.64.0.0/10` (CGNAT), `0.0.0.0/8`, `240.0.0.0/4`, broadcast; true otherwise.
  - `type LookupIPFunc func(ctx context.Context, host string) ([]net.IPAddr, error)`
  - `type DialContextFunc func(ctx context.Context, network, address string) (net.Conn, error)`
  - `type PublicDialer struct { Lookup LookupIPFunc; Dial DialContextFunc }`
  - `func NewPublicDialer() *PublicDialer` (net.DefaultResolver.LookupIPAddr; `&net.Dialer{Timeout: 30*time.Second, KeepAlive: 30*time.Second}`)
  - `func (d *PublicDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error)` — split host/port; if host is IP literal validate public; else resolve once via Lookup, reject if any resolved IP is non-public (fail closed), dial the first resolved IP literal with original port (if `d.Dial == nil` use default dialer).
  - `func NewPublicTransport() *http.Transport` — standard settings (`ProxyFromEnvironment`, `ForceAttemptHTTP2: true`, `DisableCompression: true`, `ResponseHeaderTimeout: 90*time.Second`, `MaxIdleConns: 100`, `MaxIdleConnsPerHost: 16`, `IdleConnTimeout: 90*time.Second`, `TLSHandshakeTimeout: 10*time.Second`) with `DialContext: NewPublicDialer().DialContext`.
- Produces (`internal/llmdomain`, stdlib only):
  - `func DigestToken(credential []byte) string` — `hex(sha256(credential)[:16])` (32 hex chars; never reversible).
  - `type CredentialDigester interface { CredentialDigest(ctx context.Context) (string, error) }`
  - `type TokenRefresher interface { RefreshToken(ctx context.Context) error }`

- [ ] **Step 1: Write failing tests**

`internal/httpkit/ssrf_test.go` (package `httpkit`):
- `TestIsPublicIP`: table: `93.184.216.34` true, `2606:2800:220:1:248:1893:25c8:1946` true; `127.0.0.1`, `::1`, `10.0.0.1`, `172.16.0.1`, `192.168.1.1`, `169.254.169.254`, `fe80::1`, `fc00::1`, `0.0.0.0`, `::`, `100.64.0.1`, `224.0.0.1`, `255.255.255.255` false.
- `TestPublicDialerRejectsNonPublicResolvedIP`: fake `Lookup` returns `[]net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}`, fake `Dial` records calls; `DialContext(ctx,"tcp","api.example.com:443")` errors and Dial not called. Repeat for `10.1.2.3`, `169.254.169.254`, `::1`, and mixed public+private (`93.184.216.34` + `10.0.0.1`) → error (fail closed).
- `TestPublicDialerDialsValidatedIPLiteral`: fake Lookup returns `93.184.216.34`; fake Dial captures `address`, returns one end of `net.Pipe()`; assert dialed address `93.184.216.34:443` (IPv6: `[2606:...]:443`).
- `TestPublicDialerRejectsIPLiteralHost`: `DialContext(..., "127.0.0.1:443")` errors before lookup.
- `TestPublicDialerLookupError`: Lookup returns error → propagated, Dial not called.
- `TestNewPublicTransportSettings`: asserts fields above and non-nil `DialContext`.

`internal/llmdomain/provider_test.go` additions:
- `TestDigestToken`: `DigestToken([]byte("abc"))` equals `hex.EncodeToString(sha256.Sum256([]byte("abc"))[:16])`, length 32, different inputs differ, never contains raw bytes.
- `TestFakeProviderOptionalInterfaces`: fake implementing `CredentialDigest(ctx) (string, error)` and `RefreshToken(ctx) error` satisfies `CredentialDigester`/`TokenRefresher` assertions.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./internal/httpkit/... ./internal/llmdomain/...`
Expected: FAIL (undefined `IsPublicIP`, `PublicDialer`, `NewPublicTransport`, `DigestToken`, `CredentialDigester`, `TokenRefresher`).

- [ ] **Step 3: Implement `ssrf.go` and `llmdomain` additions**

Implement exact contracts from Interfaces. Keep helpers small (CRAP ≤ 10). No new imports beyond stdlib.

- [ ] **Step 4: Run tests and gates**

Run: `go test -v -race ./internal/httpkit/... ./internal/llmdomain/...`, `go test -run 'TestArchitecture|TestExternalImports' .`, `make lint`, `gofmt -l .`, `make tidy`. Expected: PASS; `go.mod` unchanged.

- [ ] **Step 5: Commit**

```bash
git add internal/httpkit internal/llmdomain
git commit -m "feat(httpkit): add SSRF-safe public dialer and token digest helpers"
```

---

### Task 2: `llmengine` Auth — Zone Virtual Tokens & Gateway Token Precedence

**Files:**
- Create: `internal/llmengine/auth.go`, `internal/llmengine/auth_test.go`
- Modify: `internal/llmengine/engine.go` (`Config` fields, `resolveZone` usage in routing), `internal/llmengine/health.go`, `internal/llmengine/routing.go`, `internal/llmcli/serve.go`, `internal/llmcli/serve_test.go`

**Interfaces:**
- `llmengine.Config` adds:
  ```go
  ZoneTokens   llmdomain.ZoneTokenStore // optional (nil = no zone token lookup)
  GatewayToken string                   // optional (empty = no gateway token)
  Loopback     bool                     // true for loopback binds
  ```
- `(*Engine).resolveZone(r *http.Request) (llmdomain.Zone, *apiError)` precedence (applies to `/v1/messages`, `/v1/messages/count_tokens`, `/v1/models` and `/z/{zone}/...` equivalents):
  1. Extract token: `Authorization: Bearer <tok>` (trim); if absent, `x-api-key: <tok>` (zone-token-only).
  2. If a token is present:
     - If `ZoneTokens != nil`: compute `hash := sha256.Sum256([]byte(token))`; `zt, err := ZoneTokens.LookupZoneToken(ctx, hash[:])`:
       - `err == nil && zt != nil`: zone token. If path zone is set and `string(zt.Zone) != pathZone` → `403 permission_error` `"zone token does not match path zone"`. If `zt.Zone` not in `e.zones` → `403 permission_error` `"token zone is not configured"`. Return `zt.Zone`.
       - `err != nil && !errors.Is(err, llmdomain.ErrTokenNotFound)` → `503 api_error` `"auth store unavailable"`.
     - If bearer token present and `GatewayToken != ""` and `subtle.ConstantTimeCompare([]byte(bearer), []byte(GatewayToken)) == 1`: gateway token → path zone (validate in `e.zones`, else `404 not_found_error` `"unknown zone"`) or `defaultZone` (empty → `400 invalid_request_error` `"zone required: use /z/<zone>/v1/... or set default_zone"`).
     - Otherwise → `401 authentication_error` `"invalid authentication token"` (unknown token is rejected even on loopback; `x-api-key` cannot match gateway token).
  3. If no token:
     - `!e.Loopback` → `401 authentication_error` `"authentication required"`.
     - `Loopback`: path zone (validate in `e.zones`, else 404) or `defaultZone` (empty → 400).
- Health endpoints: `GET /healthz`, `GET /readyz`: when `!e.Loopback`, require valid `GatewayToken` via `Authorization: Bearer` (constant-time; missing/wrong → `401 authentication_error`); when `e.Loopback`, allow without token. Zone tokens are not accepted for health.
- `llmcli/serve.go`: `resolveServeAuth` returns `(loopback bool, gatewayToken string, err error)`: on loopback, attempt `osutil.LoadGatewayToken(cfg.Server.GatewayTokenFile)` and ignore errors (use empty if unset); on non-loopback require it. `newEngine` passes `ZoneTokens: store`, `GatewayToken: gatewayToken`, `Loopback: loopback`. `wrapServeHandler` returns `httpkit.LoopbackGuard(handler)` when loopback, else `handler` (auth now handled by engine; remove `WithBearerAuth` wrap for LLM routes).
- Existing `internal/llmengine` tests that call `llmengine.New(...)` without auth fields must be updated to set `Loopback: true` (they exercise loopback behavior); tests for auth set `Loopback`/`GatewayToken`/`ZoneTokens` explicitly.

- [ ] **Step 1: Write failing tests**

`internal/llmengine/auth_test.go` with an in-memory fake `ZoneTokenStore` (implements all 4 methods; map hash→ZoneToken, revoked filter) and existing fake provider/log/cache helpers:
- `TestLoopbackNoTokenUsesPathOrDefaultZone` (path `/z/work/...` OK; bare `/v1/...` with default zone OK; bare without default zone → 400).
- `TestNonLoopbackNoTokenReturns401`.
- `TestGatewayTokenAllowsPathAndDefaultZone`: bearer == gateway token → path zone OK, bare → default zone, unknown zone → 404.
- `TestZoneTokenAllowsItsZoneAndMismatch403`: zone token for `work` → `/z/work/...` OK; `/z/personal/...` → 403; bare `/v1/...` uses token zone (`work`) even with `default_zone: personal`; `x-api-key: <zone-token>` works.
- `TestZoneTokenNotConfiguredZone403`: token bound to zone `ghost` not in `e.zones` → 403.
- `TestUnknownOrRevokedToken401`: random bearer → 401; revoked token → 401 (fake returns `ErrTokenNotFound`).
- `TestAuthStoreErrorFailsClosed503`: fake lookup returns generic error → 503.
- `TestAuthAppliesToCountTokensAndModels`: no token on non-loopback → 401 for `/v1/models` and `/v1/messages/count_tokens`; zone token mismatch → 403 on all routes.
- `TestHealthRequiresGatewayTokenOnNonLoopback`: `/healthz`/`/readyz` 401 without token on non-loopback; 200 with gateway token; 200 without token on loopback.
- Update `internal/llmcli/serve_test.go`: existing non-loopback bearer tests keep passing via gateway token (engine auth); add zone-token e2e: store a zone token hash via `store.CreateZoneToken(ctx, "work", hash, "test", now)` and verify `/z/work/v1/messages` 200, `/z/personal/v1/messages` 403 (after creating `personal` zone/provider), bare `/v1/messages` works when `default_zone` matches token zone, unknown bearer 401; loopback runtime with no token still works.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./internal/llmengine/... ./internal/llmcli/...`
Expected: FAIL (auth not implemented).

- [ ] **Step 3: Implement auth**

Add `auth.go` with token extraction, zone-token lookup, gateway constant-time compare, and `cooldown`-free zone resolution; update `resolveZone` callers (routing, count_tokens, models, health). Keep helpers small (CRAP ≤ 10). Update `llmcli/serve.go` as specified.

- [ ] **Step 4: Run tests and gates**

Run: `go test -v -race ./internal/llmengine/... ./internal/llmcli/...`, `go test -run 'TestArchitecture|TestExternalImports' .`, `make lint`, `make crap`, `gofmt -l .`, `make tidy`. Expected: PASS; `go.mod` unchanged.

- [ ] **Step 5: Commit**

```bash
git add internal/llmengine internal/llmcli
git commit -m "feat(llmengine): enforce zone token and gateway token auth precedence"
```

---

### Task 3: `llmengine` Retry, Same-Zone Fallback, Cooldown & Refresh Policy

**Files:**
- Create: `internal/llmengine/attempts.go`, `internal/llmengine/attempts_test.go`
- Modify: `internal/llmengine/engine.go`, `internal/llmengine/routing.go`, `internal/llmcli/serve.go`, `internal/llmcli/serve_test.go`

**Interfaces:**
- `llmengine.Config` adds:
  ```go
  Cooldowns           llmdomain.CooldownStore // optional; nil = no cooldown checks/writes
  TTFTTimeout         time.Duration           // default 60s
  MaxTransientRetries int                     // 0 → default 1; negative → 0 retries (single attempt per target)
  ```
- Target chain: alias request → `[alias.Target, alias.Fallbacks...]`; explicit `<provider>/<model>` → `[target]`.
- Per-attempt loop behavior (uses `llmdomain.PolicyFor`):
  - Before each target: compute `digest` via `llmdomain.CredentialDigester` if provider implements it (else `""`; error → `""` + slog.Warn without secret). If `Cooldowns != nil`, query `ActiveCooldown(ctx, CooldownQuery{Zone, Provider: providerID, TokenDigest: digest, ModelID: target.Model}, e.now())`; if active → skip target (remember cooldown kind). Other cooldown store error → slog.Warn and continue (fail open on store error only for skip check? better: fail closed? Choose: slog.Warn and treat as no cooldown to avoid bricking; tests can cover nil store; document).
  - Per attempt: `attemptIndex` starts 0 and increments for every actual upstream attempt (retries and fallbacks); `FallbackFrom` is empty for first attempt and same-target retries, and `previousProviderID + "/" + previousModel` when switching to a fallback target.
  - `AttemptAbort`: wrap `r.Context()` in `attemptCtx, cancel`; arm `time.AfterFunc(e.ttftTimeout, cancel)` before `provider.Messages`; stop timer when attempt finishes (or stream preamble commits). If attempt fails/times out while `r.Context().Err() == nil` and `attemptCtx.Err() != nil` → classify `FailureTransient`. If caller context canceled → log `FailureClientCanceled` (status 499), no retry/fallback, return.
  - Transport error (non-nil err from provider): `FailureTransient` (unless caller canceled).
  - Response with `Failure`: class from `resp.Failure.Class`; policy = `PolicyFor(class)`.
    - `AuthExpired`: if provider implements `llmdomain.TokenRefresher` and not yet refreshed for this target → call `RefreshToken(ctx)`; on success retry same target once (counts as new attempt, `FallbackFrom` empty); on refresh error/no refresher → treat as `AuthInvalid` (no fallback; cooldown lapsed).
    - `Transient`: retry same target up to `MaxTransientRetries` times (bounded; new attempt each); after retries exhausted, fallback if policy allows and next target exists; else terminal.
    - `RateLimit` / `ModelUnsupported`: no same-target retry; cooldown per policy then fallback if allowed and next target exists; else terminal.
    - `AuthInvalid` / `Restricted` / `CallerFault`: no retry, no fallback; cooldown for AuthInvalid/Restricted then terminal.
    - `StreamTruncated`/`IdleTimeout`/`ClientCanceled`: no retry, no fallback, no cooldown; terminal (stream path only, Task 4).
  - Cooldown writes (only when `Cooldowns != nil`; `Reason` = short non-secret string, e.g. `string(class)`; `UpdatedAt: now`):
    - `RateLimit`: provider-wide `ModelID: ""`, `Kind: CooldownKindRateLimit`, duration `RetryAfter` if >0 else 1m, clamp max 24h.
    - `ModelUnsupported`: model-scoped `ModelID: target.Model`, `Kind: CooldownKindModelUnsupported`, duration 6h.
    - `AuthInvalid` (or failed AuthExpired): provider-wide, `Kind: CooldownKindLapsed`, duration 1h.
    - `Restricted`: provider-wide, `Kind: CooldownKindRestrictedHold`, duration clamp(`RetryAfter` if >0 else 1h, min 1m, max 24h).
  - Every actual upstream attempt writes one `RequestLog` row: `AttemptIndex`, `FallbackFrom`, `Zone`, `Provider`, `Model`, `StatusCode`, `FailureClass` (empty on success), `TTFTMs`, `DurationMs`, `UpstreamRequestID`, token counts (existing helpers; unreported flags true on failures), `CostUSD: nil`.
  - Terminal failure response: write the last failure response as before (status/body or class-mapped Anthropic error); if all targets were skipped by active cooldown → map first skipped cooldown kind: `rate_limit`/`restricted_hold` → `429 rate_limit_error` `"provider temporarily unavailable"`; `model_unsupported` → `404 not_found_error` `"model not supported"`; `lapsed` → `401 authentication_error` `"provider credential invalid"`.
- `llmcli/serve.go`: `newEngine` passes `Cooldowns: store`, `TTFTTimeout: 60*time.Second`, `MaxTransientRetries: 1`.

- [ ] **Step 1: Write failing tests**

`internal/llmengine/attempts_test.go` using fake providers (programmable response sequence + recorded attempts), fake cooldown store (in-memory implementing `ActiveCooldown`/`UpsertCooldown`/`ClearCooldown`/`ListCooldowns`), fake `CredentialDigester`/`TokenRefresher`, fake request log:
- `TestTransientRetrySameTargetThenSuccess`: provider returns 500 then 200; assert 2 attempts (AttemptIndex 0,1; FallbackFrom ""), 200 response, 2 log rows (failure transient, success).
- `TestTransientExhaustedFallsBackSameZone`: alias `smart` target `a/m` fallback `b/m`; a returns 503 twice (retry+initial); b returns 200; assert attempts a(0),a(1),b(2) with `FallbackFrom == "a/m"` on b; final 200; logs rows.
- `TestRateLimitRecordsCooldownAndFallsBack`: a returns 429 `RetryAfter: 5s`; b succeeds; cooldown row `(zone, a, digest, "", rate_limit, until≈now+5s)`; next request skips a (no provider call) and goes straight to b.
- `TestModelUnsupportedCooldownIsModelScoped`: a returns 400 `model_not_supported` for `m1`; b succeeds; cooldown row `(zone, a, digest, "m1", model_unsupported, 6h)`; a request for `a/m2` still dials a (no cooldown).
- `TestAuthInvalidNoFallbackAndLapsedCooldown`: a returns 401 AuthInvalid; alias fallback b exists; assert b never called, response 401 Anthropic error, cooldown `(zone, a, digest, "", lapsed, 1h)`; subsequent request with same digest skips a and returns 401 (all cooled).
- `TestAuthExpiredRefreshesOnceThenSucceeds`: provider implements `TokenRefresher` (records calls) and returns 401 AuthExpired then 200; assert refresh called once, 2 attempts, 200.
- `TestAuthExpiredRefreshFailureBecomesAuthInvalid`: refresh returns error; no fallback; lapsed cooldown; 401.
- `TestRestrictedHoldClampAndNoFallback`: provider returns Restricted with RetryAfter 10s → cooldown until ≈ now+1m (min clamp); RetryAfter 48h → 24h (max clamp); RetryAfter 0 → 1h default; fallback provider never called; response status/body.
- `TestCallerFaultNoRetryNoFallbackNoCooldown`: 400 plain CallerFault → 1 attempt, fallback not called, no cooldown row.
- `TestActiveCooldownSkipsToFallback` and `TestAllTargetsCooledReturnsMappedError` (rate_limit → 429, model_unsupported → 404, lapsed → 401).
- `TestAttemptAbortSlowTTFTFallsBack`: provider blocks on `<-ctx.Done()` returning `ctx.Err()`; `TTFTTimeout: 20ms`; fallback succeeds; assert first attempt logged Transient, fallback succeeded (no `time.Sleep`).
- `TestCredentialDigestScopesCooldown`: two different digests produce separate cooldown rows/lookups; changed digest bypasses old cooldown.
- `TestCallerCanceledLogsClientCanceledNoFallback`: canceled request context → provider returns ctx.Err; log row FailureClientCanceled, fallback not called.
- `TestFallbackOnlySameZone`: engine New rejects cross-zone alias already; ensure runtime re-check still holds (existing tests).
- Update `llmcli/serve_test.go`: a failing primary alias falls back to secondary provider through runtime config (two anthropiccompat providers pointing at fake upstreams); cooldown persisted in `llm.db` (verify via `openStore` + `ListCooldowns`).

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./internal/llmengine/... ./internal/llmcli/...`
Expected: FAIL (no retry/fallback/cooldown).

- [ ] **Step 3: Implement attempt loop**

Refactor `handleMessages` into `executeAttempts` (returns terminal failure or writes success via existing writers), `runAttempt`, `recordCooldown`, `cooldownDuration`, `terminalCooldownError`. Keep helpers small (CRAP ≤ 10). Preserve existing Slice 2 tests (update expectations only where the new per-attempt loop legitimately changes attempt counts).

- [ ] **Step 4: Run tests and gates**

Run: `go test -v -race ./internal/llmengine/... ./internal/llmcli/...`, `go test -run 'TestArchitecture|TestExternalImports' .`, `make test`, `make crap`, `make lint`, `gofmt -l .`, `make tidy`. Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/llmengine internal/llmcli
git commit -m "feat(llmengine): execute retry, fallback and cooldown policy"
```

---

### Task 4: `llmengine` Streaming Preamble Buffer, Idle Timeout & Termination

**Files:**
- Modify: `internal/llmengine/stream.go`, `internal/llmengine/engine.go`, `internal/llmengine/attempts.go`
- Tests: `internal/llmengine/stream_test.go`, `internal/llmengine/attempts_test.go`

**Interfaces:**
- `llmengine.Config` adds:
  ```go
  IdleTimeout        time.Duration // default 120s; per-read upstream idle timeout
  PreambleMaxEvents  int           // default 64
  PreambleMaxBytes   int           // default 256 * 1024
  ```
- SSE event parser (replace/extend `sseParser`): line-length cap 1 MiB; tracks event name, raw bytes, JSON `type`, content-delta detection (`type == "content_block_delta"` with non-empty `delta` object), terminal markers (`type == "message_stop"` or data `[DONE]`), in-band error events (`event: error` or `type == "error"` with `error.type`), usage parsing (`message_start`/`message_delta`).
- Preamble behavior for 2xx `text/event-stream` responses:
  - Read upstream through an idle-timeout reader (`IdleTimeout` armed per `Read`, stopped while writing to client; timeout closes upstream body / cancels attempt).
  - Buffer events until first content delta; caps `PreambleMaxEvents` / `PreambleMaxBytes`.
  - In-band error before content → classify: `overloaded_error`/`api_error`/unknown → `FailureTransient`; `authentication_error` → `FailureAuthInvalid`; `rate_limit_error` → `FailureRateLimit`; `invalid_request_error` → `FailureCallerFault`. Return pre-commit failure to attempt loop (retry/fallback allowed per `FailurePolicy`; close body).
  - EOF before any content delta (empty stream) → `FailureTransient` pre-commit (retry/fallback allowed).
  - Exceeding preamble caps without content delta → commit buffered bytes and stream remainder.
  - On first content delta: write upstream status (200/2xx) + `Content-Type`, `Cache-Control: no-store`, `X-Accel-Buffering: no`; flush buffered bytes; stream remaining bytes with flush; stop TTFT timer.
  - After commit: never replay. If read error/timeout/EOF-without-terminal-marker: write SSE error frame `event: error\ndata: {"type":"error","error":{"type":"api_error","message":"upstream stream interrupted"}}\n\n` (flush), log `FailureClass` `StreamTruncated` (bare EOF/read error), `IdleTimeout` (idle timer), or `ClientCanceled` (caller ctx canceled; no error frame), status 200; usage parsed so far applied; no fallback.
  - If terminal marker seen: log success row (status 200, `FailureClass: ""`) with usage/ttft.
- When all attempts fail pre-commit: write Anthropic JSON error with status: in-band error type mapping (`overloaded_error` → 529, `authentication_error` → 401, `rate_limit_error` → 429, `invalid_request_error` → 400, else 502); empty stream → 502 `api_error`; idle/TTFT timeout → 503 `api_error`. (Use last attempt's mapped status/message; content-free.)
- `llmcli/serve.go`: pass `IdleTimeout: 120*time.Second`, `PreambleMaxEvents: 64`, `PreambleMaxBytes: 256<<10` (or rely on engine defaults).

- [ ] **Step 1: Write failing tests**

`internal/llmengine/stream_test.go`:
- `TestPreambleBuffersUntilContentDelta`: fake upstream writes `message_start` + `content_block_start` + `content_block_delta` + `message_stop` in chunks; assert client receives all bytes in order, status 200, log success with usage.
- `TestPreambleInBandOverloadedErrorFallsBack`: provider a returns 200 `text/event-stream` with `event: error\ndata: {"type":"error","error":{"type":"overloaded_error","message":"overloaded"}}`; provider b (fallback) returns valid SSE; assert a logged `transient` (status 200 attempt log), client gets 200 from b with b's content, a's error body never written to client.
- `TestPreambleExhaustedErrorsReturnAnthropicJSON`: single provider returns 200 overloaded error twice (initial+retry); client gets 529 JSON Anthropic error (not SSE), log rows transient.
- `TestEmptyStreamRetriedThenFallback`: provider a returns 200 `text/event-stream` with empty body; provider b succeeds; assert fallback used; all-empty → 502 Anthropic JSON error.
- `TestPreambleCapsCommitStream`: `PreambleMaxEvents: 2`; upstream sends 3 `ping` events before content; assert stream still forwarded (committed at cap) and completes.
- `TestPostCommitBareEOFLogsStreamTruncatedAndErrorFrame`: provider returns 200 SSE with `content_block_delta` then EOF without `message_stop`; client body contains content + SSE error frame; log row `FailureClass == FailureStreamTruncated`; fallback provider never called.
- `TestPostCommitReadErrorLogsStreamTruncated`: body reader returns data then custom error; same expectations.
- `TestIdleTimeoutLogsIdleTimeoutAndErrorFrame`: `IdleTimeout: 20ms`, body emits one content delta then blocks on read until closed/ctx; assert client got error frame, log `FailureIdleTimeout`; no fallback.
- `TestClientCancelLogsClientCanceled`: cancel request ctx mid-stream; log `FailureClientCanceled`; no error frame requirement; no fallback.
- `TestSSEParserLineCapAndUsage`: line > 1 MiB rejected/ignored safely without unbounded memory; usage fields parsed across preamble+body; disjoint counts preserved.
- `TestStreamWithMessageStopLogsSuccess`: valid full stream logs status 200, failure_class "", usage, ttft.
- Update existing `stream_test.go` tests for new signatures/behaviors; keep non-streaming tests passing.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./internal/llmengine/...`
Expected: FAIL (no preamble/idle/termination behavior).

- [ ] **Step 3: Implement streaming pipeline**

Rewrite `stream.go` around an incremental SSE event reader + `streamOutcome` result; integrate with `attempts.go` so pre-commit failures flow through retry/fallback and post-commit failures write error frame + log and return. Keep functions small (CRAP ≤ 10).

- [ ] **Step 4: Run tests and gates**

Run: `go test -v -race ./internal/llmengine/...`, `go test -run 'TestArchitecture|TestExternalImports' .`, `make test`, `make crap`, `make lint`, `gofmt -l .`, `make tidy`. Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/llmengine
git commit -m "feat(llmengine): buffer stream preamble, enforce idle timeouts and termination"
```

---

### Task 5: `llmconfig` Slice 3 Dialects & Fields

**Files:**
- Modify: `internal/llmconfig/config.go`, `internal/llmconfig/config_test.go`

**Interfaces:**
- Constants: `DialectAnthropicCompat = "anthropiccompat"`, `DialectOpenCodeGo = "opencodego"`, `DialectGitHubCopilot = "githubcopilot"`, `DefaultOpenCodeGoBaseURL = "https://opencode.ai/inference/go/anthropic"`, `DefaultGitHubBaseURL = "https://github.com"`.
- Struct changes:
  ```go
  type Config struct {
      DefaultZone               string                            `yaml:"default_zone,omitempty"`
      Server                    ServerConfig                      `yaml:"server,omitempty"`
      AllowedCredentialCommands []string                          `yaml:"allowed_credential_commands,omitempty"`
      Zones                     map[string]ZoneConfig             `yaml:"zones"`
      Providers                 map[string]ProviderConfig         `yaml:"providers"`
      Aliases                   map[string]map[string]AliasConfig `yaml:"aliases,omitempty"`
  }
  type ProviderConfig struct {
      Dialect       string           `yaml:"dialect"`
      Zone          string           `yaml:"zone"`
      BaseURL       string           `yaml:"base_url,omitempty"`
      Credential    CredentialConfig `yaml:"credential,omitempty"`
      OAuth         *OAuthConfig     `yaml:"oauth,omitempty"`
      FetchMetadata bool             `yaml:"fetch_metadata,omitempty"`
  }
  type CredentialConfig struct {
      Secret  string   `yaml:"secret,omitempty"`
      Command []string `yaml:"command,omitempty"`
  }
  type OAuthConfig struct {
      ClientID string `yaml:"client_id"`
  }
  ```
- Defaults (in `applyDefaults` per provider): `opencodego` with empty `base_url` → `DefaultOpenCodeGoBaseURL`; `githubcopilot` with empty `base_url` → `DefaultGitHubBaseURL`.
- Validation per dialect:
  - Supported dialects list includes all three; unknown dialect error lists them.
  - `anthropiccompat`: `base_url` required & valid; `credential.secret` non-empty; `credential.command` empty; `oauth == nil`; `fetch_metadata` false.
  - `opencodego`: `base_url` valid (same URL rules; default applied); exactly one of `credential.secret` (non-empty) or `credential.command` (non-empty list; `command[0]` non-empty, no NUL/CR/LF in any arg; `command[0]` must exactly match an entry in `AllowedCredentialCommands`, else error mentioning allowlist); `oauth == nil`; `fetch_metadata: true` allowed only when normalized `base_url` equals `DefaultOpenCodeGoBaseURL` (custom host + fetch_metadata true → error).
  - `githubcopilot`: `base_url` must be `https://github.com` or `https://<single-label>.ghe.com` (https, no userinfo/query/fragment/port except empty or 443; label `[a-z0-9-]+`; no nested labels); `credential.secret` non-empty; `credential.command` empty; `oauth` optional, if present `client_id` non-empty; `fetch_metadata` false.
- Add helper `func (p ProviderConfig) GitHubHost() string`? Not needed; `llmcli` can parse `BaseURL`.

- [ ] **Step 1: Write failing tests** in `config_test.go`:
  - `TestDecodeOpenCodeGoDefaults`: dialect opencodego with `credential.secret` → base_url defaulted to `DefaultOpenCodeGoBaseURL`; `fetch_metadata` default false.
  - `TestDecodeOpenCodeGoCredentialCommand`: command list with `allowed_credential_commands: ["/usr/local/bin/oc"]` valid; command not in allowlist → error mentions allowlist; empty allowlist → error; both secret+command → error; neither → error; command with empty argv0 / CRLF arg → error.
  - `TestDecodeOpenCodeGoFetchMetadataGate`: `fetch_metadata: true` with default/empty base_url valid; with custom `https://example.com` → error.
  - `TestDecodeGitHubCopilot`: default base_url `https://github.com`; valid `https://acme.ghe.com`; rejects `http://github.com`, `https://sub.acme.ghe.com`, `https://github.com:8443` (or allow 443), userinfo, query/fragment, non-empty command, empty secret; `oauth: {client_id: "x"}` valid; `oauth: {client_id: ""}` error.
  - `TestDecodeRejectsUnknownDialectListsSupported`: error contains `anthropiccompat`, `opencodego`, `githubcopilot`.
  - Update existing `TestDecodeRejectsUnknownDialect` expectations.

- [ ] **Step 2: Run tests to verify failure**

Run: `go test ./internal/llmconfig/...`
Expected: FAIL.

- [ ] **Step 3: Implement config changes**

Update `config.go` with new fields, defaults, dialect validators; keep error messages credential-free (never echo `command` args? command path is non-secret, but avoid echoing full args; echo only provider ID/field name). Keep helpers small.

- [ ] **Step 4: Run tests and gates**

Run: `go test -v -race ./internal/llmconfig/...`, `go test -run 'TestArchitecture|TestExternalImports' .`, `make lint`, `make crap`, `gofmt -l .`, `make tidy`. Expected: PASS; `go.mod` unchanged.

- [ ] **Step 5: Commit**

```bash
git add internal/llmconfig
git commit -m "feat(llmconfig): support opencodego and githubcopilot providers"
```

---

### Task 6: `internal/llmprovider/opencodego` Adapter

**Files:**
- Create: `internal/llmprovider/opencodego/provider.go`, `session.go`, `metadata.go`, `provider_test.go`, `session_test.go`
- Modify: `architecture_test.go` (add `goarch.Layer("opencodego", "internal/llmprovider/opencodego").MayOnlyImport("internal/llmdomain", "internal/httpkit")`)

**Interfaces:**
- `const Dialect = "opencodego"`, `const DefaultBaseURL = "https://opencode.ai/inference/go/anthropic"`.
- `type Config struct { ID string; Zone llmdomain.Zone; BaseURL string; SecretKey string; CredentialCommand []string; SecretStore llmdomain.SecretStore; StreamClient, UnaryClient, MetadataClient *http.Client; Now func() time.Time; Version string; FetchMetadata bool; RunCommand func(ctx context.Context, argv []string) ([]byte, error) }`.
- `New(cfg) (*Provider, error)`: validate ID/Zone/BaseURL (https or loopback http, no query/fragment/userinfo), exactly one of SecretKey/CredentialCommand, SecretStore/clients non-nil (MetadataClient optional → fall back to UnaryClient), default `BaseURL = DefaultBaseURL`, `Now = time.Now`, `Version = "dev"` if empty; if `FetchMetadata` and BaseURL != `DefaultBaseURL` → error; default `RunCommand` = `exec.CommandContext(ctx, argv[0], argv[1:]...)` capturing stdout (cap 4 KiB), rejecting non-zero exit/empty output without echoing stderr/stdout in errors.
- Methods: `ID()`, `Dialect()`, `Zone()`, `Messages(ctx, req) (*llmdomain.UpstreamResponse, error)`, `ListModels(ctx) ([]llmdomain.ModelInfo, error)`, `CountTokens(ctx, body) ([]byte, error)`, `CredentialDigest(ctx) (string, error)`, `RefreshToken(ctx) error` (no-op nil; credential re-resolved per request).
- Auth resolution (`resolveCredential(ctx)`): if `CredentialCommand` non-empty → run `RunCommand(ctx, argv)`, trim whitespace, reject empty/CRLF-containing (sanitize error; no secret output in error); else `SecretStore.GetSecret(ctx, id, secretKey)` — `ErrSecretNotFound` → 401 AuthInvalid response with hint `"credential missing for provider "+id` (no dial); other errors → return Go error. Return credential bytes; clear after building Authorization header.
- `CredentialDigest(ctx)`: resolve credential → `llmdomain.DigestToken(cred)`.
- Session resolution (`session.go`):
  - `func resolveSession(header http.Header, body []byte, zone llmdomain.Zone, providerID string) string`:
    1. `header.Get("x-opencode-session")` trimmed, strip `\r`, `\n`, and control chars `< 0x20`/`0x7f`, trim; if non-empty use.
    2. Claude Code session ID: parse body JSON `metadata.user_id` (string; if it JSON-unmarshals to `{session_id string}` use non-empty) or `metadata.session_id` string; sanitize.
    3. Derive deterministic UUIDv5-style ID: `sum := sha256(zone + "\x00" + providerID + "\x00" + firstUserMessageText(body) + "\x00" + systemRaw(body))`; take first 16 bytes, set version nibble 5 (`u[6] = (u[6]&0x0f)|0x50`) and variant (`u[8] = (u[8]&0x3f)|0x80`), format `%x-%x-%x-%x-%x`.
  - Namespace: escape `\` → `\\` and `:` → `\:`; prefix `<zone>:`; truncate to max 128 bytes (after escaping/prefix); reject/sanitize control chars.
  - Never include secrets; tests assert same input deterministic, different inputs differ, format valid, escaping (`zone: a:b`), control-char stripping.
- `Messages`: resolve credential; build POST `<BaseURL><req.Path>` (path `/v1/messages`); headers: copy allowlisted Anthropic headers from `req.Header` (`Content-Type`, `Accept`, `Anthropic-Version`, `Anthropic-Beta`, `X-Session-Affinity`, `X-Client-Request-Id`, `Traceparent`, `Tracestate`, `B3`, `X-B3-Traceid`, `X-B3-Spanid`, `X-B3-Sampled`, `X-B3-Flags`) sanitized; set `Authorization: Bearer <cred>`, `User-Agent: veronica-llm/<version>`, `x-opencode-session: <namespaced session>`; use `StreamClient`. Non-2xx read ≤1 MiB, close, filter response headers (`Content-Type`, `Request-Id`, `X-Request-Id`, `Retry-After`, `Cache-Control`), classify:
  - parse OpenCode error envelope `{"type":"error","error":{"type":...,"message":...}}`; 400 with empty JSON/`{}` or no `error` key → `FailureTransient`;
  - 400 containing `model_not_supported` → ModelUnsupported; 401 → `AuthExpired` if `CredentialCommand` set else `AuthInvalid`; 403 → AuthInvalid; 429 → RateLimit with Retry-After (seconds/HTTP-date, clamp ≤24h); 408/5xx/529 → Transient; other 4xx → CallerFault.
- `ListModels`: resolve credential; GET `<BaseURL>/v1/models` with `Authorization: Bearer`, `User-Agent` (no `x-opencode-session`); parse `{"data":[{"id":"...","display_name":"..."}]}`; bounded 4 MiB; if `FetchMetadata` true: fetch metadata JSON from `https://models.opencode.ai/api.json` then fallback `https://models.dev/api.json` with `MetadataClient` + 5s timeout (context.WithTimeout), parse model display names/context limits defensively, merge into `[]ModelInfo`; metadata failures are ignored (return base IDs). No metadata request when `FetchMetadata` false.
- `CountTokens`: POST `<BaseURL>/v1/messages/count_tokens` with same headers/session/User-Agent; non-200 → error with status only; bounded response 1 MiB; return body.
- Tests: `TestMessagesAuthHeaderSessionUserAgentAndErrorEnvelope`, `TestMissingSecret401NoDial`, `TestCredentialCommandRunsWithoutShellAndDigest` (stub `RunCommand`; assert argv exact, no shell, digest stable, empty output → 401 AuthInvalid), `TestBare400MapsTransient` (retryable, no cooldown), `TestModelNotSupportedAndAuthClassification`, `TestSessionPrecedenceAndEscaping` (header > Claude metadata > derived; namespace escaping; control chars), `TestListModelsStripsSessionHeaderAndMetadataOffByDefault` (metadata server hit count 0), `TestFetchMetadataMergesAndSurvivesFailure`, `TestCountTokens`.

- [ ] **Step 1: Write failing tests** (per list above).
- [ ] **Step 2: Run tests to verify failure** (`go test ./internal/llmprovider/opencodego/...` → FAIL).
- [ ] **Step 3: Implement provider + session + metadata; add layer rule.**
- [ ] **Step 4: Run gates** (`go test -v -race ./internal/llmprovider/opencodego/...`, architecture/external-import tests, `make lint`, `make crap`, `gofmt`, `make tidy`). Expected PASS.
- [ ] **Step 5: Commit** `feat(opencodego): add opencode go provider adapter`.

---

### Task 7: `internal/llmprovider/githubcopilot` Adapter

**Files:**
- Create: `internal/llmprovider/githubcopilot/provider.go`, `endpoints.go`, `headers.go`, `token_cache.go`, `oauth.go`, `provider_test.go`, `endpoints_test.go`, `token_cache_test.go`, `oauth_test.go`
- Modify: `architecture_test.go` (`goarch.Layer("githubcopilot", "internal/llmprovider/githubcopilot").MayOnlyImport("internal/llmdomain", "internal/httpkit")`)

**Interfaces:**
- `const Dialect = "githubcopilot"`; constants: `defaultGitHubAPIBase = "https://api.github.com"`, `defaultCopilotAPIBase = "https://api.githubcopilot.com"`, `integrationIDVSCode = "vscode-chat"`, `integrationIDPat = "copilot-sdk"`, `integrationIDCustomApp = "copilot-developer-cli"`, `editorVersion = "vscode/1.111.0"`, `editorPluginVersion = "copilot-chat/0.40.0"`, `copilotUserAgent = "GitHubCopilotChat/0.40.0"`, `gitHubAPIVersion = "2025-04-01"`.
- `type Config struct { ID string; Zone llmdomain.Zone; SecretKey string; SecretStore llmdomain.SecretStore; OAuthClientID string; GitHubHost string; StreamClient, UnaryClient *http.Client; Now func() time.Time }` — `GitHubHost` default `github.com`, allowed `github.com` or `^[a-z0-9-]+\.ghe\.com$`; API base: `https://api.github.com` for github.com, `https://api.<label>.ghe.com` for GHE; default endpoint base `https://api.githubcopilot.com` / `https://copilot-api.<label>.ghe.com`.
- `New(cfg)`: validate ID/Zone/SecretKey/SecretStore/clients/GitHubHost; default `Now = time.Now`, `GitHubHost = "github.com"`.
- `endpoints.go`: `func validateEndpointAPI(raw, githubHost string) (string, error)` — parse URL; require `https`; reject userinfo, non-empty query/fragment, port other than empty/443, IP-literal host; allowed host: github.com → `api.githubcopilot.com` or dot-suffixed `*.githubcopilot.com`; GHE label → `copilot-api.<label>.ghe.com`; rebuild `https://`+host+trimmed path (no trailing slash). Exported? Keep unexported (tests same package).
- `headers.go`:
  - `func applyCopilotHeaders(h http.Header, integrationID, requestID, initiator string, vision bool)` sets/overrides: `Copilot-Integration-Id`, `Editor-Version`, `Editor-Plugin-Version`, `User-Agent`, `Openai-Intent: conversation-panel`, `X-GitHub-Api-Version`, `X-Request-Id`, `X-Initiator`, and `Copilot-Vision-Request: true` only if vision (delete/absent otherwise).
  - `func initiatorFromBody(body []byte) string` — parse `messages` last element `role`; `"user"` if == "user" else `"agent"` (malformed/missing → `"agent"`).
  - `func hasVisionContent(body []byte) bool` — true if any message content array item has `"type":"image"`.
- `token_cache.go`: single-flight cache keyed by string, entries `{value, expiresAt, errUntil}`; `get(ctx, key, mint)`:
  - lock; if cached and `now.Before(expiresAt - margin)` return; if cached negative backoff (`now.Before(errUntil)`) return cached error; if inflight wait on channel (select ctx.Done()); loop; else create inflight, unlock, call `mint(context.WithoutCancel(ctx))`, lock, store result (expiresAt per mint or now+ttl) or negative backoff (`now+30s`), close inflight, unlock; return.
  - `invalidate(key)` removes entry (for RefreshToken).
  - Default margin 60s; `Now` injected.
- `oauth.go`: `type DeviceFlow struct { ClientID string; HTTPClient *http.Client; DeviceCodeURL, AccessTokenURL string; Now func() time.Time }`; `func (f DeviceFlow) Start(ctx) (DeviceLogin, error)` POST form `client_id`, `scope=read:user`, `Accept: application/json` to `https://github.com/login/device/code` (defaults) → `{device_code,user_code,verification_uri,interval,expires_in}`; `func (f DeviceFlow) Poll(ctx, login) (string, error)` POST form `client_id, device_code, grant_type=urn:ietf:params:oauth:grant-type:device_code`; handle `authorization_pending` (return typed pending error/`ErrAuthorizationPending`), `slow_down` (+5s interval, `ErrSlowDown`), `expired_token`, `access_denied`; on success return `access_token`. (CLI `login copilot` in Slice 4 uses this.)
- Auth resolution in `provider.go`:
  - `resolveCredential(ctx)` → raw secret via `SecretStore.GetSecret(ctx, id, secretKey)`; `ErrSecretNotFound` → 401 AuthInvalid response (hint) no dial; other error → Go error.
  - Prefix classification: `github_pat_` → PAT; `ghu_`/`gho_` → OAuth; `ghp_`, `ghs_`, other → `FailureAuthInvalid` response with hint `"unsupported GitHub token type"` (no dial; never echo token).
  - `digest := llmdomain.DigestToken(raw)`.
  - PAT entry via cache key `"pat:"+digest`: mint GET `https://api.github.com/copilot_internal/user` with `Authorization: Bearer <pat>`, `Copilot-Integration-Id: copilot-sdk`, editor headers; parse `{copilot_plan, access_type_sku, endpoints:{api}}`; endpoint = validate `endpoints.api` if non-empty else default; bearer = raw PAT; integrationID = `copilot-sdk`; expiresAt = now+1h.
  - OAuth entry via cache key `"oauth:"+digest`: mint GET `https://api.github.com/copilot_internal/v2/token` with `Authorization: token <raw>`, `Copilot-Integration-Id: copilot-developer-cli` when `OAuthClientID != ""` else `vscode-chat`, editor headers; parse `{token, expires_at (unix seconds), endpoints:{api}}`; endpoint = validate `endpoints.api` if non-empty else default; bearer = exchanged token; integrationID = as above; expiresAt = `time.Unix(expires_at,0)` if >0 else now+30m; clamp refresh margin 60s (tokenCache margin).
  - `CredentialDigest(ctx)` → resolve raw credential, return digest (missing/unsupported → return `"", err`? Engine uses empty; define return digest, nil for valid; error for store failure).
  - `RefreshToken(ctx)` → resolve raw credential; compute key; `cache.invalidate(key)`; return nil (errors propagate store errors).
- `Messages`:
  - Resolve auth entry; on failure response return it.
  - Model routing: cached models list key `"models:"+digest+":"+entry.apiBase` TTL 5m: GET `<apiBase>/models` with protected headers (integrationID, editor, user-agent, `X-GitHub-Api-Version`, `X-Request-Id`) + `Authorization: Bearer <entry.bearer>`; parse `{"data":[{"id":"...","display_name":"...","supported_endpoints":["/v1/messages",...]}]}` (bounded 4 MiB); find model `req.Model`; if missing or `/v1/messages` not in `supported_endpoints` → return `FailureModelUnsupported` (status 400) response (no messages dial).
  - POST `<apiBase>/v1/messages` with `Content-Type: application/json` (default if client omitted), allowlisted incoming Anthropic headers (`Accept`, `Anthropic-Version`, `Anthropic-Beta`, `X-Client-Request-Id`, `Traceparent`, `Tracestate`, `B3`, `X-B3-*` sanitized), protected headers with `initiatorFromBody(req.Body)` and `hasVisionContent(req.Body)`, fresh random request ID (`req_`+hex or UUID), `Authorization: Bearer <entry.bearer>`; use `StreamClient`.
  - Non-2xx ≤1 MiB, close, filter headers (`Content-Type`, `Request-Id`, `X-Request-Id`, `Retry-After`, `X-RateLimit-Reset`, `X-Ratelimit-Reset`, `Cache-Control`), classify:
    - 400 containing `model_not_supported` → ModelUnsupported;
    - 403 or 429 with body (lowercased) containing any restricted phrase (`resource not accessible by integration`, `terms of service`, `scraping`, `policy`, `abuse`, `suspended`) → Restricted; RetryAfter from `Retry-After` (seconds/HTTP-date) else `X-RateLimit-Reset`/`X-Ratelimit-Reset` unix seconds (`time.Unix(reset,0).Sub(now)` clamped [0,24h]) else 0;
    - 429 otherwise → RateLimit with Retry-After (seconds/HTTP-date, clamp ≤24h);
    - 401 → AuthExpired if OAuth mode else AuthInvalid; 403 otherwise → AuthInvalid;
    - 408/5xx/529 → Transient; other 4xx → CallerFault.
- `ListModels(ctx)`: auth entry; GET `<apiBase>/models` protected headers + bearer (4 MiB cap); return `[]ModelInfo` for entries whose `supported_endpoints` includes `/v1/messages` (display name fallback id). No `CountTokens` method (not a `CountTokensHandler`).
- Tests:
  - `TestRejectsClassicAndAppTokensNoDial` (`ghp_`, `ghs_` → 401 AuthInvalid, zero upstream hits).
  - `TestEndpointValidation` table (valid `https://api.githubcopilot.com`, `https://api.individual.githubcopilot.com`, GHE `https://copilot-api.acme.ghe.com`; rejects userinfo, IP literal, `http://`, port 8443, `evilgithubcopilot.com`, wrong GHE tenant, query, fragment).
  - `TestProtectedHeadersAndInitiatorVision`: fake server asserts exact headers; incoming spoofed `Editor-Version`/`Copilot-Integration-Id`/`X-GitHub-Api-Version` cannot override; `X-Initiator` user vs agent from last role; `Copilot-Vision-Request` only with image content; `X-Request-Id` present.
  - `TestModelRoutingUsesSupportedEndpoints`: `/models` returns model A with `/v1/messages`, model B with `/chat/completions`; request for A succeeds; B → `FailureModelUnsupported` without `/v1/messages` hit; unknown model → ModelUnsupported.
  - `TestErrorClassification` table: 400 model_not_supported → ModelUnsupported; 403 `Resource not accessible by integration` → Restricted + Retry-After/X-Ratelimit-Reset parsing; 429 ToS text → Restricted; 429 plain → RateLimit; 401 OAuth → AuthExpired; 401 PAT → AuthInvalid; 403 plain → AuthInvalid; 500 → Transient; 422 → CallerFault.
  - `TestTokenCacheSingleFlightNegativeBackoffAndCancel`: concurrent cold misses call mint once; failure cached 30s (no remint until Now advances); `WithoutCancel` keeps mint alive after caller cancel; expiry refreshes; invalidate forces remint.
  - `TestPATAndOAuthExchangeFlows`: rewrite transport routes `https://api.github.com/...` and `https://api.githubcopilot.com/...` to fake `httptest.Server`; PAT calls `/copilot_internal/user` once (cached 1h) with `copilot-sdk`; OAuth calls `/copilot_internal/v2/token` with `token <gh>` and integration ID; bearer used for `/v1/messages`; endpoint from `endpoints.api` honored; `RefreshToken` invalidates exchange cache.
  - `TestListModelsFiltersSupportedEndpoints`.
  - `TestDeviceFlowStartPoll`: fake server returns device code then `authorization_pending`, `slow_down`, success; verify form fields, interval bump, errors for `expired_token`/`access_denied`.

- [ ] **Step 1: Write failing tests** (per list above).
- [ ] **Step 2: Run tests to verify failure** (`go test ./internal/llmprovider/githubcopilot/...` → FAIL).
- [ ] **Step 3: Implement provider, endpoints, headers, token cache, oauth; add layer rule.**
- [ ] **Step 4: Run gates** (`go test -v -race ./internal/llmprovider/githubcopilot/...`, architecture/external-import tests, `make lint`, `make crap`, `gofmt`, `make tidy`). Expected PASS.
- [ ] **Step 5: Commit** `feat(githubcopilot): add copilot claude provider adapter`.

---

### Task 8: `llmcli` Wiring for Slice 3 Providers, Auth, Cooldowns & Tuning

**Files:**
- Modify: `internal/llmcli/serve.go`, `internal/llmcli/serve_test.go`, `architecture_test.go`

**Interfaces:**
- `llmcli` layer rule: extend `MayOnlyImport` with `internal/llmprovider/opencodego`, `internal/llmprovider/githubcopilot`.
- `buildProvider(id, pc, store, version)`:
  - `anthropiccompat` as before.
  - `opencodego`: `opencodego.New(Config{ID, Zone, BaseURL: pc.BaseURL, SecretKey: pc.Credential.Secret, CredentialCommand: pc.Credential.Command, SecretStore: store, StreamClient: newStreamingHTTPClient(), UnaryClient: newUnaryHTTPClient(), MetadataClient: newMetadataHTTPClient() (5s timeout, reject redirects, httpkit.NewPublicTransport()), Now: time.Now, Version: version, FetchMetadata: pc.FetchMetadata})`.
  - `githubcopilot`: parse host from `pc.BaseURL` (`github.com` or `<label>.ghe.com`); `githubcopilot.New(Config{ID, Zone, SecretKey: pc.Credential.Secret, SecretStore: store, OAuthClientID: oauthClientID(pc), GitHubHost: host, StreamClient: newCopilotStreamingHTTPClient() (httpkit.NewPublicTransport, Timeout 0, reject redirects), UnaryClient: newCopilotUnaryHTTPClient() (httpkit.NewPublicTransport, Timeout 15s, reject redirects), Now: time.Now})`.
- `resolveServeAuth(cfg)` returns `(loopback bool, gatewayToken string, err error)`: loopback → try `osutil.LoadGatewayToken(cfg.Server.GatewayTokenFile)`; on error ignore and return `""`; non-loopback → require (error as before).
- `newEngine`: pass `ZoneTokens: store`, `Cooldowns: store`, `GatewayToken: gatewayToken`, `Loopback: loopback`, `TTFTTimeout: 60*time.Second`, `IdleTimeout: 120*time.Second`, `PreambleMaxEvents: 64`, `PreambleMaxBytes: 256<<10`, `MaxTransientRetries: 1`.
- `wrapServeHandler`: loopback → `httpkit.LoopbackGuard(handler)`; non-loopback → `handler` (engine enforces gateway/zone token auth).
- `newMetadataHTTPClient()`: `&http.Client{Timeout: 5*time.Second, CheckRedirect: rejectRedirects, Transport: httpkit.NewPublicTransport()}`; Copilot clients use `httpkit.NewPublicTransport()`.

- [ ] **Step 1: Write failing tests** in `serve_test.go`:
  - `TestServeRuntimeSupportsOpenCodeGo`: llm.yaml with `opencodego` provider base_url = httptest upstream URL (loopback http), credential secret; store secret; runtime `/z/work/v1/messages` hits fake upstream with Bearer + `x-opencode-session` + `User-Agent: veronica-llm/<version>`; response passes through.
  - `TestServeRuntimeSupportsGitHubCopilotProviderConfig`: llm.yaml with `githubcopilot` provider (`base_url: https://github.com`, credential secret) builds runtime without network; `/z/work/v1/messages` without secret returns 401 Anthropic error (provider missing secret, no dial).
  - `TestServeRuntimeZoneTokenAuth`: create zone tokens via `store.CreateZoneToken` (hash sha256 of raw token) for `work`/`personal`; loopback runtime: `/z/work/v1/messages` with work token 200, with personal token 403, bare `/v1/messages` with work token routes to work (set `default_zone: personal` to prove token wins), unknown token 401; no token + path zone works (loopback); non-loopback runtime (addr `0.0.0.0:0`, `VERONICA_GATEWAY_TOKEN` set): no token 401, gateway token 200, work zone token 200, mismatch 403.
  - `TestServeRuntimeFallbackAndCooldownE2E`: alias `smart` target `primary/model` fallback `backup/model`; primary fake upstream 503, backup 200; assert response 200 from backup; reopen store `ListCooldowns` has transient? (no cooldown for transient; use 429 primary with Retry-After → cooldown rate_limit row; second request skips primary); logs have attempts with FallbackFrom.
  - `TestMetadataClientSettings`: 5s timeout, redirect rejects, transport has SSRF DialContext (non-nil).
  - Update existing tests affected by auth-in-engine (non-loopback bearer tests now use gateway token in engine config; loopback no-token unchanged).

- [ ] **Step 2: Run tests to verify failure** (`go test ./internal/llmcli/...` → FAIL).
- [ ] **Step 3: Implement wiring + update layer rule.**
- [ ] **Step 4: Run tests and gates** (`go test -v -race ./internal/llmcli/... ./cmd/veronica-llm/...`, `make test`, `make crap`, `make lint`, `gofmt -l .`, `make tidy`). Expected PASS.
- [ ] **Step 5: Commit** `feat(llmcli): wire slice 3 providers, auth and cooldowns`.

---

### Task 9: Architecture Rules & Final Slice 3 Verification

**Files:**
- Verify/modify: `architecture_test.go`

**Interfaces:**
- Confirms layer rules for `opencodego` and `githubcopilot` (added in Tasks 6/7), `httpkit`/`llmdomain` unchanged, `llmcli` extended, `TestExternalImports` passes.

- [ ] **Step 1: Verify all layer rules present** (add only if missing; commit `test: add architecture layers for slice 3 packages` if changed).
- [ ] **Step 2: Run full gates**
  - `go test -run 'TestArchitecture|TestExternalImports' .`
  - `make test`
  - `make crap`
  - `make lint`
  - `make tidy`
  - `gofmt -l .`
  Expected: all pass; if nothing changed, report verified no-op without empty commit.

---

## Notes for Later Slices

- Slice 4: `/control/v1/*` HTTP/SSE API, `internal/llmclient`, `internal/llmtui`, `login copilot` (uses `githubcopilot.DeviceFlow`), `token create|list|revoke`, `cooldown list|clear`, `doctor` CLI.
- Slice 5: unified `cmd/veronica` outer mux, `internal/llmmeta` (`veronica_llm_*`), `SIGUSR2` SSE drain + overlapping-SQLite e2e, `veronica-llm serve`/unified switch to `internal/supervisor`.
- v2: canonical Responses-like IR with opaque replay sidecar (Copilot `reasoning_opaque`, thinking signatures), OpenAI Chat/Responses translation, Bedrock, OpenRouter, Windows.
- Deferred hardening from Slice 2 to fold in when touched: rate-limited log-write error logging, model-cache TTL/negative cache, `Cache-Control`/`X-Accel-Buffering` on all response paths, `DialContext`/`TLSHandshakeTimeout` (covered for public transport in Task 1), keystore error taxonomy for `/readyz`.
