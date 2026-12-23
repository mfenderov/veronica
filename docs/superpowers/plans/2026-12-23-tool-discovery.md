# Tool Discovery Mode Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add an opt-in tool discovery mode so MCP clients see only Veronica's meta-tools and discover/invoke downstream tools on demand via `veronica_search_tools` and `veronica_call_tool`.

**Architecture:** The registry keeps its full catalog and routing unchanged. Search runs in `internal/meta` over an in-memory, lazily built BM25 index of the live registry catalog; the index is invalidated by `registry.OnToolsChanged`. `UpstreamServer` gets a `SetToolDiscovery(bool)` switch that stops registering downstream tools on the MCP server. `cmd/veronica` wires the config flag and registers the two new meta-tools only in discovery mode.

**Tech Stack:** Go 1.26, `github.com/mark3labs/mcp-go` v1.3.0, standard library only for search (no new dependencies).

**Spec:** `docs/superpowers/specs/2026-12-23-tool-discovery-design.md`

## Global Constraints

- `server.tool_discovery: true` (bool, default false). Behavior is unchanged when off.
- Discovery mode exposes only the 9 existing `veronica_*` meta-tools plus `veronica_search_tools` and `veronica_call_tool` (11 total). Downstream tools are not registered on the MCP server.
- No semantic/embedding search, no SQLite, no persistent index. In-memory snapshot only, invalidated on catalog changes.
- Search: BM25 `k1=1.2`, `b=0.75`; field weights name ×3, module ×2, description ×1, arguments ×1; exact token match weight 1.0; symmetric prefix match weight 0.6 when the shorter token has at least 4 characters; default limit 5, max 20 (`<= 0` means default, `> 20` clamps to 20); exact case-insensitive full-name match ranks first; zero-score tools dropped; ties sort by name ascending.
- Search result JSON: `{"query": "...", "total": N, "tools": [<domain.Tool>...]}`; `total` is the count of tools with score > 0; `tools` is never nil.
- Invoke forwards `arguments` unchanged through `registry.CallTool`; the downstream `domain.ToolResult` (content blocks and `IsError`) is returned unchanged. Unknown tool name error mentions `veronica_search_tools`.
- Tool names: `veronica_search_tools`, `veronica_call_tool`.
- Quality gates: TDD; `make test` (race + shuffle), `make lint`, `make crap` (CRAP ≤ 10 for every non-test function), `make tidy`.
- Test rules from `.golangci.yml` for `_test.go`: use `t.Context()` (never `context.Background()`/`TODO()`), `t.TempDir()`, `t.Setenv()`, no `time.Sleep`, no `fmt.Print*`.

## Review Focus

- **Empty catalog (zero active tools):** `SearchTools` must return `total: 0`, an empty non-nil `tools` list, and no panic or NaN from an empty average length. Test in Task 2.
- **Query of only stopwords or punctuation:** returns an empty result, not an error. Test in Task 2.
- **Catalog changes while discovery is on:** registering or recalling a module keeps `tools/list` meta-only and the next search reflects the change (cache invalidated). Tests in Task 2 and Task 4.
- **Direct `tools/call` to a hidden downstream tool:** fails cleanly with tool-not-found; it must not route. Test in Task 4.
- **`veronica_call_tool` with unknown or missing name:** returns an `IsError` result that mentions `veronica_search_tools`; a missing name is reported. Test in Task 5.

---

### Task 1: Config flag `server.tool_discovery`

**Files:**
- Modify: `internal/config/config.go`
- Test: `internal/config/config_test.go`

**Interfaces:**
- Produces: `config.ServerConfig.ToolDiscovery bool` with tag `yaml:"tool_discovery,omitempty"`.

- [ ] **Step 1: Write the failing test**

Add to `internal/config/config_test.go`:

```go
func TestToolDiscoveryConfigRoundTrip(t *testing.T) {
	t.Parallel()

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	cfg := config.DefaultConfig()
	cfg.Server.ToolDiscovery = true

	if err := cfg.Save(cfgPath); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	loaded, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if !loaded.Server.ToolDiscovery {
		t.Fatal("expected tool_discovery to survive yaml round trip")
	}

	if config.DefaultConfig().Server.ToolDiscovery {
		t.Fatal("expected tool_discovery to default to false")
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/config/ -run TestToolDiscoveryConfigRoundTrip -v`
Expected: FAIL — compile error, `cfg.Server.ToolDiscovery` undefined.

- [ ] **Step 3: Add the field**

In `internal/config/config.go`, add to `ServerConfig`:

```go
	ToolDiscovery     bool     `yaml:"tool_discovery,omitempty"`
```

- [ ] **Step 4: Run test to verify it passes**

Run: `go test -race ./internal/config/...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/config/config.go internal/config/config_test.go
git commit -m "feat(config): add server.tool_discovery flag"
```

---

### Task 2: Search ranking and in-memory cache in `internal/meta`

**Files:**
- Create: `internal/meta/discovery.go`
- Modify: `internal/meta/tools.go` (Handler search-cache fields and `OnToolsChanged` listener)
- Create: `internal/meta/discovery_test.go`

**Interfaces:**
- Consumes: `domain.Tool`, `(*registry.Registry).ListTools()`, `(*registry.Registry).OnToolsChanged(func())`.
- Produces:
  - `meta.DefaultSearchLimit = 5`, `meta.MaxSearchLimit = 20`
  - `type meta.ToolSearchResult struct { Query string `json:"query"`; Total int `json:"total"`; Tools []domain.Tool `json:"tools"` }`
  - `func (h *Handler) SearchTools(ctx context.Context, query string, limit int) (ToolSearchResult, error)`
  - `func (h *Handler) clearSearchIndex()` (unexported, used as the registry listener)

- [ ] **Step 1: Write the failing tests**

Create `internal/meta/discovery_test.go`:

```go
package meta_test

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/mfenderov/veronica/internal/domain"
	"github.com/mfenderov/veronica/internal/meta"
	"github.com/mfenderov/veronica/internal/registry"
)

type discoveryClient struct {
	tools  []domain.Tool
	called []domain.ToolCall
	err    error
}

func (c *discoveryClient) Start(context.Context) error { return nil }
func (c *discoveryClient) Stop(context.Context) error  { return nil }
func (c *discoveryClient) ListTools(context.Context) ([]domain.Tool, error) {
	return c.tools, nil
}
func (c *discoveryClient) CallTool(_ context.Context, call domain.ToolCall) (domain.ToolResult, error) {
	c.called = append(c.called, call)
	if c.err != nil {
		return domain.ToolResult{}, c.err
	}
	return domain.ToolResult{
		Content: []domain.ToolContent{{Type: "text", Text: "called " + call.ToolName}},
	}, nil
}
func (c *discoveryClient) Status() domain.ModuleStatus { return domain.StatusActive }

func registerModule(t *testing.T, reg *registry.Registry, name string, tools ...domain.Tool) *discoveryClient {
	t.Helper()
	client := &discoveryClient{tools: tools}
	mod := domain.NewModule(domain.ModuleConfig{
		Name:      name,
		Transport: domain.TransportStdio,
		Command:   "/bin/" + name,
	})
	if err := reg.Register(mod, client); err != nil {
		t.Fatalf("Register %s failed: %v", name, err)
	}
	return client
}

func searchFixture(t *testing.T) *meta.Handler {
	t.Helper()
	reg := registry.New()
	registerModule(t, reg, "slack",
		domain.Tool{Name: "search_public", Description: "Searches for messages and files in public Slack channels"},
		domain.Tool{Name: "search_channels", Description: "Search Slack channels by name"},
	)
	registerModule(t, reg, "parallel",
		domain.Tool{Name: "web_search", Description: "Search the web and return relevant excerpts"},
	)
	registerModule(t, reg, "honeycomb",
		domain.Tool{
			Name:        "run_query",
			Description: "Run a query against a dataset",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"slo_id": map[string]any{"type": "string", "description": "Honeycomb SLO identifier"},
				},
				"required": []string{"slo_id"},
			},
		},
	)
	return meta.NewHandler(reg, nil, nil)
}

func TestSearchTools_RequiresQuery(t *testing.T) {
	t.Parallel()
	h := searchFixture(t)
	for _, q := range []string{"", "   "} {
		if _, err := h.SearchTools(t.Context(), q, 5); err == nil {
			t.Fatalf("expected error for query %q", q)
		}
	}
}

func TestSearchTools_RanksMatchingTools(t *testing.T) {
	t.Parallel()
	h := searchFixture(t)

	res, err := h.SearchTools(t.Context(), "search slack messages", 5)
	if err != nil {
		t.Fatalf("SearchTools failed: %v", err)
	}
	if len(res.Tools) == 0 || res.Tools[0].Name != "slack_search_public" {
		t.Fatalf("expected slack_search_public first, got %+v", res.Tools)
	}
	if res.Total < 2 {
		t.Fatalf("expected at least 2 matches, got total=%d", res.Total)
	}
	if res.Query != "search slack messages" {
		t.Fatalf("unexpected query echo %q", res.Query)
	}
}

func TestSearchTools_SearchesArgumentSchema(t *testing.T) {
	t.Parallel()
	h := searchFixture(t)

	res, err := h.SearchTools(t.Context(), "honeycomb slo identifier", 5)
	if err != nil {
		t.Fatalf("SearchTools failed: %v", err)
	}
	if len(res.Tools) == 0 || res.Tools[0].Name != "honeycomb_run_query" {
		t.Fatalf("expected honeycomb_run_query first, got %+v", res.Tools)
	}
	if res.Tools[0].InputSchema == nil {
		t.Fatal("expected inputSchema to be preserved in search results")
	}
}

func TestSearchTools_PrefixMatchesWordForms(t *testing.T) {
	t.Parallel()
	h := searchFixture(t)

	res, err := h.SearchTools(t.Context(), "message", 5)
	if err != nil {
		t.Fatalf("SearchTools failed: %v", err)
	}
	if len(res.Tools) == 0 || res.Tools[0].Name != "slack_search_public" {
		t.Fatalf("expected prefix match slack_search_public first, got %+v", res.Tools)
	}
}

func TestSearchTools_ExactNameFirst(t *testing.T) {
	t.Parallel()
	h := searchFixture(t)

	for _, query := range []string{"parallel_web_search", "PARALLEL_WEB_SEARCH"} {
		res, err := h.SearchTools(t.Context(), query, 5)
		if err != nil {
			t.Fatalf("SearchTools failed: %v", err)
		}
		if len(res.Tools) == 0 || res.Tools[0].Name != "parallel_web_search" {
			t.Fatalf("expected exact-name match first for %q, got %+v", query, res.Tools)
		}
	}
}

func TestSearchTools_DefaultAndMaxLimit(t *testing.T) {
	t.Parallel()
	reg := registry.New()
	tools := make([]domain.Tool, 0, 25)
	for i := 0; i < 25; i++ {
		tools = append(tools, domain.Tool{Name: fmt.Sprintf("search_item_%d", i), Description: "searchable tool"})
	}
	registerModule(t, reg, "bulk", tools...)
	h := meta.NewHandler(reg, nil, nil)

	res, err := h.SearchTools(t.Context(), "search", 0)
	if err != nil {
		t.Fatalf("SearchTools failed: %v", err)
	}
	if len(res.Tools) != meta.DefaultSearchLimit || res.Total != 25 {
		t.Fatalf("expected default limit %d with total 25, got len=%d total=%d", meta.DefaultSearchLimit, len(res.Tools), res.Total)
	}

	res, err = h.SearchTools(t.Context(), "search", 99)
	if err != nil {
		t.Fatalf("SearchTools failed: %v", err)
	}
	if len(res.Tools) != meta.MaxSearchLimit || res.Total != 25 {
		t.Fatalf("expected max limit %d with total 25, got len=%d total=%d", meta.MaxSearchLimit, len(res.Tools), res.Total)
	}

	res, err = h.SearchTools(t.Context(), "search", 2)
	if err != nil {
		t.Fatalf("SearchTools failed: %v", err)
	}
	if len(res.Tools) != 2 || res.Total != 25 {
		t.Fatalf("expected limit 2 with total 25, got len=%d total=%d", len(res.Tools), res.Total)
	}
}

func TestSearchTools_EmptyCatalogAndNoMatches(t *testing.T) {
	t.Parallel()

	empty := meta.NewHandler(registry.New(), nil, nil)
	res, err := empty.SearchTools(t.Context(), "anything", 5)
	if err != nil {
		t.Fatalf("empty catalog SearchTools failed: %v", err)
	}
	if res.Total != 0 || res.Tools == nil || len(res.Tools) != 0 {
		t.Fatalf("expected empty non-nil tools and total 0, got %+v", res)
	}

	h := searchFixture(t)
	res, err = h.SearchTools(t.Context(), "zzzznonexistent", 5)
	if err != nil {
		t.Fatalf("SearchTools failed: %v", err)
	}
	if res.Total != 0 || len(res.Tools) != 0 {
		t.Fatalf("expected no matches, got %+v", res)
	}

	res, err = h.SearchTools(t.Context(), "the of and", 5)
	if err != nil {
		t.Fatalf("stopword SearchTools failed: %v", err)
	}
	if res.Total != 0 || len(res.Tools) != 0 {
		t.Fatalf("expected stopword-only query to match nothing, got %+v", res)
	}
}

func TestSearchTools_CacheInvalidatedOnCatalogChange(t *testing.T) {
	t.Parallel()
	reg := registry.New()
	registerModule(t, reg, "alpha", domain.Tool{Name: "widget", Description: "alpha widget"})
	h := meta.NewHandler(reg, nil, nil)

	res, err := h.SearchTools(t.Context(), "alpha_widget", 5)
	if err != nil {
		t.Fatalf("SearchTools failed: %v", err)
	}
	if res.Total != 1 || res.Tools[0].Name != "alpha_widget" {
		t.Fatalf("expected alpha_widget, got %+v", res)
	}

	registerModule(t, reg, "beta", domain.Tool{Name: "gadget", Description: "beta gadget"})
	res, err = h.SearchTools(t.Context(), "beta_gadget", 5)
	if err != nil {
		t.Fatalf("SearchTools failed: %v", err)
	}
	if res.Total != 1 || res.Tools[0].Name != "beta_gadget" {
		t.Fatalf("expected beta_gadget after catalog change, got %+v", res)
	}

	if err := reg.Deactivate("beta"); err != nil {
		t.Fatalf("Deactivate failed: %v", err)
	}
	res, err = h.SearchTools(t.Context(), "beta_gadget", 5)
	if err != nil {
		t.Fatalf("SearchTools failed: %v", err)
	}
	if res.Total != 0 || len(res.Tools) != 0 {
		t.Fatalf("expected beta_gadget removed after deactivate, got %+v", res)
	}
}

func TestSearchTools_ConcurrentWithCatalogChanges(t *testing.T) {
	t.Parallel()
	reg := registry.New()
	registerModule(t, reg, "alpha", domain.Tool{Name: "widget", Description: "alpha widget"})
	h := meta.NewHandler(reg, nil, nil)
	if _, err := h.SearchTools(t.Context(), "widget", 5); err != nil {
		t.Fatalf("SearchTools failed: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if _, err := h.SearchTools(t.Context(), "widget", 5); err != nil {
					t.Errorf("concurrent SearchTools failed: %v", err)
				}
			}
		}()
	}
	for i := 0; i < 5; i++ {
		registerModule(t, reg, fmt.Sprintf("mod%d", i), domain.Tool{Name: "widget", Description: "widget tool"})
	}
	wg.Wait()
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/meta/ -run TestSearchTools -v`
Expected: FAIL — compile errors (`meta.ToolSearchResult` undefined, `SearchTools` undefined, unused imports until implemented).

- [ ] **Step 3: Add cache fields and listener to `Handler`**

In `internal/meta/tools.go` add to `Handler`:

```go
	searchMu    sync.RWMutex
	searchIndex *toolIndex
```

Change `NewHandler` to register the invalidation listener:

```go
	h := &Handler{
		registry:  reg,
		authStore: store,
		factory:   factory,
		startedAt: time.Now(),
		watch:     make(map[string]watchRecord),
	}
	reg.OnToolsChanged(h.clearSearchIndex)
	return h
```

- [ ] **Step 4: Implement `internal/meta/discovery.go`**

Implement these exact constants, types, and functions:

```go
const (
	DefaultSearchLimit = 5
	MaxSearchLimit     = 20
)
```

```go
// ToolSearchResult is the JSON payload returned by veronica_search_tools.
type ToolSearchResult struct {
	Query string        `json:"query"`
	Total int           `json:"total"`
	Tools []domain.Tool `json:"tools"`
}
```

```go
func (h *Handler) clearSearchIndex()
func (h *Handler) searchSnapshot() *toolIndex
func (h *Handler) SearchTools(_ context.Context, query string, limit int) (ToolSearchResult, error)
```

Algorithm:
- `SearchTools`: trim query; empty → `errors.New("query is required")`. Normalize limit: `<= 0` → `DefaultSearchLimit`; `> MaxSearchLimit` → `MaxSearchLimit`. Get snapshot via `searchSnapshot()`; rank with `queryTerms(trimmed)`; build `tools := make([]domain.Tool, 0, min(limit, len(ranked)))` with the first `limit` ranked tools; return `ToolSearchResult{Query: trimmed, Total: len(ranked), Tools: tools}`.
- `searchSnapshot`: double-checked lock on `h.searchMu`; lazily builds `buildToolIndex(h.registry.ListTools())` when `h.searchIndex == nil`.
- `clearSearchIndex`: lock `h.searchMu`, set `h.searchIndex = nil`, unlock.

Index types and helpers (unexported):

```go
type toolIndex struct {
	docs      []toolDoc
	avgLength float64
}

type toolDoc struct {
	tool   domain.Tool
	tokens []weightedToken
	length float64
}

type weightedToken struct {
	text   string
	weight float64
}

type rankedTool struct {
	tool  domain.Tool
	score float64
}
```

- Tokenizer: package-level `regexp.MustCompile(`[A-Z]+[a-z]*|[a-z]+|[0-9]+`)`; `tokenize(text string) []string` returns `FindAllString` results lowercased. This splits `_`/`-`, digits, and camelCase (`searchJiraIssuesUsingJql` → `search`, `jira`, `issues`, `using`, `jql`).
- Stop words map: `a, an, the, to, for, of, in, on, at, by, with, and, or, is, are, be, how, can, do, i, it, my, me, from, that, this`. Do not include `get`, `find`, `search`, `query`, `list`.
- `queryTerms(query string) []string`: tokenize, drop stop words, drop duplicates preserving order.
- `schemaText(schema any) string`: `json.Marshal(schema)` → unmarshal into `struct{ Properties map[string]struct{ Description string `json:"description"`; Enum []any `json:"enum"` } `json:"properties"`; Required []string `json:"required"` }`; iterate property names sorted; append property name, description, and each enum value via `fmt.Sprint`; then append every name in `Required`. Return `""` on marshal/unmarshal error.
- `buildToolIndex(tools []domain.Tool) *toolIndex`: build a `toolDoc` per tool, sum lengths, `avgLength = total / len(docs)` when `len(docs) > 0` (else leave 0).
- `buildToolDoc(tool domain.Tool) toolDoc`: add `tool.Name` with weight 3, `tool.OriginModule` with weight 2, `tool.Description` with weight 1, `schemaText(tool.InputSchema)` with weight 1. Each tokenized token appends to `tokens` and adds its weight to `length`.
- `tokenWeight(query, doc string) float64`: exact string match → 1.0; else let `shorter`/`longer` be the two strings ordered by length; if `len(shorter) >= 4 && strings.HasPrefix(longer, shorter)` → 0.6; else 0.
- `(toolDoc) termFrequency(term string) float64`: sum `tok.weight * tokenWeight(term, tok.text)` over `d.tokens`.
- `(toolIndex) documentFrequency(terms []string) []int`: for each term count docs with `termFrequency(term) > 0`.
- `(toolIndex) bm25(tf float64, df int, n, docLen float64) float64`: return 0 if `tf == 0 || df == 0 || idx.avgLength == 0`; `idf := math.Log(1 + (n - float64(df) + 0.5)/(float64(df) + 0.5))`; `norm := 1.2 * (1 - 0.75 + 0.75*docLen/idx.avgLength)`; return `idf * (tf * (1.2 + 1)) / (tf + norm)`.
- `(toolIndex) scoreDoc(doc toolDoc, query string, terms []string, df []int) float64`: sum `bm25(doc.termFrequency(term), df[i], float64(len(idx.docs)), doc.length)`; if `strings.EqualFold(query, doc.tool.Name)` add `1e6`.
- `(toolIndex) rank(query string, terms []string) []rankedTool`: return nil if no terms or no docs; compute `df`; score every doc, keep `score > 0`; `sort.SliceStable` by score descending, then `tool.Name` ascending.

Keep every function's cyclomatic complexity ≤ 10; split helpers as listed if needed.

- [ ] **Step 5: Run tests to verify they pass**

Run: `go test -race ./internal/meta/...`
Expected: PASS.

- [ ] **Step 6: Commit**

```bash
git add internal/meta/discovery.go internal/meta/discovery_test.go internal/meta/tools.go
git commit -m "feat(meta): add BM25 tool search over the live catalog"
```

---

### Task 3: Invoke passthrough in `internal/meta`

**Files:**
- Modify: `internal/meta/discovery.go`
- Modify: `internal/meta/discovery_test.go`

**Interfaces:**
- Produces: `func (h *Handler) InvokeTool(ctx context.Context, name string, arguments any) (domain.ToolResult, error)`

- [ ] **Step 1: Write the failing tests**

Add `errors` and `reflect` to the imports of `internal/meta/discovery_test.go`, then append:

```go
func TestInvokeTool_ForwardsAndReturnsResult(t *testing.T) {
	t.Parallel()
	reg := registry.New()
	client := registerModule(t, reg, "slack",
		domain.Tool{Name: "search_public", Description: "search"},
	)
	h := meta.NewHandler(reg, nil, nil)
	args := map[string]any{"query": "deploy"}

	res, err := h.InvokeTool(t.Context(), "slack_search_public", args)
	if err != nil {
		t.Fatalf("InvokeTool failed: %v", err)
	}
	if len(res.Content) != 1 || res.Content[0].Text != "called search_public" {
		t.Fatalf("unexpected result %+v", res)
	}
	if len(client.called) != 1 {
		t.Fatalf("expected 1 downstream call, got %d", len(client.called))
	}
	if client.called[0].ToolName != "search_public" {
		t.Fatalf("expected downstream name search_public, got %q", client.called[0].ToolName)
	}
	if !reflect.DeepEqual(client.called[0].Arguments, args) {
		t.Fatalf("arguments not forwarded unchanged: got %+v want %+v", client.called[0].Arguments, args)
	}
}

func TestInvokeTool_Errors(t *testing.T) {
	t.Parallel()
	reg := registry.New()
	registerModule(t, reg, "broken", domain.Tool{Name: "run", Description: "run"})
	h := meta.NewHandler(reg, nil, nil)

	if _, err := h.InvokeTool(t.Context(), "  ", nil); err == nil {
		t.Fatal("expected error for empty tool name")
	}

	_, err := h.InvokeTool(t.Context(), "missing_tool", nil)
	if !errors.Is(err, domain.ErrToolNotFound) {
		t.Fatalf("expected ErrToolNotFound, got %v", err)
	}
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/meta/ -run TestInvokeTool -v`
Expected: FAIL — `h.InvokeTool` undefined.

- [ ] **Step 3: Implement `InvokeTool`**

In `internal/meta/discovery.go`:

```go
func (h *Handler) InvokeTool(ctx context.Context, name string, arguments any) (domain.ToolResult, error) {
	if strings.TrimSpace(name) == "" {
		return domain.ToolResult{}, errors.New("tool name is required")
	}
	return h.registry.CallTool(ctx, domain.ToolCall{ToolName: name, Arguments: arguments})
}
```

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test -race ./internal/meta/...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/meta/discovery.go internal/meta/discovery_test.go
git commit -m "feat(meta): add InvokeTool passthrough for discovered tools"
```

---

### Task 4: Upstream server discovery switch

**Files:**
- Modify: `internal/transport/upstream.go`
- Create: `internal/transport/tool_discovery_test.go`

**Interfaces:**
- Produces: `func (u *UpstreamServer) SetToolDiscovery(enabled bool)`

- [ ] **Step 1: Write the failing test**

Create `internal/transport/tool_discovery_test.go` (package `transport_test`; it can reuse `stubDownstreamClient` from `upstream_test.go`):

```go
package transport_test

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mfenderov/veronica/internal/domain"
	"github.com/mfenderov/veronica/internal/registry"
	"github.com/mfenderov/veronica/internal/transport"
)

func TestUpstreamServer_ToolDiscoveryMode(t *testing.T) {
	t.Parallel()

	reg := registry.New()
	upstream := transport.NewUpstreamServer(reg)
	upstream.RegisterCustomTool(
		domain.Tool{Name: "veronica_search_tools", Description: "search"},
		func(ctx context.Context, args any) (domain.ToolResult, error) {
			return transport.ResultText("ok"), nil
		},
	)

	demo := domain.NewModule(domain.ModuleConfig{Name: "demo", Transport: domain.TransportStdio, Command: "/bin/demo"})
	if err := reg.Register(demo, &stubDownstreamClient{tools: []domain.Tool{{Name: "visible_tool", OriginModule: "demo"}}}); err != nil {
		t.Fatalf("Register failed: %v", err)
	}

	upstream.SetToolDiscovery(true)

	httpSrv := httptest.NewServer(upstream.Handler())
	t.Cleanup(httpSrv.Close)

	cli, err := mcpclient.NewSSEMCPClient(httpSrv.URL + "/sse")
	if err != nil {
		t.Fatalf("NewSSEMCPClient failed: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	if err := cli.Start(ctx); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	if _, err := cli.Initialize(ctx, mcp.InitializeRequest{
		Params: mcp.InitializeParams{ClientInfo: mcp.Implementation{Name: "discovery-client", Version: "1.0"}},
	}); err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}

	listNames := func() []string {
		t.Helper()
		res, err := cli.ListTools(ctx, mcp.ListToolsRequest{})
		if err != nil {
			t.Fatalf("ListTools failed: %v", err)
		}
		names := make([]string, 0, len(res.Tools))
		for _, tool := range res.Tools {
			names = append(names, tool.Name)
		}
		return names
	}
	contains := func(names []string, want string) bool {
		for _, name := range names {
			if name == want {
				return true
			}
		}
		return false
	}

	names := listNames()
	if !contains(names, "veronica_search_tools") {
		t.Fatalf("expected custom meta-tool, got %v", names)
	}
	if contains(names, "demo_visible_tool") {
		t.Fatalf("expected downstream tool hidden, got %v", names)
	}

	later := domain.NewModule(domain.ModuleConfig{Name: "later", Transport: domain.TransportStdio, Command: "/bin/later"})
	if err := reg.Register(later, &stubDownstreamClient{tools: []domain.Tool{{Name: "late_tool", OriginModule: "later"}}}); err != nil {
		t.Fatalf("Register later failed: %v", err)
	}
	names = listNames()
	if len(names) != 1 || names[0] != "veronica_search_tools" {
		t.Fatalf("expected only meta-tools after catalog change, got %v", names)
	}

	if _, err := cli.CallTool(ctx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "demo_visible_tool"},
	}); err == nil {
		t.Fatal("expected direct call to hidden tool to fail")
	}

	upstream.SetToolDiscovery(false)
	names = listNames()
	if !contains(names, "demo_visible_tool") || !contains(names, "later_late_tool") {
		t.Fatalf("expected downstream tools visible again, got %v", names)
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/transport/ -run TestUpstreamServer_ToolDiscoveryMode -v`
Expected: FAIL — `upstream.SetToolDiscovery` undefined.

- [ ] **Step 3: Implement the switch**

In `internal/transport/upstream.go`:
- Add field `toolDiscovery bool` to `UpstreamServer`.
- Add method:

```go
// SetToolDiscovery switches the upstream catalog between the full downstream
// tool list (disabled) and gateway meta-tools only (enabled).
func (u *UpstreamServer) SetToolDiscovery(enabled bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.toolDiscovery = enabled
	u.syncToolsLocked()
}
```

- Refactor `registerDownstreamToolsLocked` so that when `u.toolDiscovery` is true no downstream tools are added, and stale registered downstream tools are deleted from the MCP server:

```go
func (u *UpstreamServer) registerDownstreamToolsLocked() {
	next := make(map[string]struct{}, len(u.downstreamTools))
	if !u.toolDiscovery {
		next = u.addDownstreamToolsLocked()
	}
	u.removeStaleDownstreamToolsLocked(next)
	u.downstreamTools = next
}

func (u *UpstreamServer) addDownstreamToolsLocked() map[string]struct{} { /* existing AddTool loop, returns next */ }

func (u *UpstreamServer) removeStaleDownstreamToolsLocked(next map[string]struct{}) { /* existing DeleteTools loop */ }
```

Keep the existing closure behavior: each registered tool captures `downstreamToolName := dt.Name` and calls `u.registry.CallTool` with `domain.ToolCall{ToolName: downstreamToolName, Arguments: req.Params.Arguments}`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test -race ./internal/transport/...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add internal/transport/upstream.go internal/transport/tool_discovery_test.go
git commit -m "feat(transport): hide downstream tools behind SetToolDiscovery"
```

---

### Task 5: Wire discovery meta-tools in `cmd/veronica`

**Files:**
- Modify: `cmd/veronica/main.go`
- Modify: `cmd/veronica/main_test.go`

**Interfaces:**
- Consumes: `meta.Handler.SearchTools`, `meta.Handler.InvokeTool`, `meta.ToolSearchResult`, `transport.UpstreamServer.SetToolDiscovery`, `config.ServerConfig.ToolDiscovery`.
- Produces: `registerSearchToolsTool`, `registerCallToolTool`, `handleSearchTools(ctx context.Context, h *meta.Handler, args any) (domain.ToolResult, error)`, `handleCallTool(ctx context.Context, h *meta.Handler, args any) (domain.ToolResult, error)`, `toolCallError(err error, name string) error`.

- [ ] **Step 1: Write the failing tests**

Add to `cmd/veronica/main_test.go` (add imports `encoding/json`, `github.com/mark3labs/mcp-go/client` aliased as `mcpclient`, and `github.com/mark3labs/mcp-go/mcp`):

```go
type cmdStubClient struct {
	tools []domain.Tool
}

func (s *cmdStubClient) Start(context.Context) error { return nil }
func (s *cmdStubClient) Stop(context.Context) error  { return nil }
func (s *cmdStubClient) ListTools(context.Context) ([]domain.Tool, error) {
	return s.tools, nil
}
func (s *cmdStubClient) CallTool(context.Context, domain.ToolCall) (domain.ToolResult, error) {
	return domain.ToolResult{Content: []domain.ToolContent{{Type: "text", Text: "stub result"}}}, nil
}
func (s *cmdStubClient) Status() domain.ModuleStatus { return domain.StatusActive }

func TestHandleSearchTools(t *testing.T) {
	t.Parallel()
	reg := registry.New()
	mod := domain.NewModule(domain.ModuleConfig{Name: "slack", Transport: domain.TransportStdio, Command: "/bin/slack"})
	if err := reg.Register(mod, &cmdStubClient{tools: []domain.Tool{
		{Name: "search_public", Description: "Searches Slack messages"},
	}}); err != nil {
		t.Fatalf("Register failed: %v", err)
	}
	h := meta.NewHandler(reg, nil, nil)

	res, err := handleSearchTools(t.Context(), h, map[string]any{"query": "slack messages", "limit": 3})
	if err != nil {
		t.Fatalf("handleSearchTools failed: %v", err)
	}
	if res.IsError {
		t.Fatalf("unexpected error result: %+v", res)
	}
	var out meta.ToolSearchResult
	if err := json.Unmarshal([]byte(res.Content[0].Text), &out); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}
	if out.Total != 1 || len(out.Tools) != 1 || out.Tools[0].Name != "slack_search_public" {
		t.Fatalf("unexpected search payload: %+v", out)
	}

	errRes, err := handleSearchTools(t.Context(), h, map[string]any{"query": "  "})
	if err != nil {
		t.Fatalf("handleSearchTools failed: %v", err)
	}
	if !errRes.IsError {
		t.Fatal("expected error result for empty query")
	}
}

func TestHandleCallTool(t *testing.T) {
	t.Parallel()
	reg := registry.New()
	mod := domain.NewModule(domain.ModuleConfig{Name: "slack", Transport: domain.TransportStdio, Command: "/bin/slack"})
	if err := reg.Register(mod, &cmdStubClient{tools: []domain.Tool{
		{Name: "search_public", Description: "Searches Slack messages"},
	}}); err != nil {
		t.Fatalf("Register failed: %v", err)
	}
	h := meta.NewHandler(reg, nil, nil)

	res, err := handleCallTool(t.Context(), h, map[string]any{
		"name":      "slack_search_public",
		"arguments": map[string]any{"query": "x"},
	})
	if err != nil {
		t.Fatalf("handleCallTool failed: %v", err)
	}
	if res.IsError || len(res.Content) == 0 || res.Content[0].Text != "stub result" {
		t.Fatalf("unexpected call result: %+v", res)
	}

	missing, err := handleCallTool(t.Context(), h, map[string]any{"name": "nope_tool"})
	if err != nil {
		t.Fatalf("handleCallTool failed: %v", err)
	}
	if !missing.IsError || len(missing.Content) == 0 || !strings.Contains(missing.Content[0].Text, "veronica_search_tools") {
		t.Fatalf("expected error result pointing at veronica_search_tools, got %+v", missing)
	}

	empty, err := handleCallTool(t.Context(), h, map[string]any{"name": " "})
	if err != nil {
		t.Fatalf("handleCallTool failed: %v", err)
	}
	if !empty.IsError {
		t.Fatalf("expected error result for empty name, got %+v", empty)
	}
}

func TestRegisterMetaTools_ToolDiscoveryFlag(t *testing.T) {
	t.Parallel()

	run := func(t *testing.T, discovery bool) ([]string, *mcpclient.Client, context.Context) {
		t.Helper()
		cfg := config.DefaultConfig()
		cfg.Server.ToolDiscovery = discovery
		reg := registry.New()
		store, err := auth.NewFileStore(filepath.Join(t.TempDir(), "auth.json"))
		if err != nil {
			t.Fatalf("NewFileStore failed: %v", err)
		}
		h := meta.NewHandler(reg, store, nil)
		upstream := transport.NewUpstreamServer(reg)
		upstream.SetToolDiscovery(cfg.Server.ToolDiscovery)
		registerMetaTools(upstream, h, cfg, filepath.Join(t.TempDir(), "config.yaml"))

		httpSrv := httptest.NewServer(upstream.Handler())
		t.Cleanup(httpSrv.Close)
		cli, err := mcpclient.NewSSEMCPClient(httpSrv.URL + "/sse")
		if err != nil {
			t.Fatalf("NewSSEMCPClient failed: %v", err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		t.Cleanup(cancel)
		if err := cli.Start(ctx); err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		t.Cleanup(func() { _ = cli.Close() })
		if _, err := cli.Initialize(ctx, mcp.InitializeRequest{
			Params: mcp.InitializeParams{ClientInfo: mcp.Implementation{Name: "meta-tools-test", Version: "1.0"}},
		}); err != nil {
			t.Fatalf("Initialize failed: %v", err)
		}
		res, err := cli.ListTools(ctx, mcp.ListToolsRequest{})
		if err != nil {
			t.Fatalf("ListTools failed: %v", err)
		}
		names := make([]string, 0, len(res.Tools))
		for _, tool := range res.Tools {
			names = append(names, tool.Name)
		}
		return names, cli, ctx
	}

	names, cli, ctx := run(t, true)
	foundSearch, foundCall := false, false
	for _, name := range names {
		if name == "veronica_search_tools" {
			foundSearch = true
		}
		if name == "veronica_call_tool" {
			foundCall = true
		}
	}
	if !foundSearch || !foundCall {
		t.Fatalf("expected discovery meta-tools listed, got %v", names)
	}

	searchRes, err := cli.CallTool(ctx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "veronica_search_tools", Arguments: map[string]any{"query": "anything"}},
	})
	if err != nil || searchRes.IsError {
		t.Fatalf("veronica_search_tools call failed: err=%v res=%+v", err, searchRes)
	}

	callRes, err := cli.CallTool(ctx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "veronica_call_tool", Arguments: map[string]any{"name": "missing_tool"}},
	})
	if err != nil {
		t.Fatalf("veronica_call_tool call errored at transport level: %v", err)
	}
	if !callRes.IsError {
		t.Fatalf("expected IsError for unknown tool, got %+v", callRes)
	}

	names, _, _ = run(t, false)
	for _, name := range names {
		if name == "veronica_search_tools" || name == "veronica_call_tool" {
			t.Fatalf("expected discovery meta-tools absent when disabled, got %v", names)
		}
	}
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./cmd/veronica/ -run 'TestHandleSearchTools|TestHandleCallTool|TestRegisterMetaTools_ToolDiscoveryFlag' -v`
Expected: FAIL — `handleSearchTools`, `handleCallTool` undefined.

- [ ] **Step 3: Implement the wiring in `cmd/veronica/main.go`**

1. In `runServer`, after `upstream := transport.NewUpstreamServer(app.reg)`, add:
   ```go
   upstream.SetToolDiscovery(app.cfg.Server.ToolDiscovery)
   ```
2. In `registerMetaTools`, after the existing registrations, add:
   ```go
   if cfg.Server.ToolDiscovery {
       registerSearchToolsTool(upstream, h)
       registerCallToolTool(upstream, h)
   }
   ```
3. Add the two registrations and handlers:

```go
func registerSearchToolsTool(upstream *transport.UpstreamServer, h *meta.Handler) {
	upstream.RegisterCustomTool(
		domain.Tool{
			Name:        "veronica_search_tools",
			Description: "Search the tool catalog by intent or keywords. Returns matching tools with their exact names, descriptions, and input schemas. Use this first when the capability you need is not among your visible tools, then run the match with veronica_call_tool.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"description": "What you want to do, as keywords or a short natural-language phrase",
					},
					"limit": map[string]any{
						"type":        "integer",
						"description": "Maximum number of tools to return (default 5, max 20)",
					},
				},
				"required": []string{"query"},
			},
		},
		func(ctx context.Context, args any) (domain.ToolResult, error) {
			return handleSearchTools(ctx, h, args)
		},
	)
}

func handleSearchTools(ctx context.Context, h *meta.Handler, args any) (domain.ToolResult, error) {
	var p struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	b, _ := json.Marshal(args)
	_ = json.Unmarshal(b, &p)

	res, err := h.SearchTools(ctx, p.Query, p.Limit)
	if err != nil {
		return transport.ResultError(err), nil
	}
	return transport.ResultJSON(res), nil
}

func registerCallToolTool(upstream *transport.UpstreamServer, h *meta.Handler) {
	upstream.RegisterCustomTool(
		domain.Tool{
			Name:        "veronica_call_tool",
			Description: "Execute a tool discovered with veronica_search_tools by its exact name, passing the arguments object that matches its input schema. Returns the tool's result unchanged. Use veronica_search_tools if you do not know the exact name.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{
						"type":        "string",
						"description": "Exact tool name as returned by veronica_search_tools (for example slack_search_public)",
					},
					"arguments": map[string]any{
						"type":        "object",
						"description": "Arguments for the tool, matching its inputSchema",
					},
				},
				"required": []string{"name"},
			},
		},
		func(ctx context.Context, args any) (domain.ToolResult, error) {
			return handleCallTool(ctx, h, args)
		},
	)
}

func handleCallTool(ctx context.Context, h *meta.Handler, args any) (domain.ToolResult, error) {
	var p struct {
		Name      string `json:"name"`
		Arguments any    `json:"arguments"`
	}
	b, _ := json.Marshal(args)
	_ = json.Unmarshal(b, &p)

	res, err := h.InvokeTool(ctx, p.Name, p.Arguments)
	if err != nil {
		return transport.ResultError(toolCallError(err, p.Name)), nil
	}
	return res, nil
}

func toolCallError(err error, name string) error {
	if errors.Is(err, domain.ErrToolNotFound) {
		return fmt.Errorf("tool %q not found; call veronica_search_tools to find the exact name", name)
	}
	return err
}
```

`errors` and `fmt` are already imported in `main.go`.

- [ ] **Step 4: Run tests to verify they pass**

Run: `go test -race ./cmd/veronica/...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add cmd/veronica/main.go cmd/veronica/main_test.go
git commit -m "feat(cmd): wire tool discovery meta-tools into the gateway"
```

---

### Task 6: Document tool discovery and run the full quality gates

**Files:**
- Modify: `README.md`

- [ ] **Step 1: Document the mode**

In `README.md`, after the `## Meta-Tools (Agent Self-Administration)` table, add:

```markdown
### Tool Discovery Mode

Set `server.tool_discovery: true` in `config.yaml` to replace the downstream
`tools/list` catalog with two discovery meta-tools. This keeps every harness's
context small while all mounted tools stay reachable on demand:

| Meta-Tool | Purpose | Parameters |
| :--- | :--- | :--- |
| `veronica_search_tools` | Search active tools by intent or keywords; returns matches with full input schemas | `query` (required), `limit` (default 5, max 20) |
| `veronica_call_tool` | Execute a tool found by search by its exact name | `name`, `arguments` |

Flow: `veronica_search_tools {"query": "search slack messages"}` returns
`slack_search_public` with its schema, then
`veronica_call_tool {"name": "slack_search_public", "arguments": {...}}` runs it.
The mode is off by default; when off, all downstream tools are listed directly.
```

- [ ] **Step 2: Run the full quality gates**

Run: `make test`
Expected: all packages PASS with `-race -shuffle=on`, zero failures.

Run: `make lint`
Expected: no issues.

Run: `make crap`
Expected: every non-test function CRAP ≤ 10, command exits 0.

Run: `make tidy`
Expected: no changes (clean diff).

If `make crap` fails on a function, add a test covering the missing branch (do not raise the threshold or exclude packages).

- [ ] **Step 3: Commit**

```bash
git add README.md
git commit -m "docs: document tool discovery mode"
```

---

## Self-Review Notes

- Spec coverage: config flag (Task 1), search/BM25/cache/tokenization/schema/limit (Task 2), invoke passthrough (Task 3), upstream hide/direct-call failure (Task 4), meta-tool registration and wiring (Task 5), README + gates (Task 6).
- Type consistency: `meta.ToolSearchResult`, `SearchTools(ctx, query, limit)`, `InvokeTool(ctx, name, arguments)`, `SetToolDiscovery(bool)` are used identically across tasks.
- Review Focus items all have tests assigned: empty catalog/stopwords (Task 2), catalog-change cache + hidden tools (Tasks 2/4), hidden direct call (Task 4), unknown/missing name errors (Task 5).
