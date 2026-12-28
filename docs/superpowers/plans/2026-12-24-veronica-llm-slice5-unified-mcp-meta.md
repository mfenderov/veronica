# Veronica LLM Slice 5 (Unified Binary & MCP Meta-Tools) Implementation Plan

**Goal:** Compose the MCP gateway and LLM gateway behind one `veronica` binary and one `http.ServeMux` (MCP-only when `llm.yaml` is absent, degraded-LLM isolation when LLM startup fails), add the `veronica_llm_*` MCP meta-tools over `ReadService`/`ControlService` plus safe provider-metadata updates, and make `SIGUSR2` worker handoff drain active LLM SSE streams safely with WAL-consistent migration backups and no checkpoint collisions.

**Architecture:** Plan 5 of 6 for the `veronica-llm` spec (Slice 5). `mcpapp` keeps its MCP-only command tree and gains optional `LLMHooks`/`LLMRuntime` injection; `cmd/veronica` implements the hook using an exported `llmcli` runtime builder, `internal/llmmeta`, and a degraded fail-closed handler. `llmdomain`/`llmstore` add provider metadata persisted in additive migration v2 with WAL-consistent `VACUUM INTO` backups; `llmengine` tracks active SSE streams and exposes `Drain(ctx)`; `llmcli` exports the unified runtime, worker presence lock, checkpoint-on-final-close, and `veronica llm` command group. The LLM runtime builds before the worker signals ready and on `SIGTERM` drains streams, emits clean restart frames, flushes logs, and closes the store; the supervisor handoff waits for the new worker before stopping the old one.

**Tech Stack:** Go `1.27.5`, stdlib `net/http`/`encoding/json`/`sync`/`syscall` (`flock`), existing Cobra, `mark3labs/mcp-go` (only `transport`, `client`, `llmmeta`, `mcpapp`, `e2e`), `modernc.org/sqlite` (only `internal/llmstore`), existing `internal/llm*` packages, Bubble Tea unchanged.

**Spec:** `docs/superpowers/specs/2026-12-24-veronica-llm-design.md`

## Global Constraints

- Go `1.27.5` in `go.mod`; zero Python; zero CGO; zero vendor LLM SDKs; do not add new direct dependencies.
- `make test` (`go test -v -race -shuffle=on ./...`), `make crap` (`CRAP <= 10` on every non-test function), `make lint`, `make tidy` pass after every task.
- Tests follow `.golangci.yml`: `t.Context()`, `t.TempDir()`, `t.Setenv()`, `t.Chdir()`, no `time.Sleep`, no `fmt.Print*`; fake clocks/injected URLs/`httptest.Server`/channels.
- Only `internal/llmstore` imports `modernc.org/sqlite`; only `internal/envclean` and `internal/llmstore` import `modernc.org/libc`; only `internal/transport`, `internal/client`, `internal/llmmeta`, `internal/mcpapp` import `mark3labs/mcp-go` (plus `e2e`).
- New production code in `internal/llm*`, `internal/httpkit` must not call `context.Background()`/`context.TODO()`; use request contexts / `context.WithoutCancel` where needed.
- Secrets never appear in logs/errors/outputs; raw tokens, OAuth tokens, and provider credentials never enter metadata, MCP results, or degraded/readiness responses; control token/OAuth flows unchanged.
- Hard trust zones: no cross-zone routing, alias, or fallback; unified outer mux must not wrap LLM routes in the MCP gateway-token bearer middleware (zone virtual tokens must keep working).
- MCP-only behavior with no `llm.yaml` is byte-for-byte unchanged: zero LLM routes, zero SQLite open, zero KeyStore touch, zero `control.token` file.
- SQLite schema stays expand-and-contract compatible; migration v2 is additive only (`provider_metadata` table); no column drops/renames; WAL-consistent backup before applying pending migrations.
- `veronica-mcp` / `config.yaml` / `auth.json` / `veronica.pid` behavior stays intact; `cmd/veronica` is the unified binary; `cmd/veronica-llm` stays LLM-only.
- Commit messages use Conventional Commits and include the body line `[AI_Code]`.

## Review Focus

1. **MCP-only isolation:** missing `llm.yaml` in unified mode creates no `llm.db`, no `control.token`, no worker lock, and does not touch the KeyStore; DCP `/sse`, `/message`, `/mcp`, `veronica_llm_*` behavior stays MCP-only; `veronica upgrade` still hands off with zero failed MCP requests. Tested in Tasks 6, 7, 8.
2. **Degraded LLM isolation:** corrupt `llm.yaml`, locked/unusable KeyStore, or corrupt `llm.db` keeps MCP serving `/mcp`/`/sse`; `/healthz` stays 200; `/readyz` returns 503 with `llm:"degraded"`; `/v1/*`, `/z/*`, `/control/v1/*` fail closed 503; cause is logged to stderr; worker still signals ready and does not crash-loop; no `veronica_llm_*` tools are registered. Tested in Tasks 6, 7, 8.
3. **MCP meta-tool safe boundary:** `internal/llmmeta` imports only `internal/llmdomain` + mcp-go and uses only `ReadService`/`ControlService`; `veronica_llm_update_provider_metadata` rejects `command`, `secret`, `credential`, `base_url`, `zone`, `fallbacks`, and any unknown field; results/errors contain zero secret bytes; all ten tools are callable through the unified upstream MCP server. Tested in Tasks 3, 4, 7, 8.
4. **SSE drain + SIGUSR2 overlap:** an active LLM SSE stream during `veronica upgrade` either completes within drain grace or receives a clean `overloaded_error: server restarting` SSE frame within grace and is never `SIGKILL`ed mid-grace; new LLM requests during drain get 503; migration v2 creates `.pre-v2.bak` mode `0600` with WAL-consistent pre-migration data; `wal_checkpoint(TRUNCATE)` runs only when no other worker holds the shared DB worker lock; MCP and LLM both work after handoff. Tested in Tasks 2, 5, 6, 8.
5. **Unified auth/routing order:** `/v1/`, `/z/`, `/control/v1/`, `/healthz`, `/readyz` reach the LLM handler before the MCP catch-all; on non-loopback, MCP gateway bearer auth wraps only MCP paths while LLM zone tokens still authenticate inference; loopback Host/Origin guard applies to LLM paths including degraded ones; MCP routes are unchanged. Tested in Tasks 7, 8.

---

### Task 1: `llmdomain` Provider Metadata DTOs & Store Interface

**Files:**
- Modify: `internal/llmdomain/service.go`, `internal/llmdomain/repository.go`, `internal/llmdomain/service_test.go`

**Interfaces:**
- Consumes: existing `ProviderSummary`, `Zone`, `time`, DTO test helpers.
- Produces:
  - `ProviderSummary` gains `DisplayName string `json:"display_name,omitempty"``.
  - New DTOs in `service.go`:
    ```go
    type ProviderMetadata struct {
        Provider    string    `json:"provider"`
        DisplayName string    `json:"display_name,omitempty"`
        Notes       string    `json:"notes,omitempty"`
        UpdatedAt   time.Time `json:"updated_at"`
    }
    type ProviderMetadataUpdate struct {
        DisplayName *string `json:"display_name,omitempty"`
        Notes       *string `json:"notes,omitempty"`
    }
    ```
  - New interface in `repository.go`:
    ```go
    type ProviderMetadataStore interface {
        GetProviderMetadata(ctx context.Context, provider string) (ProviderMetadata, bool, error)
        SetProviderMetadata(ctx context.Context, meta ProviderMetadata) error
        ListProviderMetadata(ctx context.Context) ([]ProviderMetadata, error)
    }
    ```
- [ ] **Step 1: Write failing tests** in `internal/llmdomain/service_test.go`:
  - Extend `TestServiceDTOJSONRoundTrip` fixtures/expected keys for `ProviderSummary.DisplayName` (omitted when empty), `ProviderMetadata`, and `ProviderMetadataUpdate` (omitted nil pointer fields, populated values round-trip).
  - `TestFakeProviderMetadataStoreSatisfiesInterface` compile assertion.
- [ ] **Step 2: Run** `go test ./internal/llmdomain/...` → FAIL.
- [ ] **Step 3: Implement** DTOs/interface and update JSON tag tests.
- [ ] **Step 4: Run** `go test -v -race ./internal/llmdomain/...`, architecture tests, `make test`, `make lint`, `make crap`, `gofmt -l .`, `make tidy`. Expected PASS.
- [ ] **Step 5: Commit** `feat(llmdomain): add provider metadata types and store interface` with `[AI_Code]` body.

---

### Task 2: `llmstore` Migration v2, WAL-Safe Backups, Provider Metadata & Checkpoint

**Files:**
- Create: `internal/llmstore/migrations_v2.go` (default build), `internal/llmstore/migrations_v2_disabled.go` (`//go:build no_llm_v2`), `internal/llmstore/provider_metadata.go`, `internal/llmstore/checkpoint.go`, `internal/llmstore/provider_metadata_test.go`, `internal/llmstore/checkpoint_test.go`
- Modify: `internal/llmstore/migrations.go`, `internal/llmstore/sqlite.go`, `internal/llmstore/sqlite_test.go`

**Interfaces:**
- Consumes: Task 1 `llmdomain.ProviderMetadata`, `llmdomain.ProviderMetadataStore`; existing `Store`, `migration`, `Open`.
- Produces:
  - Migration v2 SQL (additive only):
    ```sql
    CREATE TABLE IF NOT EXISTS provider_metadata (
        provider TEXT PRIMARY KEY,
        display_name TEXT NOT NULL DEFAULT '',
        notes TEXT NOT NULL DEFAULT '',
        updated_at TEXT NOT NULL
    );
    ```
  - `allMigrations()` returns v1 plus `v2Migrations()`. Default file (`//go:build !no_llm_v2`) returns `[]migration{{Version: 2, SQL: migrationV2}}`; `no_llm_v2` file returns nil (used only to build a schema-v1 e2e binary with `-tags no_llm_v2`; document this in a comment).
  - Migration backup `writeBackup(ctx, db, dst)` produces a consistent snapshot including WAL contents via `VACUUM INTO` into a temp file (same dir, `0600`, fsync/close, atomic rename, temp cleanup); remove bare `copyFile` of main DB file. `applyPending` receives `ctx` and `db` and calls the new backup. `applyMigration` remains `BEGIN IMMEDIATE`; inside the transaction it skips if `SELECT COUNT(*) FROM schema_migrations WHERE version = ?` is non-zero (idempotent concurrent/overlapping apply), otherwise executes migration SQL + inserts version row.
  - `Store` implements `llmdomain.ProviderMetadataStore` (compile assertion in `sqlite.go`):
    - `SetProviderMetadata(ctx, meta)`: upsert `(provider, display_name, notes, updated_at)` using `formatTime(meta.UpdatedAt)`.
    - `GetProviderMetadata(ctx, provider) (llmdomain.ProviderMetadata, bool, error)`: `sql.ErrNoRows` → zero, `false`, `nil`; parse `updated_at` via `parseTime`.
    - `ListProviderMetadata(ctx) ([]llmdomain.ProviderMetadata, error)`: ordered by provider.
  - `var ErrCheckpointBusy = errors.New("llmstore: checkpoint busy")`; `func (s *Store) CheckpointTruncate(ctx context.Context) error`: `PRAGMA wal_checkpoint(TRUNCATE)` scanning `busy, log, checkpointed`; if `busy != 0` return `ErrCheckpointBusy`; wrap exec/scan errors.
1. **Tests:**
  - Update `TestOpenBacksUpBeforePendingMigration` for v2: delete all `schema_migrations` rows (or target v2) so migration applies; assert backup path(s) exist mode `0600`, non-empty, valid SQLite snapshot; keep fresh-DB no-backup assertion.
  - `TestMigrationBackupIsWALConsistent`: open store (v1+v2), write secret data in WAL, delete v2 schema row, open second store on same path → `.pre-v2.bak` created; open backup read-only via `database/sql` (`sqlite` driver) and assert pre-migration data row exists and `MAX(version) == 1`; assert backup mode `0600`.
  - `TestApplyMigrationSkipsAlreadyAppliedVersion`: insert/apply version twice or pre-insert version row inside race simulation; second apply does not error.
  - Update `TestWriteBackupErrors` for new signature (missing destination dir / unwritable target errors, no temp leftovers).
  - `provider_metadata_test.go`: `TestProviderMetadataStoreRoundTrip` (upsert, get, update notes/display, list sorted, missing returns found=false), `TestProviderMetadataCorruptTimestampFailsClosed`, closed-store error.
  - `checkpoint_test.go`: `TestCheckpointTruncateClearsWAL` (open store, insert request log/secret to grow WAL, call `CheckpointTruncate`, assert `-wal` file size is 0 or `CheckpointTruncate` returns nil and re-checkpoint returns nil), closed store error.
  - Note: existing `TestOpenBacksUpBeforePendingMigration` deleting only version 1 will no longer trigger migrations because v2 is max; update explicitly.
- [ ] **Step 1: Write failing tests** (above).
- [ ] **Step 2: Run** `go test ./internal/llmstore/...` → FAIL.
- [ ] **Step 3: Implement** v2 migration, build-tag files, WAL backup, idempotent apply, provider metadata store, checkpoint.
- [ ] **Step 4: Run** `go test -v -race ./internal/llmstore/...`, architecture tests, `make test`, `make lint`, `make crap`, `gofmt -l .`, `make tidy`. Expected PASS; also verify `go build -tags no_llm_v2 ./...` compiles.
- [ ] **Step 5: Commit** `feat(llmstore): add migration v2, wal-safe backups and provider metadata` with `[AI_Code]` body.

---

### Task 3: Provider Metadata Update Across Engine, Control API, Client & CLI Wiring

**Files:**
- Modify: `internal/llmdomain/service.go` (add `UpdateProviderMetadata` to `ControlService`), `internal/llmengine/engine.go`, `internal/llmengine/service.go`, `internal/llmengine/service_test.go`, `internal/llmcontrol/control.go`, `internal/llmcontrol/control_test.go`, `internal/llmclient/client.go`, `internal/llmclient/client_test.go`, `internal/llmtui/model_test.go` (fake), `internal/llmcli/serve.go` (pass `ProviderMetadata: store` to engine Config), any other fake implementing `ControlService` found by compile errors.

**Interfaces:**
- Consumes: Task 1 `ProviderMetadata`, `ProviderMetadataUpdate`, `ProviderMetadataStore`, `ProviderSummary.DisplayName`; Task 2 store implementation.
- Produces:
  - `llmdomain.ControlService` adds:
    ```go
    UpdateProviderMetadata(ctx context.Context, providerID string, update ProviderMetadataUpdate) (ProviderMetadata, error)
    ```
  - `llmengine.Config` adds `ProviderMetadata llmdomain.ProviderMetadataStore` (optional; nil allowed).
  - `Engine.UpdateProviderMetadata(ctx, providerID, update)`:
    - provider absent → wrap `llmdomain.ErrProviderNotFound`; both update pointers nil → wrap `llmdomain.ErrInvalidControlRequest` `"no metadata fields provided"`; nil metadata store → error `"llmengine: provider metadata store is not configured"`.
    - Load current metadata via `GetProviderMetadata` (missing → empty); apply non-nil `DisplayName` / `Notes`; validate: display name rune count ≤128, no runes `<0x20` or `0x7f`; notes rune count ≤1024, reject NUL/CR/control runes `<0x20` except `\n`/`\t` and `0x7f`; validation errors wrap `ErrInvalidControlRequest` with fixed message (no field value echo).
    - `SetProviderMetadata` with `Provider: providerID`, `UpdatedAt: e.now()`; return the stored `ProviderMetadata`.
  - `Engine.ListProviders` and `ToggleProvider` populate `DisplayName` from metadata store (nil store/missing/error → empty string; store error logs `slog.Warn` and continues).
  - `llmcontrol`: new route `POST /control/v1/providers/{id}/metadata`, strict-decodes `ProviderMetadataUpdate` (64 KiB cap, DisallowUnknownFields, non-empty body), calls `Control.UpdateProviderMetadata`, returns `ProviderMetadata` JSON; existing error mapping (404/400/500).
  - `llmclient`: `UpdateProviderMetadata(ctx, providerID string, update llmdomain.ProviderMetadataUpdate) (llmdomain.ProviderMetadata, error)` → POST `/control/v1/providers/<url.PathEscape(id)>/metadata` body update; decode `ProviderMetadata`.
  - `llmcli.newEngine` passes `ProviderMetadata: store`.
- [ ] **Step 1: Write failing tests:**
  - `llmengine/service_test.go`: `TestUpdateProviderMetadataPersistsAndUpdatesSummary` (updates display name/notes; `ListProviders`/`ToggleProvider` reflect `DisplayName`); `TestUpdateProviderMetadataValidation` (unknown provider → `ErrProviderNotFound`; no fields → `ErrInvalidControlRequest`; display >128 runes; control chars/NUL/CR; notes >1024; nil store error; store Get/Set errors propagated; missing existing metadata initializes empty and updates one field preserving other); `TestListProvidersIgnoresMetadataStoreErrorWithWarning`.
  - `llmcontrol/control_test.go`: `TestUpdateProviderMetadataEndpoint` (valid body, strict unknown field 400, empty/invalid JSON 400, provider error 404, internal error 500 with fixed message, response JSON shape); update fake ControlService; update auth-required route table to include the new route.
  - `llmclient/client_test.go`: `TestControlServiceCalls` asserts POST `/control/v1/providers/.../metadata` body + decoded response; update any fake interfaces.
  - Update `llmtui` test fake `ControlService` with method returning zero/error.
- [ ] **Step 2: Run** `go test ./internal/llmengine/... ./internal/llmcontrol/... ./internal/llmclient/... ./internal/llmtui/...` → FAIL/compile errors.
- [ ] **Step 3: Implement** interface method + engine logic + endpoint + client + fakes + llmcli wiring.
- [ ] **Step 4: Run** `go test -v -race ./internal/llmengine/... ./internal/llmcontrol/... ./internal/llmclient/... ./internal/llmtui/... ./internal/llmcli/...`, architecture tests, `make test`, `make lint`, `make crap`, `gofmt -l .`, `make tidy`. Expected PASS.
- [ ] **Step 5: Commit** `feat(llm): add provider metadata update service` with `[AI_Code]` body.

---

### Task 4: `internal/llmmeta` MCP Meta-Tools & `transport.MCPServer()` Accessor

**Files:**
- Create: `internal/llmmeta/meta.go`, `internal/llmmeta/meta_test.go`
- Modify: `internal/transport/upstream.go` (add `MCPServer() *server.MCPServer`), `architecture_test.go` (`goarch.Layer("llmmeta", "internal/llmmeta").MayOnlyImport("internal/llmdomain")`), optional transport test for accessor.

**Interfaces:**
- Consumes: Task 1/3 `llmdomain.ReadService`, `ControlService` (with `UpdateProviderMetadata`), DTOs; Task 3 `ProviderMetadataUpdate`.
- Produces:
  - `transport.UpstreamServer.MCPServer() *server.MCPServer` returning its underlying `mcpServer` (used by unified wiring; no change to custom-tool behavior).
  - `llmmeta.Register(s *server.MCPServer, read llmdomain.ReadService, control llmdomain.ControlService)` registering exactly these ten tools via `mcp.NewTool`/`s.AddTool`:
    1. `veronica_llm_status` — no args → `ReadService.Status` JSON.
    2. `veronica_llm_list_providers` — no args → `ListProviders` JSON.
    3. `veronica_llm_list_models` — no args → `ListModels` JSON.
    4. `veronica_llm_list_zones` — no args → `ListZones` JSON.
    5. `veronica_llm_recent_requests` — optional integer `limit` (default 0 passed through; service clamps) → `RecentRequests` JSON.
    6. `veronica_llm_doctor` — no args → `Doctor` JSON.
    7. `veronica_llm_toggle_provider` — required `provider` string, required `enabled` boolean → `ToggleProvider` JSON.
    8. `veronica_llm_toggle_model` — required `provider` string, required `model` string, required `enabled` boolean → `ToggleModel` JSON.
    9. `veronica_llm_clear_cooldown` — required `zone` string, required `provider` string, optional `model` string, optional `token_digest` string → `ClearCooldown` → JSON `ClearCooldownResponse`.
    10. `veronica_llm_update_provider_metadata` — required `provider` string, optional `display_name` string, optional `notes` string; strict raw-args validation rejects any other key (including `command`, `secret`, `credential`, `base_url`, `zone`, `fallbacks`, `oauth`, `api_key`, `token`), rejects missing provider or no metadata fields, builds `ProviderMetadataUpdate` pointers only for present keys, calls `Control.UpdateProviderMetadata`, returns `ProviderMetadata` JSON.
  - Argument decoding: marshal `req.Params.Arguments` then strict decode (`DisallowUnknownFields`) into typed structs; missing/empty required fields return tool error result (`mcp.NewToolResultError(...), nil`) with fixed messages and no echoed secret values; service errors map to `mcp.NewToolResultError(err.Error()), nil` (service errors are fixed/credential-free; never include raw args). Result text: indented JSON via `json.MarshalIndent` text content.
  - Hard boundary: imports only `internal/llmdomain`, stdlib, `github.com/mark3labs/mcp-go/mcp`, `github.com/mark3labs/mcp-go/server`; never references `AuthFlowService`, `SecretStore`, `llmstore`, `llmcontrol`, `llmclient`.
- [ ] **Step 1: Write failing tests** (in-package `llmmeta`, using `server.NewMCPServer` + `server.NewSSEServer` or streamable HTTP over `httptest.Server` + mcp-go client; no `time.Sleep`, use t.Context):
  - `TestRegisterExposesAllTenTools`: connect MCP client, list tools, assert exact name set.
  - `TestReadToolsReturnServiceJSON`: fake ReadService fixtures; call each read tool; decode text JSON and assert fields; recent requests passes limit.
  - `TestToggleAndClearToolsCallService`: fakes record args; call toggle provider/model/clear cooldown with optional fields; assert recorded values and JSON results; missing required args → `IsError` true, service not called.
  - `TestUpdateProviderMetadataStrictSafeAndSecretFree`: valid display_name/notes calls control with pointer fields; response has no secret; table of disallowed keys (`command`, `secret`, `credential`, `base_url`, `zone`, `fallbacks`, `unknown`) → `IsError` true, service not called, secret marker value never appears in result text; both fields omitted → `IsError` true; service error → `IsError` true.
  - `TestTransportMCPServerAccessorReturnsRegisteredServer`: in `internal/transport/upstream_test.go` (or llmmeta test can't import transport) assert `NewUpstreamServer(reg).MCPServer() != nil`.
- [ ] **Step 2: Run** `go test ./internal/llmmeta/...` → FAIL.
- [ ] **Step 3: Implement** `meta.go`, transports accessor, architecture layer rule.
- [ ] **Step 4: Run** `go test -v -race ./internal/llmmeta/... ./internal/transport/...`, architecture/external-import tests, `make test`, `make lint`, `make crap`, `gofmt -l .`, `make tidy`. Expected PASS.
- [ ] **Step 5: Commit** `feat(llmmeta): add veronica_llm MCP meta-tools` with `[AI_Code]` body.

---

### Task 5: `llmengine` Active Stream Drain & Restart Frames

**Files:**
- Create: `internal/llmengine/drain.go`, `internal/llmengine/drain_test.go`
- Modify: `internal/llmengine/engine.go`, `internal/llmengine/stream.go`, `internal/llmengine/errors.go`

**Interfaces:**
- Consumes: existing `Engine`, `streamSession`, `attemptResult`, `handleMessages`, `handleCountTokens`, `sseErrorFrame`, `writeAnthropicError`.
- Produces:
  - `Config` adds `DrainGrace time.Duration`; default `30 * time.Second` (negative/zero → default; `newEngine` later passes 0 to use default or configured value).
  - `errorTypeOverloaded = "overloaded_error"` in `errors.go`; `sseRestartFrame = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"server restarting\"}}\n\n"` in `stream.go`.
  - `Engine.Drain(ctx context.Context) error`: sets draining; if zero active committed streams returns nil immediately; otherwise waits up to `DrainGrace` (timer via `context.WithTimeout(context.WithoutCancel(ctx), drainGrace)` so a canceled shutdown ctx still gets grace); if all active streams finish before grace returns nil; on grace expiry marks all active streams aborted, invokes their abort callbacks (cancel attempt context/close upstream), waits for them to finish (bounded safety wait e.g. 5s via `context.WithoutCancel(ctx)` timer), returns nil. Idempotent; second call returns nil when no active streams.
  - While draining, `handleMessages` and `handleCountTokens` reject new requests before dialing with HTTP `503` JSON Anthropic error `{"type":"error","error":{"type":"overloaded_error","message":"server restarting"}}` and `Cache-Control: no-store`, `X-Accel-Buffering: no`.
  - Active stream registry (`drain.go`, same mutex pattern as event hub): registers a stream when `streamSession.commit()` commits response headers/bytes; stores `aborted atomic.Bool` + abort callback (`res.cancel` / close body) and unregisters when `streamResponse` returns (defer; after log write). `Drain` tracks idle channel.
  - `streamSession.handleReadEnd`: if committed and stream was drain-aborted (`aborted` flag), writes `sseRestartFrame` (only if no terminal marker seen; commit path with terminal already finishes success) and logs `FailureStreamTruncated` status 200 via `finishPostCommit` (existing usage/ttft preserved); generic truncation/idle/client-cancel behavior unchanged when not drain-aborted.
- [ ] **Step 1: Write failing tests** in `drain_test.go`:
  - `TestDrainRejectsNewRequestsWith503Overloaded`: call `Drain(t.Context())` on idle engine; POST `/v1/messages` and `/z/work/v1/messages/count_tokens` with valid loopback request → 503, JSON error type `overloaded_error`, message `server restarting`, provider not dialed.
  - `TestDrainFastExitWhenNoActiveStreams`: zero active streams → `Drain` returns immediately nil.
  - `TestDrainWaitsForActiveStreamToCompleteWithinGrace`: fake provider returns SSE that commits a content delta then blocks on a channel; start `Drain` with `DrainGrace: 2*time.Second`; verify Drain does not return until channel released; release stream to send `message_stop`; assert client got terminal frame, no restart error frame, log row `failure_class == ""`, Drain returns nil.
  - `TestDrainAbortsActiveStreamAtGraceWithRestartFrame`: `DrainGrace: 20*time.Millisecond`; upstream SSE commits content delta then blocks until request context canceled; call `Drain`; assert returns; client body contains committed content plus exactly `sseRestartFrame`; fallback provider never called; request log row status 200 `failure_class == stream_truncated`; upstream reader observed cancellation.
  - `TestDrainMultipleStreamsWaitsAndAbortsRemaining`: one stream finishes, one blocks → completing stream succeeds, blocked stream gets restart frame, Drain returns after both.
  - Existing stream tests continue passing (no change to non-drain behavior).
- [ ] **Step 2: Run** `go test ./internal/llmengine/...` → FAIL.
- [ ] **Step 3: Implement** drain registry, draining rejection, abort frame, `DrainGrace` default.
- [ ] **Step 4: Run** `go test -v -race ./internal/llmengine/...`, architecture/external-import tests, `make test`, `make lint`, `make crap`, `gofmt -l .`, `make tidy`. Expected PASS.
- [ ] **Step 5: Commit** `feat(llmengine): drain active streams with restart frames` with `[AI_Code]` body.

---

### Task 6: `llmcli` Exported Unified Runtime, Degraded Handler, Worker Lock & `llm` Command Group

**Files:**
- Create: `internal/llmcli/runtime.go`, `internal/llmcli/worker_lock.go`, `internal/llmcli/degraded.go`, `internal/llmcli/runtime_test.go`, `internal/llmcli/degraded_test.go`, `internal/llmcli/worker_lock_test.go`, `internal/llmcli/command_test.go`
- Modify: `internal/llmcli/serve.go`, `internal/llmcli/control.go`, `internal/llmcli/root.go`, tests `serve_test.go` (signature updates)

**Interfaces:**
- Consumes: Task 3 `ProviderMetadata` store wiring; Task 5 `Engine.Drain`/`DrainGrace`; Task 2 `CheckpointTruncate`; existing unexported runtime construction (`resolveServeAuth`, `openStore`, `newServeRuntime`, `prepareControlToken`, `mountControl`, `wrapServeHandler`, `serveListener`).
- Produces:
  ```go
  type ServeOptions struct {
      ConfigDir  string        // state/config dir; default DefaultPaths when empty
      ConfigPath string        // optional explicit llm.yaml path
      Keystore   string
      KeyFile    string
      Version    string
      DrainGrace time.Duration // 0 -> env VERONICA_LLM_DRAIN_GRACE -> 30s
  }
  type ServeRuntime struct {
      Handler     http.Handler
      Read        llmdomain.ReadService
      Control     llmdomain.ControlService
      Addr        string
      CommitToken func() error
      Drain       func(ctx context.Context) error
      Shutdown    func()
      Close       func() error
  }
  func BuildServeRuntime(ctx context.Context, opts ServeOptions) (*ServeRuntime, error)
  func DegradedHandler(version string) http.Handler
  func NewLLMCommand(version string) *cobra.Command
  ```
  - `BuildServeRuntime`: resolves `PathsForDir(ConfigDir)` when ConfigDir set (else DefaultPaths); `ConfigPath` override; loads `llmconfig.Load` first (missing wraps `os.ErrNotExist`; **no store/keystore/lock/control-token touch on error**); resolves auth; opens store; acquires shared worker lock (`<db>.worker.lock`, mode `0600`, `flock(LOCK_SH|LOCK_NB)`); builds runtime via existing `newServeRuntime`; passes `DrainGrace` (env `VERONICA_LLM_DRAIN_GRACE` if opts zero; invalid env logs warning and uses 30s) into `newEngine` `DrainGrace` and `ProviderMetadata: store`; exposes `Read`/`Control` from engine; `Drain` calls engine `Drain`; `Shutdown` cancels control context; `Close` is idempotent: calls Shutdown, stops prune loop, attempts non-blocking exclusive upgrade of worker lock; if upgrade succeeds calls `store.CheckpointTruncate` (5s timeout derived via `context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)` from build ctx; log warn on error), else skips checkpoint; closes store; releases lock. Existing `buildServeRuntime`/`serveRuntime` become thin compatibility wrappers (or replace tests using type); update existing tests (`commitRuntimeToken` takes `*ServeRuntime`, `rt.Close` remains no-arg).
  - Standalone `runServe`/`serveListener`: on ctx cancel call `rt.Drain` (with `context.WithoutCancel(ctx)`; engine grace handles wait) before `http.Server.Shutdown`; keep `onShutdown` canceling control context; server shutdown timeout unchanged after drain. Existing tests updated for serveListener signature if needed; add `TestServeDrainsActiveLLMStreamOnShutdown` (grace small via `DrainGrace` option/engine config? test runtime direct: build runtime with `DrainGrace: 20ms`, active SSE stream, cancel serve ctx → stream gets restart frame, serve returns nil).
  - `DegradedHandler(version)`: `http.Handler` handling LLM prefixes:
    - `/healthz` GET/any → 200 `{"status":"ok"}` JSON.
    - `/readyz` → 503 JSON matching `llmengine.Readiness` with `version`, `llm:"degraded"`, `keystore:"error"`, `db:"error"`, `log_write_failures:0`, `providers_by_zone:{}`; `Cache-Control: no-store`.
    - `/control/v1/` → 503 JSON `{"error":"llm unavailable"}`.
    - `/v1/` and `/z/` → 503 JSON Anthropic error `{"type":"error","error":{"type":"api_error","message":"llm unavailable"}}` with `Cache-Control: no-store`, `X-Accel-Buffering: no`.
    - other → 404 JSON `{"error":"not found"}`.
  - `NewLLMCommand(version)`: Cobra command `Use: "llm"`, own `globalOptions` persistent flags (`--config-dir`, `--keystore`, `--key-file`), subcommands: `serve`, `secret`, `token`, `cooldown`, `doctor`, `login`, `tui` (same constructors as `NewRootCmd`; refactor shared `addLLMCommands`). `NewRootCmd` unchanged externally (root `veronica-llm` with `version` + same subcommands/flags).
  - Worker lock helpers in `worker_lock.go`: `acquireWorkerLock(path string) (*workerLock, error)`, `(*workerLock) TryExclusive() bool`, `Release() error`; tests: shared locks coexist, `TryExclusive` fails while second shared holder open and succeeds after it closes; mode `0600`.
- [ ] **Step 1: Write failing tests:**
  - `runtime_test.go`: `TestBuildServeRuntimeExposesServicesAndClosesIdempotently` (temp config+key file+seeded store; returns Handler/Read/Control/Addr; `CommitToken` works; `Drain` nil; `Close` twice no error; WAL checkpoint behavior tested with two runtimes? add `TestWorkerLockSkipsCheckpointDuringOverlap`: open runtime1 (holds shared lock), write store WAL via another handle? simpler test helper `checkpointIfExclusive` with lock1/lock2 and a store → returns false while lock2 shared, true after lock2 release); `TestBuildServeRuntimeMissingConfigDoesNotTouchState` (missing llm.yaml + bogus key file → error `errors.Is(os.ErrNotExist)`, no llm.db/control.token/lock created); `TestBuildServeRuntimeDrainGraceEnv` (valid env duration parsed, invalid ignored with default; inspect engine config? add exported? test via behavior or unexported field on runtime? `ServeRuntime` could expose `DrainGrace time.Duration`? Not in interface; test `BuildServeRuntime` with env invalid still starts; valid env set; maybe test helper parser function).
  - `degraded_test.go`: `TestDegradedHandlerStatusesAndBodies` (healthz 200; readyz 503 JSON decodes Readiness `llm:degraded`; control prefix 503 `{"error":"llm unavailable"}`; v1/z prefixes 503 Anthropic error `api_error`/`llm unavailable`; unknown 404; headers; no secrets).
  - `command_test.go`: `TestNewLLMCommandExposesCommands` (Use `llm`, persistent flags present, subcommands set); `TestNewRootCmdUnchanged` (still `veronica-llm` with version + commands).
  - `serve_test.go`: `TestServeDrainsActiveLLMStreamOnShutdown` (build runtime with small grace via `buildServeRuntime` options? use exported `BuildServeRuntime` with config; start httptest or serveListener; active SSE request; cancel ctx; read stream body contains restart frame; serve returns nil).
- [ ] **Step 2: Run** `go test ./internal/llmcli/...` → FAIL.
- [ ] **Step 3: Implement** runtime export, degraded handler, worker lock/checkpoint, drain wiring, `NewLLMCommand`.
- [ ] **Step 4: Run** `go test -v -race ./internal/llmcli/... ./cmd/veronica-llm/...`, architecture/external-import tests, `make test`, `make lint`, `make crap`, `gofmt -l .`, `make tidy`. Expected PASS.
- [ ] **Step 5: Commit** `feat(llmcli): export unified runtime, degraded handler and drain` with `[AI_Code]` body.

---

### Task 7: Unified `cmd/veronica` Outer Mux, `mcpapp` Hooks, Supervisor Wiring & `cmd/veronica-mcp`

**Files:**
- Create: `cmd/veronica/unified.go`, `cmd/veronica/unified_test.go`, `cmd/veronica-mcp/main.go`, `internal/mcpapp/unified.go`, `internal/mcpapp/unified_test.go`
- Modify: `cmd/veronica/main.go`, `internal/mcpapp/main.go`, `internal/mcpapp/supervisor.go`, `internal/mcpapp/main_test.go` (only if signatures/wrappers change), `architecture_test.go` if needed.

**Interfaces:**
- Consumes: Task 4 `llmmeta.Register`, `transport.UpstreamServer.MCPServer()`; Task 6 `llmcli.BuildServeRuntime`, `ServeOptions`, `ServeRuntime`, `DegradedHandler`, `NewLLMCommand`; existing `mcpapp` command/runtime/supervisor.
- Produces in `internal/mcpapp`:
  ```go
  type LLMOptions struct { Keystore, KeyFile string }
  type LLMRuntime interface {
      Handler() http.Handler
      RegisterTools(u *transport.UpstreamServer)
      CommitToken() error
      Drain(ctx context.Context) error
      Shutdown()
      Close() error
  }
  type LLMHooks interface {
      // StartRuntime returns (nil, nil) when llm.yaml is absent.
      StartRuntime(ctx context.Context, cfgPath string, opts LLMOptions) (LLMRuntime, error)
      DegradedHandler() http.Handler
  }
  func NewRootCmdWithHooks(version string, hooks LLMHooks) *cobra.Command
  func NewServeCmdWithHooks(version string, hooks LLMHooks) *cobra.Command
  ```
  - Keep `NewRootCmd`, `NewServeCmd`, `runServer`, `serveHTTP`, `drainGateway`, `runSupervisor` wrappers with existing signatures (`nil` hooks) so existing tests keep passing.
  - `NewServeCmdWithHooks`: same flags plus `--keystore`, `--key-file`; supervisor worker args include `--keystore <v>`/`--key-file <v>` when set; worker/stdio paths pass options into hooks; `runSupervisorWithHooks` uses `ReadyTimeout: 75*time.Second`, `DrainTimeout: 45*time.Second`, `RestartDelay: time.Second`.
  - Worker startup (`runServerWithHooks`): after MCP app/upstream/meta-tool setup, if `hooks != nil` call `hooks.StartRuntime(ctx, app.cfgPath, opts)`:
    - `err != nil`: write `[veronica] LLM startup failed: <err>` to stderr; set `llmHandler = hooks.DegradedHandler()`, `llmRuntime = nil`; on loopback wrap degraded handler with `httpkit.LoopbackGuard`; continue serving MCP.
    - `rt != nil`: set runtime; `llmHandler = rt.Handler()`; `rt.RegisterTools(upstream)`.
    - `nil, nil`: no LLM routes.
  - Outer mux helper `buildUnifiedHandler(mcpHandler, llmHandler http.Handler) http.Handler`: if `llmHandler == nil` return `mcpHandler`; else `http.NewServeMux()` with `"/v1/"`, `"/z/"`, `"/control/v1/"`, `"/healthz"`, `"/readyz"` → `llmHandler`, `"/"` → `mcpHandler`. `mcpHandler` remains `buildGatewayHandler(upstream, app.cfg.Server)` so non-loopback MCP bearer auth wraps only MCP fallback; LLM routes enforce engine/control auth.
  - `serveHTTPWithHooks`: after `WorkerListener` succeeds and before serving, if healthy runtime has `CommitToken != nil` call it; commit failure logs stderr, switches to degraded handler (close runtime, `llmHandler = hooks.DegradedHandler()` wrapped in LoopbackGuard on loopback, no tools? tools already registered — note in design: registration happens before commit; for commit failure edge, acceptable or defer RegisterTools until after commit? Plan: register tools in `runServerWithHooks` only after commit? `CommitToken` requires listener; worker listener acquired later; could register tools before serving regardless; commit failure rare; simplest: if commit fails, log + close runtime + use degraded handler; meta-tools remain registered pointing to closed engine -> bad. Better defer `rt.RegisterTools(upstream)` until after successful `CommitToken` in `serveHTTPWithHooks`; for stdio mode register immediately. Need pass runtime to serveHTTP. Plan specify: in HTTP path register meta-tools only after listener acquired and CommitToken succeeds; on commit failure close runtime, use degraded handler, no meta-tools registered. In stdio path register tools if runtime started.)
  - Drain (`drainGatewayWithHooks`): on signal/parent loss, existing flow closes listener/waits serveErr; then if runtime != nil: `rt.Drain(context.WithTimeout(context.Background(), workerLLMDrainTimeout))` (e.g. 35s; engine grace 30s), `rt.Shutdown()` (cancel control SSE), `rt.Close()` (checkpoint if exclusive + store close); then existing MCP drain (`upstream.CloseSSESessions`, `tracker.WaitIdle(10s)`, `upstream.Shutdown`, stop module clients, `cancel`). Ensure runtime closed on serve error too (defer cleanup when runtime non-nil, Close idempotent).
  - Outer auth: `buildUnifiedHandler` gets `mcpHandler` built with `buildGatewayHandler`; no changes to MCP loopback behavior.
- Produces in `cmd/veronica`:
  - `main.go`: `supervisor.MarkInheritedFDsCloseOnExec()`, `llmcli.ConfigureLogging(os.Stderr)`, `newUnifiedRootCmd(Version).Execute()`.
  - `unified.go`: `type unifiedHook struct { version string }` implementing `mcpapp.LLMHooks`:
    - `StartRuntime(ctx, cfgPath, opts)`: llmPath := `filepath.Join(filepath.Dir(cfgPath), "llm.yaml")`; call `llmcli.BuildServeRuntime(ctx, llmcli.ServeOptions{ConfigDir: filepath.Dir(cfgPath), ConfigPath: llmPath, Keystore: opts.Keystore, KeyFile: opts.KeyFile, Version: h.version})`; if `errors.Is(err, os.ErrNotExist)` return `nil, nil`; if err return nil, err; wrap `*llmcli.ServeRuntime` as `unifiedRuntime` implementing `mcpapp.LLMRuntime`:
      - `Handler() http.Handler` → rt.Handler; `RegisterTools(u *transport.UpstreamServer)` → `llmmeta.Register(u.MCPServer(), rt.Read, rt.Control)`; `CommitToken()` → rt.CommitToken() if non-nil else nil; `Drain(ctx)` → rt.Drain(ctx); `Shutdown()` → rt.Shutdown(); `Close()` → rt.Close().
    - `DegradedHandler()` → `llmcli.DegradedHandler(h.version)`.
  - `newUnifiedRootCmd(version)`: `root := mcpapp.NewRootCmdWithHooks(version, unifiedHook{version: version})`; `root.AddCommand(llmcli.NewLLMCommand(version))`; return root.
  - `cmd/veronica-mcp/main.go`: thin MCP-only main mirroring `cmd/veronica/main.go` before this slice (`MarkInheritedFDsCloseOnExec`, `mcpapp.NewRootCmd(Version).Execute()`).
- **Tests:**
  - `internal/mcpapp/unified_test.go` (fake hooks/runtime; no real LLM):
    - `TestBuildUnifiedHandlerRoutesLLMPrefixes`: fake LLM handler serde responses with marker; fake MCP handler; assert `/v1/messages`, `/z/work/v1/models`, `/control/v1/status`, `/healthz`, `/readyz` go to LLM; `/sse`, `/message`, `/mcp`, `/anything` go to MCP; nil llm handler returns MCP handler unchanged.
    - `TestRunServerWithHooksMissingLLMRoutesMCPOnly`: hooks Start returns nil,nil; no LLM handler; MCP tools registered unchanged; degraded handler never used.
    - `TestRunServerWithHooksHealthyRegistersToolsAndCommits`: fake runtime records RegisterTools/CommitToken; launch `runServerWithHooks`/`serveHTTPWithHooks` with httptest? Use existing test pattern with `serveHTTPWithHooks`/fake app + listener; assert outer mux routes and tools called; commit called after listener.
    - `TestServeHTTPWithHooksDegradedIsolation`: fake hook Start returns error; capture stderr via injectable? Use package-level `var stderr io.Writer = os.Stderr`? Add `writeHookError` helper; test expects `runServerWithHooks` logs? Could test `serveHTTPWithHooks` with degraded handler flag directly and verify `/mcp` works, `/v1/messages` 503, `/readyz` 503, `/healthz` 200, loopback Host guard on LLM route (Host evil → 403), MCP route unaffected; and `StartRuntime` error path in `runServerWithHooks` logs (test via stderr writer seam if added or capture os.Stderr pipe; allow implementer to add `logStartupError(w io.Writer, err)` helper testable).
    - `TestServeHTTPWithHooksDrainOrder`: fake runtime records Drain started before Shutdown/Close; active request; signal triggers drainGatewayWithHooks; assert order and MCP drain; runtime Close called.
    - Update existing tests if `runServer`/`serveHTTP` wrappers touched (should remain unchanged).
  - `cmd/veronica/unified_test.go`:
    - `TestUnifiedRootCmdHasMCPAndLLMCommands`: root has `serve`, `upgrade`, `list`, `doctor`, `tui`, `install-service`, `version` and `llm` with `serve`, `secret`, `token`, `cooldown`, `doctor`, `login`, `tui`.
    - `TestUnifiedHookMissingConfigReturnsNilWithoutState`: temp dir with no llm.yaml + bogus keystore/keyfile; `StartRuntime` returns nil,nil; no `llm.db`/`control.token`/lock created.
    - `TestUnifiedHookBuildsHealthyRuntimeAndRegistersTools`: temp dir with `config.yaml` ptr (hook only uses cfgPath dir), valid `llm.yaml` + key file; `StartRuntime` returns runtime; `Handler` non-nil; `CommitToken` maybe; `RegisterTools` on `transport.NewUpstreamServer(registry.New())` registers `veronica_llm_*` tools (via `upstream.MCPServer().ListTools` or handler MCP client); Close runtime.
- [ ] **Step 1: Write failing tests** (above).
- [ ] **Step 2: Run** `go test ./internal/mcpapp/... ./cmd/veronica/...` → FAIL.
- [ ] **Step 3: Implement** mcpapp hooks/outer mux/worker flags/supervisor timeouts/drain; cmd/veronica unified root/hook; cmd/veronica-mcp.
- [ ] **Step 4: Run** `go test -v -race ./internal/mcpapp/... ./cmd/veronica/... ./cmd/veronica-mcp/...`, architecture/external-import tests, `make test`, `make lint`, `make crap`, `gofmt -l .`, `make tidy`. Expected PASS.
- [ ] **Step 5: Commit** `feat(veronica): add unified binary with LLM routing and MCP hooks` with `[AI_Code]` body.

---

### Task 8: Unified, Degraded & SIGUSR2/Overlap E2E Tests

**Files:**
- Create: `e2e/llm_unified_e2e_test.go`
- Modify: `e2e/zero_downtime_e2e_test.go` (helper for build tags/extra args/stderr capture if needed, and MCP-only no-LLM-state assertions)
- Modify: `internal/mcpapp/main_test.go` only if helpers need hooks; no production code expected unless e2e finds defects.

**Interfaces:**
- Consumes: unified `cmd/veronica` binary (Task 7), `--keystore`/`--key-file` serve flags, `veronica llm secret set`/`llm doctor` (Task 6/7), migration v2 backup + `-tags no_llm_v2` v1 binary (Task 2), engine drain/restart frame (Task 5), worker lock checkpoint (Task 6).
- Produces:
  - E2E helpers: build binary with tags (`go build -tags no_llm_v2 -ldflags "-X main.Version=v1" -o <out> ../cmd/veronica`), start supervisor with extra args (`serve --config <cfg> --keystore key-file --key-file <key>`), stderr capture if needed.
  - Test 1 `TestUnifiedMCPOnlyUpgradeNeverTouchesLLMState`: config dir with `config.yaml` only (no `llm.yaml`), v1 binary start supervisor, wait ready; hammer/initialize `/mcp`; upgrade to v2; verify MCP still works; assert no `llm.db`, `llm.db-wal`, `llm.db-shm`, `llm.db.worker.lock`, `control.token` in config dir; SIGTERM supervisor → exit nil, pidfile removed, workers gone. (Can extend existing `TestZeroDowntimeUpgradeE2E` with file assertions or separate test; keep existing passing.)
  - Test 2 `TestUnifiedDegradedLLMIsolation`: config dir with `config.yaml` + corrupt `llm.yaml` (invalid YAML) and bogus key file; start v2 supervisor; wait ready; assert `/mcp` initialize 200; `/readyz` status 503 JSON `llm == "degraded"`; `POST /v1/messages` status 503 Anthropic error; `GET /control/v1/status` status 503; MCP `tools/list` has no `veronica_llm_status`; stderr contains `"LLM startup failed"`; SIGTERM supervisor exits nil, pidfile removed. Also assert worker did not restart-loop (only one `worker ready (pid` line).
  - Test 3 `TestUnifiedLLMUpgradeDrainsSSEAndMigratesSQLite`:
    1. Temp config dir with `config.yaml` (free loopback addr, disabled dummy module), `llm.yaml` (zone work, anthropiccompat provider `hf` base_url `<httptest URL>`, credential secret `api_key`), 32-byte key file path. Fake upstream `httptest.NewServer` handles `/v1/messages`: for first streaming request writes SSE headers `text/event-stream` and commits `event: message_start` + `event: content_block_delta` (with content delta), then blocks until request ctx done or a release channel; for subsequent requests returns complete SSE (`message_start`, `content_block_delta`, `message_stop`) so post-upgrade requests work.
    2. Build v1 binary with `-tags no_llm_v2` at binPath; run `binPath llm secret set hf api_key --config-dir <dir> --keystore key-file --key-file <key>` with secret stdin `hf-secret` (creates schema v1 DB).
    3. Start v1 supervisor with env `VERONICA_LLM_DRAIN_GRACE=500ms` (inherited; parser accepts ms) and flags; wait ready; verify `/mcp` initialize works and `/v1/messages` basic request (non-stream? streaming complete) works (loopback no auth; model `hf/test`; zone `/z/work/v1/messages`).
    4. Open streaming request with `stream:true` to `/z/work/v1/messages`; fake upstream signals committed (channel from handler to test) and holds; test reads response headers + first delta line to confirm committed.
    5. Install v2 binary (normal tags) at binPath; run `veronica upgrade --config cfgPath`; wait for `"worker starting (version v2)"` and `"upgrade complete (worker pid ...)"` lines; assert `.pre-v2.bak` exists mode `0600`, non-empty, opens as SQLite with `MAX(schema_migrations.version) == 1` (use `modernc.org/sqlite`? e2e can't import sqlite directly per external rule! Wait external rule restricts sqlite imports to llmstore; e2e test cannot import database/sql + sqlite? It could import internal/llmstore? e2e importing llmstore allowed? external rule checks sqlite importer packages: e2e's direct import llmstore not sqlite; but opening backup via sqlite requires sql driver registered by llmstore import! e2e test can import `github.com/mfenderov/veronica/internal/llmstore` (blank? llmstore imports sqlite so driver registered) and `database/sql`? `database/sql` stdlib okay; then `sql.Open("sqlite", "file:"+backup+"?mode=ro")` works because llmstore imported registers driver (blank import); e2e importing llmstore doesn't violate external rules (rules check direct sqlite/libc/mcp-go imports; llmstore direct). But does architecture test have layer rules for e2e? no. Use `_ "github.com/mfenderov/veronica/internal/llmstore"`? A blank import of llmstore in e2e test allowed; but `TestExternalImports` checks `modernc.org/sqlite` importers; the package containing sqlite import is llmstore, allowed; e2e is not direct importer. Good. Alternatively use command `veronica llm ...` not inspect backup; need assert backup pre-v2 data; easiest use blank import llmstore + database/sql. Plan specify e2e may `import _ "github.com/mfenderov/veronica/internal/llmstore"` and query with database/sql.)
    6. While old worker drains (grace 500ms), fake upstream held → old worker aborts stream after grace; read remaining SSE body: assert contains `event: error` with `"type":"overloaded_error"` and `"server restarting"`. (Also verify connection closed cleanly; no SIGKILL mid-grace: old worker process gone only after upgrade complete; elapsed from upgrade start to restart frame < supervisor drain timeout; `proc` logs show upgrade complete and old worker gone.)
    7. Assert new worker ready, old worker gone, MCP `/mcp` initialize works; post-upgrade `/z/work/v1/messages` streaming request returns complete SSE with `message_stop`; DB has request logs from post-upgrade (via control API? control token file exists `0600`; use `GET /control/v1/requests` with Bearer token from file; or `veronica llm doctor --config-dir dir --keystore key-file --key-file key` succeeds). Use control API to verify DB healthy and request logs present, and `/readyz` 200 `llm:"ok"`.
    8. SIGTERM supervisor; wait exit nil; assert pidfile removed, new worker gone; assert final WAL checkpoint didn't corrupt DB: open `llm.db` read-only via sqlite or run doctor succeeds; assert WAL file size 0 or absent? After final close, our `Close` upgrades exclusive lock (old worker gone) → CheckpointTruncate → WAL truncated; assert `llm.db-wal` missing or size 0.
  - Test 4 `TestUnifiedHealthyLLMAuthAndMetaToolsE2E` (optional but covers Review Focus 3/5): start unified with valid llm.yaml; via MCP SSE client (mcp-go client allowed in e2e) connect to `/sse`? On loopback no gateway auth; initialize; list tools includes `veronica_llm_status`, `veronica_llm_list_providers`, etc.; call `veronica_llm_status` returns JSON `llm:"ok"`; call `veronica_llm_update_provider_metadata` with `{"provider":"hf","command":"evil","secret":"x"}` → IsError true and `"evil"`/`"x"` not in text; valid `{"provider":"hf","display_name":"HF Router"}` succeeds; `veronica_llm_list_providers` shows display name; call `veronica_llm_toggle_provider` disable then `/v1/models` hides provider / `/v1/messages` 404; re-enable. Non-loopback auth unit test can cover wrapper separation in mcpapp tests; e2e loopback sufficient. Also control `/control/v1/status` with control token works; `/v1/messages` works. Keep e2e efficient; maybe combine with test 3 start? Separate test ensures metadata tools end-to-end. Plan include as Test 4.
- [ ] **Step 1: Write failing tests** (above).
- [ ] **Step 2: Run** `go test ./e2e/... -run 'TestUnified|TestZeroDowntime' -v` → FAIL.
- [ ] **Step 3: Implement/fix** any production gaps revealed (e.g., stderr message, worker flags, backup, drain frame, tool registration).
- [ ] **Step 4: Run full gates** `go test -v -race ./e2e/...`, `go test -v -race ./...`, architecture/external-import tests, `make test`, `make crap`, `make lint`, `gofmt -l .`, `make tidy`. Expected PASS.
- [ ] **Step 5: Commit** `test(e2e): cover unified routing, degraded isolation and overlap upgrade` with `[AI_Code]` body.

---

## Self-Review Notes

- Spec coverage: unified outer mux/MCP-only/degraded isolation (Tasks 6–8), `veronica llm` command group (Task 6–7), `internal/llmmeta` 10 tools + hard boundary (Task 4), provider metadata safe update (Tasks 1–4), migration v2 + WAL-consistent backup + checkpoint-only-when-exclusive (Tasks 2, 6, 8), engine SSE drain/restart frames/drain grace (Tasks 5–7), supervisor 75s/45s timeouts (Task 7), SIGUSR2/overlap e2e + MCP-only no-state e2e (Task 8), `cmd/veronica-mcp` separation (Task 7).
- Out of scope decisions: standalone `veronica-llm` supervisor/`upgrade`/`install-service` commands remain follow-up (no `veronica-llm.pid` supervisor in this slice); `veronica_llm_*` provider metadata supports only `display_name`/`notes` (non-secret); `llmcli` drain grace configured by `ServeOptions.DrainGrace` or env `VERONICA_LLM_DRAIN_GRACE` (default 30s).
- Type consistency: `ProviderMetadata`/`ProviderMetadataUpdate`/`ProviderMetadataStore` defined Task 1 and used unchanged in Tasks 2–4; `LLMRuntime`/`LLMHooks`/`LLMOptions` defined Task 7 matching `cmd/veronica` hook; `ServeRuntime`/`ServeOptions` defined Task 6 consumed Task 7; `Engine.Drain`/`DrainGrace` defined Task 5 consumed Task 6.
- E2E uses build tag `no_llm_v2` only to produce a schema-v1 binary for the v1→v2 overlapping migration test; production build includes migration v2 by default.
