package llmengine

import (
	"context"
	"log/slog"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

func (e *Engine) providerEnabled(ctx context.Context, providerID string) bool {
	return e.effectiveEnabled(ctx, llmdomain.RuntimeScopeProvider, providerID)
}

func (e *Engine) targetEnabled(ctx context.Context, target Target) bool {
	if !e.providerEnabled(ctx, target.ProviderID) {
		return false
	}
	return e.effectiveEnabled(ctx, llmdomain.RuntimeScopeModel, modelScopeID(target.ProviderID, target.Model))
}

func modelScopeID(providerID, modelID string) string {
	return providerID + "/" + modelID
}

// effectiveEnabled reports whether a runtime-state scope is enabled. Missing
// state, a nil store, and store errors fail open as enabled.
func (e *Engine) effectiveEnabled(ctx context.Context, scopeType, scopeID string) bool {
	if e.runtimeState == nil {
		return true
	}
	enabled, found, err := e.runtimeState.GetRuntimeState(ctx, scopeType, scopeID)
	if err != nil {
		slog.Warn("llm runtime state lookup failed", "scope_type", scopeType, "scope_id", scopeID, "error", err)
		return true
	}
	return !found || enabled
}
