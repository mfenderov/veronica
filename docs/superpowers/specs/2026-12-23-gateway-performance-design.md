# Gateway Performance — Design (2026-12-23)

Status: **draft for review** — no code until approved.
Implementation follows via `writing-plans` + TDD.

## 1. Context

Veronica must be blazing fast in everything the gateway itself controls. Downstream
IO (Slack/Jira/Parallel network calls, Python/Node MCP children) is outside our
control; the gateway's own startup and per-call overhead are not.

Observed today:
- **Cold start is sequential.** `mountAllModules` loops modules one at a time,
  waiting on each child spawn or HTTP handshake. A restart took roughly 20 s to
  become ready with 10 active modules; the sum of per-module start times is the
  problem, not any single module.
- **Per-call path is thin but carries avoidable work.** Request path is HTTP →
  mcp-go → registry map lookup → one downstream RPC. In discovery mode
  `veronica_call_tool` first JSON-marshals and unmarshals the whole argument
  object (`json.Marshal(args)` + `json.Unmarshal`), then the downstream result
  content is JSON-marshaled in `toToolContent` and JSON-unmarshaled again in
  `toMCPContent` (double content round trip), and each trace allocates a
  crypto/rand ID.
- **No benchmark harness exists**, so "fast" is unmeasured.

## 2. Goals / Non-goals

Goals:
- **Parallel module startup**: mount enabled modules concurrently; daemon ready in
  roughly the slowest single module instead of the sum. Target: ready < 5 s for
  the current 10 modules (from ~20 s).
- **Repeatable benchmarks**: Go benchmarks + `make bench` for gateway-added
  overhead — registry dispatch, discovery search, proxied tool call over the
  upstream transport, tools/list, content conversion. Baseline recorded before
  optimization.
- **Remove measurable gateway hot-path overhead**: target gateway-added
  per-call overhead < 1 ms, search < 1 ms.
- Behavior, protocol output, discovery mode, and configuration stay unchanged.

Non-goals:
- No optimization of downstream IO or child runtimes.
- No result caching, no SQLite, no new external dependencies.
- No listen-before-mount (clients keep getting the full catalog at first connect;
  out of scope).
- No diff-based tool re-registration or other catalog-sync work unless the new
  benchmarks show it matters.

## 3. Approaches considered

- A. Speculative micro-optimizations without measurement — rejected; risk spending
  effort on noise and proving nothing.
- B. Parallel startup only — rejected; one-time win, per-call gateway overhead
  stays unmeasured.
- C. Measure-first benchmark harness + parallel startup + profile/benchmark-guided
  hot-path optimizations — chosen.

## 4. Locked decisions

- **Benchmarks**: Go `testing.B` benchmarks (stdlib only) + `make bench` target.
  Baselines captured before changes; after-numbers recorded for every optimization.
  Targets: gateway-ready < 5 s, per-call gateway overhead < 1 ms, search < 1 ms.
- **Parallel startup**: `mountAllModules` mounts enabled modules concurrently and
  waits for all; failures stay per-module (`RegisterError`) with no fail-fast
  change; log lines are emitted deterministically (sorted by module name) after
  all mounts finish. `mountSingleModule` keeps its existing behavior for callers
  and tests.
- **Hot-path optimizations in scope** (each justified by before/after benchmark):
  1. Remove the `json.Marshal`/`json.Unmarshal` argument round trip in the
     discovery handlers (`handleSearchTools`, `handleCallTool`), decoding from the
     `map[string]any` arguments directly with a JSON fallback for non-map inputs.
  2. Avoid the second JSON round trip of result content blocks: add an opaque
     `Native any` (`json:"-"`) field to `domain.ToolContent`; `toToolContent`
     stores the `mcp.Content`, `toMCPContent` returns it directly when present,
     keeping the Raw/flattened fallback unchanged. JSON shape is unchanged.
  3. Cheap trace IDs: replace per-trace `crypto/rand` with a fast in-process
     unique ID (atomic sequence), format stays an opaque string.
  4. Tuned downstream HTTP transport pooling: use a shared cloned
     `http.DefaultTransport` with higher idle limits
     (`MaxIdleConnsPerHost`, `MaxIdleConns`) instead of raw `DefaultTransport`
     (default per-host idle limit is 2).
- **Constraints**: zero new dependencies; clean architecture import rules intact
  (`domain` stays stdlib-only; `Native any` is opaque to domain); full gates green
  (`make test`, `make lint`, `make crap`, `make tidy`, `make bench`).

## 5. Benchmark harness

- `internal/registry`: `BenchmarkRegistryCallTool` — routing + trace overhead with
  a stub downstream client.
- `internal/meta`: `BenchmarkSearchTools` — ~160-tool fixture, cached snapshot,
  representative queries.
- `internal/transport`: `BenchmarkUpstreamProxyCall` — real streamable HTTP client
  against `httptest` server + `UpstreamServer` + stub downstream (gateway-added
  overhead per proxy call); `BenchmarkContentConversion` — large-text content
  through `toToolContent`/`toMCPContent`.
- `cmd/veronica`: parallel-mount concurrency test (blocking fake factory with
  channels, no sleeps) plus live cold-start timing before/after.
- `Makefile`: `bench` target running `go test -run '^$' -bench . -benchmem ./...`.

## 6. Parallel startup

- `mountAllModules` sorts enabled module configs by name, launches one goroutine
  per module, waits with `sync.WaitGroup`, then logs warnings/mounts in sorted
  order.
- Shared helper performs start + register + `RegisterError` on failure without
  logging; `mountSingleModule` wraps it with the existing log behavior.
- Registry, OAuth store, and factory are already concurrency-safe; race detector
  covers concurrent mounting.
- New test `TestMountAllModulesConcurrent` (blocking fake factory) proves modules
  start concurrently; sequential mounting would fail it.

## 7. Code placement

- `cmd/veronica/main.go` + `main_test.go`: parallel `mountAllModules`, argument
  decoding helpers for discovery handlers.
- `internal/meta/discovery.go` (+ tests): handler arg helpers if they live in meta
  (final placement in plan).
- `internal/domain/interfaces.go`: `ToolContent.Native any` (`json:"-"`).
- `internal/transport/downstream.go`, `upstream.go` (+ tests/benchmarks):
  content fast path, tuned HTTP transport.
- `internal/registry/traces.go` (+ tests): fast trace ID.
- `internal/registry`, `internal/meta`, `internal/transport` benchmarks.
- `Makefile`: `bench` target.
- `README.md` / `AGENTS.md`: document `make bench` and parallel startup if needed.

## 8. Quality gates

- Benchmarks added first, baseline recorded.
- TDD for behavior; `make test` (race + shuffle), `make lint`, `make crap`
  (CRAP ≤ 10), `make tidy`, `make bench` all green.
