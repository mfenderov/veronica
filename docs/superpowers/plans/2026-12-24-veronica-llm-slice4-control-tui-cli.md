# Veronica LLM Slice 4 (Control API, TUI, & Recovery CLI) Implementation Plan

**Goal:** Add the authenticated loopback `/control/v1/*` HTTP+SSE API, typed `internal/llmclient`, Bubble Tea `internal/llmtui` dashboard, runtime provider/model toggles with live content-free events, and the recovery CLI commands `login copilot`, `token create|list|revoke`, `cooldown list|clear`, `doctor`, and `tui`.

**Architecture:** Plan 4 of 6 for the `veronica-llm` spec (Slice 4). Builds on Slice 3's engine/store/seams: `llmdomain` gains segregated service interfaces + JSON DTOs; `llmengine` implements `ReadService`/`ControlService`/`EventStream`, enforces `runtime_state` toggles, and publishes content-free attempt events; `llmcontrol` serves `/control/v1/*` over those interfaces; `llmclient` consumes it over HTTP+SSE; `llmtui` renders a Bubble Tea dashboard over those interfaces; `llmcli` wires control auth (`control.token`), Copilot device login, and the offline recovery commands. No unified binary/MCP meta-tools/SIGUSR2 drain (Slice 5), no SQLite migration v2.

**Tech Stack:** Go `1.27.5`, stdlib `net/http`/`encoding/json`/`bufio`, existing Cobra, Bubble Tea v1.3.11 + Bubbles v1.0.1 + Lipgloss v1.1.1 (already in `go.mod`), existing `internal/llmdomain`, `internal/llmengine`, `internal/llmstore`, `internal/llmconfig`, `internal/llmprovider/githubcopilot`, `internal/osutil`, `internal/httpkit`.

**Spec:** `docs/superpowers/specs/2026-12-24-veronica-llm-design.md`

## Global Constraints

- Go `1.27.5` in `go.mod`; zero Python; zero CGO; zero vendor LLM SDKs; do not add new direct dependencies (`bubbletea`/`bubbles`/`lipgloss` already required).
- `make test` (`go test -v -race -shuffle=on ./...`), `make crap` (`CRAP <= 10` on every non-test function), `make lint`, `make tidy` pass after every task.
- Tests follow `.golangci.yml`: `t.Context()`, `t.TempDir()`, `t.Setenv()`, `t.Chdir()`, no `time.Sleep`, no `fmt.Print*`; fake clocks/injected URLs/`httptest.Server`/channels.
- Only `internal/llmstore` imports `modernc.org/sqlite`; only `internal/envclean` and `internal/llmstore` import `modernc.org/libc`; only `internal/transport`, `internal/client`, `internal/llmmeta`, `internal/mcpapp` import `mark3labs/mcp-go` (plus `e2e`).
- New production code in `internal/llm*`, `internal/httpkit` must not call `context.Background()`/`context.TODO()`; use request contexts / `context.WithoutCancel` where needed.
- Secrets never appear in logs/errors/outputs; raw zone tokens, OAuth access tokens, and control tokens are never logged or echoed by list/status endpoints; CLI prints a new raw zone token exactly once.
- Hard trust zones: no cross-zone routing, alias, or fallback; control API requires a Bearer token on every route including `/control/v1/events`; loopback binds keep the Host/Origin guard.
- Runtime toggles live in `runtime_state` and never rewrite `llm.yaml`.
- No SQLite migration v2 in this plan; all state uses existing v1 tables (`runtime_state`, `cooldowns`, `zone_tokens`, `request_logs`, `model_cache`, `secrets`).
- `veronica-mcp`/`:9090` behavior and `config.yaml`/`auth.json`/`veronica.pid` stay untouched.
- Commit messages use Conventional Commits.

## Review Focus

1. **Control API auth bypass:** any `/control/v1/*` request (including SSE, toggles, cooldown clear, login start/poll) without a valid `Authorization: Bearer <token>` returns `401` and has zero side effects (no store writes, no upstream calls); token compare is constant-time; `control.token` file is `0600`; non-loopback uses the gateway token; loopback `Host: evil.com` / bad `Origin` still `403`. Tested in Tasks 3 and 6.
2. **Runtime toggle enforcement:** disabling a provider or model omits it from `/v1/models`, skips it in alias fallback chains, and makes an explicit target return `404 not_found_error`; re-enabling restores routing; store errors fail open with a warning; toggles never mutate `llm.yaml`. Tested in Tasks 2 and 6.
3. **Token/secret/content leakage:** status, providers, models, zones, requests, doctor, events, and login responses contain no secret bytes, prompt/response content, or raw OAuth tokens; `token create` prints the raw token once to stdout and list/revoke never print it; TUI never renders tokens. Tested in Tasks 3, 6, 7, 8.
4. **Event stream safety:** one content-free event per logged attempt; slow subscribers drop events without blocking inference; client disconnect unsubscribes and closes the channel without leaking goroutines (race-tested); heartbeats are comments; malformed SSE frames do not corrupt state. Tested in Tasks 2, 3, and 4.
5. **Offline recovery CLI:** `doctor`, `token`, `cooldown`, and `login copilot` work with no running server; missing/corrupt config or locked keystore returns actionable non-zero errors; `llmclient`/`tui` report a clear error when the server is down or `control.token` is missing. Tested in Tasks 6, 7, and 8.

---

### Task 1: `llmdomain` Service Interfaces, DTOs, and Event Types

**Files:**
- Create: `internal/llmdomain/service.go`, `internal/llmdomain/service_test.go`
- Modify: `internal/llmdomain/types.go` (add JSON tags to `RequestLog` and `Cooldown`)

**Interfaces:**
- Consumes: existing `Zone`, `FailureClass`, `Cooldown`, `CooldownKind`, `RequestLog` in `llmdomain`.
- Produces (all in `llmdomain`, zero internal imports):
  - Constants: `RuntimeScopeProvider = "provider"`, `RuntimeScopeModel = "model"`; `CopilotLoginPending = "pending"`, `CopilotLoginSlowDown = "slow_down"`, `CopilotLoginComplete = "complete"`, `CopilotLoginExpired = "expired"`, `CopilotLoginDenied = "denied"`.
  - Sentinel errors: `ErrProviderNotFound`, `ErrModelNotFound`, `ErrCopilotLoginUnsupported`, `ErrInvalidControlRequest`.
  - DTOs with exact JSON tags:
    ```go
    type StatusSnapshot struct {
        Version          string        `json:"version"`
        LLM              string        `json:"llm"`
        KeyStore         string        `json:"keystore"`
        DB               string        `json:"db"`
        LogWriteFailures uint64        `json:"log_write_failures"`
        Zones            []ZoneSummary `json:"zones"`
        Providers        int           `json:"providers"`
        Models           int           `json:"models"`
        ActiveCooldowns  int           `json:"active_cooldowns"`
        ActiveZoneTokens int           `json:"active_zone_tokens"`
    }
    type ProviderSummary struct {
        ID      string `json:"id"`
        Dialect string `json:"dialect"`
        Zone    Zone   `json:"zone"`
        Enabled bool   `json:"enabled"`
    }
    type ModelSummary struct {
        Provider    string `json:"provider"`
        ModelID     string `json:"model_id"`
        DisplayName string `json:"display_name"`
        Zone        Zone   `json:"zone"`
        Enabled     bool   `json:"enabled"`
    }
    type ZoneSummary struct {
        Name      string   `json:"name"`
        Default   bool     `json:"default"`
        Providers []string `json:"providers"`
        Aliases   []string `json:"aliases"`
    }
    type DoctorCheck struct {
        Name   string `json:"name"`
        Status string `json:"status"` // "ok" | "warn" | "error"
        Detail string `json:"detail,omitempty"`
    }
    type DoctorReport struct {
        Version          string            `json:"version"`
        ConfigPath       string            `json:"config_path,omitempty"`
        LLM              string            `json:"llm"`
        KeyStore         string            `json:"keystore"`
        DB               string            `json:"db"`
        LogWriteFailures uint64            `json:"log_write_failures"`
        Zones            []ZoneSummary     `json:"zones"`
        Providers        []ProviderSummary `json:"providers"`
        ActiveCooldowns  []Cooldown        `json:"active_cooldowns"`
        Checks           []DoctorCheck     `json:"checks"`
        Healthy          bool              `json:"healthy"`
    }
    type RequestEvent struct {
        RequestID         string       `json:"request_id"`
        AttemptIndex      int          `json:"attempt_index"`
        FallbackFrom      string       `json:"fallback_from,omitempty"`
        Timestamp         time.Time    `json:"timestamp"`
        Zone              Zone         `json:"zone"`
        Provider          string       `json:"provider"`
        Model             string       `json:"model"`
        StatusCode        int          `json:"status_code"`
        FailureClass      FailureClass `json:"failure_class,omitempty"`
        TTFTMs            int64        `json:"ttft_ms"`
        DurationMs        int64        `json:"duration_ms"`
        InputTokens       int64        `json:"input_tokens"`
        CachedInputTokens int64        `json:"cached_input_tokens"`
        CacheWriteTokens  int64        `json:"cache_write_tokens"`
        OutputTokens      int64        `json:"output_tokens"`
        ReasoningTokens   int64        `json:"reasoning_tokens"`
        InputUnreported   bool         `json:"input_unreported"`
        OutputUnreported  bool         `json:"output_unreported"`
    }
    type ClearCooldownRequest struct {
        Zone        Zone   `json:"zone"`
        Provider    string `json:"provider"`
        ModelID     string `json:"model_id,omitempty"`
        TokenDigest string `json:"token_digest,omitempty"`
    }
    type CopilotLoginStart struct {
        Provider        string `json:"provider"`
        DeviceCode      string `json:"device_code"`
        UserCode        string `json:"user_code"`
        VerificationURI string `json:"verification_uri"`
        Interval        int    `json:"interval"`
        ExpiresIn       int    `json:"expires_in"`
    }
    type CopilotLoginPoll struct {
        Provider string `json:"provider"`
        Status   string `json:"status"`
        KeyName  string `json:"key_name,omitempty"`
    }
    type ToggleProviderRequest struct {
        Enabled bool `json:"enabled"`
    }
    type ToggleModelRequest struct {
        Provider string `json:"provider"`
        Model    string `json:"model"`
        Enabled  bool   `json:"enabled"`
    }
    type ClearCooldownResponse struct {
        Cleared int `json:"cleared"`
    }
    type CopilotLoginStartRequest struct {
        Provider string `json:"provider"`
    }
    type CopilotLoginPollRequest struct {
        Provider   string `json:"provider"`
        DeviceCode string `json:"device_code"`
    }
    ```
  - `func RequestEventFromLog(entry RequestLog) RequestEvent` copying all content-free fields (no `ID`, `UpstreamRequestID`, or `CostUSD`).
  - Interfaces:
    ```go
    type ReadService interface {
        Status(ctx context.Context) (StatusSnapshot, error)
        ListProviders(ctx context.Context) ([]ProviderSummary, error)
        ListModels(ctx context.Context) ([]ModelSummary, error)
        ListZones(ctx context.Context) ([]ZoneSummary, error)
        RecentRequests(ctx context.Context, limit int) ([]RequestLog, error)
        Doctor(ctx context.Context) (DoctorReport, error)
    }
    type ControlService interface {
        ToggleProvider(ctx context.Context, providerID string, enabled bool) (ProviderSummary, error)
        ToggleModel(ctx context.Context, providerID, modelID string, enabled bool) (ModelSummary, error)
        ClearCooldown(ctx context.Context, req ClearCooldownRequest) (int, error)
    }
    type AuthFlowService interface {
        StartCopilotLogin(ctx context.Context, providerID string) (CopilotLoginStart, error)
        PollCopilotLogin(ctx context.Context, providerID, deviceCode string) (CopilotLoginPoll, error)
    }
    type EventStream interface {
        SubscribeEvents(ctx context.Context) (<-chan RequestEvent, error)
    }
    ```
  - `RequestLog` JSON tags: `id`, `request_id`, `attempt_index`, `fallback_from`, `upstream_request_id`, `ts`, `zone`, `provider`, `model`, `status_code`, `failure_class`, `ttft_ms`, `duration_ms`, `input_tokens`, `cached_input_tokens`, `cache_write_tokens`, `output_tokens`, `reasoning_tokens`, `input_unreported`, `output_unreported`, `cost_usd`; `Cooldown` JSON tags: `zone`, `provider`, `token_digest`, `model_id`, `kind`, `reason`, `until`, `updated_at`.

- [ ] **Step 1: Write failing tests** in `service_test.go`:
  - `TestServiceDTOJSONRoundTrip`: marshal/unmarshal every DTO and assert exact JSON keys (camel/snake) and field values; marshal `RequestLog` and `Cooldown` and assert keys `request_id`, `attempt_index`, `token_digest`, `until`, etc.
  - `TestRequestEventFromLog`: assert all fields copied, `FailureClass`/`Zone` preserved, timestamp preserved, no secret/content fields exist.
  - `TestFakeServicesSatisfyInterfaces`: compile-time fakes implementing `ReadService`, `ControlService`, `AuthFlowService`, `EventStream`; assert sentinel errors are distinct with `errors.Is`.
- [ ] **Step 2: Run tests to verify failure** (`go test ./internal/llmdomain/...` → FAIL; missing types).
- [ ] **Step 3: Implement** `service.go` and JSON tags in `types.go`.
- [ ] **Step 4: Run** `go test -v -race ./internal/llmdomain/...`, `go test -run 'TestArchitecture|TestExternalImports' .`, `make lint`, `make crap`, `gofmt -l .`, `make tidy`. Expected PASS.
- [ ] **Step 5: Commit** `feat(llmdomain): add control service interfaces and DTOs`.

---

### Task 2: `llmengine` Runtime Toggles, Read/Control Services & Event Hub

**Files:**
- Create: `internal/llmengine/toggles.go`, `internal/llmengine/service.go`, `internal/llmengine/events.go`, `internal/llmengine/toggles_test.go`, `internal/llmengine/service_test.go`, `internal/llmengine/events_test.go`
- Modify: `internal/llmengine/engine.go`, `internal/llmengine/routing.go`

**Interfaces:**
- Consumes: Task 1's `llmdomain` service interfaces, DTOs, `RuntimeScopeProvider`, `RuntimeScopeModel`, sentinels; existing `Engine` fields (`providers`, `providerCounts`, `aliases`, `zones`, `logs`, `modelCache`, `cooldowns`, `zoneTokens`, `now`, `defaultZone`, `readinessFn`, `version`).
- Produces:
  - `Config` adds `RuntimeState llmdomain.RuntimeStateStore` (optional in tests; nil means all enabled, toggle calls return a fixed error) and `ConfigPath string`.
  - `Engine` implements `llmdomain.ReadService`, `llmdomain.ControlService`, `llmdomain.EventStream` (compile-time assertions in `service.go`).
  - Engine creates an internal `eventHub` in `New`; `SubscribeEvents(ctx)` returns a buffered channel (`cap 64`).
  - `e.logAttempt` publishes `llmdomain.RequestEventFromLog(entry)` to subscribers after every attempt log insert (success, failure, stream failure, cancel) regardless of log insert error; content-free.
  - Toggle enforcement:
    - `providerEnabled(ctx, providerID) bool`: read `GetRuntimeState(ctx, "provider", providerID)`; `found && !enabled` → false; store error → `slog.Warn` and true.
    - `targetEnabled(ctx, Target) bool`: provider enabled AND model enabled via `GetRuntimeState(ctx, "model", providerID+"/"+model)`; store error → warn + true.
    - `resolveTargets(ctx, zone, model)` (new ctx param): validate chain targets as today (unknown provider → 404 `unknown provider`, wrong zone → 403); alias chain keeps only enabled targets; explicit target disabled or alias with no enabled targets → 404 `not_found_error` message `"model not available"`.
    - `/v1/models`: skip disabled providers before `loadModels` (no discovery dial), skip disabled model cache entries, omit alias rows whose targets are all disabled.
  - Service methods:
    - `Status(ctx)`: readiness snapshot, `Zones: e.ListZones(ctx)`-equivalent sorted zone summaries, `Providers` = total configured provider count, `Models` = total cached model entries across all providers (from `modelCache.ListModelCache`, no network discovery), `ActiveCooldowns` = len(`cooldowns.ListCooldowns(ctx, e.now())`), `ActiveZoneTokens` = count of `zoneTokens.ListZoneTokens(ctx)` entries with `RevokedAt == nil`. Nil optional stores contribute 0.
    - `ListProviders(ctx)`: sorted by ID; `Enabled` effective via runtime state (default true).
    - `ListModels(ctx)`: sorted by provider ID then model ID; uses `loadModels` per enabled provider (cache first), filters disabled models, `Enabled` always true for returned rows (disabled omitted); propagates load error.
    - `ListZones(ctx)`: sorted zone names, `Default` = zone == `defaultZone`, sorted provider IDs in zone, sorted alias names in zone.
    - `RecentRequests(ctx, limit)`: `limit <= 0` → 50, `limit > 500` → 500; calls `logs.RecentRequestLogs`.
    - `Doctor(ctx)`: `DoctorReport` with `ConfigPath`, readiness fields, zones, providers, active cooldowns, checks: `config` (ok if `ConfigPath != ""` else warn), `llm` (ok iff readiness.LLM == `"ok"` else error), `keystore` (ok iff `"unlocked"` else error), `db` (ok iff `"ok"` else error), `request_logs` (ok if `LogWriteFailures == 0` else error detail `"N write failures"`), `cooldowns` (ok if 0 else warn detail `"N active"`); `Healthy` = no check with status `"error"`.
    - `ToggleProvider(ctx, id, enabled)`: unknown provider → `llmdomain.ErrProviderNotFound`; nil runtimeState → error `"llmengine: runtime state store is not configured"`; `SetRuntimeState(ctx, RuntimeScopeProvider, id, enabled, e.now())`; returns summary with `Enabled: enabled`; store error wrapped.
    - `ToggleModel(ctx, providerID, modelID, enabled)`: unknown provider → `ErrProviderNotFound`; empty modelID → `ErrInvalidControlRequest`; store scope `model` ID `providerID+"/"+modelID`; returns `ModelSummary{Provider, ModelID, Zone, Enabled: enabled}`.
    - `ClearCooldown(ctx, req)`: validate `req.Zone.Validate()` and non-empty provider (otherwise wrap `ErrInvalidControlRequest`); nil cooldowns → error; list active cooldowns at `e.now()`, match zone/provider and optional exact `ModelID` and optional exact `TokenDigest`; for each match call `ClearCooldown` with the row's exact `CooldownQuery` (empty ModelID clears the provider/credential scope per store semantics); return matched count; store errors wrapped.

- [ ] **Step 1: Write failing tests:**
  - `toggles_test.go`: `TestDisabledProviderOmittedFromModelsAndExplicit404` (runtime state false → `/v1/models` excludes provider and does not call `ListModels`; `POST /v1/messages` explicit target returns 404 `not_found_error` and provider not dialed), `TestDisabledModelOmittedAnd404`, `TestAliasSkipsDisabledProviderToFallback` (alias primary disabled, fallback enabled → 200 from fallback; log row shows fallback), `TestDisabledAliasAllTargetsReturns404`, `TestReenableRestoresRouting`, `TestRuntimeStateStoreErrorFailsOpenWithWarning` (fake store returning error; request still dials; capture `slog` via handler or assert behavior only).
  - `service_test.go`: `TestStatusSnapshotCounts` (zones/providers/cached models/active cooldowns/active tokens; revoked token excluded), `TestListProvidersEffectiveEnabled`, `TestListModelsFiltersDisabledAndPropagatesErrors`, `TestListZonesShape`, `TestRecentRequestsLimitClamp`, `TestDoctorHealthyAndUnhealthyChecks` (healthy; `LogWriteFailures` error via fake logs store; ConfigPath empty warn), `TestToggleProviderAndModelPersistence` (fake RuntimeStateStore captures scope/ID/enabled/now; unknown provider `ErrProviderNotFound`; empty model `ErrInvalidControlRequest`; nil store error), `TestClearCooldownFiltersAndCounts` (all models vs model-only vs token-digest filter; verify store ClearCooldown calls; invalid zone/provider `ErrInvalidControlRequest`; store error propagated).
  - `events_test.go`: `TestEventsPublishedPerAttempt` (successful streaming/non-streaming and failure requests each publish one event with matching fields), `TestSlowSubscriberDropsWithoutBlocking` (fill 64-event buffer with no reader; publish more returns immediately), `TestSubscribeCancelClosesChannelAndUnsubscribes`, `TestConcurrentPublishCancelRace` (many goroutines under `-race`).
- [ ] **Step 2: Run tests to verify failure** (`go test ./internal/llmengine/...` → FAIL).
- [ ] **Step 3: Implement** toggles, service methods, event hub; update callers of `resolveTargets` and model listing; add compile-time interface assertions.
- [ ] **Step 4: Run** `go test -v -race ./internal/llmengine/... ./internal/llmcli/...`, architecture/external-import tests, `make test`, `make lint`, `make crap`, `gofmt -l .`, `make tidy`. Expected PASS; update any existing engine tests whose constructor needs no changes (new Config fields optional).
- [ ] **Step 5: Commit** `feat(llmengine): add runtime toggles, service reads and attempt events`.

---

### Task 3: `internal/llmcontrol` HTTP + SSE Control API

**Files:**
- Create: `internal/llmcontrol/control.go`, `internal/llmcontrol/control_test.go`
- Modify: `architecture_test.go` (`goarch.Layer("llmcontrol", "internal/llmcontrol").MayOnlyImport("internal/llmdomain", "internal/httpkit")`)

**Interfaces:**
- Consumes: Task 1 `llmdomain` interfaces/DTOs/sentinels; `httpkit` if needed for header sanitization.
- Produces:
  ```go
  type Config struct {
      Read      llmdomain.ReadService
      Control   llmdomain.ControlService
      Auth      llmdomain.AuthFlowService // optional; nil -> login endpoints return 503
      Events    llmdomain.EventStream
      Token     string        // required control bearer token
      Heartbeat time.Duration // default 15s for /events comments
      Now       func() time.Time
  }
  func New(cfg Config) (http.Handler, error)
  ```
  Routes (exact JSON bodies, strict decode with `DisallowUnknownFields`, body cap 64 KiB; register each path without method prefix and check the method inside each handler so wrong-method responses are JSON `{"error":"method not allowed"}` with `Allow` header):
  - `GET /control/v1/status` → `StatusSnapshot`
  - `GET /control/v1/providers` → `[]ProviderSummary`
  - `GET /control/v1/models` → `[]ModelSummary`
  - `GET /control/v1/zones` → `[]ZoneSummary`
  - `GET /control/v1/requests?limit=N` → `[]RequestLog` (default 50, max 500; invalid/non-positive → 400)
  - `GET /control/v1/doctor` → `DoctorReport`
  - `GET /control/v1/events` → SSE `Content-Type: text/event-stream`, `Cache-Control: no-store`, `X-Accel-Buffering: no`; each event `data: <json>\n\n` flushed; heartbeat comment `: ping\n\n` every `Heartbeat`; exit on client disconnect; subscribe error → 503 before headers.
  - `POST /control/v1/providers/{id}/toggle` body `ToggleProviderRequest` → `ProviderSummary`
  - `POST /control/v1/models/toggle` body `ToggleModelRequest` → `ModelSummary`
  - `POST /control/v1/cooldowns/clear` body `ClearCooldownRequest` → `ClearCooldownResponse`
  - `POST /control/v1/login/copilot/start` body `CopilotLoginStartRequest` → `CopilotLoginStart`
  - `POST /control/v1/login/copilot/poll` body `CopilotLoginPollRequest` → `CopilotLoginPoll`
  Auth: every request requires `Authorization: Bearer <Token>` constant-time compare (`subtle.ConstantTimeCompare`); missing/malformed/wrong → `401` JSON `{"error":"unauthorized"}`. `New` errors when `Token`, `Read`, `Control`, or `Events` is nil/empty.
  Error mapping: `ErrProviderNotFound`/`ErrModelNotFound`/`ErrCopilotLoginUnsupported` → 404; `ErrInvalidControlRequest`/decode errors → 400; auth-flow upstream errors → 502; other internal errors → 500; fixed non-leaking messages. Error JSON shape `{"error":"message"}` for all errors. Unknown route with valid token → 404 JSON; wrong method → 405 JSON (wrap mux or check).
- [ ] **Step 1: Write failing tests:**
  - `TestControlAuthRequiredForAllRoutes`: table over all 13 routes/methods: no header, malformed header, wrong token → 401 JSON `{"error":"unauthorized"}` and fake services/lifecycle record zero calls; valid token succeeds; `New` rejects empty token/nil services.
  - `TestReadEndpoints`: fakes return fixtures; assert exact JSON keys/values for status/providers/models/zones/doctor/requests; `limit=abc`, `limit=0`, `limit=-1` → 400; `limit=9999` clamped to 500 (fake records limit).
  - `TestToggleProviderAndModel`: valid body invokes fake with exact args, returns updated object; unknown provider error → 404; malformed/unknown-field JSON → 400; empty body → 400.
  - `TestClearCooldownEndpoint`: body decoded with optional fields; returns `{"cleared":2}`; invalid request error → 400; internal error → 500 with fixed message.
  - `TestCopilotLoginEndpoints`: start/poll success payloads; missing provider field → 400; unsupported → 404; upstream error → 502; nil Auth → 503; unknown field → 400.
  - `TestEventsSSEStreamsContentFreeEvents`: httptest server; connect with token; write two `RequestEvent`s from fake stream; assert headers, `data:` lines decode to events, flush works; heartbeat with `Heartbeat: 10ms` emits `: ping`; disconnect context cancels subscription; subscribe error → 503; response body contains no secret/header values.
- [ ] **Step 2: Run** `go test ./internal/llmcontrol/...` → FAIL.
- [ ] **Step 3: Implement** handler with stdlib `http.ServeMux` (method patterns), auth middleware, JSON helpers, SSE loop; add architecture rule.
- [ ] **Step 4: Run** `go test -v -race ./internal/llmcontrol/...`, architecture/external-import tests, `make test`, `make lint`, `make crap`, `gofmt -l .`, `make tidy`. Expected PASS.
- [ ] **Step 5: Commit** `feat(llmcontrol): add authenticated control API and event stream`.

---

### Task 4: `internal/llmclient` Typed HTTP + SSE Client

**Files:**
- Create: `internal/llmclient/client.go`, `internal/llmclient/events.go`, `internal/llmclient/client_test.go`
- Modify: `architecture_test.go` (`goarch.Layer("llmclient", "internal/llmclient").MayOnlyImport("internal/llmdomain")`)

**Interfaces:**
- Consumes: Task 1 `llmdomain` interfaces/DTOs; Task 3 endpoint shapes.
- Produces:
  ```go
  const DefaultBaseURL = "http://127.0.0.1:9092"

  type Config struct {
      BaseURL    string // default DefaultBaseURL
      Token      string // required
      HTTPClient *http.Client // optional; nil -> unary timeout 10s, streaming timeout 0
  }
  func New(cfg Config) (*Client, error)
  ```
  `*Client` implements `llmdomain.ReadService`, `llmdomain.ControlService`, `llmdomain.AuthFlowService`, `llmdomain.EventStream` (compile-time assertions). All requests set `Authorization: Bearer <Token>`; JSON responses capped 4 MiB; non-2xx decodes `{"error":"..."}` into `fmt.Errorf("control API: %s: %s", resp.Status, message)` with fixed fallback `"request failed"` when undecodable; body closed on every path; URLs path-escape provider IDs (`url.PathEscape`).
- `SubscribeEvents(ctx)`: synchronous GET `/control/v1/events` with `Accept: text/event-stream` using the streaming client; non-2xx returns error synchronously (decoded error message); on 2xx spawns goroutine scanning lines with 1 MiB max token, accumulating `data:` lines until blank line, ignoring `:` comments; unmarshals `RequestEvent`; malformed JSON closes channel and returns (no panic); sends events to buffered channel (`cap 16`) select on ctx; closes body and channel on EOF/error/ctx cancel.
- [ ] **Step 1: Write failing tests** (`client_test.go`) using `httptest.NewServer`:
  - `TestNewValidatesConfig`: empty token error; invalid URL error; default BaseURL used; trailing slash trimmed.
  - `TestReadServiceCalls`: assert paths, `Authorization: Bearer t`, query `limit=7`, decoded DTOs for all six read methods.
  - `TestControlServiceCalls`: toggle provider/model/clear cooldown method POST, path, JSON body (`ToggleProviderRequest`/`ToggleModelRequest`/`ClearCooldownRequest`), decoded outputs (`ProviderSummary`/`ModelSummary`/`ClearCooldownResponse`).
  - `TestAuthFlowCalls`: start/poll request bodies (`CopilotLoginStartRequest`/`CopilotLoginPollRequest`) + decoded responses.
  - `TestErrorMappingAndBodyCap`: 401/404/500 with `{"error":"nope"}` → error contains status and `nope`; non-JSON error body → fixed message; oversized body errors.
  - `TestSubscribeEventsParsesSSEAndIgnoresComments`: server sends `: ping\n\n`, two `data:` events with blank separators; events arrive in order; server sees `Accept: text/event-stream` and bearer header; canceling ctx closes channel and unblocks server (`ctx.Done`); initial 401 returns error synchronously; malformed JSON event closes channel.
- [ ] **Step 2: Run** `go test ./internal/llmclient/...` → FAIL.
- [ ] **Step 3: Implement** client + event stream; add architecture rule.
- [ ] **Step 4: Run** `go test -v -race ./internal/llmclient/...`, architecture/external-import tests, `make test`, `make lint`, `make crap`, `gofmt -l .`, `make tidy`. Expected PASS.
- [ ] **Step 5: Commit** `feat(llmclient): add typed control API and event stream client`.

---

### Task 5: `internal/llmtui` Bubble Tea Dashboard

**Files:**
- Create: `internal/llmtui/model.go`, `internal/llmtui/update.go`, `internal/llmtui/views.go`, `internal/llmtui/styles.go`, `internal/llmtui/model_test.go`, `internal/llmtui/views_test.go`
- Modify: `architecture_test.go` (`goarch.Layer("llmtui", "internal/llmtui").MayOnlyImport("internal/llmdomain")`)

**Interfaces:**
- Consumes: Task 1 `llmdomain` interfaces/DTOs; `bubbletea`, `bubbles`, `lipgloss` (already in `go.mod`).
- Produces:
  ```go
  type Deps struct {
      Read    llmdomain.ReadService
      Control llmdomain.ControlService
      Events  llmdomain.EventStream
  }
  func NewModel(deps Deps) Model
  ```
  Model implements `tea.Model` (`Init`, `Update`, `View`) with:
  - Seven views cycled by `1`..`7`, `tab`, `shift+tab`: Status, Providers, Models, Requests, Cooldowns, Doctor, Events.
  - Keys: `q`/`ctrl+c` quit; `r` refresh current data (reload status/providers/models/requests/doctor); `up`/`k`, `down`/`j` move cursor; `t` on Providers toggles selected provider (`!Enabled`) via `ToggleProvider`; `t` on Models toggles selected model via `ToggleModel`; `c` on Cooldowns calls `ClearCooldown` with selected cooldown's Zone/Provider/ModelID/TokenDigest.
  - Init loads status/providers/models/requests/doctor via tea.Cmds and subscribes to events; each received event appends to a capped list (max 100, newest kept) and re-issues the wait command; channel close marks events disconnected.
  - Action results refresh data and set a status line; errors set an error banner (cleared on next successful load); empty lists render an explicit empty message.
  - Render uses Lipgloss style palette mirroring existing `internal/tui` (sky/slate); safe for zero width/height; never renders tokens/secrets.
- [ ] **Step 1: Write failing tests** using fake Read/Control/Events services (no network, no timers):
  - `TestInitIssuesLoadsAndEventSubscription`: `Init` command batch executes all load cmds + subscribe; feeding resulting messages stores fixtures.
  - `TestTabSwitchingAndRendering`: number keys and `tab` change view; `View()` contains expected headings/rows for all seven views (provider id/dialect/zone/status, model ids, request status/tokens, cooldown kind/until, doctor checks, event fields); empty data shows empty-state text.
  - `TestToggleProviderKey`: select second provider, press `t` → fake called with `"provider-2", !enabled`; result message refreshes providers.
  - `TestToggleModelKey`: Models view, select model, press `t` → fake called with provider/model/`!enabled`.
  - `TestClearCooldownKey`: seed doctor message with two cooldowns, Cooldowns view, move cursor, press `c` → fake called with exact `ClearCooldownRequest`; action result shows cleared count.
  - `TestEventsAppendCapAndDisconnect`: feed event msgs beyond 100 → length 100 newest retained; channel-closed msg sets disconnected text; error event sets banner.
  - `TestRefreshAndQuit`: `r` returns refresh command batch; `q` returns `tea.Quit`; error banner clears after successful load.
- [ ] **Step 2: Run** `go test ./internal/llmtui/...` → FAIL.
- [ ] **Step 3: Implement** model/update/views/styles; add architecture rule.
- [ ] **Step 4: Run** `go test -v -race ./internal/llmtui/...`, architecture/external-import tests, `make test`, `make lint`, `make crap`, `gofmt -l .`, `make tidy`. Expected PASS.
- [ ] **Step 5: Commit** `feat(llmtui): add Bubble Tea LLM control dashboard`.

---

### Task 6: `llmcli` Serve Wiring — Control Token, Control API Mount & Copilot Auth Flow

**Files:**
- Create: `internal/llmcli/control.go`, `internal/llmcli/control_test.go`, `internal/llmcli/copilot_auth.go`, `internal/llmcli/copilot_auth_test.go`
- Modify: `internal/llmcli/serve.go`, `internal/llmcli/serve_test.go`, `architecture_test.go` (extend `llmcli` `MayOnlyImport` with `internal/llmcontrol`, `internal/llmclient`, `internal/llmtui`)

**Interfaces:**
- Consumes: Tasks 1–5 packages; existing `newServeRuntime`, `resolveServeAuth`, `wrapServeHandler`, `openStore`, `resolvePaths`, `buildProviders`, `newEngine`.
- Produces:
  - `const controlTokenFilename = "control.token"`; `controlTokenPath(paths Paths) string` = `<ConfigDir>/control.token`; `ensureControlToken(paths Paths, loopback bool, gatewayToken string) (string, error)`: non-loopback or non-empty gateway token returns it unchanged; otherwise generates 32 random bytes hex-prefixed `ct_`, writes atomically via temp file in `ConfigDir` (`0600`), fsync-close, rename, chmod `0600`, returns token.
  - `loadControlToken(opts globalOptions, cfg *llmconfig.Config) (string, error)`: env `VERONICA_GATEWAY_TOKEN` first; else if `cfg.Server.GatewayTokenFile != ""` use `osutil.LoadGatewayToken` (propagate read errors); else read `<config-dir>/control.token` trimmed (error mentioning running `veronica-llm serve` when missing/empty).
  - `newServeRuntime` passes `RuntimeState: store`, `ConfigPath: paths.LLMConfig` to `newEngine`; resolves control token via `ensureControlToken`; builds `llmcontrol.New(llmcontrol.Config{Read: engine, Control: engine, Auth: authFlow, Events: engine, Token: controlToken, Now: time.Now})`; composes a root mux where `/control/v1/` routes to control handler and everything else to `engine.Handler()`; `wrapServeHandler` applies `httpkit.LoopbackGuard` to the composed mux on loopback. `buildServeRuntime` resolves paths once and threads them through.
  - `copilotAuthFlow` implementing `llmdomain.AuthFlowService` (constructor `newCopilotAuthFlow(cfg *llmconfig.Config, store llmdomain.SecretStore) *copilotAuthFlow`, with unexported `newFlow func(clientID string) githubcopilot.DeviceFlow` test seam; default flow uses public transport client `{Timeout: 15s, CheckRedirect: rejectRedirects, Transport: httpkit.NewPublicTransport()}`):
    - `StartCopilotLogin(ctx, providerID)`: provider must exist (`ErrProviderNotFound`), be `githubcopilot` dialect with non-nil `OAuth` and non-empty `client_id` (else `ErrCopilotLoginUnsupported`); calls `flow.Start(ctx)`; returns `CopilotLoginStart` with provider + device fields; maps flow errors to fixed non-leaking error wrapping (no raw response/body).
    - `PollCopilotLogin(ctx, providerID, deviceCode)`: same provider validation; empty deviceCode → `ErrInvalidControlRequest`; calls `flow.Poll(ctx, DeviceLogin{DeviceCode: deviceCode})`; maps `ErrAuthorizationPending` → `CopilotLoginPending`, `ErrSlowDown` → `CopilotLoginSlowDown`, `ErrExpiredToken` → `CopilotLoginExpired`, `ErrAccessDenied` → `CopilotLoginDenied` (all nil error); on success require token prefix `ghu_` or `gho_` (else error), `store.PutSecret(ctx, providerID, pc.Credential.Secret, []byte(token))`, clear token bytes, return `CopilotLoginComplete` with `KeyName`.
- [ ] **Step 1: Write failing tests:**
  - `control_test.go`: `TestEnsureControlToken` (loopback/no gateway generates a fresh token, writes `control.token` mode `0600` whose trimmed content equals the returned token; gateway token returns unchanged and writes no file; non-loopback returns gateway token; unwritable config dir errors), `TestLoadControlTokenPriority` (env wins; gateway_token_file next; control.token fallback; missing file error mentions `serve`; unreadable gateway token file propagates), `TestControlMuxRoutes` (status with token 200 / without 401; engine path `/healthz` still works).
  - `copilot_auth_test.go`: `TestCopilotStartPollStatuses` with fake `newFlow` backed by httptest device/token endpoints: start returns device fields; poll pending/slow_down/expired/denied map statuses with nil error; complete stores secret (`store.GetSecret` equals token, no token in error/status fields) and returns key name; `TestCopilotAuthValidation` (unknown provider `ErrProviderNotFound`, anthropiccompat/opencodego or missing oauth `ErrCopilotLoginUnsupported`, empty device code `ErrInvalidControlRequest`, unexpected token prefix rejected and not stored); `TestCopilotFlowUsesOAuthClientID` (config client_id passed to flow factory).
  - `serve_test.go`: `TestServeRuntimeControlAPIE2E` (temp config dir with `llm.yaml` + fake upstream; loopback `serve` runtime; `control.token` exists mode `0600`; status 200 with bearer token from file, 401 without; `/healthz` unauthenticated still 200 on loopback; toggle provider off via POST → `/v1/models` excludes it, toggle on → returns; run `/v1/messages` then connect `/control/v1/events` and assert content-free event arrives; `LoopbackGuard` rejects `Host: evil.com` on `/control/v1/status` with 403); `TestServeRuntimeNonLoopbackControlUsesGatewayToken` (addr `0.0.0.0:0` + `VERONICA_GATEWAY_TOKEN`; control token = gateway token; no `control.token` file required/created).
  - Update existing serve tests for any signature changes; keep auth/cooldown tests passing.
- [ ] **Step 2: Run** `go test ./internal/llmcli/...` → FAIL.
- [ ] **Step 3: Implement** control wiring and auth flow; update architecture rule.
- [ ] **Step 4: Run** `go test -v -race ./internal/llmcli/...`, architecture/external-import tests, `make test`, `make lint`, `make crap`, `gofmt -l .`, `make tidy`. Expected PASS.
- [ ] **Step 5: Commit** `feat(llmcli): mount control API with loopback control token and copilot auth flow`.

---

### Task 7: `token` and `cooldown` CLI Commands (Offline Store Access)

**Files:**
- Create: `internal/llmcli/token.go`, `internal/llmcli/token_test.go`, `internal/llmcli/cooldown.go`, `internal/llmcli/cooldown_test.go`
- Modify: `internal/llmcli/root.go` (register `newTokenCmd`, `newCooldownCmd`)

**Interfaces:**
- Consumes: existing `openStore`, `resolvePaths`, `llmconfig.Load`, `llmdomain.ZoneTokenStore` (`CreateZoneToken`, `ListZoneTokens`, `RevokeZoneToken`), `llmdomain.CooldownStore` (`ListCooldowns`, `ClearCooldown`), `llmdomain.DigestToken`-style SHA-256 hash.
- Produces:
  - `veronica-llm token create <zone> [--label <label>]`: loads `llm.yaml` and requires `<zone>` to be a configured zone (unknown/invalid zone error); generates raw token `vt_` + 32 random bytes base64.RawURLEncoding; SHA-256 hash stored via `store.CreateZoneToken(ctx, zone, hash[:], label, time.Now())`; prints to stdout exactly:
    ```
    created zone token <id>
    zone: <zone>
    label: <label>
    token: <raw>
    ```
    (message states the token is shown once); never prints raw token to stderr or logs.
  - `veronica-llm token list`: table `ID\tZONE\tLABEL\tCREATED_AT\tREVOKED_AT`; revoked shows RFC3339 time or `no`; `no zone tokens` when empty.
  - `veronica-llm token revoke <id>`: calls `RevokeZoneToken(ctx, id, time.Now())`; not found → error containing `token not found` (`errors.Is` preserved through `%w`); prints `revoked zone token <id>`.
  - `veronica-llm cooldown list`: active cooldowns at `time.Now()`; table `ZONE\tPROVIDER\tMODEL\tKIND\tREASON\tUNTIL\tTOKEN_DIGEST`; empty model shown as `*`; `no active cooldowns` when empty.
  - `veronica-llm cooldown clear <scope> [--token-digest <digest>]`: scope is `<zone>/<provider>` or `<zone>/<provider>/<model...>` (split first two `/`, rest is model); validates non-empty zone/provider and `Zone.Validate()`; lists active cooldowns, filters zone + provider + optional exact model + optional exact token digest; for each match calls `store.ClearCooldown` with the matching row's exact `CooldownQuery`; prints `cleared N cooldown(s)`; invalid scope error; zero matches prints `cleared 0 cooldown(s)`.
- [ ] **Step 1: Write failing tests** (execute `NewRootCmd("test").SetArgs(...)` with `SetOut`/`SetErr` buffers, `t.TempDir()` config dir, key-file keystore or testing in-memory keystore matching `secret_test.go` patterns):
  - `TestTokenCreateListRevoke`: create writes token matching `vt_...` and stdout has token once; `store.LookupZoneToken(ctx, sha256(raw))` finds it with zone/label; list shows id/zone/label and does NOT contain raw token; revoke marks revoked (lookup returns `ErrTokenNotFound`); revoke unknown id errors containing `token not found`.
  - `TestTokenCreateRejectsUnknownOrInvalidZone`: config zones only `work`; `token create personal` fails; invalid zone name fails; missing config fails.
  - `TestCooldownListAndClear`: seed store with provider-wide rate-limit row, model-scoped row, another provider row; list shows rows (`*` for empty model) and hides nothing; clear `<zone>/<provider>` removes both rows for provider and leaves other provider; clear `<zone>/<provider>/<model>` removes only that model row; `--token-digest` filters; malformed scope `<zone>` errors; second clear prints `cleared 0 cooldown(s)`.
- [ ] **Step 2: Run** `go test ./internal/llmcli/...` → FAIL.
- [ ] **Step 3: Implement** commands; register in `root.go`.
- [ ] **Step 4: Run** `go test -v -race ./internal/llmcli/...`, architecture/external-import tests, `make test`, `make lint`, `make crap`, `gofmt -l .`, `make tidy`. Expected PASS.
- [ ] **Step 5: Commit** `feat(llmcli): add token and cooldown management commands`.

---

### Task 8: `doctor`, `login copilot`, and `tui` CLI Commands

**Files:**
- Create: `internal/llmcli/doctor.go`, `internal/llmcli/doctor_test.go`, `internal/llmcli/login.go`, `internal/llmcli/login_test.go`, `internal/llmcli/tui.go`, `internal/llmcli/tui_test.go`
- Modify: `internal/llmcli/root.go` (register `newDoctorCmd`, `newLoginCmd`, `newTUICmd`)

**Interfaces:**
- Consumes: Tasks 1, 4, 5, 6 (`copilotAuthFlow`, `loadControlToken`), `llmstore.Store`, `llmconfig.Load`, `llmclient.New`, `llmtui.NewModel`, `osutil.OpenBrowser`, `tea.NewProgram`.
- Produces:
  - `veronica-llm doctor`: loads `llm.yaml`; opens store/keystore; builds `llmdomain.DoctorReport` with `ConfigPath`, `LLM`, `KeyStore`, `DB`, `LogWriteFailures`, zones, providers, active cooldowns, checks (`config`, `llm`, `keystore`, `db`, `request_logs`, `cooldowns`), `Healthy`; prints a readable table/check list with a final `healthy: yes|no` line; returns non-nil error when unhealthy (store open failure still prints an unhealthy report-shaped error before returning non-nil); exit code 1 via command error. Never prints secrets.
  - `veronica-llm login copilot [--provider <id>]`: loads config; opens store; selects provider: `--provider` must be a `githubcopilot` provider with `oauth.client_id` configured; without flag requires exactly one such provider (zero → error explaining `oauth.client_id` is required in `llm.yaml`; multiple → error listing IDs); uses `copilotAuthFlow`; prints `Open <verification_uri> and enter code <user_code>` to stdout; attempts `osutil.OpenBrowser(ctx, verificationURI)` through injectable seam; polls with injectable wait seam; interval default 5s when `Interval <= 0`, `slow_down` adds 5s; on `pending` continues; on `complete` prints `copilot login complete for provider <id>`; `expired`/`denied` return error; raw token never printed; context cancellation stops polling and returns ctx error. Structure for tests: `type loginDeps struct { cfg *llmconfig.Config; store *llmstore.Store; flow *copilotAuthFlow; openBrowser func(ctx context.Context, targetURL string) error; wait func(ctx context.Context, d time.Duration) error }`; `runCopilotLogin(ctx context.Context, deps loginDeps, providerID string, out io.Writer) error`.
  - `veronica-llm tui`: loads config; resolves client base URL via `tuiBaseURL(cfg.Server.Addr) (string, error)`: `http://127.0.0.1:<port>` when host is empty/`0.0.0.0`/`::`/`127.0.0.1`/`localhost`, otherwise `http://<host>:<port>`; loads control token via `loadControlToken`, builds `llmclient.New`, `llmtui.NewModel(Deps{Read, Control, Events})`, runs `tea.NewProgram(model).Run()`; injectable `runTUI` seam (default runs the real program) for tests; error when config missing, token missing, or client config invalid.
- [ ] **Step 1: Write failing tests:**
  - `doctor_test.go`: `TestDoctorHealthyReport` (temp config + store; output contains `healthy: yes`, `llm`, `keystore`, `db`, `zones`, `providers`; returns nil); `TestDoctorUnhealthyOnStoreFailure` (config pointing at DB with key-file mismatch/corrupt DB → returns error and output indicates unhealthy/db error; no secret values printed); `TestDoctorShowsCooldownWarningAndTokenCounts` (seed cooldown + zone token; report shows counts and healthy remains yes with warn).
  - `login_test.go`: `TestLoginCopilotHappyPath` (inject fake device flow factory + fake sleep recording wait durations + fake browser; sequence pending → slow_down → complete; assert interval starts at configured value, slow_down increases next wait by +5s, browser called with verification URI, final stdout has completion line, store secret equals issued token, token never appears in stdout/stderr); `TestLoginCopilotProviderSelection` (missing `oauth.client_id` error; multiple providers require `--provider`; `--provider` picks correct; `--provider` with non-copilot errors); `TestLoginCopilotExpiredAndDenied` (errors, secret not stored); `TestLoginCopilotContextCanceled` stops polling.
  - `tui_test.go`: `TestTUIBaseURLAndClientConfig` (wildcard/empty/localhost addrs map to `http://127.0.0.1:<port>`; explicit host preserved; invalid addr error; token resolution env/file; missing config/token errors); `TestRootCmdIncludesSlice4Commands` (root has `token`, `cooldown`, `doctor`, `login`, `tui`, `secret`, `serve`, `version`; `login` has `copilot` subcommand with `--provider`); `TestRunTUIInvokesProgram` (inject `runTUI` seam, assert model built with services and runner error propagated).
- [ ] **Step 2: Run** `go test ./internal/llmcli/...` → FAIL.
- [ ] **Step 3: Implement** commands; register in `root.go`; keep existing command tests passing.
- [ ] **Step 4: Run full gates** `go test -v -race ./internal/llmcli/... ./cmd/veronica-llm/...`, `go test -run 'TestArchitecture|TestExternalImports' .`, `make test`, `make crap`, `make lint`, `gofmt -l .`, `make tidy`. Expected PASS.
- [ ] **Step 5: Commit** `feat(llmcli): add doctor, copilot login and tui commands`.

---

## Self-Review Notes

- Spec coverage: `/control/v1/*` endpoints (Task 3), control token file + loopback/non-loopback auth (Task 6), `llmclient` (Task 4), `llmtui` (Task 5), `login copilot` + `token` + `cooldown` + `doctor` + `tui` CLI (Tasks 7–8), runtime toggles + events (Task 2), service interfaces/DTOs (Task 1). Provider metadata update stays for Slice 5 `llmmeta` (no endpoint listed in spec for it). No migration v2.
- Type consistency: all DTO names, sentinels, scope constants, method signatures, and endpoint bodies are defined in Task 1 and reused verbatim in Tasks 2–8.
- Tests pin every Review Focus line: auth bypass (Tasks 3, 6), toggle enforcement (Tasks 2, 6), leakage (Tasks 3, 6, 7, 8), event stream safety (Tasks 2, 3, 4), offline CLI (Tasks 6, 7, 8).
