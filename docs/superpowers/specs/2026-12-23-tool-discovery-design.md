# Tool Discovery Mode — Design (2026-12-23)

Status: **draft for review** — no code until approved.
Implementation follows via `writing-plans` + TDD.

## 1. Context

Veronica mounts 10 modules and exposes ~159 tools to every client (honeycomb 47,
chrome-devtools 38, slack 30, atlassian 18, parallel 12, ...). Every harness loads
all tool definitions into context at session start. Tool selection accuracy drops
past 30–50 tools, and the schemas consume the context the agent needs for work.

This adds an opt-in **tool discovery mode**: clients see only the `veronica_*`
meta-tools plus two new tools, `veronica_search_tools` and `veronica_call_tool`,
and discover and invoke downstream tools on demand.

## 2. Goals / Non-goals

Goals:
- Cut the upstream `tools/list` surface to the meta-tool set.
- Find any active downstream tool by intent or keyword, returning its full
  definition (name, description, inputSchema, module).
- Invoke a discovered tool by exact name with unchanged result passthrough.
- Search live in memory over the registry catalog, with cached tokenized
  documents invalidated on catalog changes. No persistent index.
- Mode is off by default. Existing behavior is unchanged when disabled.

Non-goals:
- No semantic/embedding search. No SQLite or any persistent index.
- No per-client or per-URL modes in v1 (one global config flag).
- No hot-tools list, pagination, or argument validation on invoke.
- No changes to module-management meta-tools, registry routing, or the TUI.

## 3. Approaches considered

- A. Static per-module allow/deny filter — rejected as too manual; requires
  curating every module and does not scale as modules are added.
- B. Named profiles with separate endpoints — deferred; larger upstream change.
- C. Gateway-side progressive disclosure (`search_tools` + `call_tool`) —
  chosen. Mirrors Anthropic's Tool Search Tool, MCP Gateway's SEARCH_EXECUTE
  mode, LiteLLM's `mcp_tool_search`/`mcp_tool_call`, and SecureAuth's
  `search_tools`/`invoke_tool`.

## 4. Locked decisions

- Config: `server.tool_discovery: true` (bool, default false), read at startup.
- In discovery mode `UpstreamServer` registers only the 9 existing `veronica_*`
  meta-tools plus `veronica_search_tools` and `veronica_call_tool`. Downstream
  tools are not registered on the MCP server, so `tools/list` returns 11 tools.
  A direct `tools/call` to a hidden tool fails tool-not-found.
- The registry catalog and routing are unchanged. Discovery reads
  `registry.ListTools()` and invokes `registry.CallTool(...)`.
- Search caches tokenized documents in memory and invalidates the cache on
  catalog changes. Query scoring runs per call. No persistent index; no SQLite.
- Search results include full schemas, so there is no separate describe step.
- Default result limit is 5; values above 20 are capped at 20.
- Tool names: `veronica_search_tools`, `veronica_call_tool`.

## 5. Search

### 5.1 Inputs and output

`veronica_search_tools` input:
- `query` (string, required, non-empty after trim)
- `limit` (integer, optional, default 5, max 20)

Output JSON:
`{"query": "...", "total": N, "tools": [<domain.Tool>...]}`

`tools` holds the top `limit` matches by score. `total` is the number of tools
with score > 0, so the model can see more matched than it received. Empty or
whitespace query returns an error result. No matches returns `tools: []`,
`total: 0`.

### 5.2 Document and tokenization

The document for each tool is built from:
- exposed name (`slack_search_public`) split on `_`, `-`, and camelCase
- description (includes the `[module]` prefix)
- origin module name
- inputSchema arguments: property names, property descriptions, enum values,
  and required names (schema marshaled to JSON and walked)

All lowercase; split on non-alphanumeric; split camelCase boundaries.

Stop words: a small fixed list (`a`, `an`, `the`, `to`, `for`, `of`, `in`, `on`,
`with`, `and`, `or`, `how`, `can`, ...).

Matching: exact token match weight 1.0. Symmetric prefix match when the shorter
token has at least 4 characters (`message` matches `messages`, `search` matches
`searches`) has weight 0.6.

### 5.3 Scoring

BM25 (`k1=1.2`, `b=0.75`) over the N active tools:
- weighted term frequency: name ×3, module ×2, description ×1, arguments ×1
- IDF: `ln(1 + (N - df + 0.5) / (df + 0.5))`
- score per tool = sum over query terms
- tools with score 0 are dropped
- sort by score descending, then name ascending
- an exact case-insensitive full-name match ranks first

### 5.4 Example

`veronica_search_tools {"query": "search slack messages"}` returns
`slack_search_public` and `slack_search_public_and_private` first, with schemas.
`total` reports the match count.

### 5.5 In-memory index cache

The cached snapshot holds the tokenized documents and document lengths. It is
built lazily on the first search and reused; term document frequencies are
computed per query against the cached snapshot, because prefix matching makes
them query-term dependent. `meta.Handler` invalidates the cache through the
registry's `OnToolsChanged` listener, which fires on every catalog rebuild
(deploy, recall, toggle, restart, error registration).

Cache access is concurrency-safe: one `sync.RWMutex` guards an immutable
snapshot. A search takes the read lock; if the snapshot is empty it builds once
under the write lock. Query scoring runs against the snapshot per call.

No staleness risk: every path that changes the tool set goes through
`rebuildCatalogLocked` and `notifyListeners`.

## 6. Invoke

`veronica_call_tool` input:
- `name` (string, required): exposed tool name as returned by search
- `arguments` (object, optional): forwarded unchanged

The handler calls `meta.Handler` → `registry.CallTool` and returns the
`domain.ToolResult` unchanged (content blocks and `IsError`) through the
existing upstream conversion. An unknown name returns an error result that
points at `veronica_search_tools`. Downstream tool errors pass through. The
registry trace records the real module and tool; the outer custom-tool trace is
recorded as with other meta-tools.

## 7. Code placement

- `internal/config/config.go`: `ServerConfig.ToolDiscovery bool`
  (`yaml:"tool_discovery,omitempty"`).
- `internal/transport/upstream.go`: `toolDiscovery` flag on `UpstreamServer`;
  `registerDownstreamToolsLocked` skips (and removes stale) downstream tools
  when the flag is on.
- `internal/meta/discovery.go` + tests: document building, tokenizer, BM25
  scorer, index cache + invalidation hook, `SearchTools`, `InvokeTool`. `meta`
  may import `domain`, `registry`, `auth` only (verified by
  `architecture_test.go`).
- `cmd/veronica/main.go`: register the two meta-tools with JSON schemas when
  discovery is enabled; pass config flag to the upstream server.
- `README.md`: document `server.tool_discovery` and the two meta-tools.
- Tests: tokenizer/scoring/limit/empty-query/unknown-tool units; cache reuse
  and invalidation on catalog change (plus race coverage); upstream
  `tools/list` in both modes and direct-call failure; full `make test`, `make
  lint`, `make crap`.

## 8. Quality gates

- TDD first. `make test` (race + shuffle), `make lint`, `make crap` (CRAP ≤ 10
  for every non-test function).
