package main

import (
	"testing"

	"github.com/mfenderov/veronica/tools/goarch"
)

func TestArchitecture(t *testing.T) {
	t.Parallel()

	goarch.Check(t,
		// Domain layer has no dependencies on other internal layers
		goarch.Layer("domain", "internal/domain").
			MayOnlyImport(),

		// Registry manages domain modules and tools
		goarch.Layer("registry", "internal/registry").
			MayOnlyImport("internal/domain"),

		// Auth manages credentials and tokens
		goarch.Layer("auth", "internal/auth").
			MayOnlyImport("internal/domain", "internal/osutil"),

		// Shared OS helpers for gateway token loading and browser launch
		goarch.Layer("osutil", "internal/osutil").
			MayOnlyImport(),

		// Meta-tools interact with domain, registry, and auth
		goarch.Layer("meta", "internal/meta").
			MayOnlyImport("internal/domain", "internal/registry", "internal/auth"),

		// Shared bearer auth and listener helpers
		goarch.Layer("httpkit", "internal/httpkit").
			MayOnlyImport(),

		// Supervisor process management and inherited worker FDs
		goarch.Layer("supervisor", "internal/supervisor").
			MayOnlyImport("internal/httpkit"),

		// MCP gateway wiring shared by cmd/veronica and cmd/veronica-mcp
		goarch.Layer("mcpapp", "internal/mcpapp").
			MayOnlyImport("internal/auth", "internal/client", "internal/config", "internal/domain", "internal/httpkit", "internal/meta", "internal/registry", "internal/supervisor", "internal/transport", "internal/tui"),

		// MCP-only binary composes mcpapp and supervisor without LLM dependencies
		goarch.Layer("veronica-mcp", "cmd/veronica-mcp").
			MayOnlyImport("internal/mcpapp", "internal/supervisor"),

		// Unified binary composes MCP, LLM CLI, and meta-tools
		goarch.Layer("veronica", "cmd/veronica").
			MayOnlyImport("internal/llmcli", "internal/llmmeta", "internal/mcpapp", "internal/supervisor", "internal/transport"),

		// Transports connect downstream and upstream MCPs
		goarch.Layer("transport", "internal/transport").
			MayOnlyImport("internal/domain", "internal/registry", "internal/auth", "internal/httpkit"),

		// Config persistence
		goarch.Layer("config", "internal/config").
			MayOnlyImport("internal/domain", "internal/registry", "internal/auth"),

		// Client adapter connects to Veronica gateway
		goarch.Layer("client", "internal/client").
			MayOnlyImport("internal/domain"),

		// TUI presentation layer
		goarch.Layer("tui", "internal/tui").
			MayOnlyImport("internal/domain"),

		// Environment sanitization for modernc libc
		goarch.Layer("envclean", "internal/envclean").
			MayOnlyImport(),

		// LLM domain types, failure policy, and repository interfaces
		goarch.Layer("llmdomain", "internal/llmdomain").
			MayOnlyImport(),

		// veronica_llm_* MCP meta-tools over LLM read and control services
		goarch.Layer("llmmeta", "internal/llmmeta").
			MayOnlyImport("internal/llmdomain"),

		// Strict llm.yaml loader and zone/alias validation
		goarch.Layer("llmconfig", "internal/llmconfig").
			MayOnlyImport("internal/llmdomain"),

		// Anthropic-compatible pass-through provider adapter
		goarch.Layer("anthropiccompat", "internal/llmprovider/anthropiccompat").
			MayOnlyImport("internal/llmdomain", "internal/httpkit"),

		// OpenCode Go Anthropic-compatible pass-through provider adapter
		goarch.Layer("opencodego", "internal/llmprovider/opencodego").
			MayOnlyImport("internal/llmdomain", "internal/httpkit"),

		// GitHub Copilot Claude-native provider adapter
		goarch.Layer("githubcopilot", "internal/llmprovider/githubcopilot").
			MayOnlyImport("internal/llmdomain", "internal/httpkit"),

		// LLM gateway routing, streaming, request logs, and health
		goarch.Layer("llmengine", "internal/llmengine").
			MayOnlyImport("internal/llmdomain", "internal/httpkit"),

		// Authenticated /control/v1 HTTP and SSE control API
		goarch.Layer("llmcontrol", "internal/llmcontrol").
			MayOnlyImport("internal/llmdomain", "internal/httpkit"),

		// Typed HTTP and SSE client for the control API
		goarch.Layer("llmclient", "internal/llmclient").
			MayOnlyImport("internal/llmdomain"),

		// Bubble Tea dashboard for the Veronica LLM control API
		goarch.Layer("llmtui", "internal/llmtui").
			MayOnlyImport("internal/llmdomain"),

		// Secret redaction, keystores, key files, and envelope AEAD
		goarch.Layer("secret", "internal/secret").
			MayOnlyImport(),

		// Encrypted SQLite state store for the Veronica LLM gateway
		goarch.Layer("llmstore", "internal/llmstore").
			MayOnlyImport("internal/envclean", "internal/llmdomain", "internal/secret"),

		// CLI wiring for the standalone veronica-llm binary
		goarch.Layer("llmcli", "internal/llmcli").
			MayOnlyImport("internal/config", "internal/llmdomain", "internal/llmstore", "internal/secret", "internal/httpkit", "internal/osutil", "internal/llmconfig", "internal/llmengine", "internal/llmprovider/anthropiccompat", "internal/llmprovider/opencodego", "internal/llmprovider/githubcopilot", "internal/llmcontrol", "internal/llmclient", "internal/llmtui"),
	)
}
