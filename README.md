# 🛰️ Veronica

**Autonomous Local MCP Gateway & Dynamic Tool Pod**

[![CI](https://github.com/mfenderov/veronica/actions/workflows/ci.yml/badge.svg)](https://github.com/mfenderov/veronica/actions/workflows/ci.yml)
[![Go Version](https://img.shields.io/badge/go-1.26-blue.svg)](https://golang.org)
[![License](https://img.shields.io/badge/license-MIT-green.svg)](LICENSE)

`veronica` is a lightweight, agent-driven local Model Context Protocol (MCP) gateway and tool multiplexer written in Go. It eliminates tool inflation and fragmented configuration across multiple AI coding harnesses (**Copilot / VS Code**, **OpenCode**, **Pi**, **Claude Code**, and **Cursor**) by serving as a single, unified point of tool administration.

---

## Why Veronica?

1. **Autonomous Tool Pod (Agent-Managed)**:
   Veronica exposes built-in **meta-tools** (`veronica_list_modules`, `veronica_deploy_module`, `veronica_recall_module`, `veronica_toggle_module`, `veronica_reauth_module`, `veronica_status`). Connected AI assistants can discover, mount, retire, and refresh tools on demand without human configuration edits.
2. **Harmonized Harnesses**:
   Copilot, VS Code, OpenCode, Pi, Claude Code, and Cursor connect to a single SSE/Streamable HTTP endpoint (`http://localhost:9090/sse`). Any tool mounted in Veronica is immediately available across all harnesses.
3. **No Docker Desktop**:
   Zero container overhead. Spawns local CLI MCP processes natively and proxies remote HTTP/SSE servers with sub-millisecond dispatch and ~2MB RAM footprint.
4. **Centralized OAuth, PKCE & Secrets**:
   Includes an automated local OAuth callback listener (`:9091/oauth/callback` or custom callback ports such as `:3118/callback`), native RFC 7636 PKCE S256 support, RFC 7591 Dynamic Client Registration (DCR), and automatic token import from OpenCode (`~/.local/share/opencode/mcp-auth.json`). Absorbs ad-hoc shell and Node bridge scripts into a single Go binary.
5. **Interactive Charm TUI**:
   Full terminal dashboard (`veronica tui`) powered by Bubble Tea & Lipgloss with instant module toggling, in-place editing, and 1-key force re-authentication.
6. **Merciless Simplification & Quality**:
   - $\text{CRAP} \le 10$ enforced across the entire codebase with zero directory exclusions.
   - Automated compile-time DDD architecture verification (`goarch`).
   - Strict race detector and linter compliance.

---

## Installation

### 1. Homebrew (macOS)
```bash
brew install mfenderov/tap/veronica
# Or manually tap first:
# brew tap mfenderov/tap && brew install veronica
```

### 2. Go Toolchain (Requires Go 1.26+)
```bash
go install github.com/mfenderov/veronica/cmd/veronica@latest
```
*Ensure `$(go env GOPATH)/bin` (typically `~/go/bin`) is in your `$PATH`.*

### 3. One-Liner Script (macOS / Linux)
```bash
curl -fsSL https://raw.githubusercontent.com/mfenderov/veronica/main/install.sh | bash
```
*Automatically detects OS (`darwin` / `linux`) and architecture (`arm64` / `amd64`), downloads the latest release tarball, and installs `veronica` to `~/.local/bin` or `~/bin`.*

### 4. GitHub Releases (Pre-built Binaries)
Download pre-built universal binary archives and `checksums.txt` for macOS (`darwin/arm64`, `darwin/amd64`) and Linux (`linux/amd64`, `linux/arm64`) from the [Releases](https://github.com/mfenderov/veronica/releases) page.

### 5. Build from Source
```bash
git clone https://github.com/mfenderov/veronica.git
cd veronica
make install  # Compiles binary and installs to ~/bin/veronica
```

---

## Architecture

```text
┌────────────────────────────────────────────────────────┐
│ AI Clients (Copilot, OpenCode, Pi, Claude Code, Cursor)│
└───────────────────────────┬────────────────────────────┘
                            │ Single Endpoint: http://localhost:9090/sse
                            ▼
┌────────────────────────────────────────────────────────┐
│ Veronica Gateway Daemon (127.0.0.1:9090)               │
│                                                        │
│  - 🌟 Meta-Tools (`veronica_deploy_module`, etc.)      │
│  - 🔐 Central Auth & OAuth Engine (:9091)              │
│  - 🔀 Thread-Safe Router & Dynamic Catalog             │
│  - 🔌 Stdio Supervisor & Remote SSE/HTTP Client        │
└──────┬────────────────────────────┬────────────────────┘
       ▼                            ▼
 [Local Stdio MCPs]         [Remote HTTP/SSE MCPs]
 - Node CLIs (npx)          - Streamable HTTP
 - Python CLIs (uvx)        - Server-Sent Events (SSE)
 - Native Go/Rust binaries  - OAuth 2.0 / Bearer Auth
```

---

## Universal MCP Support

Veronica is completely agnostic to downstream implementations and supports any MCP-compliant server:

- **Local Stdio MCPs**: Any executable command (`npx`, `uvx`, custom binaries, scripts) communicating over standard JSON-RPC. Veronica supervises processes, monitors memory, and restarts failed instances.
- **Remote HTTP & SSE MCPs**: Connects to remote endpoints over both modern Streamable HTTP (POST) and legacy Server-Sent Events (GET), automatically injecting dynamic OAuth Bearer tokens and custom headers.
- **On-Demand Toggling**: Keep modules configured but paused (`disabled: true`). Activate them in seconds via the TUI or when your agent calls `veronica_toggle_module`, keeping your prompt context small and fast.

---

## Interactive TUI Dashboard

Launch the interactive terminal user interface anytime:

```bash
veronica tui
```

### Keyboard Shortcuts

#### Dashboard View

| Shortcut | Action | Description |
| :--- | :--- | :--- |
| **`↑` / `↓`** or **`j` / `k`** | **Navigate** | Move cursor between configured MCP modules |
| **`Space`** | **Toggle** | Enable or disable the selected module on the fly |
| **`e`** | **Edit** | Edit target command/URL or transport in-place |
| **`A`** or **`Ctrl+A`** | **Re-auth** | Force immediate OAuth token refresh and reconnect client |
| **`a`** | **Deploy** | Open modal dialog to deploy a new MCP module |
| **`d`** | **Recall** | Gracefully unmount and remove the selected module |
| **`r`** | **Refresh** | Re-query daemon metrics and reload module catalog |
| **`q`** or **`Ctrl+C`** | **Quit** | Exit the TUI |

#### Modal Dialog Controls (Deploy & Edit)

| Shortcut | Action | Description |
| :--- | :--- | :--- |
| **`Tab`** | **Switch Field** | Toggle focus between Module Name and Command / URL input fields |
| **`Ctrl+T`** | **Toggle Transport** | Flip transport mode between `stdio` and `http` |
| **`Enter`** | **Submit** | Confirm and deploy the module or save configuration edits |
| **`Esc`** | **Cancel** | Close the modal dialog and return to the main dashboard |

---

## Meta-Tools (Agent Self-Administration)

Veronica equips connected AI agents with tools to manage their own tool environment:

| Meta-Tool | Purpose | Parameters |
| :--- | :--- | :--- |
| `veronica_list_modules` | List all active and mounted modules and their tool schemas | None |
| `veronica_deploy_module` | Mount a new stdio CLI or remote HTTP/SSE MCP on demand | `name`, `transport`, `command`/`url`, `args`, `env`, `headers` |
| `veronica_recall_module` | Gracefully stop and unmount an active module | `name` |
| `veronica_toggle_module` | Enable or disable an MCP module live | `name`, `enable` |
| `veronica_reauth_module` | Force immediate OAuth token renewal and header injection | `name` |
| `veronica_status` | Gateway health, memory footprint, uptime, active tool counts | None |

### Tool Discovery Mode

Set `server.tool_discovery: true` in `config.yaml` to hide the downstream
`tools/list` entries. The existing `veronica_*` meta-tools stay visible
alongside two new discovery meta-tools (11 tools total). This keeps every
harness's context small while all mounted tools stay reachable on demand:

| Meta-Tool | Purpose | Parameters |
| :--- | :--- | :--- |
| `veronica_search_tools` | Search active tools by intent or keywords; returns matches with full input schemas | `query` (required), `limit` (default 5, max 20) |
| `veronica_call_tool` | Execute a tool found by search by its exact name | `name`, `arguments` |

Flow: `veronica_search_tools {"query": "search slack messages"}` returns
`slack_search_public` with its schema, then
`veronica_call_tool {"name": "slack_search_public", "arguments": {...}}` runs it.
The mode is off by default; when off, all downstream tools are listed directly.

---

## CLI Usage

```bash
# Start the gateway daemon (loopback-only by default: 127.0.0.1:9090)
veronica serve

# Start with a custom configuration file path
veronica serve --config ~/.config/veronica/config.yaml

# Hand off the running gateway to the current binary with zero refused connections
veronica upgrade

# Run directly as a stdio MCP server (for single-client subprocess mode)
veronica serve --stdio

# Launch the interactive Charm TUI dashboard
veronica tui

# Connect TUI to a custom gateway endpoint
veronica tui --endpoint http://localhost:9090/sse

# List configured modules and target endpoints
veronica list

# Diagnose config, credentials, health, and missing local binaries
veronica doctor

# Show Veronica version
veronica version
```

## LLM Gateway (`veronica-llm` & unified `veronica`)

`veronica` also embeds an Anthropic-compatible LLM gateway (`veronica-llm`). It is off unless `llm.yaml` exists beside `config.yaml` (or the `--config` path directory); without `llm.yaml`, `veronica serve` is MCP-only and never opens SQLite, the keystore, or `control.token`.

```bash
# Unified binary: MCP + LLM on one listener when llm.yaml is present
veronica serve --config ~/.config/veronica/config.yaml

# Standalone LLM binary (commands also available as `veronica llm ...`)
veronica-llm serve --config ~/.config/veronica/llm.yaml
veronica-llm secret set hf api_key            # read secret from stdin/TTY prompt
veronica-llm secret list
veronica-llm token create work --label laptop # prints zone virtual token once
veronica-llm token list
veronica-llm token revoke <id>
veronica-llm cooldown list
veronica-llm cooldown clear work/hf [--token-digest <digest>]
veronica-llm login copilot --provider copilot
veronica-llm doctor
veronica-llm tui
```

LLM routes in unified mode:

- `POST /v1/messages` and `POST /z/<zone>/v1/messages` (Anthropic Messages pass-through; streaming SSE supported)
- `POST /v1/messages/count_tokens`, `GET /v1/models` and `/z/<zone>/...` equivalents
- `GET /healthz`, `GET /readyz` (`llm`, `keystore`, `db`, `log_write_failures`, per-zone provider counts)
- `/control/v1/{status,providers,models,zones,requests,doctor,events}` and control POSTs (toggles, cooldown clear, provider metadata, Copilot login)
- All other paths (`/sse`, `/message`, `/mcp`, `/`) stay on the MCP gateway.

If LLM startup fails (corrupt `llm.yaml`, locked keystore, corrupt `llm.db`, or missing gateway token on a non-loopback bind), MCP keeps serving: `/healthz` stays 200, `/readyz` returns 503 with `"llm":"degraded"`, LLM routes return 503, stderr logs the cause, and `veronica_llm_*` MCP tools are not registered.

Unified mode takes loopback/auth ownership from `config.yaml` (`server.addr`, `server.auth_token_file`, or `VERONICA_GATEWAY_TOKEN`); `llm.yaml` `server.addr`/`gateway_token_file` apply only to standalone `veronica-llm serve`. Inference accepts zone virtual tokens (`Authorization: Bearer` or `x-api-key`) or the gateway token on non-loopback; loopback is open unless a gateway token is set. The control API always requires the gateway token or the auto-generated loopback `control.token` (0600).

State lives in the config directory: `llm.db` (encrypted SQLite with WAL), `control.token`, and `llm.db.worker.lock`. Migration v2 adds `provider_metadata`; pending migrations write a WAL-consistent `VACUUM INTO` snapshot to `<db>.pre-v<N>.bak` (0600) before applying. During `SIGUSR2`/shutdown, committed LLM SSE streams either finish or receive a clean `overloaded_error: server restarting` SSE frame within `VERONICA_LLM_DRAIN_GRACE` (default and max 30 s) before the store closes; only the final worker runs `wal_checkpoint(TRUNCATE)`.

Unified mode also exposes MCP meta-tools: `veronica_llm_status`, `veronica_llm_list_providers`, `veronica_llm_list_models`, `veronica_llm_list_zones`, `veronica_llm_recent_requests`, `veronica_llm_doctor`, `veronica_llm_toggle_provider`, `veronica_llm_toggle_model`, `veronica_llm_clear_cooldown`, and `veronica_llm_update_provider_metadata` (non-secret `display_name`/`notes` only).

### Protocols: Streamable (preferred) vs SSE (legacy) vs stdio

- **Streamable HTTP (preferred):** modern MCP transport served by the daemon at `/mcp` (also answers `POST /sse` and `POST /`). Point new clients here.
- **SSE legacy:** `GET /sse` event stream + `POST /message` for older clients (OpenCode remote, existing configs). Kept for backward compatibility.
- **stdio:** `veronica serve --stdio` runs as a single-client subprocess over stdin/stdout (no TCP port). Use for Claude Code / CLI `mcp add` local modes.

### Persistent daemon (systemd / launchd)

```bash
veronica install-service             # write + enable + start the background service
veronica install-service --dry-run   # print the unit file without installing
veronica install-service --uninstall # stop, disable and remove it
```

Uses `~/.config/veronica/config.yaml` unless `--config` points elsewhere. The unit restarts the gateway on failure.

### Zero-downtime upgrades

In daemon mode, `veronica serve` is a stable supervisor. It holds an exclusive
lock on `veronica.pid` beside the config file (default
`~/.config/veronica/veronica.pid`, 0600) for its lifetime, so only one
supervisor can run per config directory; a second `veronica serve` exits with
`another supervisor is already running (pid N)` instead of co-binding the port.
The supervisor binds the configured listen address once with `SO_REUSEPORT`
and owns that listening socket for its lifetime. It passes a duplicate of the
socket to each worker as fd 4 (`VERONICA_LISTENER_FD=4`), so workers inherit and
serve on the same socket instead of binding their own. Direct non-supervised
runs (for example a manual `serve --worker`) still bind their own `SO_REUSEPORT`
listener.

Install the new binary at the supervisor's invocation path (for example the
Homebrew symlink or the path the service unit runs). The supervisor resolves
the worker binary from its invocation path when it spawns a worker, so a binary
installed elsewhere is not picked up. Then run:

```bash
veronica upgrade
```

The command checks that the pidfile lock is held by a live supervisor and sends
`SIGUSR2`. A missing or stale (unlocked) pidfile returns a migration hint:
`no running supervisor found; if you upgraded from an older single-process
version, restart the service once to migrate`. The supervisor starts a
replacement worker from the installed binary, waits until it is ready on the
shared listening socket, then sends `SIGTERM` to the old worker. At drain start
the old worker closes legacy `/sse` sessions (clients reconnect to the new
worker), closes only its duplicate of the shared listening socket, and lets
connections it already accepted finish before HTTP shutdown. When the unified
LLM runtime is present, active LLM SSE streams drain first for up to 30 seconds
(`VERONICA_LLM_DRAIN_GRACE`, capped at 30 s) and receive a clean
`overloaded_error: server restarting` frame if they outlast the grace; the MCP
connection barrier then waits up to 10 seconds, and the store closes with a
2-second checkpoint budget within the 45-second supervisor drain timeout (75 s
ready timeout). Connections pending in the shared accept queue stay open and are
accepted by the new worker, so handoff does not reset or drop pending
connections (no RST/EOF). If the replacement worker fails to start, it is killed
and the old worker keeps serving.

The first install of this version needs one normal service restart to replace
the old single-process daemon with a supervisor; until then `veronica upgrade`
reports that no running supervisor was found. `veronica serve --stdio` bypasses
the supervisor and stays a single process.

### First-run prerequisites

On first `serve`, Veronica warns (to stderr, never fails the daemon) when an enabled
`stdio` module's `command` is not found in `$PATH`, with an install hint:

```text
Missing prerequisites:
- markitdown: command "uvx" not found. Install with: brew install uv (then uvx markitdown-mcp).
```

Run `veronica doctor` anytime to re-check config, credentials, health, and binaries.

## End-to-End Walkthrough: OpenCode + Mark42 via Veronica

Here is a complete, real-world example showing how to mount a memory tool (`mark42`) into Veronica and query it from **OpenCode** with zero manual tool configuration in OpenCode:

### 1. Launch the Veronica Daemon
```bash
veronica serve
# [veronica] 🛰️ Veronica gateway listening on 127.0.0.1:9090/sse
```
*(Or keep it running 24/7 — `veronica install-service` writes a systemd user unit on Linux or a LaunchAgent plist on macOS and starts it. Re-run with `--uninstall` to remove.)*

### 2. Mount Mark42 into Veronica
Mount your MCP server dynamically using the TUI (`veronica tui` -> press `a`), ask your AI assistant to call `veronica_deploy_module`, or add it to `~/.config/veronica/config.yaml` before starting the daemon:

```yaml
modules:
  mark42:
    name: mark42
    transport: stdio
    command: /home/linuxbrew/.linuxbrew/bin/mark42-server
```
*(Use your local path — run `which mark42-server`. On Apple Silicon Homebrew it is typically `/opt/homebrew/bin/mark42-server`.)*

Veronica starts Mark42, adds its tools to the catalog, and notifies connected clients with `notifications/tools/list_changed`.

Veronica exposes only namespaced tool names, such as `mark42_search_nodes`. Names that already start with the module prefix stay unchanged. If a client uses a short name such as `search_nodes`, replace it with the full name.

### 3. Connect OpenCode to Veronica (Once)
In `~/.config/opencode/opencode.jsonc`, point OpenCode to Veronica (OpenCode V2 shape, Streamable HTTP endpoint):

```jsonc
{
  "mcp": {
    "servers": {
      "veronica": {
        "type": "remote",
        "url": "http://localhost:9090/mcp"
      }
    }
  }
}
```
*Or via the CLI (writes the same entry globally):*
```bash
opencode mcp add veronica --global --url http://localhost:9090/mcp
```
*You never have to edit OpenCode's configuration again when adding, updating, or removing tools.*

### 4. Query Mark42 from OpenCode
Open your OpenCode chat and ask:

> *"What architecture decisions do we have recorded for our Go microservices?"*

**Behind the Scenes:**
1. OpenCode calls `mark42_search_nodes(query="Go microservices")`.
2. Veronica catches the request on `127.0.0.1:9090/mcp` and routes it over stdio JSON-RPC to the supervised `mark42-server` process.
3. Mark42 queries its local knowledge graph and returns the entities.
4. Veronica delivers the payload back to OpenCode's context window with sub-millisecond dispatch.

---

## Client Configurations

Veronica supports **Streamable HTTP** (preferred, `/mcp`), **SSE legacy** (`GET /sse` + `POST /message`),
and **stdio** (`veronica serve --stdio`, direct subprocess, no TCP). Daemon mode (`veronica serve`) exposes
both HTTP transports on the same port; stdio mode serves one client over stdin/stdout.

### 1. VS Code

In workspace `.vscode/mcp.json` or user profile `mcp.json` (`~/Library/Application Support/Code/User/mcp.json` on macOS, `~/.config/Code/User/mcp.json` on Linux):

```json
{
  "servers": {
    "veronica": {
      "type": "http",
      "url": "http://localhost:9090/sse"
    }
  }
}
```

*Or via local stdio:*
```json
{
  "servers": {
    "veronica": {
      "type": "stdio",
      "command": "veronica",
      "args": ["serve", "--stdio"]
    }
  }
}
```

### 2. GitHub Copilot CLI

In `~/.copilot/mcp-config.json` (or workspace `.mcp.json`):

```json
{
  "mcpServers": {
    "veronica": {
      "type": "http",
      "url": "http://localhost:9090/sse",
      "tools": ["*"]
    }
  }
}
```

*Or via local stdio:*
```json
{
  "mcpServers": {
    "veronica": {
      "type": "stdio",
      "command": "veronica",
      "args": ["serve", "--stdio"],
      "tools": ["*"]
    }
  }
}
```

### 3. OpenCode

In `~/.config/opencode/opencode.jsonc` (OpenCode V2 shape, Streamable HTTP endpoint):

```jsonc
{
  "mcp": {
    "servers": {
      "veronica": {
        "type": "remote",
        "url": "http://localhost:9090/mcp"
      }
    }
  }
}
```

*Or via the CLI:*
```bash
opencode mcp add veronica --global --url http://localhost:9090/mcp
```

*Or via local stdio:*
```jsonc
{
  "mcp": {
    "veronica": {
      "type": "local",
      "command": ["veronica", "serve", "--stdio"]
    }
  }
}
```

### 4. Pi

In `~/.pi/agent/mcp.json`:

```json
{
  "mcpServers": {
    "veronica": {
      "url": "http://localhost:9090/sse"
    }
  }
}
```

*Or via local stdio:*
```json
{
  "mcpServers": {
    "veronica": {
      "command": "veronica",
      "args": ["serve", "--stdio"]
    }
  }
}
```

### 5. Claude Code

Connect to Veronica with the `claude mcp` CLI:

```bash
# Connect to background daemon via SSE
claude mcp add --transport sse veronica http://localhost:9090/sse

# Or run directly via local stdio
claude mcp add veronica -- veronica serve --stdio
```

*Or via project `.mcp.json` / `~/.claude.json`:*
```json
{
  "mcpServers": {
    "veronica": {
      "type": "sse",
      "url": "http://localhost:9090/sse"
    }
  }
}
```

### 6. Cursor

In `~/.cursor/mcp.json` (global) or `.cursor/mcp.json` (workspace):

```json
{
  "mcpServers": {
    "veronica": {
      "url": "http://localhost:9090/sse"
    }
  }
}
```

*Or via local stdio:*
```json
{
  "mcpServers": {
    "veronica": {
      "type": "stdio",
      "command": "veronica",
      "args": ["serve", "--stdio"]
    }
  }
}
```

---

## Zero-Boilerplate Configuration (`~/.config/veronica/config.yaml`)

Veronica manages tool definitions cleanly. You only need to define your downstream modules:

```yaml
server:
  # Loopback-only default. An empty host (:9090), 0.0.0.0, [::], or any
  # non-loopback address switches to shared mode (see below) and requires
  # a gateway token.
  addr: 127.0.0.1:9090
  # Shared mode only: path to a file containing the bearer token
  # (alternative to the VERONICA_GATEWAY_TOKEN environment variable).
  # auth_token_file: ~/.config/veronica/gateway-token
  # Optional allowlist for dynamically deployed stdio commands.
  # Empty (default) preserves current local behavior.
  # allowed_commands: [/opt/homebrew/bin/mark42-server]
  # Opt-in tool discovery: list only the 11 veronica_* meta-tools and find
  # downstream tools through veronica_search_tools / veronica_call_tool.
  # tool_discovery: true

modules:
  # Local stdio MCP
  mark42:
    transport: stdio
    command: /opt/homebrew/bin/mark42-server

  # Remote MCPs (OAuth: register your own OAuth app with the provider,
  # then fill in oauth.client_id / client_secret below)
  atlassian:
    transport: http
    url: https://mcp.atlassian.com/v2/mcp
    oauth:
      client_id: YOUR-ATLASSIAN-CLIENT-ID

  slack:
    transport: http
    url: https://mcp.slack.com/mcp
    oauth:
      client_id: YOUR-SLACK-CLIENT-ID
```

### Automated OAuth & Secrets Lifecycle
- **User-Supplied Credentials**: OAuth `client_id`/`client_secret` live only in your
  `~/.config/veronica/config.yaml` (never in the repo or defaults). Obtain them by
  registering an OAuth app with the provider, then run `veronica doctor` to verify.
- **Automatic Defaults & Discovery**: Endpoint URLs, required scopes, callback ports,
  and extra auth params are seeded by Veronica defaults; Dynamic Client Registration
  (RFC 7591) metadata (`/.well-known/oauth-protected-resource`) is used where available.
- **Interactive Consent**: Triggering re-auth in the TUI (or calling `veronica_reauth_module`) automatically opens your browser for OAuth 2.0 PKCE consent and captures the callback on a local listener.
- **Transparent Token Management**: Tokens, refresh cycles, and header injections are persisted in `~/.config/veronica/auth.json`. You never have to manually author raw credentials, scopes, or tokens.

### Local Loopback vs Shared Mode

The gateway binds to loopback by default (`127.0.0.1:9090`), so no bearer token is
required for local use — local processes are the declared trust boundary. stdio mode
(`veronica serve --stdio`) never opens a TCP port and is unaffected.

Binding to a non-loopback address is an explicit opt-in to **shared mode**. An empty
host (`:9090`), `0.0.0.0`, `[::]`, or any non-loopback hostname requires a gateway
bearer token; without one the daemon refuses to start before listening:

```text
failed to configure gateway handler: failed to load gateway token: gateway token is missing
```

Provide the token via the `VERONICA_GATEWAY_TOKEN` environment variable (takes
precedence) or point `server.auth_token_file` at a file containing the token. The
token lives outside the YAML config — ideally in an owner-readable file — and is never
logged or echoed in errors. Malformed listen addresses also fail before the server
starts.

Shared mode wraps every HTTP transport path — legacy SSE (`/sse`, `/message`) and
Streamable HTTP (`/mcp`, `/`) — in bearer authentication. Requests without a valid
`Authorization: Bearer <token>` header receive HTTP 401 with
`WWW-Authenticate: Bearer` and never reach MCP dispatch. The `veronica tui` remote
client sends the token automatically when `VERONICA_GATEWAY_TOKEN` is set; other
harnesses use their native header configuration, e.g.:

```json
{
  "servers": {
    "veronica": {
      "type": "http",
      "url": "http://<shared-host>:9090/mcp",
      "headers": {
        "Authorization": "Bearer <your-gateway-token>"
      }
    }
  }
}
```

### Optional Stdio Command Allowlist

Dynamic stdio deployment (`veronica_deploy_module`) stays available. To restrict which
executables agents may deploy, set `server.allowed_commands` to a list of executable
paths or names. Entries are resolved with `exec.LookPath` at startup — an unresolvable
entry is a configuration error — and each deploy request is resolved the same way and
compared by exact path before any process is spawned. An empty list (the default)
preserves current local behavior. The allowlist is an additional control, not a
replacement for shared-mode authentication.

---

## Releases

After CI passes on `main`, the release job tags the tested commit without
pushing a version commit to `main`. Cocogitto selects the next version from
conventional commits. If there is no conventional bump, or if the highest
stable tag is not in the tested commit's history, CI increments the patch
version. GoReleaser publishes the binaries (`veronica`, `veronica-llm`, `veronica-mcp`) and release notes on GitHub and
updates the Homebrew cask. CI does not update `CHANGELOG.md`.

If a release fails after CI pushes its tag, rerun the `release` workflow for
that tag. Do not move the tag or create another version for the same commit.

## Quality & Testing Gates

```bash
# Run unit and integration tests with race detector and test shuffle
make test

# Run full end-to-end integration test suite
make test-e2e

# Run strict CRAP score quality gate (max 10 across all functions)
make crap

# Run golangci-lint
make lint

# Run gateway performance benchmarks
make bench

# Run code formatters and modern Go fixers
make fmt
make fix

# Verify module dependencies
make tidy

# Compile binaries and install them to ~/bin
make install
```
