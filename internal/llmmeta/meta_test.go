package llmmeta

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/mfenderov/veronica/internal/llmdomain"
)

func TestRegisterExposesAllTenTools(t *testing.T) {
	t.Parallel()

	cli, ctx := newTestClient(t, &fakeRead{}, &fakeControl{})

	toolsRes, err := cli.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}

	wantNames := []string{
		"veronica_llm_status",
		"veronica_llm_list_providers",
		"veronica_llm_list_models",
		"veronica_llm_list_zones",
		"veronica_llm_recent_requests",
		"veronica_llm_doctor",
		"veronica_llm_toggle_provider",
		"veronica_llm_toggle_model",
		"veronica_llm_clear_cooldown",
		"veronica_llm_update_provider_metadata",
	}
	if len(toolsRes.Tools) != len(wantNames) {
		t.Fatalf("got %d tools, want %d: %+v", len(toolsRes.Tools), len(wantNames), toolsRes.Tools)
	}
	byName := make(map[string]mcp.Tool, len(toolsRes.Tools))
	for _, tool := range toolsRes.Tools {
		byName[tool.Name] = tool
	}
	for _, name := range wantNames {
		if _, ok := byName[name]; !ok {
			t.Errorf("missing tool %q", name)
		}
	}

	wantRequired := map[string][]string{
		"veronica_llm_status":                   nil,
		"veronica_llm_list_providers":           nil,
		"veronica_llm_list_models":              nil,
		"veronica_llm_list_zones":               nil,
		"veronica_llm_recent_requests":          nil,
		"veronica_llm_doctor":                   nil,
		"veronica_llm_toggle_provider":          {"provider", "enabled"},
		"veronica_llm_toggle_model":             {"provider", "model", "enabled"},
		"veronica_llm_clear_cooldown":           {"zone", "provider"},
		"veronica_llm_update_provider_metadata": {"provider"},
	}
	for name, want := range wantRequired {
		tool, ok := byName[name]
		if !ok {
			continue
		}
		if got, expected := sortedJoined(tool.InputSchema.Required), sortedJoined(want); got != expected {
			t.Errorf("%s required = %q, want %q", name, got, expected)
		}
	}

	recent := byName["veronica_llm_recent_requests"]
	limitProp, ok := recent.InputSchema.Properties["limit"].(map[string]any)
	if !ok || limitProp["type"] != "integer" {
		t.Errorf("recent_requests limit property = %#v, want integer schema", recent.InputSchema.Properties["limit"])
	}
}

func TestReadToolsReturnServiceJSON(t *testing.T) {
	t.Parallel()

	zones := []llmdomain.ZoneSummary{{
		Name:      "default",
		Default:   true,
		Providers: []string{"hf"},
		Aliases:   []string{"claude"},
	}}
	status := llmdomain.StatusSnapshot{
		Version:          "1.0.0",
		LLM:              "ok",
		KeyStore:         "unlocked",
		DB:               "ok",
		LogWriteFailures: 2,
		Zones:            zones,
		Providers:        3,
		Models:           4,
		ActiveCooldowns:  1,
		ActiveZoneTokens: 5,
	}
	providers := []llmdomain.ProviderSummary{{
		ID:          "hf",
		DisplayName: "HF Router",
		Dialect:     "anthropic",
		Zone:        "default",
		Enabled:     true,
	}}
	models := []llmdomain.ModelSummary{{
		Provider:    "hf",
		ModelID:     "claude-sonnet",
		DisplayName: "Claude Sonnet",
		Zone:        "default",
		Enabled:     true,
	}}
	requests := []llmdomain.RequestLog{{
		ID:           11,
		RequestID:    "req-1",
		AttemptIndex: 0,
		Timestamp:    time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC),
		Zone:         "default",
		Provider:     "hf",
		Model:        "claude-sonnet",
		StatusCode:   200,
		DurationMs:   120,
	}}
	doctor := llmdomain.DoctorReport{
		Version:    "1.0.0",
		ConfigPath: "/etc/veronica/llm.yaml",
		LLM:        "ok",
		KeyStore:   "unlocked",
		DB:         "ok",
		Zones:      zones,
		Providers:  providers,
		Checks:     []llmdomain.DoctorCheck{{Name: "llm", Status: "ok"}},
		Healthy:    true,
	}
	read := &fakeRead{
		status:    status,
		providers: providers,
		models:    models,
		zones:     zones,
		requests:  requests,
		doctor:    doctor,
	}
	cli, ctx := newTestClient(t, read, &fakeControl{})

	t.Run("status", func(t *testing.T) {
		res := callLLMTool(t, cli, ctx, "veronica_llm_status", nil)
		got := decodeToolResult[llmdomain.StatusSnapshot](t, res)
		if !reflect.DeepEqual(got, status) {
			t.Errorf("status = %+v, want %+v", got, status)
		}
	})

	t.Run("list providers", func(t *testing.T) {
		res := callLLMTool(t, cli, ctx, "veronica_llm_list_providers", nil)
		got := decodeToolResult[[]llmdomain.ProviderSummary](t, res)
		if !reflect.DeepEqual(got, providers) {
			t.Errorf("providers = %+v, want %+v", got, providers)
		}
	})

	t.Run("list models", func(t *testing.T) {
		res := callLLMTool(t, cli, ctx, "veronica_llm_list_models", nil)
		got := decodeToolResult[[]llmdomain.ModelSummary](t, res)
		if !reflect.DeepEqual(got, models) {
			t.Errorf("models = %+v, want %+v", got, models)
		}
	})

	t.Run("list zones", func(t *testing.T) {
		res := callLLMTool(t, cli, ctx, "veronica_llm_list_zones", nil)
		got := decodeToolResult[[]llmdomain.ZoneSummary](t, res)
		if !reflect.DeepEqual(got, zones) {
			t.Errorf("zones = %+v, want %+v", got, zones)
		}
	})

	t.Run("doctor", func(t *testing.T) {
		res := callLLMTool(t, cli, ctx, "veronica_llm_doctor", nil)
		got := decodeToolResult[llmdomain.DoctorReport](t, res)
		if !reflect.DeepEqual(got, doctor) {
			t.Errorf("doctor = %+v, want %+v", got, doctor)
		}
	})

	t.Run("recent requests default limit", func(t *testing.T) {
		res := callLLMTool(t, cli, ctx, "veronica_llm_recent_requests", nil)
		got := decodeToolResult[[]llmdomain.RequestLog](t, res)
		if !reflect.DeepEqual(got, requests) {
			t.Errorf("requests = %+v, want %+v", got, requests)
		}
		called, limit := read.recentCall()
		if !called || limit != 0 {
			t.Errorf("RecentRequests called=%v limit=%d, want called=true limit=0", called, limit)
		}
	})

	t.Run("recent requests explicit limit", func(t *testing.T) {
		res := callLLMTool(t, cli, ctx, "veronica_llm_recent_requests", map[string]any{"limit": 25})
		got := decodeToolResult[[]llmdomain.RequestLog](t, res)
		if len(got) != len(requests) {
			t.Errorf("got %d requests, want %d", len(got), len(requests))
		}
		called, limit := read.recentCall()
		if !called || limit != 25 {
			t.Errorf("RecentRequests called=%v limit=%d, want called=true limit=25", called, limit)
		}
	})

	t.Run("recent requests passes negative limit through", func(t *testing.T) {
		res := callLLMTool(t, cli, ctx, "veronica_llm_recent_requests", map[string]any{"limit": -3})
		_ = decodeToolResult[[]llmdomain.RequestLog](t, res)
		_, limit := read.recentCall()
		if limit != -3 {
			t.Errorf("RecentRequests limit = %d, want -3 passed through", limit)
		}
	})
}

func TestReadToolsRejectInvalidArgsAndSurfaceServiceErrors(t *testing.T) {
	t.Parallel()

	read := &fakeRead{}
	cli, ctx := newTestClient(t, read, &fakeControl{})

	invalid := []struct {
		name string
		tool string
		args any
	}{
		{"string limit", "veronica_llm_recent_requests", map[string]any{"limit": "many"}},
		{"fractional limit", "veronica_llm_recent_requests", map[string]any{"limit": 1.5}},
		{"unknown argument on status", "veronica_llm_status", map[string]any{"unexpected": true}},
		{"array arguments payload", "veronica_llm_doctor", []any{"value"}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			res := callLLMTool(t, cli, ctx, tc.tool, tc.args)
			requireToolError(t, res, "invalid arguments")
			if called, _ := read.recentCall(); called {
				t.Error("RecentRequests was called for invalid arguments")
			}
		})
	}

	t.Run("read service error", func(t *testing.T) {
		read.setError(errors.New("store unavailable"))
		t.Cleanup(func() { read.setError(nil) })
		res := callLLMTool(t, cli, ctx, "veronica_llm_status", nil)
		requireToolError(t, res, "store unavailable")
	})
}

func TestToggleAndClearToolsCallService(t *testing.T) {
	t.Parallel()

	wantProvider := llmdomain.ProviderSummary{
		ID:          "hf",
		DisplayName: "HF Router",
		Dialect:     "anthropic",
		Zone:        "default",
		Enabled:     false,
	}
	wantModel := llmdomain.ModelSummary{
		Provider:    "hf",
		ModelID:     "claude-sonnet",
		DisplayName: "Claude Sonnet",
		Zone:        "default",
		Enabled:     true,
	}
	control := &fakeControl{
		providerResult: wantProvider,
		modelResult:    wantModel,
		clearResult:    4,
	}
	cli, ctx := newTestClient(t, &fakeRead{}, control)

	t.Run("toggle provider records false enabled value", func(t *testing.T) {
		control.resetCalls()
		res := callLLMTool(t, cli, ctx, "veronica_llm_toggle_provider", map[string]any{
			"provider": "hf",
			"enabled":  false,
		})
		got := decodeToolResult[llmdomain.ProviderSummary](t, res)
		if !reflect.DeepEqual(got, wantProvider) {
			t.Errorf("toggle provider result = %+v, want %+v", got, wantProvider)
		}
		calls := control.callSnapshot()
		if len(calls) != 1 {
			t.Fatalf("got %d control calls, want 1", len(calls))
		}
		call := calls[0]
		if call.method != "ToggleProvider" || call.provider != "hf" || call.enabled {
			t.Errorf("recorded call = %+v, want ToggleProvider(hf, false)", call)
		}
	})

	t.Run("toggle model", func(t *testing.T) {
		control.resetCalls()
		res := callLLMTool(t, cli, ctx, "veronica_llm_toggle_model", map[string]any{
			"provider": "hf",
			"model":    "claude-sonnet",
			"enabled":  true,
		})
		got := decodeToolResult[llmdomain.ModelSummary](t, res)
		if !reflect.DeepEqual(got, wantModel) {
			t.Errorf("toggle model result = %+v, want %+v", got, wantModel)
		}
		calls := control.callSnapshot()
		if len(calls) != 1 {
			t.Fatalf("got %d control calls, want 1", len(calls))
		}
		call := calls[0]
		if call.method != "ToggleModel" || call.provider != "hf" || call.model != "claude-sonnet" || !call.enabled {
			t.Errorf("recorded call = %+v, want ToggleModel(hf, claude-sonnet, true)", call)
		}
	})

	t.Run("clear cooldown with optional fields", func(t *testing.T) {
		control.resetCalls()
		res := callLLMTool(t, cli, ctx, "veronica_llm_clear_cooldown", map[string]any{
			"zone":         "default",
			"provider":     "hf",
			"model":        "claude-sonnet",
			"token_digest": "digest-123",
		})
		got := decodeToolResult[llmdomain.ClearCooldownResponse](t, res)
		if got.Cleared != 4 {
			t.Errorf("cleared = %d, want 4", got.Cleared)
		}
		calls := control.callSnapshot()
		if len(calls) != 1 {
			t.Fatalf("got %d control calls, want 1", len(calls))
		}
		wantReq := llmdomain.ClearCooldownRequest{
			Zone:        "default",
			Provider:    "hf",
			ModelID:     "claude-sonnet",
			TokenDigest: "digest-123",
		}
		if calls[0].method != "ClearCooldown" || calls[0].clearReq != wantReq {
			t.Errorf("recorded call = %+v, want ClearCooldown(%+v)", calls[0], wantReq)
		}
	})

	t.Run("clear cooldown required fields only", func(t *testing.T) {
		control.resetCalls()
		res := callLLMTool(t, cli, ctx, "veronica_llm_clear_cooldown", map[string]any{
			"zone":     "default",
			"provider": "hf",
		})
		got := decodeToolResult[llmdomain.ClearCooldownResponse](t, res)
		if got.Cleared != 4 {
			t.Errorf("cleared = %d, want 4", got.Cleared)
		}
		calls := control.callSnapshot()
		if len(calls) != 1 {
			t.Fatalf("got %d control calls, want 1", len(calls))
		}
		wantReq := llmdomain.ClearCooldownRequest{Zone: "default", Provider: "hf"}
		if calls[0].clearReq != wantReq {
			t.Errorf("recorded request = %+v, want %+v", calls[0].clearReq, wantReq)
		}
	})

	t.Run("missing or invalid required arguments", func(t *testing.T) {
		cases := []struct {
			name string
			tool string
			args any
			want string
		}{
			{"toggle provider no arguments", "veronica_llm_toggle_provider", nil, "provider is required"},
			{"toggle provider missing provider", "veronica_llm_toggle_provider", map[string]any{"enabled": true}, "provider is required"},
			{"toggle provider empty provider", "veronica_llm_toggle_provider", map[string]any{"provider": "", "enabled": true}, "provider is required"},
			{"toggle provider blank provider", "veronica_llm_toggle_provider", map[string]any{"provider": "   ", "enabled": true}, "provider is required"},
			{"toggle provider missing enabled", "veronica_llm_toggle_provider", map[string]any{"provider": "hf"}, "enabled is required"},
			{"toggle provider non-boolean enabled", "veronica_llm_toggle_provider", map[string]any{"provider": "hf", "enabled": "yes"}, "invalid arguments"},
			{"toggle provider unknown argument", "veronica_llm_toggle_provider", map[string]any{"provider": "hf", "enabled": true, "command": "rm"}, "invalid arguments"},
			{"toggle model missing provider", "veronica_llm_toggle_model", map[string]any{"model": "claude-sonnet", "enabled": true}, "provider is required"},
			{"toggle model missing model", "veronica_llm_toggle_model", map[string]any{"provider": "hf", "enabled": true}, "model is required"},
			{"toggle model empty model", "veronica_llm_toggle_model", map[string]any{"provider": "hf", "model": "", "enabled": true}, "model is required"},
			{"toggle model missing enabled", "veronica_llm_toggle_model", map[string]any{"provider": "hf", "model": "claude-sonnet"}, "enabled is required"},
			{"clear cooldown missing zone", "veronica_llm_clear_cooldown", map[string]any{"provider": "hf"}, "zone is required"},
			{"clear cooldown empty zone", "veronica_llm_clear_cooldown", map[string]any{"zone": "", "provider": "hf"}, "zone is required"},
			{"clear cooldown missing provider", "veronica_llm_clear_cooldown", map[string]any{"zone": "default"}, "provider is required"},
			{"clear cooldown unknown argument", "veronica_llm_clear_cooldown", map[string]any{"zone": "default", "provider": "hf", "secret": "value"}, "invalid arguments"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				control.resetCalls()
				res := callLLMTool(t, cli, ctx, tc.tool, tc.args)
				requireToolError(t, res, tc.want)
				if calls := control.callSnapshot(); len(calls) != 0 {
					t.Errorf("control service called with %+v", calls)
				}
			})
		}
	})

	t.Run("service error is returned as tool error", func(t *testing.T) {
		control.resetCalls()
		control.setError(errors.New("provider not found"))
		t.Cleanup(func() { control.setError(nil) })
		res := callLLMTool(t, cli, ctx, "veronica_llm_toggle_provider", map[string]any{
			"provider": "missing",
			"enabled":  true,
		})
		requireToolError(t, res, "provider not found")
		if calls := control.callSnapshot(); len(calls) != 1 {
			t.Fatalf("got %d control calls, want 1", len(calls))
		}
	})
}

func TestUpdateProviderMetadataStrictSafeAndSecretFree(t *testing.T) {
	t.Parallel()

	updatedAt := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	wantMetadata := llmdomain.ProviderMetadata{
		Provider:    "hf",
		DisplayName: "HF Router",
		Notes:       "primary",
		UpdatedAt:   updatedAt,
	}
	control := &fakeControl{metadataResult: wantMetadata}
	cli, ctx := newTestClient(t, &fakeRead{}, control)

	t.Run("valid display name and notes", func(t *testing.T) {
		control.resetCalls()
		res := callLLMTool(t, cli, ctx, "veronica_llm_update_provider_metadata", map[string]any{
			"provider":     "hf",
			"display_name": "HF Router",
			"notes":        "primary",
		})
		got := decodeToolResult[llmdomain.ProviderMetadata](t, res)
		if !reflect.DeepEqual(got, wantMetadata) {
			t.Errorf("metadata = %+v, want %+v", got, wantMetadata)
		}
		assertResultExcludesMarker(t, res)
		calls := control.callSnapshot()
		if len(calls) != 1 {
			t.Fatalf("got %d control calls, want 1", len(calls))
		}
		call := calls[0]
		if call.method != "UpdateProviderMetadata" || call.provider != "hf" {
			t.Errorf("recorded call = %+v, want UpdateProviderMetadata(hf)", call)
		}
		if call.metadata.DisplayName == nil || *call.metadata.DisplayName != "HF Router" {
			t.Errorf("recorded display_name = %v, want HF Router", call.metadata.DisplayName)
		}
		if call.metadata.Notes == nil || *call.metadata.Notes != "primary" {
			t.Errorf("recorded notes = %v, want primary", call.metadata.Notes)
		}
	})

	t.Run("metadata field presence and clearing", func(t *testing.T) {
		displayName := "New Name"
		empty := ""
		note := "operator note"
		cases := []struct {
			name        string
			args        map[string]any
			wantDisplay *string
			wantNotes   *string
		}{
			{"display name only", map[string]any{"provider": "hf", "display_name": "New Name"}, &displayName, nil},
			{"notes only", map[string]any{"provider": "hf", "notes": "operator note"}, nil, &note},
			{"empty display name clears", map[string]any{"provider": "hf", "display_name": ""}, &empty, nil},
			{"empty notes clears", map[string]any{"provider": "hf", "notes": ""}, nil, &empty},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				control.resetCalls()
				res := callLLMTool(t, cli, ctx, "veronica_llm_update_provider_metadata", tc.args)
				_ = decodeToolResult[llmdomain.ProviderMetadata](t, res)
				assertResultExcludesMarker(t, res)
				calls := control.callSnapshot()
				if len(calls) != 1 {
					t.Fatalf("got %d control calls, want 1", len(calls))
				}
				call := calls[0]
				if call.method != "UpdateProviderMetadata" || call.provider != "hf" {
					t.Errorf("recorded call = %+v, want UpdateProviderMetadata(hf)", call)
				}
				assertOptionalString(t, "display_name", call.metadata.DisplayName, tc.wantDisplay)
				assertOptionalString(t, "notes", call.metadata.Notes, tc.wantNotes)
			})
		}
	})

	t.Run("disallowed keys rejected without calling service", func(t *testing.T) {
		disallowed := []string{
			"command", "secret", "credential", "base_url", "zone", "fallbacks", "oauth", "api_key", "token", "unknown",
		}
		for _, key := range disallowed {
			t.Run(key, func(t *testing.T) {
				control.resetCalls()
				res := callLLMTool(t, cli, ctx, "veronica_llm_update_provider_metadata", map[string]any{
					"provider": "hf",
					key:        forbiddenMarker,
				})
				requireToolError(t, res, "unsupported metadata field")
				assertResultExcludesMarker(t, res)
				if calls := control.callSnapshot(); len(calls) != 0 {
					t.Errorf("control service called with %+v", calls)
				}
			})
		}

		malformed := []struct {
			name string
			args map[string]any
		}{
			{"nested object under display_name", map[string]any{"provider": "hf", "display_name": map[string]any{"secret": forbiddenMarker}}},
			{"array under notes", map[string]any{"provider": "hf", "notes": []any{forbiddenMarker}}},
		}
		for _, tc := range malformed {
			t.Run(tc.name, func(t *testing.T) {
				control.resetCalls()
				res := callLLMTool(t, cli, ctx, "veronica_llm_update_provider_metadata", tc.args)
				requireToolError(t, res, "invalid arguments")
				assertResultExcludesMarker(t, res)
				if calls := control.callSnapshot(); len(calls) != 0 {
					t.Errorf("control service called with %+v", calls)
				}
			})
		}
	})

	t.Run("missing provider or metadata fields rejected", func(t *testing.T) {
		cases := []struct {
			name string
			args any
			want string
		}{
			{"no metadata fields", map[string]any{"provider": "hf"}, "no metadata fields provided"},
			{"empty object", map[string]any{}, "provider is required"},
			{"no arguments", nil, "provider is required"},
			{"missing provider", map[string]any{"display_name": "HF Router"}, "provider is required"},
			{"empty provider", map[string]any{"provider": "", "display_name": "HF Router"}, "provider is required"},
			{"blank provider", map[string]any{"provider": "   ", "notes": "primary"}, "provider is required"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				control.resetCalls()
				res := callLLMTool(t, cli, ctx, "veronica_llm_update_provider_metadata", tc.args)
				requireToolError(t, res, tc.want)
				if calls := control.callSnapshot(); len(calls) != 0 {
					t.Errorf("control service called with %+v", calls)
				}
			})
		}
	})

	t.Run("service error is returned as tool error", func(t *testing.T) {
		control.resetCalls()
		control.setError(errors.New("provider not found"))
		t.Cleanup(func() { control.setError(nil) })
		res := callLLMTool(t, cli, ctx, "veronica_llm_update_provider_metadata", map[string]any{
			"provider":     "missing",
			"display_name": "Missing",
		})
		requireToolError(t, res, "provider not found")
		assertResultExcludesMarker(t, res)
		calls := control.callSnapshot()
		if len(calls) != 1 {
			t.Fatalf("got %d control calls, want 1", len(calls))
		}
		if calls[0].method != "UpdateProviderMetadata" || calls[0].provider != "missing" {
			t.Errorf("recorded call = %+v, want UpdateProviderMetadata(missing)", calls[0])
		}
	})
}

func newTestClient(t *testing.T, read llmdomain.ReadService, control llmdomain.ControlService) (*mcpclient.Client, context.Context) {
	t.Helper()

	s := server.NewMCPServer("llmmeta-test", "1.0.0")
	Register(s, read, control)

	httpSrv := httptest.NewServer(server.NewSSEServer(s))
	t.Cleanup(httpSrv.Close)

	cli, err := mcpclient.NewSSEMCPClient(httpSrv.URL + "/sse")
	if err != nil {
		t.Fatalf("NewSSEMCPClient failed: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)

	if err := cli.Start(ctx); err != nil {
		t.Fatalf("client.Start failed: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })

	if _, err := cli.Initialize(ctx, mcp.InitializeRequest{
		Params: mcp.InitializeParams{
			ClientInfo: mcp.Implementation{Name: "llmmeta-test", Version: "1.0.0"},
		},
	}); err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}
	return cli, ctx
}

func callLLMTool(t *testing.T, cli *mcpclient.Client, ctx context.Context, name string, args any) *mcp.CallToolResult {
	t.Helper()
	params := mcp.CallToolParams{Name: name}
	if args != nil {
		params.Arguments = args
	}
	res, err := cli.CallTool(ctx, mcp.CallToolRequest{Params: params})
	if err != nil {
		t.Fatalf("CallTool %s failed: %v", name, err)
	}
	return res
}

func decodeToolResult[T any](t *testing.T, res *mcp.CallToolResult) T {
	t.Helper()
	if res.IsError {
		t.Fatalf("unexpected tool error: %s", toolResultText(t, res))
	}
	var out T
	if err := json.Unmarshal([]byte(toolResultText(t, res)), &out); err != nil {
		t.Fatalf("decode tool result JSON: %v", err)
	}
	return out
}

func toolResultText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if len(res.Content) == 0 {
		t.Fatal("tool result has no content")
	}
	text, ok := res.Content[0].(mcp.TextContent)
	if !ok {
		t.Fatalf("tool result content = %T, want mcp.TextContent", res.Content[0])
	}
	return text.Text
}

func requireToolError(t *testing.T, res *mcp.CallToolResult, wantText string) {
	t.Helper()
	if !res.IsError {
		t.Fatalf("expected tool error %q, got success: %s", wantText, toolResultText(t, res))
	}
	if got := toolResultText(t, res); got != wantText {
		t.Fatalf("tool error = %q, want %q", got, wantText)
	}
}

const forbiddenMarker = "do-not-echo-me"

func assertResultExcludesMarker(t *testing.T, res *mcp.CallToolResult) {
	t.Helper()
	encoded, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	if strings.Contains(string(encoded), forbiddenMarker) {
		t.Fatalf("result leaked forbidden value %q: %s", forbiddenMarker, encoded)
	}
}

func assertOptionalString(t *testing.T, name string, got, want *string) {
	t.Helper()
	if want == nil {
		if got != nil {
			t.Errorf("%s = %q, want nil", name, *got)
		}
		return
	}
	if got == nil {
		t.Errorf("%s = nil, want %q", name, *want)
		return
	}
	if *got != *want {
		t.Errorf("%s = %q, want %q", name, *got, *want)
	}
}

func sortedJoined(values []string) string {
	sorted := append([]string(nil), values...)
	sort.Strings(sorted)
	return strings.Join(sorted, ",")
}

type fakeRead struct {
	mu sync.Mutex

	status    llmdomain.StatusSnapshot
	providers []llmdomain.ProviderSummary
	models    []llmdomain.ModelSummary
	zones     []llmdomain.ZoneSummary
	requests  []llmdomain.RequestLog
	doctor    llmdomain.DoctorReport
	err       error

	recentCalled bool
	recentLimit  int
}

func (f *fakeRead) Status(context.Context) (llmdomain.StatusSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status, f.err
}

func (f *fakeRead) ListProviders(context.Context) ([]llmdomain.ProviderSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.providers, f.err
}

func (f *fakeRead) ListModels(context.Context) ([]llmdomain.ModelSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.models, f.err
}

func (f *fakeRead) ListZones(context.Context) ([]llmdomain.ZoneSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.zones, f.err
}

func (f *fakeRead) RecentRequests(_ context.Context, limit int) ([]llmdomain.RequestLog, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recentCalled = true
	f.recentLimit = limit
	return f.requests, f.err
}

func (f *fakeRead) Doctor(context.Context) (llmdomain.DoctorReport, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.doctor, f.err
}

func (f *fakeRead) setError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *fakeRead) recentCall() (bool, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.recentCalled, f.recentLimit
}

type controlCall struct {
	method   string
	provider string
	model    string
	enabled  bool
	clearReq llmdomain.ClearCooldownRequest
	metadata llmdomain.ProviderMetadataUpdate
}

type fakeControl struct {
	mu sync.Mutex

	err error

	providerResult llmdomain.ProviderSummary
	modelResult    llmdomain.ModelSummary
	clearResult    int
	metadataResult llmdomain.ProviderMetadata
	calls          []controlCall
}

func (f *fakeControl) ToggleProvider(_ context.Context, providerID string, enabled bool) (llmdomain.ProviderSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record(controlCall{method: "ToggleProvider", provider: providerID, enabled: enabled})
	if f.err != nil {
		return llmdomain.ProviderSummary{}, f.err
	}
	return f.providerResult, nil
}

func (f *fakeControl) UpdateProviderMetadata(_ context.Context, providerID string, update llmdomain.ProviderMetadataUpdate) (llmdomain.ProviderMetadata, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record(controlCall{method: "UpdateProviderMetadata", provider: providerID, metadata: update})
	if f.err != nil {
		return llmdomain.ProviderMetadata{}, f.err
	}
	return f.metadataResult, nil
}

func (f *fakeControl) ToggleModel(_ context.Context, providerID, modelID string, enabled bool) (llmdomain.ModelSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record(controlCall{method: "ToggleModel", provider: providerID, model: modelID, enabled: enabled})
	if f.err != nil {
		return llmdomain.ModelSummary{}, f.err
	}
	return f.modelResult, nil
}

func (f *fakeControl) ClearCooldown(_ context.Context, req llmdomain.ClearCooldownRequest) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record(controlCall{method: "ClearCooldown", clearReq: req})
	if f.err != nil {
		return 0, f.err
	}
	return f.clearResult, nil
}

func (f *fakeControl) record(call controlCall) {
	f.calls = append(f.calls, call)
}

func (f *fakeControl) callSnapshot() []controlCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]controlCall(nil), f.calls...)
}

func (f *fakeControl) resetCalls() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = nil
}

func (f *fakeControl) setError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}
