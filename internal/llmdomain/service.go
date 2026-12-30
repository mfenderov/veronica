package llmdomain

import (
	"context"
	"errors"
	"time"
)

// Runtime state scope types stored in runtime_state.
const (
	RuntimeScopeProvider = "provider"
	RuntimeScopeModel    = "model"
)

// Copilot device login status values.
const (
	CopilotLoginPending  = "pending"
	CopilotLoginSlowDown = "slow_down"
	CopilotLoginComplete = "complete"
	CopilotLoginExpired  = "expired"
	CopilotLoginDenied   = "denied"
)

// Sentinel errors returned by control services.
var (
	ErrProviderNotFound        = errors.New("provider not found")
	ErrModelNotFound           = errors.New("model not found")
	ErrCopilotLoginUnsupported = errors.New("copilot login unsupported")
	ErrInvalidControlRequest   = errors.New("invalid control request")
)

// StatusSnapshot summarizes runtime status for the control API and TUI.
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

// ProviderSummary describes one configured provider and its runtime state.
type ProviderSummary struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name,omitempty"`
	Dialect     string `json:"dialect"`
	Zone        Zone   `json:"zone"`
	Enabled     bool   `json:"enabled"`
}

// ProviderMetadata stores operator-provided display metadata for one provider.
type ProviderMetadata struct {
	Provider    string    `json:"provider"`
	DisplayName string    `json:"display_name,omitempty"`
	Notes       string    `json:"notes,omitempty"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// ProviderMetadataUpdate sets optional provider metadata fields.
type ProviderMetadataUpdate struct {
	DisplayName *string `json:"display_name,omitempty"`
	Notes       *string `json:"notes,omitempty"`
}

// ModelSummary describes one discovered model and its runtime state.
type ModelSummary struct {
	Provider    string `json:"provider"`
	ModelID     string `json:"model_id"`
	DisplayName string `json:"display_name"`
	Zone        Zone   `json:"zone"`
	Enabled     bool   `json:"enabled"`
}

// ZoneSummary describes one trust zone and its configured routing members.
type ZoneSummary struct {
	Name      string   `json:"name"`
	Default   bool     `json:"default"`
	Providers []string `json:"providers"`
	Aliases   []string `json:"aliases"`
}

// DoctorCheck is one diagnostic result in a DoctorReport.
type DoctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"` // "ok" | "warn" | "error"
	Detail string `json:"detail,omitempty"`
}

// DoctorReport is the offline or online health report for the gateway.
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

// RequestEvent is the content-free event published for each logged attempt.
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

// ClearCooldownRequest selects cooldown rows to clear.
type ClearCooldownRequest struct {
	Zone        Zone   `json:"zone"`
	Provider    string `json:"provider"`
	ModelID     string `json:"model_id,omitempty"`
	TokenDigest string `json:"token_digest,omitempty"`
}

// CopilotLoginStart is the device-flow challenge returned when login starts.
type CopilotLoginStart struct {
	Provider        string `json:"provider"`
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	Interval        int    `json:"interval"`
	ExpiresIn       int    `json:"expires_in"`
}

// CopilotLoginPoll reports the current status of a device-flow login.
type CopilotLoginPoll struct {
	Provider string `json:"provider"`
	Status   string `json:"status"`
	KeyName  string `json:"key_name,omitempty"`
}

// ToggleProviderRequest sets a provider's runtime enabled state.
type ToggleProviderRequest struct {
	Enabled bool `json:"enabled"`
}

// ToggleModelRequest sets a model's runtime enabled state.
type ToggleModelRequest struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Enabled  bool   `json:"enabled"`
}

// ClearCooldownResponse reports how many cooldown rows were cleared.
type ClearCooldownResponse struct {
	Cleared int `json:"cleared"`
}

// CopilotLoginStartRequest names the provider to start device login for.
type CopilotLoginStartRequest struct {
	Provider string `json:"provider"`
}

// CopilotLoginPollRequest names an in-progress device login to poll.
type CopilotLoginPollRequest struct {
	Provider   string `json:"provider"`
	DeviceCode string `json:"device_code"`
}

// RequestEventFromLog projects a stored request log onto its content-free event.
func RequestEventFromLog(entry RequestLog) RequestEvent {
	return RequestEvent{
		RequestID:         entry.RequestID,
		AttemptIndex:      entry.AttemptIndex,
		FallbackFrom:      entry.FallbackFrom,
		Timestamp:         entry.Timestamp,
		Zone:              entry.Zone,
		Provider:          entry.Provider,
		Model:             entry.Model,
		StatusCode:        entry.StatusCode,
		FailureClass:      entry.FailureClass,
		TTFTMs:            entry.TTFTMs,
		DurationMs:        entry.DurationMs,
		InputTokens:       entry.InputTokens,
		CachedInputTokens: entry.CachedInputTokens,
		CacheWriteTokens:  entry.CacheWriteTokens,
		OutputTokens:      entry.OutputTokens,
		ReasoningTokens:   entry.ReasoningTokens,
		InputUnreported:   entry.InputUnreported,
		OutputUnreported:  entry.OutputUnreported,
	}
}

// ReadService exposes read-only control API queries.
type ReadService interface {
	Status(ctx context.Context) (StatusSnapshot, error)
	ListProviders(ctx context.Context) ([]ProviderSummary, error)
	ListModels(ctx context.Context) ([]ModelSummary, error)
	ListZones(ctx context.Context) ([]ZoneSummary, error)
	RecentRequests(ctx context.Context, limit int) ([]RequestLog, error)
	Doctor(ctx context.Context) (DoctorReport, error)
}

// ControlService exposes runtime control operations.
type ControlService interface {
	ToggleProvider(ctx context.Context, providerID string, enabled bool) (ProviderSummary, error)
	UpdateProviderMetadata(ctx context.Context, providerID string, update ProviderMetadataUpdate) (ProviderMetadata, error)
	ToggleModel(ctx context.Context, providerID, modelID string, enabled bool) (ModelSummary, error)
	ClearCooldown(ctx context.Context, req ClearCooldownRequest) (int, error)
}

// AuthFlowService exposes interactive provider login flows.
type AuthFlowService interface {
	StartCopilotLogin(ctx context.Context, providerID string) (CopilotLoginStart, error)
	PollCopilotLogin(ctx context.Context, providerID, deviceCode string) (CopilotLoginPoll, error)
}

// EventStream publishes content-free attempt events to subscribers.
type EventStream interface {
	SubscribeEvents(ctx context.Context) (<-chan RequestEvent, error)
}
