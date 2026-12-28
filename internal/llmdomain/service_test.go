package llmdomain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"
)

func TestServiceDTOJSONRoundTrip(t *testing.T) {
	t.Parallel()
	ts := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	cost := 0.25
	zone := ZoneSummary{Name: "work", Default: true, Providers: []string{"copilot"}, Aliases: []string{"fast"}}
	provider := ProviderSummary{ID: "copilot", Dialect: "openai", Zone: "work", Enabled: true}
	namedProvider := ProviderSummary{
		ID: "copilot", DisplayName: "GitHub Copilot", Dialect: "openai", Zone: "work", Enabled: true,
	}
	displayName := "GitHub Copilot"
	notes := "Preferred provider"
	metadata := ProviderMetadata{
		Provider: "copilot", DisplayName: "GitHub Copilot", Notes: "Preferred provider", UpdatedAt: ts,
	}
	metadataUpdate := ProviderMetadataUpdate{DisplayName: &displayName, Notes: &notes}
	model := ModelSummary{Provider: "copilot", ModelID: "gpt-5", DisplayName: "GPT-5", Zone: "work", Enabled: true}
	cooldown := Cooldown{
		Zone: "work", Provider: "copilot", TokenDigest: "digest-1", ModelID: "gpt-5",
		Kind: CooldownKindRateLimit, Reason: "429", Until: ts.Add(time.Minute), UpdatedAt: ts,
	}
	cases := []struct {
		name     string
		value    any
		wantKeys []string
	}{
		{
			name: "StatusSnapshot",
			value: StatusSnapshot{
				Version: "1.2.3", LLM: "ready", KeyStore: "encrypted", DB: "ok",
				LogWriteFailures: 3, Zones: []ZoneSummary{zone},
				Providers: 2, Models: 5, ActiveCooldowns: 1, ActiveZoneTokens: 4,
			},
			wantKeys: []string{
				"version", "llm", "keystore", "db", "log_write_failures",
				"zones", "providers", "models", "active_cooldowns", "active_zone_tokens",
			},
		},
		{
			name:     "ProviderSummary",
			value:    provider,
			wantKeys: []string{"id", "dialect", "zone", "enabled"},
		},
		{
			name:     "ProviderSummaryWithDisplayName",
			value:    namedProvider,
			wantKeys: []string{"id", "display_name", "dialect", "zone", "enabled"},
		},
		{
			name:     "ProviderMetadata",
			value:    metadata,
			wantKeys: []string{"provider", "display_name", "notes", "updated_at"},
		},
		{
			name:     "ProviderMetadataOptionalFieldsOmitted",
			value:    ProviderMetadata{Provider: "copilot", UpdatedAt: ts},
			wantKeys: []string{"provider", "updated_at"},
		},
		{
			name:     "ProviderMetadataUpdate",
			value:    metadataUpdate,
			wantKeys: []string{"display_name", "notes"},
		},
		{
			name:     "ProviderMetadataUpdateNilFieldsOmitted",
			value:    ProviderMetadataUpdate{},
			wantKeys: []string{},
		},
		{
			name:     "ModelSummary",
			value:    model,
			wantKeys: []string{"provider", "model_id", "display_name", "zone", "enabled"},
		},
		{
			name:     "ZoneSummary",
			value:    zone,
			wantKeys: []string{"name", "default", "providers", "aliases"},
		},
		{
			name:     "DoctorCheck",
			value:    DoctorCheck{Name: "config", Status: "ok", Detail: "loaded"},
			wantKeys: []string{"name", "status", "detail"},
		},
		{
			name: "DoctorReport",
			value: DoctorReport{
				Version: "1.2.3", ConfigPath: "/etc/veronica/llm.yaml", LLM: "ready",
				KeyStore: "encrypted", DB: "ok", LogWriteFailures: 1,
				Zones: []ZoneSummary{zone}, Providers: []ProviderSummary{provider},
				ActiveCooldowns: []Cooldown{cooldown},
				Checks:          []DoctorCheck{{Name: "config", Status: "ok"}},
				Healthy:         true,
			},
			wantKeys: []string{
				"version", "config_path", "llm", "keystore", "db", "log_write_failures",
				"zones", "providers", "active_cooldowns", "checks", "healthy",
			},
		},
		{
			name: "RequestEvent",
			value: RequestEvent{
				RequestID: "req-1", AttemptIndex: 2, FallbackFrom: "backup", Timestamp: ts,
				Zone: "work", Provider: "copilot", Model: "gpt-5", StatusCode: 429,
				FailureClass: FailureRateLimit, TTFTMs: 120, DurationMs: 350,
				InputTokens: 10, CachedInputTokens: 2, CacheWriteTokens: 3,
				OutputTokens: 4, ReasoningTokens: 1, InputUnreported: true, OutputUnreported: true,
			},
			wantKeys: []string{
				"request_id", "attempt_index", "fallback_from", "timestamp", "zone",
				"provider", "model", "status_code", "failure_class", "ttft_ms",
				"duration_ms", "input_tokens", "cached_input_tokens", "cache_write_tokens",
				"output_tokens", "reasoning_tokens", "input_unreported", "output_unreported",
			},
		},
		{
			name:     "ClearCooldownRequest",
			value:    ClearCooldownRequest{Zone: "work", Provider: "copilot", ModelID: "gpt-5", TokenDigest: "digest-1"},
			wantKeys: []string{"zone", "provider", "model_id", "token_digest"},
		},
		{
			name: "CopilotLoginStart",
			value: CopilotLoginStart{
				Provider: "copilot", DeviceCode: "device-1", UserCode: "ABCD-1234",
				VerificationURI: "https://example.test/device", Interval: 5, ExpiresIn: 900,
			},
			wantKeys: []string{"provider", "device_code", "user_code", "verification_uri", "interval", "expires_in"},
		},
		{
			name:     "CopilotLoginPoll",
			value:    CopilotLoginPoll{Provider: "copilot", Status: CopilotLoginComplete, KeyName: "oauth"},
			wantKeys: []string{"provider", "status", "key_name"},
		},
		{
			name:     "ToggleProviderRequest",
			value:    ToggleProviderRequest{Enabled: true},
			wantKeys: []string{"enabled"},
		},
		{
			name:     "ToggleModelRequest",
			value:    ToggleModelRequest{Provider: "copilot", Model: "gpt-5", Enabled: false},
			wantKeys: []string{"provider", "model", "enabled"},
		},
		{
			name:     "ClearCooldownResponse",
			value:    ClearCooldownResponse{Cleared: 2},
			wantKeys: []string{"cleared"},
		},
		{
			name:     "CopilotLoginStartRequest",
			value:    CopilotLoginStartRequest{Provider: "copilot"},
			wantKeys: []string{"provider"},
		},
		{
			name:     "CopilotLoginPollRequest",
			value:    CopilotLoginPollRequest{Provider: "copilot", DeviceCode: "device-1"},
			wantKeys: []string{"provider", "device_code"},
		},
		{
			name: "RequestLog",
			value: RequestLog{
				ID: 9, RequestID: "req-9", AttemptIndex: 2, FallbackFrom: "backup",
				UpstreamRequestID: "up-1", Timestamp: ts, Zone: "work", Provider: "copilot",
				Model: "gpt-5", StatusCode: 429, FailureClass: FailureRateLimit,
				TTFTMs: 120, DurationMs: 340, InputTokens: 100, CachedInputTokens: 20,
				CacheWriteTokens: 5, OutputTokens: 30, ReasoningTokens: 7,
				InputUnreported: true, OutputUnreported: true, CostUSD: &cost,
			},
			wantKeys: []string{
				"id", "request_id", "attempt_index", "fallback_from", "upstream_request_id",
				"ts", "zone", "provider", "model", "status_code", "failure_class",
				"ttft_ms", "duration_ms", "input_tokens", "cached_input_tokens",
				"cache_write_tokens", "output_tokens", "reasoning_tokens",
				"input_unreported", "output_unreported", "cost_usd",
			},
		},
		{
			name:     "Cooldown",
			value:    cooldown,
			wantKeys: []string{"zone", "provider", "token_digest", "model_id", "kind", "reason", "until", "updated_at"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertJSONRoundTrip(t, tc.value, tc.wantKeys)
		})
	}
}

func assertJSONRoundTrip(t *testing.T, value any, wantKeys []string) {
	t.Helper()
	raw, object := marshalJSONObject(t, value)
	gotKeys := make([]string, 0, len(object))
	for key := range object {
		gotKeys = append(gotKeys, key)
	}
	slices.Sort(gotKeys)
	want := slices.Clone(wantKeys)
	slices.Sort(want)
	if !slices.Equal(gotKeys, want) {
		t.Errorf("JSON keys = %v, want %v", gotKeys, want)
	}
	out := reflect.New(reflect.TypeOf(value))
	if err := json.Unmarshal(raw, out.Interface()); err != nil {
		t.Fatalf("json.Unmarshal(%T) error = %v", value, err)
	}
	if got := out.Elem().Interface(); !reflect.DeepEqual(got, value) {
		t.Errorf("round trip = %#v, want %#v", got, value)
	}
}

func marshalJSONObject(t *testing.T, value any) ([]byte, map[string]json.RawMessage) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("json.Marshal(%T) error = %v", value, err)
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatalf("json.Unmarshal(%T) into object error = %v", value, err)
	}
	return raw, object
}

func TestRequestEventFromLog(t *testing.T) {
	t.Parallel()
	ts := time.Date(2026, 12, 24, 13, 14, 15, 0, time.UTC)
	cost := 0.42
	entry := RequestLog{
		ID: 17, RequestID: "req-1", AttemptIndex: 2, FallbackFrom: "primary",
		UpstreamRequestID: "upstream-secret", Timestamp: ts, Zone: "work",
		Provider: "copilot", Model: "gpt-5", StatusCode: 429,
		FailureClass: FailureRateLimit, TTFTMs: 120, DurationMs: 350,
		InputTokens: 10, CachedInputTokens: 2, CacheWriteTokens: 3,
		OutputTokens: 4, ReasoningTokens: 1, InputUnreported: true,
		OutputUnreported: true, CostUSD: &cost,
	}
	want := RequestEvent{
		RequestID: "req-1", AttemptIndex: 2, FallbackFrom: "primary", Timestamp: ts,
		Zone: "work", Provider: "copilot", Model: "gpt-5", StatusCode: 429,
		FailureClass: FailureRateLimit, TTFTMs: 120, DurationMs: 350,
		InputTokens: 10, CachedInputTokens: 2, CacheWriteTokens: 3,
		OutputTokens: 4, ReasoningTokens: 1, InputUnreported: true, OutputUnreported: true,
	}
	if got := RequestEventFromLog(entry); got != want {
		t.Fatalf("RequestEventFromLog() = %+v, want %+v", got, want)
	}
	_, object := marshalJSONObject(t, RequestEventFromLog(entry))
	for _, forbidden := range []string{"id", "upstream_request_id", "cost_usd", "prompt", "content"} {
		if _, ok := object[forbidden]; ok {
			t.Errorf("RequestEvent JSON contains forbidden key %q", forbidden)
		}
	}
	if entry.ID != 17 || entry.UpstreamRequestID != "upstream-secret" ||
		entry.CostUSD == nil || *entry.CostUSD != cost {
		t.Errorf("RequestEventFromLog modified input entry: %+v", entry)
	}
}

type fakeReadService struct{}

func (fakeReadService) Status(context.Context) (StatusSnapshot, error) { return StatusSnapshot{}, nil }
func (fakeReadService) ListProviders(context.Context) ([]ProviderSummary, error) {
	return nil, nil
}
func (fakeReadService) ListModels(context.Context) ([]ModelSummary, error) { return nil, nil }
func (fakeReadService) ListZones(context.Context) ([]ZoneSummary, error)   { return nil, nil }
func (fakeReadService) RecentRequests(context.Context, int) ([]RequestLog, error) {
	return nil, nil
}
func (fakeReadService) Doctor(context.Context) (DoctorReport, error) { return DoctorReport{}, nil }

type fakeControlService struct{}

func (fakeControlService) ToggleProvider(context.Context, string, bool) (ProviderSummary, error) {
	return ProviderSummary{}, nil
}
func (fakeControlService) ToggleModel(context.Context, string, string, bool) (ModelSummary, error) {
	return ModelSummary{}, nil
}
func (fakeControlService) ClearCooldown(context.Context, ClearCooldownRequest) (int, error) {
	return 0, nil
}
func (fakeControlService) UpdateProviderMetadata(context.Context, string, ProviderMetadataUpdate) (ProviderMetadata, error) {
	return ProviderMetadata{}, nil
}

type fakeAuthFlowService struct{}

func (fakeAuthFlowService) StartCopilotLogin(context.Context, string) (CopilotLoginStart, error) {
	return CopilotLoginStart{}, nil
}
func (fakeAuthFlowService) PollCopilotLogin(context.Context, string, string) (CopilotLoginPoll, error) {
	return CopilotLoginPoll{}, nil
}

type fakeEventStream struct{}

func (fakeEventStream) SubscribeEvents(context.Context) (<-chan RequestEvent, error) {
	ch := make(chan RequestEvent)
	close(ch)
	return ch, nil
}

type fakeProviderMetadataStore struct{}

func (fakeProviderMetadataStore) GetProviderMetadata(context.Context, string) (ProviderMetadata, bool, error) {
	return ProviderMetadata{}, false, nil
}
func (fakeProviderMetadataStore) SetProviderMetadata(context.Context, ProviderMetadata) error {
	return nil
}
func (fakeProviderMetadataStore) ListProviderMetadata(context.Context) ([]ProviderMetadata, error) {
	return nil, nil
}

var (
	_ ReadService           = fakeReadService{}
	_ ControlService        = fakeControlService{}
	_ AuthFlowService       = fakeAuthFlowService{}
	_ EventStream           = fakeEventStream{}
	_ ProviderMetadataStore = fakeProviderMetadataStore{}
)

func TestFakeProviderMetadataStoreSatisfiesInterface(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := ProviderMetadataStore(fakeProviderMetadataStore{})
	if _, ok, err := store.GetProviderMetadata(ctx, "copilot"); err != nil || ok {
		t.Errorf("GetProviderMetadata() = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
	if err := store.SetProviderMetadata(ctx, ProviderMetadata{Provider: "copilot"}); err != nil {
		t.Errorf("SetProviderMetadata() error = %v", err)
	}
	if _, err := store.ListProviderMetadata(ctx); err != nil {
		t.Errorf("ListProviderMetadata() error = %v", err)
	}
}

func TestFakeServicesSatisfyInterfaces(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	read := ReadService(fakeReadService{})
	if _, err := read.Status(ctx); err != nil {
		t.Errorf("Status() error = %v", err)
	}
	if _, err := read.ListProviders(ctx); err != nil {
		t.Errorf("ListProviders() error = %v", err)
	}
	if _, err := read.ListModels(ctx); err != nil {
		t.Errorf("ListModels() error = %v", err)
	}
	if _, err := read.ListZones(ctx); err != nil {
		t.Errorf("ListZones() error = %v", err)
	}
	if _, err := read.RecentRequests(ctx, 10); err != nil {
		t.Errorf("RecentRequests() error = %v", err)
	}
	if _, err := read.Doctor(ctx); err != nil {
		t.Errorf("Doctor() error = %v", err)
	}
	control := ControlService(fakeControlService{})
	if _, err := control.ToggleProvider(ctx, "copilot", true); err != nil {
		t.Errorf("ToggleProvider() error = %v", err)
	}
	if _, err := control.ToggleModel(ctx, "copilot", "gpt-5", true); err != nil {
		t.Errorf("ToggleModel() error = %v", err)
	}
	if _, err := control.ClearCooldown(ctx, ClearCooldownRequest{}); err != nil {
		t.Errorf("ClearCooldown() error = %v", err)
	}
	if _, err := control.UpdateProviderMetadata(ctx, "copilot", ProviderMetadataUpdate{}); err != nil {
		t.Errorf("UpdateProviderMetadata() error = %v", err)
	}
	authFlow := AuthFlowService(fakeAuthFlowService{})
	if _, err := authFlow.StartCopilotLogin(ctx, "copilot"); err != nil {
		t.Errorf("StartCopilotLogin() error = %v", err)
	}
	if _, err := authFlow.PollCopilotLogin(ctx, "copilot", "device-1"); err != nil {
		t.Errorf("PollCopilotLogin() error = %v", err)
	}
	stream := EventStream(fakeEventStream{})
	if ch, err := stream.SubscribeEvents(ctx); err != nil || ch == nil {
		t.Errorf("SubscribeEvents() = (%v, %v), want non-nil channel and nil error", ch, err)
	}

	sentinels := []error{ErrProviderNotFound, ErrModelNotFound, ErrCopilotLoginUnsupported, ErrInvalidControlRequest}
	for i, sentinel := range sentinels {
		if !errors.Is(sentinel, sentinel) {
			t.Errorf("errors.Is(%v, %v) = false, want true", sentinel, sentinel)
		}
		if !errors.Is(fmt.Errorf("wrapped: %w", sentinel), sentinel) {
			t.Errorf("errors.Is(wrapped %v, %v) = false, want true", sentinel, sentinel)
		}
		for j, other := range sentinels {
			if i != j && errors.Is(sentinel, other) {
				t.Errorf("errors.Is(%v, %v) = true, want false", sentinel, other)
			}
		}
	}
}
