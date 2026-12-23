// Package meta implements administrative meta-tools and management handlers for the Veronica pod.
package meta

import (
	"context"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/mfenderov/veronica/internal/domain"
	"github.com/mfenderov/veronica/internal/registry"
)

// ClientFactory defines an abstraction for instantiating downstream MCP clients.
type ClientFactory interface {
	CreateClient(ctx context.Context, cfg domain.ModuleConfig) (domain.DownstreamClient, error)
}

// Handler implements domain.PodService to manage modules, authentication, and gateway status.
type Handler struct {
	registry      *registry.Registry
	authStore     domain.AuthStore
	tokenProvider domain.TokenProvider
	factory       ClientFactory
	commandPolicy CommandPolicy
	startedAt     time.Time
	// watch holds the supervisor's per-module binary watch state, shared so
	// module summaries can expose it to clients like the TUI.
	watchMu sync.Mutex
	watch   map[string]watchRecord
	// searchMu guards the lazily built tool index, invalidated on catalog changes.
	searchMu    sync.RWMutex
	searchIndex *toolIndex
}

// watchRecord is the binary watch state of one module: the fingerprint its running
// child was started from, and whether a binary change was seen but not swapped in yet.
type watchRecord struct {
	baseline string
	stale    bool
}

// NewHandler creates a new Handler with the given registry, auth store, and client factory.
func NewHandler(reg *registry.Registry, store domain.AuthStore, factory ClientFactory) *Handler {
	h := &Handler{
		registry:  reg,
		authStore: store,
		factory:   factory,
		startedAt: time.Now(),
		watch:     make(map[string]watchRecord),
	}
	reg.OnToolsChanged(h.clearSearchIndex)
	return h
}

// watchState reports the recorded binary watch state for a module and whether one
// was ever recorded.
func (h *Handler) watchState(name string) (watchRecord, bool) {
	h.watchMu.Lock()
	defer h.watchMu.Unlock()
	rec, ok := h.watch[name]
	return rec, ok
}

// recordWatch stores the binary watch state reported by the supervisor.
func (h *Handler) recordWatch(name, baseline string, stale bool) {
	h.watchMu.Lock()
	defer h.watchMu.Unlock()
	h.watch[name] = watchRecord{baseline: baseline, stale: stale}
}

// clearWatch drops the watch state of a module that is no longer registered.
func (h *Handler) clearWatch(name string) {
	h.watchMu.Lock()
	defer h.watchMu.Unlock()
	delete(h.watch, name)
}

// moduleConfig returns the module's config as a locked snapshot, so callers can copy it
// while tool calls flip the runtime watch flag. A module that is no longer registered
// falls back to the live struct: SetWatchBinary only writes registered modules, so that
// copy cannot race with it.
func (h *Handler) moduleConfig(mod *domain.Module) domain.ModuleConfig {
	if cfg, ok := h.registry.ConfigSnapshot(mod.Name); ok {
		return cfg
	}
	return mod.Config
}

// SetTokenProvider configures the token provider used for OAuth module authentication.
func (h *Handler) SetTokenProvider(provider domain.TokenProvider) {
	h.tokenProvider = provider
}

// SetCommandPolicy configures the policy used for stdio module commands.
func (h *Handler) SetCommandPolicy(policy CommandPolicy) {
	h.commandPolicy = policy
}

var _ domain.PodService = (*Handler)(nil)

// DeployParams is an alias for domain.DeployParams.
type DeployParams = domain.DeployParams

// DeployResult is an alias for domain.DeployResult.
type DeployResult = domain.DeployResult

// RecallResult is an alias for domain.RecallResult.
type RecallResult = domain.RecallResult

// ModuleSummary is an alias for domain.ModuleSummary.
type ModuleSummary = domain.ModuleSummary

// GatewayStatus is an alias for domain.GatewayStatus.
type GatewayStatus = domain.GatewayStatus

// DeployModule validates configuration, starts a downstream client, and registers the module.
func (h *Handler) DeployModule(ctx context.Context, p DeployParams) (DeployResult, error) {
	cfg := domain.ModuleConfig{
		Name:      p.Name,
		Transport: domain.TransportType(p.Transport),
		Command:   p.Command,
		Args:      p.Args,
		URL:       p.URL,
		Env:       p.Env,
		Headers:   p.Headers,
	}

	if err := cfg.Validate(); err != nil {
		return DeployResult{}, fmt.Errorf("invalid module config: %w", err)
	}
	if cfg.Transport == domain.TransportStdio {
		if err := h.commandPolicy.Validate(cfg.Command); err != nil {
			return DeployResult{}, fmt.Errorf("stdio command rejected by policy: %w", err)
		}
	}

	client, err := h.factory.CreateClient(ctx, cfg)
	if err != nil {
		return DeployResult{}, fmt.Errorf("failed to create client: %w", err)
	}

	if err := client.Start(ctx); err != nil {
		return DeployResult{}, fmt.Errorf("failed to start client: %w", err)
	}

	mod := domain.NewModule(cfg)
	if err := h.registry.Register(mod, client); err != nil {
		_ = client.Stop(ctx)
		return DeployResult{}, fmt.Errorf("failed to register module: %w", err)
	}

	return DeployResult{
		Name:    mod.Name,
		Status:  mod.Status,
		Tools:   exposedToolNames(mod),
		Message: fmt.Sprintf("Module %s successfully deployed with %d tool(s)", mod.Name, len(mod.Tools)),
	}, nil
}

func exposedToolNames(mod *domain.Module) []string {
	names := make([]string, 0, len(mod.Tools))
	for _, tool := range mod.Tools {
		names = append(names, registry.FormatExposedToolName(mod.Name, tool.Name))
	}
	return names
}

// RecallModule unregisters and stops the specified module.
func (h *Handler) RecallModule(ctx context.Context, name string) (RecallResult, error) {
	if err := h.registry.Unregister(name); err != nil {
		return RecallResult{}, err
	}
	h.clearWatch(name)

	return RecallResult{
		Name:    name,
		Success: true,
		Message: fmt.Sprintf("Module %s recalled successfully", name),
	}, nil
}

// ToggleModule enables or disables a module by starting or stopping its client and updating registry state.
func (h *Handler) ToggleModule(ctx context.Context, name string, enable bool) (domain.ToggleResult, error) {
	mod, exists := h.registry.GetModule(name)
	if !exists {
		return domain.ToggleResult{}, domain.ErrModuleNotFound
	}

	if !enable {
		if err := h.registry.Deactivate(name); err != nil {
			return domain.ToggleResult{}, err
		}
		return domain.ToggleResult{
			Name:    name,
			Enabled: false,
			Status:  domain.StatusInactive,
			Message: fmt.Sprintf("Module %s disabled", name),
		}, nil
	}

	client, err := h.factory.CreateClient(ctx, h.moduleConfig(mod))
	if err != nil {
		return domain.ToggleResult{}, err
	}
	if err := client.Start(ctx); err != nil {
		return domain.ToggleResult{}, err
	}
	if err := h.registry.Register(mod, client); err != nil {
		_ = client.Stop(ctx)
		return domain.ToggleResult{}, err
	}

	return domain.ToggleResult{
		Name:    name,
		Enabled: true,
		Status:  domain.StatusActive,
		Message: fmt.Sprintf("Module %s enabled", name),
	}, nil
}

// SetWatchBinary flips a module's runtime binary-watch flag. The change is runtime-only:
// it is never persisted to the yaml config, and the supervisor honors it from its next tick.
func (h *Handler) SetWatchBinary(_ context.Context, name string, enable bool) error {
	return h.registry.SetWatchBinary(name, enable)
}

// RestartDaemon gracefully reloads all active downstream MCP modules, reporting any
// module that failed to reload instead of swallowing the error.
func (h *Handler) RestartDaemon(ctx context.Context) (domain.RestartResult, error) {
	var failed []string
	for _, mod := range h.registry.ListModules() {
		if mod.Status == domain.StatusActive {
			if err := h.restartModuleClient(ctx, mod); err != nil {
				failed = append(failed, fmt.Sprintf("%s: %v", mod.Name, err))
			}
		}
	}
	if len(failed) > 0 {
		return domain.RestartResult{
			Success: false,
			Message: "some modules failed to reload: " + strings.Join(failed, "; "),
		}, nil
	}
	return domain.RestartResult{
		Success: true,
		Message: "Daemon and all MCP modules reloaded",
	}, nil
}

// ReauthModule refreshes the OAuth token for a module and restarts its downstream client.
func (h *Handler) ReauthModule(ctx context.Context, name string) (domain.ReauthResult, error) {
	mod, exists := h.registry.GetModule(name)
	if !exists {
		return domain.ReauthResult{}, domain.ErrModuleNotFound
	}
	if mod.Config.OAuth == nil {
		return domain.ReauthResult{}, fmt.Errorf("module %s does not use OAuth", name)
	}

	oauthCfg := *mod.Config.OAuth
	var tok *domain.AuthToken
	var err error

	if oauthCfg.AuthURL != "" && h.tokenProvider != nil {
		tok, err = h.tokenProvider.StartInteractiveFlow(ctx, oauthCfg)
	} else {
		tok, err = h.refreshModuleToken(ctx, oauthCfg)
	}

	if err != nil {
		return domain.ReauthResult{}, err
	}

	if restartErr := h.restartModuleClient(ctx, mod); restartErr != nil {
		h.registry.RegisterError(mod, restartErr)
		return domain.ReauthResult{}, fmt.Errorf("auth succeeded but failed to start module %s: %w", name, restartErr)
	}

	return domain.ReauthResult{
		Name:      name,
		Success:   true,
		ExpiresAt: tok.ExpiresAt,
		Message:   "Auth completed for " + name,
	}, nil
}

func (h *Handler) refreshModuleToken(ctx context.Context, oauthCfg domain.OAuthClientConfig) (*domain.AuthToken, error) {
	tok, err := h.authStore.GetToken(ctx, oauthCfg.ServerName)
	if err != nil || tok == nil {
		return nil, fmt.Errorf("no token found for %s", oauthCfg.ServerName)
	}
	return h.tryTokenRenewal(ctx, oauthCfg, tok), nil
}

func (h *Handler) tryTokenRenewal(ctx context.Context, oauthCfg domain.OAuthClientConfig, tok *domain.AuthToken) *domain.AuthToken {
	if !h.canRefreshToken(oauthCfg, tok) {
		return tok
	}
	refreshed, err := h.tokenProvider.RefreshToken(ctx, oauthCfg, tok.RefreshToken)
	if err == nil && refreshed != nil {
		return refreshed
	}
	return tok
}

func (h *Handler) canRefreshToken(oauthCfg domain.OAuthClientConfig, tok *domain.AuthToken) bool {
	return tok.RefreshToken != "" && h.tokenProvider != nil && oauthCfg.TokenURL != ""
}

// restartModuleClient replaces a module's downstream client with a fresh one. The old
// client is captured before Register (which overwrites the registry entry) and only
// stopped once the new client is serving, so any failure along the way leaves the old
// client registered and serving.
func (h *Handler) restartModuleClient(ctx context.Context, mod *domain.Module) error {
	old := h.registry.GetClient(mod.Name)
	client, err := h.factory.CreateClient(ctx, h.moduleConfig(mod))
	if err != nil {
		return err
	}
	if err := client.Start(ctx); err != nil {
		// Best effort: a Start that fails after spawning must not leak the child.
		_ = client.Stop(ctx)
		return err
	}
	if err := h.registry.Register(mod, client); err != nil {
		_ = client.Stop(ctx)
		return err
	}
	if old != nil {
		if err := old.Stop(ctx); err != nil {
			slog.Warn("failed to stop old module client after restart", "module", mod.Name, "error", err)
		}
	}
	return nil
}

// RecentTraces returns recent tool execution traces from the registry up to limit.
func (h *Handler) RecentTraces(ctx context.Context, limit int) ([]domain.ToolTrace, error) {
	return h.registry.RecentTraces(limit), nil
}

// ListModules returns summaries of all registered modules and their exposed tools.
func (h *Handler) ListModules(ctx context.Context) ([]ModuleSummary, error) {
	modules := h.registry.ListModules()
	summaries := make([]ModuleSummary, 0, len(modules))

	for _, m := range modules {
		target := m.Config.Command
		if m.Config.URL != "" {
			target = m.Config.URL
		}
		rec, _ := h.watchState(m.Name)
		watch := h.registry.WatchFlag(m.Name)
		summaries = append(summaries, ModuleSummary{
			Name:        m.Name,
			Transport:   m.Config.Transport,
			Status:      m.Status,
			Target:      target,
			Tools:       exposedToolNames(m),
			Error:       m.ErrorMessage,
			WatchBinary: &watch,
			WatchStale:  rec.stale,
			Fingerprint: rec.baseline,
		})
	}

	return summaries, nil
}

// Status returns gateway uptime, active module and tool counts, and memory allocation.
func (h *Handler) Status(ctx context.Context) (GatewayStatus, error) {
	var memStats runtime.MemStats
	runtime.ReadMemStats(&memStats)

	active := 0
	for _, m := range h.registry.ListModules() {
		if m.Status == domain.StatusActive {
			active++
		}
	}

	return GatewayStatus{
		Uptime:        time.Since(h.startedAt).Round(time.Second).String(),
		ActiveModules: active,
		TotalTools:    len(h.registry.ListTools()),
		AllocMB:       memStats.Alloc / 1024 / 1024,
	}, nil
}
