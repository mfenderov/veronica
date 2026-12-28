// Package llmmeta registers the veronica_llm_* MCP meta-tools over the LLM
// domain read and control services.
package llmmeta

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/mfenderov/veronica/internal/llmdomain"
)

const (
	errInvalidArguments         = "invalid arguments"
	errUnsupportedMetadataField = "unsupported metadata field"
	errNoMetadataFields         = "no metadata fields provided"
	errProviderRequired         = "provider is required"
	errModelRequired            = "model is required"
	errZoneRequired             = "zone is required"
	errEnabledRequired          = "enabled is required"
	errResultEncoding           = "failed to encode result"
)

type tools struct {
	read    llmdomain.ReadService
	control llmdomain.ControlService
}

type recentRequestsArgs struct {
	Limit *int `json:"limit"`
}

type toggleProviderArgs struct {
	Provider *string `json:"provider"`
	Enabled  *bool   `json:"enabled"`
}

type toggleModelArgs struct {
	Provider *string `json:"provider"`
	Model    *string `json:"model"`
	Enabled  *bool   `json:"enabled"`
}

type clearCooldownArgs struct {
	Zone        *string `json:"zone"`
	Provider    *string `json:"provider"`
	Model       string  `json:"model"`
	TokenDigest string  `json:"token_digest"`
}

type updateMetadataArgs struct {
	Provider    *string `json:"provider"`
	DisplayName *string `json:"display_name"`
	Notes       *string `json:"notes"`
}

// Register adds the veronica_llm_* meta-tools to the MCP server. Read tools
// use only ReadService and control tools use only ControlService.
func Register(s *server.MCPServer, read llmdomain.ReadService, control llmdomain.ControlService) {
	t := &tools{read: read, control: control}

	s.AddTool(mcp.NewTool("veronica_llm_status",
		mcp.WithDescription("Show Veronica LLM gateway status"),
	), t.status)
	s.AddTool(mcp.NewTool("veronica_llm_list_providers",
		mcp.WithDescription("List configured LLM providers and their runtime state"),
	), t.listProviders)
	s.AddTool(mcp.NewTool("veronica_llm_list_models",
		mcp.WithDescription("List discovered LLM models and their runtime state"),
	), t.listModels)
	s.AddTool(mcp.NewTool("veronica_llm_list_zones",
		mcp.WithDescription("List configured LLM trust zones and routing members"),
	), t.listZones)
	s.AddTool(mcp.NewTool("veronica_llm_recent_requests",
		mcp.WithDescription("List recent LLM request log entries"),
		mcp.WithInteger("limit", mcp.Description("Maximum number of recent entries; 0 uses the service default")),
	), t.recentRequests)
	s.AddTool(mcp.NewTool("veronica_llm_doctor",
		mcp.WithDescription("Run LLM gateway diagnostics"),
	), t.doctor)
	s.AddTool(mcp.NewTool("veronica_llm_toggle_provider",
		mcp.WithDescription("Enable or disable an LLM provider"),
		mcp.WithString("provider", mcp.Required(), mcp.Description("Provider ID")),
		mcp.WithBoolean("enabled", mcp.Required(), mcp.Description("Whether the provider is enabled")),
	), t.toggleProvider)
	s.AddTool(mcp.NewTool("veronica_llm_toggle_model",
		mcp.WithDescription("Enable or disable an LLM model"),
		mcp.WithString("provider", mcp.Required(), mcp.Description("Provider ID")),
		mcp.WithString("model", mcp.Required(), mcp.Description("Model ID")),
		mcp.WithBoolean("enabled", mcp.Required(), mcp.Description("Whether the model is enabled")),
	), t.toggleModel)
	s.AddTool(mcp.NewTool("veronica_llm_clear_cooldown",
		mcp.WithDescription("Clear active LLM cooldown records matching the given fields"),
		mcp.WithString("zone", mcp.Required(), mcp.Description("Zone name")),
		mcp.WithString("provider", mcp.Required(), mcp.Description("Provider ID")),
		mcp.WithString("model", mcp.Description("Optional model ID")),
		mcp.WithString("token_digest", mcp.Description("Optional provider token digest")),
	), t.clearCooldown)
	s.AddTool(mcp.NewTool("veronica_llm_update_provider_metadata",
		mcp.WithDescription("Update operator display metadata for an LLM provider"),
		mcp.WithString("provider", mcp.Required(), mcp.Description("Provider ID")),
		mcp.WithString("display_name", mcp.Description("Optional display name; an empty string clears it")),
		mcp.WithString("notes", mcp.Description("Optional notes; an empty string clears them")),
	), t.updateProviderMetadata)
}

func (t *tools) status(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if !validNoArgs(req.Params.Arguments) {
		return mcp.NewToolResultError(errInvalidArguments), nil
	}
	return serviceResult(t.read.Status(ctx))
}

func (t *tools) listProviders(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if !validNoArgs(req.Params.Arguments) {
		return mcp.NewToolResultError(errInvalidArguments), nil
	}
	return serviceResult(t.read.ListProviders(ctx))
}

func (t *tools) listModels(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if !validNoArgs(req.Params.Arguments) {
		return mcp.NewToolResultError(errInvalidArguments), nil
	}
	return serviceResult(t.read.ListModels(ctx))
}

func (t *tools) listZones(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if !validNoArgs(req.Params.Arguments) {
		return mcp.NewToolResultError(errInvalidArguments), nil
	}
	return serviceResult(t.read.ListZones(ctx))
}

func (t *tools) recentRequests(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args recentRequestsArgs
	if err := decodeArgs(req.Params.Arguments, &args); err != nil {
		return mcp.NewToolResultError(errInvalidArguments), nil
	}
	limit := 0
	if args.Limit != nil {
		limit = *args.Limit
	}
	return serviceResult(t.read.RecentRequests(ctx, limit))
}

func (t *tools) doctor(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if !validNoArgs(req.Params.Arguments) {
		return mcp.NewToolResultError(errInvalidArguments), nil
	}
	return serviceResult(t.read.Doctor(ctx))
}

func (t *tools) toggleProvider(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args toggleProviderArgs
	if err := decodeArgs(req.Params.Arguments, &args); err != nil {
		return mcp.NewToolResultError(errInvalidArguments), nil
	}
	provider, ok := requiredString(args.Provider)
	if !ok {
		return mcp.NewToolResultError(errProviderRequired), nil
	}
	if args.Enabled == nil {
		return mcp.NewToolResultError(errEnabledRequired), nil
	}
	return serviceResult(t.control.ToggleProvider(ctx, provider, *args.Enabled))
}

func (t *tools) toggleModel(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args toggleModelArgs
	if err := decodeArgs(req.Params.Arguments, &args); err != nil {
		return mcp.NewToolResultError(errInvalidArguments), nil
	}
	provider, ok := requiredString(args.Provider)
	if !ok {
		return mcp.NewToolResultError(errProviderRequired), nil
	}
	model, ok := requiredString(args.Model)
	if !ok {
		return mcp.NewToolResultError(errModelRequired), nil
	}
	if args.Enabled == nil {
		return mcp.NewToolResultError(errEnabledRequired), nil
	}
	return serviceResult(t.control.ToggleModel(ctx, provider, model, *args.Enabled))
}

func (t *tools) clearCooldown(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args clearCooldownArgs
	if err := decodeArgs(req.Params.Arguments, &args); err != nil {
		return mcp.NewToolResultError(errInvalidArguments), nil
	}
	zone, ok := requiredString(args.Zone)
	if !ok {
		return mcp.NewToolResultError(errZoneRequired), nil
	}
	provider, ok := requiredString(args.Provider)
	if !ok {
		return mcp.NewToolResultError(errProviderRequired), nil
	}
	cleared, err := t.control.ClearCooldown(ctx, llmdomain.ClearCooldownRequest{
		Zone:        llmdomain.Zone(zone),
		Provider:    provider,
		ModelID:     args.Model,
		TokenDigest: args.TokenDigest,
	})
	return serviceResult(llmdomain.ClearCooldownResponse{Cleared: cleared}, err)
}

func (t *tools) updateProviderMetadata(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	provider, update, errMsg := parseMetadataArgs(req.Params.Arguments)
	if errMsg != "" {
		return mcp.NewToolResultError(errMsg), nil
	}
	return serviceResult(t.control.UpdateProviderMetadata(ctx, provider, update))
}

func parseMetadataArgs(raw any) (string, llmdomain.ProviderMetadataUpdate, string) {
	data, err := marshalArgs(raw)
	if err != nil {
		return "", llmdomain.ProviderMetadataUpdate{}, errInvalidArguments
	}
	return parseMetadataJSON(data)
}

func parseMetadataJSON(data []byte) (string, llmdomain.ProviderMetadataUpdate, string) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return "", llmdomain.ProviderMetadataUpdate{}, errInvalidArguments
	}
	if hasUnsupportedMetadataKey(fields) {
		return "", llmdomain.ProviderMetadataUpdate{}, errUnsupportedMetadataField
	}
	var args updateMetadataArgs
	if err := decodeStrict(data, &args); err != nil {
		return "", llmdomain.ProviderMetadataUpdate{}, errInvalidArguments
	}
	return buildMetadataUpdate(args)
}

func hasUnsupportedMetadataKey(fields map[string]json.RawMessage) bool {
	for key := range fields {
		switch key {
		case "provider", "display_name", "notes":
		default:
			return true
		}
	}
	return false
}

func buildMetadataUpdate(args updateMetadataArgs) (string, llmdomain.ProviderMetadataUpdate, string) {
	provider, ok := requiredString(args.Provider)
	if !ok {
		return "", llmdomain.ProviderMetadataUpdate{}, errProviderRequired
	}
	update := llmdomain.ProviderMetadataUpdate{
		DisplayName: args.DisplayName,
		Notes:       args.Notes,
	}
	if update.DisplayName == nil && update.Notes == nil {
		return "", llmdomain.ProviderMetadataUpdate{}, errNoMetadataFields
	}
	return provider, update, ""
}

func serviceResult[T any](value T, err error) (*mcp.CallToolResult, error) {
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return jsonResult(value), nil
}

func jsonResult(value any) *mcp.CallToolResult {
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return mcp.NewToolResultError(errResultEncoding)
	}
	return mcp.NewToolResultText(string(encoded))
}

func validNoArgs(raw any) bool {
	var args struct{}
	return decodeArgs(raw, &args) == nil
}

func decodeArgs(raw any, target any) error {
	data, err := marshalArgs(raw)
	if err != nil {
		return err
	}
	return decodeStrict(data, target)
}

func decodeStrict(data []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(target)
}

func marshalArgs(raw any) ([]byte, error) {
	if raw == nil {
		return []byte("{}"), nil
	}
	return json.Marshal(raw)
}

func requiredString(value *string) (string, bool) {
	if value == nil || strings.TrimSpace(*value) == "" {
		return "", false
	}
	return *value, true
}
