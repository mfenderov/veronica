# Gateway Performance Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Make the gateway itself blazingly fast: parallel module startup, a reproducible benchmark harness with recorded baselines, and benchmark-justified removal of avoidable per-call overhead.

**Architecture:** Startup mounts enabled modules concurrently with `sync.WaitGroup.Go`, registers each under the existing registry locks, and logs determinants after all settle. A stdlib-only benchmark suite (`testing.B.Loop`, `-benchmem`) captures baseline and after numbers. Hot-path fixes remove argument re-encoding, the second content JSON round trip, crypto/rand trace IDs, and low HTTP idle-connection caps.

**Tech Stack:** Go 1.26, stdlib only (no new dependencies), mcp-go v1.3.0.

**Spec:** `docs/superpowers/specs/2026-12-23-gateway-performance-design.md`

## Global Constraints

- No new dependencies; `domain` stays stdlib-only. No behavior or protocol output changes.
- Targets: gateway ready < 5 s for current ~10 modules; gateway-added per-call overhead < 1 ms; discovery search < 1 ms.
- Go best practices: benchmarks use `b.Loop()` (Go 1.24+), `b.ReportAllocs()`, `b.Context()`, setup outside the loop, consumed results, and `-benchmem`. Concurrency uses `sync.WaitGroup.Go` (Go 1.25+); sorting uses `slices.Sort` / `maps.Keys` helpers. No `time.Sleep` in tests; `t.Context()`; goroutines in tests are unblocked via channels/context on failure (no goroutine leaks).
- Quality gates: TDD; `make test` (race + shuffle), `make lint`, `make crap` (CRAP ≤ 10 for every non-test function), `make tidy`, `make bench` all pass.
- Test rules from `.golangci.yml`: no `context.Background()`/`TODO()`, no `os.MkdirTemp`/`os.Setenv`/`os.Chdir`, no `time.Sleep`, no `fmt.Print*` in `_test.go`.

## Review Focus

- **Parallel mount with disabled/empty modules or partial failures:** disabled modules are skipped; a failing module becomes error-state without blocking or dropping successful ones. Test in Task 2.
- **Concurrency data race during startup:** concurrent `Register` writes to per-index result slices and reads after `Wait`; deterministic sorted log order. Covered by Task 2 test under `-race`.
- **Content `Native` fast path:** wire output unchanged for rich blocks; wrong-typed `Native` falls back to Raw/flattened reconstruction; JSON serialization omits `Native`. Tests in Task 4.
- **Argument decoding edges:** nil args, non-map fallback (struct), wrong types, missing fields, JSON `float64`/`int` limits. Tests in Task 3.
- **Trace ID uniqueness under concurrency and benchmark integrity:** atomic IDs unique across goroutines; benchmark results consumed, setup outside loops. Tests in Task 5 and Tasks 1/7.

---

### Task 1: Benchmark harness and `make bench`

**Files:**
- Create: `internal/registry/bench_test.go`
- Create: `internal/meta/discovery_bench_test.go`
- Modify: `internal/meta/discovery_test.go` (helper signature `testing.TB`)
- Create: `internal/transport/bench_test.go`
- Create: `internal/transport/content_bench_test.go`
- Create: `cmd/veronica/bench_test.go`
- Modify: `Makefile`

**Interfaces:**
- Produces: `make bench` target; benchmarks `BenchmarkRegistryCallTool`, `BenchmarkSearchTools`, `BenchmarkUpstreamProxyCall`, `BenchmarkUpstreamToolsList`, `BenchmarkContentConversion`, `BenchmarkHandleCallTool`, `BenchmarkHandleSearchTools`.

- [ ] **Step 1: Write the benchmarks and Makefile target**

`internal/registry/bench_test.go` (package `registry_test`):

```go
package registry_test

import (
	"context"
	"testing"

	"github.com/mfenderov/veronica/internal/domain"
	"github.com/mfenderov/veronica/internal/registry"
)

type perfBenchClient struct{}

func (perfBenchClient) Start(context.Context) error { return nil }
func (perfBenchClient) Stop(context.Context) error  { return nil }
func (perfBenchClient) ListTools(context.Context) ([]domain.Tool, error) {
	return []domain.Tool{{Name: "echo", Description: "echo tool"}}, nil
}
func (perfBenchClient) CallTool(context.Context, domain.ToolCall) (domain.ToolResult, error) {
	return domain.ToolResult{Content: []domain.ToolContent{{Type: domain.ContentTypeText, Text: "ok"}}}, nil
}
func (perfBenchClient) Status() domain.ModuleStatus { return domain.StatusActive }

func BenchmarkRegistryCallTool(b *testing.B) {
	reg := registry.New()
	mod := domain.NewModule(domain.ModuleConfig{Name: "bench", Transport: domain.TransportStdio, Command: "/bin/bench"})
	if err := reg.Register(mod, perfBenchClient{}); err != nil {
		b.Fatalf("Register failed: %v", err)
	}
	call := domain.ToolCall{ToolName: "bench_echo", Arguments: map[string]any{"msg": "hi"}}
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := reg.CallTool(ctx, call); err != nil {
			b.Fatalf("CallTool failed: %v", err)
		}
	}
}
```

`internal/meta/discovery_bench_test.go` (package `meta_test`, reuses `discoveryClient` and `registerModule` from `discovery_test.go`):

```go
package meta_test

import (
	"fmt"
	"testing"

	"github.com/mfenderov/veronica/internal/domain"
	"github.com/mfenderov/veronica/internal/meta"
	"github.com/mfenderov/veronica/internal/registry"
)

func BenchmarkSearchTools(b *testing.B) {
	reg := registry.New()
	modules := []string{"slack", "atlassian", "honeycomb", "parallel", "chrome-devtools", "shopify-dev", "markitdown", "duckduckgo", "context7", "mark42"}
	descriptions := []string{
		"Searches for messages and files in Slack channels",
		"Search Jira issues and Confluence pages by query",
		"Run a query against a Honeycomb dataset and return results",
		"Search the web and return relevant excerpts",
		"Take a browser snapshot and interact with page elements",
		"Search documentation chunks for the storefront platform",
		"Convert a document or URL to markdown",
		"Search DuckDuckGo for web results",
		"Query library documentation for a package",
		"Recall nodes from the knowledge graph",
	}
	for mi, mod := range modules {
		tools := make([]domain.Tool, 0, 16)
		for i := 0; i < 16; i++ {
			tools = append(tools, domain.Tool{
				Name:        fmt.Sprintf("tool_%d_%d", mi, i),
				Description: descriptions[mi] + " with extra details and sample parameter guidance",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"query": map[string]any{"type": "string", "description": "search query"},
						"limit": map[string]any{"type": "integer", "description": "maximum results"},
					},
					"required": []string{"query"},
				},
			})
		}
		registerModule(b, reg, mod, tools...)
	}
	h := meta.NewHandler(reg, nil, nil)
	if _, err := h.SearchTools(b.Context(), "search slack messages", 5); err != nil {
		b.Fatalf("warm SearchTools failed: %v", err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := h.SearchTools(b.Context(), "search slack messages", 5); err != nil {
			b.Fatalf("SearchTools failed: %v", err)
		}
	}
}
```

Change `registerModule` in `internal/meta/discovery_test.go` from `t *testing.T` to `t testing.TB` so the benchmark can reuse it.

`internal/transport/bench_test.go` (package `transport_test`, reuses `stubDownstreamClient` from `upstream_test.go`):

```go
package transport_test

import (
	"fmt"
	"testing"

	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mfenderov/veronica/internal/domain"
	"github.com/mfenderov/veronica/internal/registry"
	"github.com/mfenderov/veronica/internal/transport"
	"net/http/httptest"
)

func newBenchGatewayClient(b *testing.B, modName string, tools []domain.Tool) *mcpclient.Client {
	b.Helper()
	reg := registry.New()
	upstream := transport.NewUpstreamServer(reg)
	mod := domain.NewModule(domain.ModuleConfig{Name: modName, Transport: domain.TransportStdio, Command: "/bin/" + modName})
	if err := reg.Register(mod, &stubDownstreamClient{tools: tools}); err != nil {
		b.Fatalf("Register failed: %v", err)
	}
	srv := httptest.NewServer(upstream.Handler())
	b.Cleanup(srv.Close)
	cli, err := mcpclient.NewStreamableHttpClient(srv.URL + "/mcp")
	if err != nil {
		b.Fatalf("NewStreamableHttpClient failed: %v", err)
	}
	if err := cli.Start(b.Context()); err != nil {
		b.Fatalf("Start failed: %v", err)
	}
	b.Cleanup(func() { _ = cli.Close() })
	if _, err := cli.Initialize(b.Context(), mcp.InitializeRequest{
		Params: mcp.InitializeParams{ClientInfo: mcp.Implementation{Name: "bench", Version: "1.0"}},
	}); err != nil {
		b.Fatalf("Initialize failed: %v", err)
	}
	return cli
}

func BenchmarkUpstreamProxyCall(b *testing.B) {
	cli := newBenchGatewayClient(b, "bench", []domain.Tool{{Name: "echo", Description: "echo tool"}})
	req := mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "bench_echo", Arguments: map[string]any{"msg": "hi"}}}
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		res, err := cli.CallTool(ctx, req)
		if err != nil || res.IsError {
			b.Fatalf("CallTool failed: %v %+v", err, res)
		}
	}
}

func BenchmarkUpstreamToolsList(b *testing.B) {
	tools := make([]domain.Tool, 0, 160)
	for i := 0; i < 160; i++ {
		tools = append(tools, domain.Tool{
			Name:        fmt.Sprintf("tool_%d", i),
			Description: "benchmark tool with a description and parameter schema",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}},
		})
	}
	cli := newBenchGatewayClient(b, "bench", tools)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := cli.ListTools(ctx, mcp.ListToolsRequest{}); err != nil {
			b.Fatalf("ListTools failed: %v", err)
		}
	}
}
```

`internal/transport/content_bench_test.go` (package `transport` — internal access to unexported conversions):

```go
package transport

import (
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
)

func BenchmarkContentConversion(b *testing.B) {
	content := mcp.TextContent{Type: "text", Text: strings.Repeat("x", 64*1024)}
	b.ReportAllocs()
	for b.Loop() {
		converted := toToolContent(content)
		if converted.Text == "" {
			b.Fatal("conversion dropped text")
		}
		back := toMCPContent(converted)
		if _, ok := back.(mcp.TextContent); !ok {
			b.Fatalf("unexpected content type %T", back)
		}
	}
}
```

`cmd/veronica/bench_test.go` (package `main`, reuses `cmdStubClient` from `main_test.go`):

```go
package main

import (
	"strings"
	"testing"

	"github.com/mfenderov/veronica/internal/domain"
	"github.com/mfenderov/veronica/internal/meta"
	"github.com/mfenderov/veronica/internal/registry"
)

func newBenchDiscoveryHandler(b *testing.B) (*meta.Handler, map[string]any) {
	b.Helper()
	reg := registry.New()
	mod := domain.NewModule(domain.ModuleConfig{Name: "bench", Transport: domain.TransportStdio, Command: "/bin/bench"})
	if err := reg.Register(mod, &cmdStubClient{tools: []domain.Tool{{Name: "echo", Description: "echo tool"}}}); err != nil {
		b.Fatalf("Register failed: %v", err)
	}
	h := meta.NewHandler(reg, nil, nil)
	args := map[string]any{
		"name":      "bench_echo",
		"arguments": map[string]any{"msg": strings.Repeat("x", 1024)},
	}
	return h, args
}

func BenchmarkHandleCallTool(b *testing.B) {
	h, args := newBenchDiscoveryHandler(b)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		res, err := handleCallTool(ctx, h, args)
		if err != nil || res.IsError {
			b.Fatalf("handleCallTool failed: %v %+v", err, res)
		}
	}
}

func BenchmarkHandleSearchTools(b *testing.B) {
	h, _ := newBenchDiscoveryHandler(b)
	args := map[string]any{"query": "echo", "limit": 5}
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		res, err := handleSearchTools(ctx, h, args)
		if err != nil || res.IsError {
			b.Fatalf("handleSearchTools failed: %v %+v", err, res)
		}
	}
}
```

`Makefile`: add `bench` to `.PHONY` and add:

```make
bench:
	go test -run='^$$' -bench=. -benchmem -count=1 ./...
```

- [ ] **Step 2: Run the benchmarks to validate compilation and record baselines**

Run: `make bench`
Expected: every benchmark runs (`BenchmarkRegistryCallTool`, `BenchmarkSearchTools`, `BenchmarkUpstreamProxyCall`, `BenchmarkUpstreamToolsList`, `BenchmarkContentConversion`, `BenchmarkHandleCallTool`, `BenchmarkHandleSearchTools`) with `ns/op`, `B/op`, `allocs/op` lines; no failures.

Record the baseline numbers in your report (copy the benchmark output).

- [ ] **Step 3: Run full gates**

Run: `make test` then `make lint` then `make crap` then `make tidy`
Expected: all green.

- [ ] **Step 4: Commit**

```bash
git add internal/registry/bench_test.go internal/meta/discovery_bench_test.go internal/meta/discovery_test.go internal/transport/bench_test.go internal/transport/content_bench_test.go cmd/veronica/bench_test.go Makefile
git commit -m "test: add gateway performance benchmarks and bench target"
```

---

### Task 2: Parallel module startup

**Files:**
- Modify: `cmd/veronica/main.go`
- Modify: `cmd/veronica/main_test.go`

**Interfaces:**
- Produces:
  - `func mountAllModules(ctx context.Context, cfg *config.Config, factory meta.ClientFactory, reg *registry.Registry, quiet bool)`
  - `func mountSingleModule(ctx context.Context, modCfg domain.ModuleConfig, factory meta.ClientFactory, reg *registry.Registry, quiet bool)`
  - `func mountModule(ctx context.Context, modCfg domain.ModuleConfig, factory meta.ClientFactory, reg *registry.Registry) (int, error)`
  - `func enabledModule(modCfg domain.ModuleConfig) bool`
  - `func startModuleClient(ctx context.Context, modCfg domain.ModuleConfig, factory meta.ClientFactory) (domain.DownstreamClient, error)`

- [ ] **Step 1: Write the failing tests**

Add to `cmd/veronica/main_test.go`:

```go
type gatedMountClient struct {
	name    string
	started chan<- string
	release <-chan struct{}
}

func (c *gatedMountClient) Start(ctx context.Context) error {
	c.started <- c.name
	select {
	case <-c.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (c *gatedMountClient) Stop(context.Context) error { return nil }
func (c *gatedMountClient) ListTools(context.Context) ([]domain.Tool, error) {
	return []domain.Tool{{Name: "echo"}}, nil
}
func (c *gatedMountClient) CallTool(context.Context, domain.ToolCall) (domain.ToolResult, error) {
	return transport.ResultText("ok"), nil
}
func (c *gatedMountClient) Status() domain.ModuleStatus { return domain.StatusActive }

type failingMountClient struct{ err error }

func (c *failingMountClient) Start(context.Context) error { return c.err }
func (c *failingMountClient) Stop(context.Context) error  { return nil }
func (c *failingMountClient) ListTools(context.Context) ([]domain.Tool, error) {
	return nil, c.err
}
func (c *failingMountClient) CallTool(context.Context, domain.ToolCall) (domain.ToolResult, error) {
	return domain.ToolResult{}, c.err
}
func (c *failingMountClient) Status() domain.ModuleStatus { return domain.StatusError }

type mountTestFactory struct {
	started chan<- string
	release <-chan struct{}
	fail    map[string]error
}

func (f *mountTestFactory) CreateClient(_ context.Context, cfg domain.ModuleConfig) (domain.DownstreamClient, error) {
	if err := f.fail[cfg.Name]; err != nil {
		return &failingMountClient{err: err}, nil
	}
	return &gatedMountClient{name: cfg.Name, started: f.started, release: f.release}, nil
}

func TestMountAllModulesConcurrent(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	cfg := config.DefaultConfig()
	for _, name := range []string{"alpha", "beta", "gamma"} {
		cfg.AddModule(domain.ModuleConfig{Name: name, Transport: domain.TransportStdio, Command: "/bin/" + name})
	}
	cfg.AddModule(domain.ModuleConfig{Name: "off", Transport: domain.TransportStdio, Command: "/bin/off", Disabled: true})

	started := make(chan string, 3)
	release := make(chan struct{})
	factory := &mountTestFactory{started: started, release: release}
	reg := registry.New()

	done := make(chan struct{})
	go func() {
		mountAllModules(ctx, cfg, factory, reg, true)
		close(done)
	}()

	seen := make(map[string]bool)
	for len(seen) < 3 {
		select {
		case name := <-started:
			seen[name] = true
		case <-ctx.Done():
			close(release)
			t.Fatalf("expected 3 modules to start concurrently, saw %v", seen)
		}
	}
	close(release)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("mountAllModules did not finish after release")
	}

	if len(reg.ListModules()) != 3 {
		t.Fatalf("expected 3 registered modules, got %d", len(reg.ListModules()))
	}
	for _, mod := range reg.ListModules() {
		if mod.Status != domain.StatusActive {
			t.Fatalf("expected %s active, got %s", mod.Name, mod.Status)
		}
	}
}

func TestMountAllModulesPartialFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	cfg := config.DefaultConfig()
	cfg.AddModule(domain.ModuleConfig{Name: "good", Transport: domain.TransportStdio, Command: "/bin/good"})
	cfg.AddModule(domain.ModuleConfig{Name: "bad", Transport: domain.TransportStdio, Command: "/bin/bad"})

	started := make(chan string, 1)
	release := make(chan struct{})
	factory := &mountTestFactory{
		started: started,
		release: release,
		fail:    map[string]error{"bad": errors.New("boom")},
	}
	reg := registry.New()

	done := make(chan struct{})
	go func() {
		mountAllModules(ctx, cfg, factory, reg, true)
		close(done)
	}()

	select {
	case name := <-started:
		if name != "good" {
			t.Fatalf("unexpected started module %q", name)
		}
	case <-ctx.Done():
		t.Fatal("good module did not start")
	}
	close(release)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("mountAllModules did not finish after release")
	}

	modules := reg.ListModules()
	if len(modules) != 2 {
		t.Fatalf("expected 2 registered modules, got %d", len(modules))
	}
	byName := map[string]domain.ModuleStatus{}
	for _, mod := range modules {
		byName[mod.Name] = mod.Status
	}
	if byName["good"] != domain.StatusActive || byName["bad"] != domain.StatusError {
		t.Fatalf("expected good active and bad error, got %v", byName)
	}
}
```

(`errors` is already imported in `main_test.go`; add it only if missing.)

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./cmd/veronica/ -run 'TestMountAllModules' -v`
Expected: FAIL / compile error: `mountAllModules` expects `*downstreamFactory`, not `*mountTestFactory` (or sequential timeout).

- [ ] **Step 3: Implement concurrent mounting**

In `cmd/veronica/main.go`:
- Change the factory parameter of `mountAllModules`, `mountSingleModule`, and `startModuleClient` to `meta.ClientFactory`.
- Add:

```go
func enabledModule(modCfg domain.ModuleConfig) bool {
	return !modCfg.Disabled && strings.TrimSpace(modCfg.Name) != ""
}
```

- Add `mountModule`:

```go
func mountModule(ctx context.Context, modCfg domain.ModuleConfig, factory meta.ClientFactory, reg *registry.Registry) (int, error) {
	mod := domain.NewModule(modCfg)
	cli, err := startModuleClient(ctx, modCfg, factory)
	if err != nil {
		reg.RegisterError(mod, err)
		return 0, err
	}
	if err := reg.Register(mod, cli); err != nil {
		reg.RegisterError(mod, err)
		return 0, fmt.Errorf("register %s: %w", modCfg.Name, err)
	}
	return len(mod.Tools), nil
}
```

- Rewrite `mountSingleModule` to keep its current logging behavior:

```go
func mountSingleModule(ctx context.Context, modCfg domain.ModuleConfig, factory meta.ClientFactory, reg *registry.Registry, quiet bool) {
	if !enabledModule(modCfg) {
		return
	}
	toolCount, err := mountModule(ctx, modCfg, factory, reg)
	if err != nil {
		logModuleWarn(quiet, err)
		return
	}
	if !quiet {
		logMountedModule(os.Stdout, modCfg.Name, toolCount)
	}
}
```

- Rewrite `mountAllModules` using `sync.WaitGroup.Go`:

```go
func mountAllModules(ctx context.Context, cfg *config.Config, factory meta.ClientFactory, reg *registry.Registry, quiet bool) {
	names := make([]string, 0, len(cfg.Modules))
	for name, modCfg := range cfg.Modules {
		if enabledModule(modCfg) {
			names = append(names, name)
		}
	}
	slices.Sort(names)

	type outcome struct {
		toolCount int
		err       error
	}
	results := make([]outcome, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		modCfg := cfg.Modules[name]
		wg.Go(func() {
			toolCount, err := mountModule(ctx, modCfg, factory, reg)
			results[i] = outcome{toolCount: toolCount, err: err}
		})
	}
	wg.Wait()

	for i, name := range names {
		if results[i].err != nil {
			logModuleWarn(quiet, results[i].err)
			continue
		}
		if !quiet {
			logMountedModule(os.Stdout, name, results[i].toolCount)
		}
	}
}
```

Add imports `slices` and `sync` if not already present. `runServer` keeps calling `mountAllModules(ctx, app.cfg, app.factory, app.reg, stdioMode)` — `*downstreamFactory` satisfies `meta.ClientFactory`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test -race ./cmd/veronica/...`
Expected: PASS, including `TestMountAllModulesConcurrent` and `TestMountAllModulesPartialFailure`; existing mount tests stay green.

- [ ] **Step 5: Commit**

```bash
git add cmd/veronica/main.go cmd/veronica/main_test.go
git commit -m "perf: mount modules concurrently at startup"
```

---

### Task 3: Fast discovery argument decoding

**Files:**
- Modify: `cmd/veronica/main.go`
- Modify: `cmd/veronica/main_test.go`

**Interfaces:**
- Produces:
  - `func parseSearchToolsArgs(args any) (query string, limit int)`
  - `func parseCallToolArgs(args any) (name string, arguments any)`
  - `func intArg(v any) int`
  - `func decodeArgs(args any, out any)`
- Consumes: `handleSearchTools`, `handleCallTool`, and the Task 1 benchmarks `BenchmarkHandleCallTool`, `BenchmarkHandleSearchTools`.

- [ ] **Step 1: Write the failing tests**

Add to `cmd/veronica/main_test.go` (add `encoding/json` if not already imported — it is, from Task 5 discovery wiring):

```go
func TestParseSearchToolsArgs(t *testing.T) {
	t.Parallel()

	type fallback struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}

	cases := []struct {
		name      string
		args      any
		wantQuery string
		wantLimit int
	}{
		{name: "nil", args: nil},
		{name: "map string and float limit", args: map[string]any{"query": "echo", "limit": float64(7)}, wantQuery: "echo", wantLimit: 7},
		{name: "map string and int limit", args: map[string]any{"query": "echo", "limit": 3}, wantQuery: "echo", wantLimit: 3},
		{name: "wrong types", args: map[string]any{"query": 42, "limit": "x"}},
		{name: "missing limit", args: map[string]any{"query": "echo"}, wantQuery: "echo"},
		{name: "fallback struct", args: fallback{Query: "echo", Limit: 4}, wantQuery: "echo", wantLimit: 4},
	}
	for _, tc := range cases {
		query, limit := parseSearchToolsArgs(tc.args)
		if query != tc.wantQuery || limit != tc.wantLimit {
			t.Errorf("%s: got (%q, %d), want (%q, %d)", tc.name, query, limit, tc.wantQuery, tc.wantLimit)
		}
	}
}

func TestParseCallToolArgs(t *testing.T) {
	t.Parallel()

	type fallback struct {
		Name      string `json:"name"`
		Arguments any    `json:"arguments"`
	}

	inner := map[string]any{"query": "x"}
	if name, args := parseCallToolArgs(map[string]any{"name": "slack_search_public", "arguments": inner}); name != "slack_search_public" || !reflect.DeepEqual(args, inner) {
		t.Fatalf("map args parsed as (%q, %v)", name, args)
	}
	if name, args := parseCallToolArgs(fallback{Name: "echo", Arguments: inner}); name != "echo" || !reflect.DeepEqual(args, any(inner)) {
		t.Fatalf("fallback args parsed as (%q, %v)", name, args)
	}
	if name, args := parseCallToolArgs(nil); name != "" || args != nil {
		t.Fatalf("nil args parsed as (%q, %v)", name, args)
	}
	if name, _ := parseCallToolArgs(map[string]any{"name": 123}); name != "" {
		t.Fatalf("wrong-typed name parsed as %q", name)
	}
}

func TestIntArg(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   any
		want int
	}{
		{float64(5), 5},
		{int(6), 6},
		{int64(7), 7},
		{json.Number("8"), 8},
		{"bad", 0},
		{nil, 0},
	}
	for _, tc := range cases {
		if got := intArg(tc.in); got != tc.want {
			t.Errorf("intArg(%v) = %d, want %d", tc.in, got, tc.want)
		}
	}
}
```

(Add `reflect` to imports if missing; `encoding/json` is already imported.)

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./cmd/veronica/ -run 'TestParseSearchToolsArgs|TestParseCallToolArgs|TestIntArg' -v`
Expected: FAIL — compile errors, parse helpers undefined.

- [ ] **Step 3: Implement the helpers and use them in the handlers**

In `cmd/veronica/main.go`:

```go
func decodeArgs(args any, out any) {
	b, _ := json.Marshal(args)
	_ = json.Unmarshal(b, out)
}

func intArg(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case json.Number:
		i, err := n.Int64()
		if err == nil {
			return int(i)
		}
	}
	return 0
}

func parseSearchToolsArgs(args any) (string, int) {
	if m, ok := args.(map[string]any); ok {
		query, _ := m["query"].(string)
		return query, intArg(m["limit"])
	}
	var p struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	decodeArgs(args, &p)
	return p.Query, p.Limit
}

func parseCallToolArgs(args any) (string, any) {
	if m, ok := args.(map[string]any); ok {
		name, _ := m["name"].(string)
		return name, m["arguments"]
	}
	var p struct {
		Name      string `json:"name"`
		Arguments any    `json:"arguments"`
	}
	decodeArgs(args, &p)
	return p.Name, p.Arguments
}
```

Then replace the marshal/unmarshal blocks in `handleSearchTools` and `handleCallTool`:

```go
query, limit := parseSearchToolsArgs(args)
res, err := h.SearchTools(ctx, query, limit)
```

```go
name, arguments := parseCallToolArgs(args)
res, err := h.InvokeTool(ctx, name, arguments)
```

- [ ] **Step 4: Run tests, then rerun the handler benchmarks**

Run: `go test -race ./cmd/veronica/...`
Expected: PASS (existing `TestHandleSearchTools`/`TestHandleCallTool` plus the new parser tests).

Run: `go test -run='^$' -bench='BenchmarkHandle' -benchmem ./cmd/veronica/`
Expected: benchmarks pass; compare `ns/op` and `allocs/op` against the Task 1 report and record after-numbers.

- [ ] **Step 5: Commit**

```bash
git add cmd/veronica/main.go cmd/veronica/main_test.go
git commit -m "perf: decode discovery tool arguments without JSON round trip"
```

---

### Task 4: Native content passthrough

**Files:**
- Modify: `internal/domain/interfaces.go`
- Create: `internal/domain/interfaces_test.go`
- Modify: `internal/transport/downstream.go`
- Modify: `internal/transport/upstream.go`
- Create: `internal/transport/content_native_test.go`

**Interfaces:**
- Produces: `domain.ToolContent.Native any` (`json:"-"`); `toMCPContent` returns `Native.(mcp.Content)` when present, else existing Raw/flattened path.

- [ ] **Step 1: Write the failing tests**

Create `internal/domain/interfaces_test.go` (package `domain_test`):

```go
package domain_test

import (
	"encoding/json"
	"testing"

	"github.com/mfenderov/veronica/internal/domain"
)

func TestToolContentNativeIsNotSerialized(t *testing.T) {
	t.Parallel()

	content := domain.ToolContent{
		Type:   domain.ContentTypeText,
		Text:   "hello",
		Native: map[string]any{"opaque": "transport-only"},
	}
	raw, err := json.Marshal(content)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}
	if _, exists := fields["Native"]; exists {
		t.Fatalf("Native leaked into JSON: %s", raw)
	}
	if _, exists := fields["native"]; exists {
		t.Fatalf("native leaked into JSON: %s", raw)
	}
	if fields["type"] != "text" || fields["text"] != "hello" {
		t.Fatalf("unexpected serialized fields: %s", raw)
	}
}
```

Create `internal/transport/content_native_test.go` (package `transport` — internal):

```go
package transport

import (
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mfenderov/veronica/internal/domain"
)

func TestToMCPContentUsesNativePassthrough(t *testing.T) {
	t.Parallel()

	original := mcp.ImageContent{Type: "image", Data: "aW1n", MIMEType: "image/png"}
	converted := toToolContent(original)
	if converted.Native == nil {
		t.Fatal("expected toToolContent to retain the native content")
	}
	back := toMCPContent(converted)
	image, ok := back.(mcp.ImageContent)
	if !ok {
		t.Fatalf("expected mcp.ImageContent, got %T", back)
	}
	if image.Data != original.Data || image.MIMEType != original.MIMEType {
		t.Fatalf("native content changed: got %+v want %+v", image, original)
	}
}

func TestToMCPContentFallsBackWhenNativeWrongType(t *testing.T) {
	t.Parallel()

	content := domain.ToolContent{
		Type:   domain.ContentTypeText,
		Text:   "fallback text",
		Raw:    []byte(`{"type":"text","text":"raw text"}`),
		Native: "not an mcp content",
	}
	back := toMCPContent(content)
	text, ok := back.(mcp.TextContent)
	if !ok {
		t.Fatalf("expected mcp.TextContent, got %T", back)
	}
	if !strings.Contains(text.Text, "raw text") {
		t.Fatalf("expected Raw fallback to win, got %q", text.Text)
	}
}

func TestToMCPContentNonTextWithNilNative(t *testing.T) {
	t.Parallel()

	content := domain.ToolContent{Type: domain.ContentTypeImage, Data: "aW1n", MIMEType: "image/png"}
	back := toMCPContent(content)
	if _, ok := back.(mcp.ImageContent); !ok {
		t.Fatalf("expected rebuilt mcp.ImageContent, got %T", back)
	}
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test -race ./internal/domain/... ./internal/transport/ -run 'TestToolContentNative|TestToMCPContent' -v`
Expected: FAIL — `domain.ToolContent` has no field `Native`; `converted.Native` undefined.

- [ ] **Step 3: Implement the native field and fast path**

In `internal/domain/interfaces.go`, add to `ToolContent`:

```go
	// Native holds a transport-specific representation for in-process fast paths.
	// It is opaque to the domain and ignored by JSON serialization.
	Native any `json:"-"`
```

In `internal/transport/downstream.go` `toToolContent`: set `content.Native = c` before returning (keep the existing flattening and `Raw` logic unchanged).

In `internal/transport/upstream.go` `toMCPContent`, add at the top:

```go
	if native, ok := c.Native.(mcp.Content); ok {
		return native
	}
```

and leave the existing Raw/type-switch fallback unchanged.

- [ ] **Step 4: Run tests and benchmarks**

Run: `go test -race ./internal/domain/... ./internal/transport/...`
Expected: PASS including existing rich-content round-trip tests (`TestUpstreamServer_RoundTripsRichContent`, etc.).

Run: `go test -run='^$' -bench='BenchmarkContentConversion|BenchmarkUpstreamProxyCall' -benchmem ./internal/transport/`
Expected: pass; record after-numbers vs Task 1 baseline.

- [ ] **Step 5: Commit**

```bash
git add internal/domain/interfaces.go internal/domain/interfaces_test.go internal/transport/downstream.go internal/transport/upstream.go internal/transport/content_native_test.go
git commit -m "perf: pass result content through without a second JSON round trip"
```

---

### Task 5: Fast trace IDs

**Files:**
- Modify: `internal/registry/traces.go`
- Modify: `internal/registry/traces_test.go`

**Interfaces:**
- Produces: `generateTraceID() string` backed by an atomic sequence; no crypto/rand.

- [ ] **Step 1: Write the failing test**

Add to `internal/registry/traces_test.go` (package `registry`, which already imports `sync`/`testing`; add `sync/atomic` if needed or use plain goroutines + map with mutex):

```go
func TestGenerateTraceIDUniqueAcrossGoroutines(t *testing.T) {
	t.Parallel()

	const workers = 8
	const perWorker = 500
	results := make(chan string, workers*perWorker)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < perWorker; j++ {
				id := generateTraceID()
				if id == "" {
					t.Error("empty trace ID")
					return
				}
				results <- id
			}
		}()
	}
	wg.Wait()
	close(results)

	seen := make(map[string]struct{}, workers*perWorker)
	for id := range results {
		if _, dup := seen[id]; dup {
			t.Fatalf("duplicate trace ID %q", id)
		}
		seen[id] = struct{}{}
	}
	if len(seen) != workers*perWorker {
		t.Fatalf("expected %d unique IDs, got %d", workers*perWorker, len(seen))
	}
}
```

- [ ] **Step 2: Run test (and benchmark baseline comparison)**

Run: `go test -race ./internal/registry/ -run TestGenerateTraceID -v`
Expected: PASS on the existing crypto/rand implementation but slow-ish; this test pins uniqueness. Also confirm Task 1 baseline benchmark exists.

- [ ] **Step 3: Replace crypto/rand with an atomic sequence**

In `internal/registry/traces.go`:
- Remove `crypto/rand` and `encoding/hex` imports; add `strconv` and `sync/atomic`.
- Replace `generateTraceID`:

```go
var traceSequence atomic.Uint64

func generateTraceID() string {
	return strconv.FormatUint(traceSequence.Add(1), 16)
}
```

- [ ] **Step 4: Run tests and rerun the registry benchmark**

Run: `go test -race ./internal/registry/...`
Expected: PASS (existing trace tests still pass).

Run: `go test -run='^$' -bench=BenchmarkRegistryCallTool -benchmem ./internal/registry/`
Expected: record after-numbers vs Task 1 baseline.

- [ ] **Step 5: Commit**

```bash
git add internal/registry/traces.go internal/registry/traces_test.go
git commit -m "perf: use an atomic sequence for trace IDs"
```

---

### Task 6: Tuned downstream HTTP transport pooling

**Files:**
- Modify: `internal/transport/downstream.go`
- Create: `internal/transport/transport_pool_test.go`

**Interfaces:**
- Produces:
  - `func newDownstreamTransportFrom(base http.RoundTripper) *http.Transport`
  - `var sharedDownstreamTransport = newDownstreamTransportFrom(http.DefaultTransport)`

- [ ] **Step 1: Write the failing test**

Create `internal/transport/transport_pool_test.go` (package `transport`):

```go
package transport

import (
	"errors"
	"net/http"
	"testing"
)

type nonHTTPTransport struct{}

func (nonHTTPTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("not an http transport")
}

func TestNewDownstreamTransportFromClonesDefault(t *testing.T) {
	t.Parallel()

	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Fatal("http.DefaultTransport is not *http.Transport")
	}
	transport := newDownstreamTransportFrom(base)
	if transport == base {
		t.Fatal("expected a cloned transport, not the shared default pointer")
	}
	if transport.MaxIdleConnsPerHost < 64 {
		t.Fatalf("MaxIdleConnsPerHost = %d, want >= 64", transport.MaxIdleConnsPerHost)
	}
	if transport.MaxIdleConns < 200 {
		t.Fatalf("MaxIdleConns = %d, want >= 200", transport.MaxIdleConns)
	}
	if !transport.ForceAttemptHTTP2 {
		t.Fatal("expected ForceAttemptHTTP2 to stay enabled")
	}
}

func TestNewDownstreamTransportFromFallback(t *testing.T) {
	t.Parallel()

	transport := newDownstreamTransportFrom(nonHTTPTransport{})
	if transport.Proxy == nil {
		t.Fatal("expected ProxyFromEnvironment in fallback transport")
	}
	if transport.MaxIdleConns != 200 || transport.MaxIdleConnsPerHost != 64 {
		t.Fatalf("unexpected fallback limits: %d/%d", transport.MaxIdleConns, transport.MaxIdleConnsPerHost)
	}
	if !transport.ForceAttemptHTTP2 {
		t.Fatal("expected ForceAttemptHTTP2 in fallback transport")
	}
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/transport/ -run TestNewDownstreamTransportFrom -v`
Expected: FAIL — `newDownstreamTransportFrom` undefined.

- [ ] **Step 3: Implement the shared tuned transport**

In `internal/transport/downstream.go`:

```go
const (
	downstreamMaxIdleConns        = 200
	downstreamMaxIdleConnsPerHost = 64
)

// sharedDownstreamTransport pools idle HTTP connections across all downstream
// modules and calls. http.DefaultTransport caps idle connections per host at 2,
// which throttles concurrent calls to the same remote MCP server.
var sharedDownstreamTransport = newDownstreamTransportFrom(http.DefaultTransport)

func newDownstreamTransportFrom(base http.RoundTripper) *http.Transport {
	if baseTransport, ok := base.(*http.Transport); ok {
		clone := baseTransport.Clone()
		clone.MaxIdleConns = downstreamMaxIdleConns
		clone.MaxIdleConnsPerHost = downstreamMaxIdleConnsPerHost
		return clone
	}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          downstreamMaxIdleConns,
		MaxIdleConnsPerHost:   downstreamMaxIdleConnsPerHost,
	}
}
```

Update `createHTTPClient` to use `NewRetryRoundTripper(sharedDownstreamTransport, DefaultRetryConfig())`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test -race ./internal/transport/...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/transport/downstream.go internal/transport/transport_pool_test.go
git commit -m "perf: pool downstream HTTP connections with higher idle limits"
```

---

### Task 7: Documentation and final quality gates

**Files:**
- Modify: `AGENTS.md`
- Modify: `README.md`

- [ ] **Step 1: Update docs**

`AGENTS.md`:
- Add `make bench` to the Essential commands block:
  `make bench         # Run gateway performance benchmarks with allocs (no unit tests)`.
- In Code organization / `cmd/veronica/main.go` mention: `mountAllModules` mounts enabled modules concurrently via `sync.WaitGroup.Go` and logs sorted module outcomes.
- In Conventions or Gotchas add: `ToolContent.Native` (`json:"-"`) is an opaque transport fast-path field set by `toToolContent` and consumed by `toMCPContent`; Raw/flattened fallback remains authoritative when Native is absent or not an `mcp.Content`. Trace IDs are atomic in-process sequences (not crypto-random). Downstream HTTP uses `sharedDownstreamTransport` (cloned DefaultTransport, 200 idle / 64 per host).

`README.md` — under `Quality & Testing Gates` code block add:

```bash
# Run gateway performance benchmarks
make bench
```

- [ ] **Step 2: Run full gates and benchmarks**

Run: `make test`, `make lint`, `make crap`, `make tidy`, `make bench`
Expected: all pass. Record final benchmark numbers in your report and compare them with the Task 1 baseline summary.

- [ ] **Step 3: Commit**

```bash
git add AGENTS.md README.md
git commit -m "docs: document performance benchmarks and startup behavior"
```
