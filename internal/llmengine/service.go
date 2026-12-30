package llmengine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

const (
	defaultRecentRequestsLimit = 50
	maxRecentRequestsLimit     = 500

	checkStatusOK    = "ok"
	checkStatusWarn  = "warn"
	checkStatusError = "error"

	maxProviderDisplayNameRunes = 128
	maxProviderNotesRunes       = 1024
)

var (
	_ llmdomain.ReadService    = (*Engine)(nil)
	_ llmdomain.ControlService = (*Engine)(nil)
	_ llmdomain.EventStream    = (*Engine)(nil)
)

var (
	errRuntimeStateNotConfigured     = errors.New("llmengine: runtime state store is not configured")
	errCooldownStoreNotConfigured    = errors.New("llmengine: cooldown store is not configured")
	errProviderMetadataNotConfigured = errors.New("llmengine: provider metadata store is not configured")
)

// Status summarizes readiness, configured zones, and runtime store counts.
func (e *Engine) Status(ctx context.Context) (llmdomain.StatusSnapshot, error) {
	readiness := e.Readiness()
	zones, err := e.ListZones(ctx)
	if err != nil {
		return llmdomain.StatusSnapshot{}, err
	}
	models, err := e.cachedModelCount(ctx)
	if err != nil {
		return llmdomain.StatusSnapshot{}, err
	}
	cooldowns, err := e.activeCooldownCount(ctx)
	if err != nil {
		return llmdomain.StatusSnapshot{}, err
	}
	tokens, err := e.activeZoneTokenCount(ctx)
	if err != nil {
		return llmdomain.StatusSnapshot{}, err
	}
	return llmdomain.StatusSnapshot{
		Version:          readiness.Version,
		LLM:              readiness.LLM,
		KeyStore:         readiness.KeyStore,
		DB:               readiness.DB,
		LogWriteFailures: readiness.LogWriteFailures,
		Zones:            zones,
		Providers:        len(e.providers),
		Models:           models,
		ActiveCooldowns:  cooldowns,
		ActiveZoneTokens: tokens,
	}, nil
}

func (e *Engine) cachedModelCount(ctx context.Context) (int, error) {
	total := 0
	for _, providerID := range e.sortedProviderIDs() {
		entries, err := e.modelCache.ListModelCache(ctx, providerID)
		if err != nil {
			return 0, fmt.Errorf("llmengine: list model cache for %q: %w", providerID, err)
		}
		total += len(entries)
	}
	return total, nil
}

func (e *Engine) activeCooldownCount(ctx context.Context) (int, error) {
	active, err := e.listActiveCooldowns(ctx)
	if err != nil {
		return 0, err
	}
	return len(active), nil
}

func (e *Engine) listActiveCooldowns(ctx context.Context) ([]llmdomain.Cooldown, error) {
	if e.cooldowns == nil {
		return make([]llmdomain.Cooldown, 0), nil
	}
	active, err := e.cooldowns.ListCooldowns(ctx, e.now())
	if err != nil {
		return nil, fmt.Errorf("llmengine: list cooldowns: %w", err)
	}
	if active == nil {
		return make([]llmdomain.Cooldown, 0), nil
	}
	return active, nil
}

func (e *Engine) activeZoneTokenCount(ctx context.Context) (int, error) {
	if e.zoneTokens == nil {
		return 0, nil
	}
	tokens, err := e.zoneTokens.ListZoneTokens(ctx)
	if err != nil {
		return 0, fmt.Errorf("llmengine: list zone tokens: %w", err)
	}
	active := 0
	for _, token := range tokens {
		if token.RevokedAt == nil {
			active++
		}
	}
	return active, nil
}

// ListProviders returns configured providers sorted by ID with effective state.
func (e *Engine) ListProviders(ctx context.Context) ([]llmdomain.ProviderSummary, error) {
	summaries := make([]llmdomain.ProviderSummary, 0, len(e.providers))
	for _, providerID := range e.sortedProviderIDs() {
		provider := e.providers[providerID]
		summaries = append(summaries, llmdomain.ProviderSummary{
			ID:          providerID,
			DisplayName: e.providerDisplayName(ctx, providerID),
			Dialect:     provider.Dialect(),
			Zone:        provider.Zone(),
			Enabled:     e.providerEnabled(ctx, providerID),
		})
	}
	return summaries, nil
}

// ListModels returns discovered models for enabled providers sorted by
// provider and model ID, with each model's effective runtime toggle state.
func (e *Engine) ListModels(ctx context.Context) ([]llmdomain.ModelSummary, error) {
	summaries := make([]llmdomain.ModelSummary, 0)
	for _, providerID := range e.sortedProviderIDs() {
		if !e.providerEnabled(ctx, providerID) {
			continue
		}
		entries, err := e.loadModels(ctx, e.providers[providerID])
		if err != nil {
			return nil, fmt.Errorf("llmengine: load models for %q: %w", providerID, err)
		}
		summaries = append(summaries, e.modelSummaries(ctx, providerID, entries)...)
	}
	return summaries, nil
}

func (e *Engine) modelSummaries(ctx context.Context, providerID string, entries []llmdomain.ModelCacheEntry) []llmdomain.ModelSummary {
	sorted := slices.Clone(entries)
	slices.SortFunc(sorted, func(a, b llmdomain.ModelCacheEntry) int {
		return strings.Compare(a.ModelID, b.ModelID)
	})
	providerZone := e.providers[providerID].Zone()
	summaries := make([]llmdomain.ModelSummary, 0, len(sorted))
	for _, entry := range sorted {
		summaries = append(summaries, llmdomain.ModelSummary{
			Provider:    providerID,
			ModelID:     entry.ModelID,
			DisplayName: displayNameOrDefault(entry.DisplayName, entry.ModelID),
			Zone:        providerZone,
			Enabled:     e.effectiveEnabled(ctx, llmdomain.RuntimeScopeModel, modelScopeID(providerID, entry.ModelID)),
		})
	}
	return summaries
}

// enabledModelEntries filters out models disabled in runtime state. Callers
// must already have checked that the provider itself is enabled.
func (e *Engine) enabledModelEntries(ctx context.Context, providerID string, entries []llmdomain.ModelCacheEntry) []llmdomain.ModelCacheEntry {
	out := make([]llmdomain.ModelCacheEntry, 0, len(entries))
	for _, entry := range entries {
		if e.effectiveEnabled(ctx, llmdomain.RuntimeScopeModel, modelScopeID(providerID, entry.ModelID)) {
			out = append(out, entry)
		}
	}
	return out
}

func displayNameOrDefault(displayName, fallback string) string {
	if displayName == "" {
		return fallback
	}
	return displayName
}

// ListZones returns configured zones sorted by name with sorted members.
func (e *Engine) ListZones(_ context.Context) ([]llmdomain.ZoneSummary, error) {
	names := make([]string, 0, len(e.zones))
	for zone := range e.zones {
		names = append(names, string(zone))
	}
	slices.Sort(names)
	summaries := make([]llmdomain.ZoneSummary, 0, len(names))
	for _, name := range names {
		zone := llmdomain.Zone(name)
		summaries = append(summaries, llmdomain.ZoneSummary{
			Name:      name,
			Default:   zone == e.defaultZone,
			Providers: e.zoneProviderIDs(zone),
			Aliases:   sortedAliasNames(e.aliases[zone]),
		})
	}
	return summaries, nil
}

func (e *Engine) zoneProviderIDs(zone llmdomain.Zone) []string {
	providers := e.providersInZone(zone)
	ids := make([]string, 0, len(providers))
	for _, provider := range providers {
		ids = append(ids, provider.ID())
	}
	return ids
}

func sortedAliasNames(zoneAliases map[string]Alias) []string {
	names := make([]string, 0, len(zoneAliases))
	for name := range zoneAliases {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// RecentRequests returns recent request logs with limit clamped to 1..500.
func (e *Engine) RecentRequests(ctx context.Context, limit int) ([]llmdomain.RequestLog, error) {
	return e.logs.RecentRequestLogs(ctx, clampRecentLimit(limit))
}

func clampRecentLimit(limit int) int {
	switch {
	case limit <= 0:
		return defaultRecentRequestsLimit
	case limit > maxRecentRequestsLimit:
		return maxRecentRequestsLimit
	default:
		return limit
	}
}

// Doctor builds an offline-capable health report from readiness and stores.
func (e *Engine) Doctor(ctx context.Context) (llmdomain.DoctorReport, error) {
	readiness := e.Readiness()
	zones, err := e.ListZones(ctx)
	if err != nil {
		return llmdomain.DoctorReport{}, err
	}
	providers, err := e.ListProviders(ctx)
	if err != nil {
		return llmdomain.DoctorReport{}, err
	}
	cooldowns, err := e.listActiveCooldowns(ctx)
	if err != nil {
		return llmdomain.DoctorReport{}, err
	}
	checks := doctorChecks(readiness, e.configPath, len(cooldowns))
	return llmdomain.DoctorReport{
		Version:          readiness.Version,
		ConfigPath:       e.configPath,
		LLM:              readiness.LLM,
		KeyStore:         readiness.KeyStore,
		DB:               readiness.DB,
		LogWriteFailures: readiness.LogWriteFailures,
		Zones:            zones,
		Providers:        providers,
		ActiveCooldowns:  cooldowns,
		Checks:           checks,
		Healthy:          doctorHealthy(checks),
	}, nil
}

func doctorChecks(readiness Readiness, configPath string, activeCooldowns int) []llmdomain.DoctorCheck {
	return []llmdomain.DoctorCheck{
		configCheck(configPath),
		stateCheck("llm", readiness.LLM == "ok", readiness.LLM),
		stateCheck("keystore", readiness.KeyStore == "unlocked", readiness.KeyStore),
		stateCheck("db", readiness.DB == "ok", readiness.DB),
		requestLogsCheck(readiness.LogWriteFailures),
		cooldownsCheck(activeCooldowns),
	}
}

func configCheck(configPath string) llmdomain.DoctorCheck {
	if configPath == "" {
		return llmdomain.DoctorCheck{Name: "config", Status: checkStatusWarn, Detail: "config path unknown"}
	}
	return llmdomain.DoctorCheck{Name: "config", Status: checkStatusOK}
}

func stateCheck(name string, ok bool, state string) llmdomain.DoctorCheck {
	if ok {
		return llmdomain.DoctorCheck{Name: name, Status: checkStatusOK}
	}
	return llmdomain.DoctorCheck{Name: name, Status: checkStatusError, Detail: state}
}

func requestLogsCheck(failures uint64) llmdomain.DoctorCheck {
	if failures == 0 {
		return llmdomain.DoctorCheck{Name: "request_logs", Status: checkStatusOK}
	}
	return llmdomain.DoctorCheck{
		Name:   "request_logs",
		Status: checkStatusError,
		Detail: fmt.Sprintf("%d write failures", failures),
	}
}

func cooldownsCheck(active int) llmdomain.DoctorCheck {
	if active == 0 {
		return llmdomain.DoctorCheck{Name: "cooldowns", Status: checkStatusOK}
	}
	return llmdomain.DoctorCheck{Name: "cooldowns", Status: checkStatusWarn, Detail: fmt.Sprintf("%d active", active)}
}

func doctorHealthy(checks []llmdomain.DoctorCheck) bool {
	for _, check := range checks {
		if check.Status == checkStatusError {
			return false
		}
	}
	return true
}

// ToggleProvider sets a provider's runtime enabled state.
func (e *Engine) ToggleProvider(ctx context.Context, providerID string, enabled bool) (llmdomain.ProviderSummary, error) {
	provider, ok := e.providers[providerID]
	if !ok {
		return llmdomain.ProviderSummary{}, llmdomain.ErrProviderNotFound
	}
	if err := e.setRuntimeState(ctx, llmdomain.RuntimeScopeProvider, providerID, enabled); err != nil {
		return llmdomain.ProviderSummary{}, err
	}
	return llmdomain.ProviderSummary{
		ID:          providerID,
		DisplayName: e.providerDisplayName(ctx, providerID),
		Dialect:     provider.Dialect(),
		Zone:        provider.Zone(),
		Enabled:     enabled,
	}, nil
}

// UpdateProviderMetadata updates operator-provided display metadata for a provider.
func (e *Engine) UpdateProviderMetadata(ctx context.Context, providerID string, update llmdomain.ProviderMetadataUpdate) (llmdomain.ProviderMetadata, error) {
	if _, ok := e.providers[providerID]; !ok {
		return llmdomain.ProviderMetadata{}, fmt.Errorf("llmengine: update provider metadata: %w", llmdomain.ErrProviderNotFound)
	}
	if err := validateProviderMetadataUpdate(update); err != nil {
		return llmdomain.ProviderMetadata{}, err
	}
	if e.providerMetadata == nil {
		return llmdomain.ProviderMetadata{}, errProviderMetadataNotConfigured
	}
	e.metadataMu.Lock()
	defer e.metadataMu.Unlock()
	current, err := e.loadProviderMetadata(ctx, providerID)
	if err != nil {
		return llmdomain.ProviderMetadata{}, err
	}
	next, err := applyProviderMetadataUpdate(current, update)
	if err != nil {
		return llmdomain.ProviderMetadata{}, err
	}
	return e.storeProviderMetadata(ctx, providerID, next)
}

func validateProviderMetadataUpdate(update llmdomain.ProviderMetadataUpdate) error {
	if update.DisplayName == nil && update.Notes == nil {
		return fmt.Errorf("%w: no metadata fields provided", llmdomain.ErrInvalidControlRequest)
	}
	return nil
}

func (e *Engine) loadProviderMetadata(ctx context.Context, providerID string) (llmdomain.ProviderMetadata, error) {
	meta, found, err := e.providerMetadata.GetProviderMetadata(ctx, providerID)
	if err != nil {
		return llmdomain.ProviderMetadata{}, fmt.Errorf("llmengine: get provider metadata: %w", err)
	}
	if !found {
		return llmdomain.ProviderMetadata{Provider: providerID}, nil
	}
	meta.Provider = providerID
	return meta, nil
}

func applyProviderMetadataUpdate(current llmdomain.ProviderMetadata, update llmdomain.ProviderMetadataUpdate) (llmdomain.ProviderMetadata, error) {
	if update.DisplayName != nil {
		current.DisplayName = *update.DisplayName
	}
	if update.Notes != nil {
		current.Notes = *update.Notes
	}
	if err := validateProviderMetadata(current); err != nil {
		return llmdomain.ProviderMetadata{}, err
	}
	return current, nil
}

func validateProviderMetadata(meta llmdomain.ProviderMetadata) error {
	if utf8.RuneCountInString(meta.DisplayName) > maxProviderDisplayNameRunes {
		return fmt.Errorf("%w: display_name must be at most %d characters", llmdomain.ErrInvalidControlRequest, maxProviderDisplayNameRunes)
	}
	if strings.ContainsFunc(meta.DisplayName, invalidDisplayNameRune) {
		return fmt.Errorf("%w: display_name contains invalid characters", llmdomain.ErrInvalidControlRequest)
	}
	if utf8.RuneCountInString(meta.Notes) > maxProviderNotesRunes {
		return fmt.Errorf("%w: notes must be at most %d characters", llmdomain.ErrInvalidControlRequest, maxProviderNotesRunes)
	}
	if strings.ContainsFunc(meta.Notes, invalidNotesRune) {
		return fmt.Errorf("%w: notes contains invalid characters", llmdomain.ErrInvalidControlRequest)
	}
	return nil
}

func invalidDisplayNameRune(r rune) bool {
	return r < 0x20 || r == 0x7f
}

func invalidNotesRune(r rune) bool {
	if r == '\n' || r == '\t' {
		return false
	}
	return r < 0x20 || r == 0x7f
}

func (e *Engine) storeProviderMetadata(ctx context.Context, providerID string, meta llmdomain.ProviderMetadata) (llmdomain.ProviderMetadata, error) {
	meta.Provider = providerID
	meta.UpdatedAt = e.now()
	if err := e.providerMetadata.SetProviderMetadata(ctx, meta); err != nil {
		return llmdomain.ProviderMetadata{}, fmt.Errorf("llmengine: set provider metadata: %w", err)
	}
	return meta, nil
}

func (e *Engine) providerDisplayName(ctx context.Context, providerID string) string {
	if e.providerMetadata == nil {
		return ""
	}
	meta, found, err := e.providerMetadata.GetProviderMetadata(ctx, providerID)
	if err != nil {
		slog.Warn("llm provider metadata lookup failed", "provider", providerID, "error", err)
		return ""
	}
	if !found {
		return ""
	}
	return meta.DisplayName
}

// ToggleModel sets a model's runtime enabled state.
func (e *Engine) ToggleModel(ctx context.Context, providerID, modelID string, enabled bool) (llmdomain.ModelSummary, error) {
	provider, ok := e.providers[providerID]
	if !ok {
		return llmdomain.ModelSummary{}, llmdomain.ErrProviderNotFound
	}
	if modelID == "" {
		return llmdomain.ModelSummary{}, fmt.Errorf("%w: model must not be empty", llmdomain.ErrInvalidControlRequest)
	}
	if err := e.setRuntimeState(ctx, llmdomain.RuntimeScopeModel, modelScopeID(providerID, modelID), enabled); err != nil {
		return llmdomain.ModelSummary{}, err
	}
	return llmdomain.ModelSummary{
		Provider:    providerID,
		ModelID:     modelID,
		DisplayName: e.modelDisplayName(ctx, providerID, modelID),
		Zone:        provider.Zone(),
		Enabled:     enabled,
	}, nil
}

func (e *Engine) setRuntimeState(ctx context.Context, scopeType, scopeID string, enabled bool) error {
	if e.runtimeState == nil {
		return errRuntimeStateNotConfigured
	}
	if err := e.runtimeState.SetRuntimeState(ctx, scopeType, scopeID, enabled, e.now()); err != nil {
		return fmt.Errorf("llmengine: set runtime state: %w", err)
	}
	return nil
}

func (e *Engine) modelDisplayName(ctx context.Context, providerID, modelID string) string {
	entries, err := e.modelCache.ListModelCache(ctx, providerID)
	if err != nil {
		return modelID
	}
	for _, entry := range entries {
		if entry.ModelID == modelID && entry.DisplayName != "" {
			return entry.DisplayName
		}
	}
	return modelID
}

// ClearCooldown clears active cooldown rows matching req and returns the match count.
func (e *Engine) ClearCooldown(ctx context.Context, req llmdomain.ClearCooldownRequest) (int, error) {
	if err := validateClearCooldownRequest(req); err != nil {
		return 0, err
	}
	if e.cooldowns == nil {
		return 0, errCooldownStoreNotConfigured
	}
	active, err := e.cooldowns.ListCooldowns(ctx, e.now())
	if err != nil {
		return 0, fmt.Errorf("llmengine: list cooldowns: %w", err)
	}
	cleared := 0
	for _, cd := range active {
		if !cooldownMatches(cd, req) {
			continue
		}
		if err := e.cooldowns.ClearCooldown(ctx, cooldownQueryFor(cd)); err != nil {
			return 0, fmt.Errorf("llmengine: clear cooldown: %w", err)
		}
		cleared++
	}
	return cleared, nil
}

func validateClearCooldownRequest(req llmdomain.ClearCooldownRequest) error {
	if err := req.Zone.Validate(); err != nil {
		return fmt.Errorf("%w: %w", llmdomain.ErrInvalidControlRequest, err)
	}
	if req.Provider == "" {
		return fmt.Errorf("%w: provider is required", llmdomain.ErrInvalidControlRequest)
	}
	return nil
}

func cooldownMatches(cd llmdomain.Cooldown, req llmdomain.ClearCooldownRequest) bool {
	if cd.Zone != req.Zone || cd.Provider != req.Provider {
		return false
	}
	if req.ModelID != "" && cd.ModelID != req.ModelID {
		return false
	}
	return req.TokenDigest == "" || cd.TokenDigest == req.TokenDigest
}

func cooldownQueryFor(cd llmdomain.Cooldown) llmdomain.CooldownQuery {
	return llmdomain.CooldownQuery{
		Zone:        cd.Zone,
		Provider:    cd.Provider,
		TokenDigest: cd.TokenDigest,
		ModelID:     cd.ModelID,
	}
}

func (e *Engine) sortedProviderIDs() []string {
	ids := make([]string, 0, len(e.providers))
	for id := range e.providers {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}
