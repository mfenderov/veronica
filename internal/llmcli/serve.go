package llmcli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mfenderov/veronica/internal/httpkit"
	"github.com/mfenderov/veronica/internal/llmconfig"
	"github.com/mfenderov/veronica/internal/llmcontrol"
	"github.com/mfenderov/veronica/internal/llmdomain"
	"github.com/mfenderov/veronica/internal/llmengine"
	"github.com/mfenderov/veronica/internal/llmprovider/anthropiccompat"
	"github.com/mfenderov/veronica/internal/llmprovider/githubcopilot"
	"github.com/mfenderov/veronica/internal/llmprovider/opencodego"
	"github.com/mfenderov/veronica/internal/llmstore"
	"github.com/mfenderov/veronica/internal/osutil"
	"github.com/spf13/cobra"
)

const (
	shutdownTimeout       = 10 * time.Second
	readHeaderTimeout     = 30 * time.Second
	serverIdleTimeout     = 5 * time.Minute
	unaryTimeout          = 15 * time.Second
	metadataTimeout       = 5 * time.Second
	responseHeaderTimeout = 90 * time.Second
	idleConnTimeout       = 90 * time.Second
	maxIdleConns          = 100
	maxIdleConnsPerHost   = 16
	pruneInterval         = time.Hour
)

func newServeCmd(opts *globalOptions, version string) *cobra.Command {
	var configPath string
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the Veronica LLM gateway",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return runServe(ctx, *opts, version, configPath)
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "path to llm.yaml (default: <config-dir>/llm.yaml)")
	return cmd
}

func runServe(ctx context.Context, opts globalOptions, version, configPath string) error {
	rt, err := buildServeRuntime(ctx, opts, version, configPath)
	if err != nil {
		return err
	}
	defer closeServeRuntime(rt)
	ln, err := net.Listen("tcp", rt.Addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", rt.Addr, err)
	}
	if rt.CommitToken != nil {
		if err := rt.CommitToken(); err != nil {
			_ = ln.Close()
			return fmt.Errorf("install control token: %w", err)
		}
	}
	return serveListenerWithDrain(ctx, ln, rt.Handler, rt.Shutdown, rt.Drain)
}

func closeServeRuntime(rt *serveRuntime) {
	if err := rt.Close(); err != nil {
		slog.Error("close llm runtime failed", "error", err)
	}
}

func serveListener(ctx context.Context, ln net.Listener, handler http.Handler, onShutdown func()) error {
	return serveListenerWithDrain(ctx, ln, handler, onShutdown, nil)
}

func serveListenerWithDrain(ctx context.Context, ln net.Listener, handler http.Handler, onShutdown func(), drain func(context.Context) error) error {
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       serverIdleTimeout,
	}
	if onShutdown != nil {
		srv.RegisterOnShutdown(onShutdown)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	select {
	case err := <-errCh:
		return normalizeServeError(err)
	case <-ctx.Done():
		var drainErr error
		if drain != nil {
			drainErr = drain(context.WithoutCancel(ctx))
		}
		return errors.Join(drainErr, shutdownServer(ctx, srv, errCh))
	}
}

func normalizeServeError(err error) error {
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func shutdownServer(ctx context.Context, srv *http.Server, errCh <-chan error) error {
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		_ = srv.Close()
		serveErr := normalizeServeError(<-errCh)
		return errors.Join(fmt.Errorf("shutdown server: %w", err), serveErr)
	}
	return normalizeServeError(<-errCh)
}

func buildServeRuntime(ctx context.Context, opts globalOptions, version, configPath string) (*serveRuntime, error) {
	return BuildServeRuntime(ctx, ServeOptions{
		ConfigDir:  opts.configDir,
		ConfigPath: configPath,
		Keystore:   opts.keystore,
		KeyFile:    opts.keyFile,
		Version:    version,
	})
}

func resolveServeAuth(cfg *llmconfig.Config, opts ServeOptions) (bool, string, error) {
	if opts.ListenerAddr != "" {
		return resolveUnifiedServeAuth(opts)
	}
	return resolveStandaloneServeAuth(cfg)
}

func resolveUnifiedServeAuth(opts ServeOptions) (bool, string, error) {
	loopback, err := httpkit.IsLoopbackAddr(opts.ListenerAddr)
	if err != nil {
		return false, "", fmt.Errorf("invalid unified listener address %q: %w", opts.ListenerAddr, err)
	}
	if opts.GatewayToken != "" {
		return loopback, opts.GatewayToken, nil
	}
	if loopback {
		return true, "", nil
	}
	return false, "", fmt.Errorf("non-loopback unified listener %q requires gateway token", opts.ListenerAddr)
}

func resolveStandaloneServeAuth(cfg *llmconfig.Config) (bool, string, error) {
	loopback, err := httpkit.IsLoopbackAddr(cfg.Server.Addr)
	if err != nil {
		loopback = false
	}
	token, loadErr := osutil.LoadGatewayToken(cfg.Server.GatewayTokenFile)
	if loadErr == nil {
		return loopback, token, nil
	}
	if !loopback {
		return false, "", fmt.Errorf("non-loopback bind %q requires gateway token: %w", cfg.Server.Addr, loadErr)
	}
	return true, "", nil
}

func newServeRuntime(ctx context.Context, cfg *llmconfig.Config, store *llmstore.Store, settings runtimeSettings) (*ServeRuntime, error) {
	pruneRequestLogs(ctx, store)
	controlToken, commitToken, err := prepareControlToken(settings.paths, settings.loopback, settings.gatewayToken)
	if err != nil {
		return nil, err
	}
	providers, err := buildProviders(cfg, store, settings.version)
	if err != nil {
		return nil, err
	}
	aliases, err := buildAliases(cfg)
	if err != nil {
		return nil, err
	}
	engine, err := newEngine(cfg, providers, aliases, store, settings)
	if err != nil {
		return nil, fmt.Errorf("build engine: %w", err)
	}
	authFlow := newCopilotAuthFlow(cfg, store)
	controlCtx, cancelControl := context.WithCancel(ctx)
	controlHandler, err := llmcontrol.New(llmcontrol.Config{
		Read:    engine,
		Control: engine,
		Auth:    authFlow,
		Events:  engine,
		Token:   controlToken,
		Now:     time.Now,
		Context: controlCtx,
	})
	if err != nil {
		cancelControl()
		return nil, fmt.Errorf("build control handler: %w", err)
	}
	stopPrune := startPruneLoop(ctx, store)
	var shutdownOnce sync.Once
	shutdown := func() {
		shutdownOnce.Do(cancelControl)
	}
	return &ServeRuntime{
		Handler:     wrapServeHandler(mountControl(engine.Handler(), controlHandler), settings.loopback),
		Read:        engine,
		Control:     engine,
		Addr:        settings.addr,
		CommitToken: commitToken,
		Drain:       engine.Drain,
		Shutdown:    shutdown,
		Close:       newRuntimeClose(ctx, store, settings.lock, shutdown, stopPrune),
		drainGrace:  settings.drainGrace,
	}, nil
}

func pruneRequestLogs(ctx context.Context, store *llmstore.Store) {
	if err := pruneStore(ctx, store); err != nil {
		slog.Error("prune request logs failed", "error", err)
	}
}

func pruneStore(ctx context.Context, store *llmstore.Store) error {
	_, err := store.PruneRequestLogsByAge(ctx)
	return err
}

func runPruneLoop(ctx context.Context, ticks <-chan time.Time, prune func(context.Context) error) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticks:
			if err := prune(ctx); err != nil {
				return err
			}
		}
	}
}

func startPruneLoop(ctx context.Context, store *llmstore.Store) func() {
	loopCtx, cancel := context.WithCancel(ctx)
	ticker := time.NewTicker(pruneInterval)
	done := make(chan struct{})
	go func() {
		defer ticker.Stop()
		defer close(done)
		if err := runPruneLoop(loopCtx, ticker.C, func(ctx context.Context) error {
			if err := pruneStore(ctx, store); err != nil {
				slog.Error("prune request logs failed", "error", err)
			}
			return nil
		}); err != nil {
			slog.Error("prune request logs loop failed", "error", err)
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
}

func wrapServeHandler(handler http.Handler, loopback bool) http.Handler {
	if loopback {
		return httpkit.LoopbackGuard(handler)
	}
	return handler
}

func newEngine(cfg *llmconfig.Config, providers []llmdomain.Provider, aliases map[llmdomain.Zone]map[string]llmengine.Alias, store *llmstore.Store, settings runtimeSettings) (*llmengine.Engine, error) {
	return llmengine.New(llmengine.Config{
		Version:             settings.version,
		ConfigPath:          settings.configPath,
		DefaultZone:         llmdomain.Zone(cfg.DefaultZone),
		Zones:               cfg.ZoneList(),
		Providers:           providers,
		Aliases:             aliases,
		Logs:                store,
		ModelCache:          store,
		Cooldowns:           store,
		RuntimeState:        store,
		ProviderMetadata:    store,
		Now:                 time.Now,
		MaxBodyBytes:        cfg.Server.MaxBodyBytes,
		TTFTTimeout:         60 * time.Second,
		MaxTransientRetries: 1,
		IdleTimeout:         120 * time.Second,
		DrainGrace:          settings.drainGrace,
		PreambleMaxEvents:   64,
		PreambleMaxBytes:    256 << 10,
		ZoneTokens:          store,
		GatewayToken:        settings.gatewayToken,
		Loopback:            settings.loopback,
	})
}

func buildProviders(cfg *llmconfig.Config, store *llmstore.Store, version string) ([]llmdomain.Provider, error) {
	ids := slices.Sorted(maps.Keys(cfg.Providers))
	providers := make([]llmdomain.Provider, 0, len(ids))
	for _, id := range ids {
		provider, err := buildProvider(id, cfg.Providers[id], store, version)
		if err != nil {
			return nil, err
		}
		providers = append(providers, provider)
	}
	return providers, nil
}

func buildProvider(id string, pc llmconfig.ProviderConfig, store *llmstore.Store, version string) (llmdomain.Provider, error) {
	provider, err := newProvider(id, pc, store, version)
	if err != nil {
		return nil, fmt.Errorf("provider %q: %w", id, err)
	}
	return provider, nil
}

func newProvider(id string, pc llmconfig.ProviderConfig, store *llmstore.Store, version string) (llmdomain.Provider, error) {
	switch pc.Dialect {
	case anthropiccompat.Dialect:
		return newAnthropicCompatProvider(id, pc, store)
	case opencodego.Dialect:
		return newOpenCodeGoProvider(id, pc, store, version)
	case githubcopilot.Dialect:
		return newGitHubCopilotProvider(id, pc, store)
	default:
		return nil, fmt.Errorf("unsupported dialect %q", pc.Dialect)
	}
}

func newAnthropicCompatProvider(id string, pc llmconfig.ProviderConfig, store *llmstore.Store) (llmdomain.Provider, error) {
	return anthropiccompat.New(anthropiccompat.Config{
		ID:           id,
		Zone:         llmdomain.Zone(pc.Zone),
		BaseURL:      pc.BaseURL,
		SecretKey:    pc.Credential.Secret,
		SecretStore:  store,
		StreamClient: newStreamingHTTPClient(),
		UnaryClient:  newUnaryHTTPClient(),
		Now:          time.Now,
	})
}

func newOpenCodeGoProvider(id string, pc llmconfig.ProviderConfig, store *llmstore.Store, version string) (llmdomain.Provider, error) {
	return opencodego.New(opencodego.Config{
		ID:                id,
		Zone:              llmdomain.Zone(pc.Zone),
		BaseURL:           pc.BaseURL,
		SecretKey:         pc.Credential.Secret,
		CredentialCommand: pc.Credential.Command,
		SecretStore:       store,
		StreamClient:      newStreamingHTTPClient(),
		UnaryClient:       newUnaryHTTPClient(),
		MetadataClient:    newMetadataHTTPClient(),
		Now:               time.Now,
		Version:           version,
		FetchMetadata:     pc.FetchMetadata,
	})
}

func newGitHubCopilotProvider(id string, pc llmconfig.ProviderConfig, store *llmstore.Store) (llmdomain.Provider, error) {
	host, err := githubHostFromBaseURL(pc.BaseURL)
	if err != nil {
		return nil, err
	}
	return githubcopilot.New(githubcopilot.Config{
		ID:            id,
		Zone:          llmdomain.Zone(pc.Zone),
		SecretKey:     pc.Credential.Secret,
		SecretStore:   store,
		OAuthClientID: oauthClientID(pc),
		GitHubHost:    host,
		StreamClient:  newCopilotStreamingHTTPClient(),
		UnaryClient:   newCopilotUnaryHTTPClient(),
		Now:           time.Now,
	})
}

func githubHostFromBaseURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return "", errors.New("invalid github copilot base_url")
	}
	return strings.ToLower(u.Hostname()), nil
}

func oauthClientID(pc llmconfig.ProviderConfig) string {
	if pc.OAuth == nil {
		return ""
	}
	return pc.OAuth.ClientID
}

func buildAliases(cfg *llmconfig.Config) (map[llmdomain.Zone]map[string]llmengine.Alias, error) {
	aliases := make(map[llmdomain.Zone]map[string]llmengine.Alias, len(cfg.Aliases))
	for zoneName, zoneAliases := range cfg.Aliases {
		converted, err := buildZoneAliases(zoneAliases)
		if err != nil {
			return nil, fmt.Errorf("zone %q: %w", zoneName, err)
		}
		aliases[llmdomain.Zone(zoneName)] = converted
	}
	return aliases, nil
}

func buildZoneAliases(zoneAliases map[string]llmconfig.AliasConfig) (map[string]llmengine.Alias, error) {
	out := make(map[string]llmengine.Alias, len(zoneAliases))
	for name, aliasCfg := range zoneAliases {
		alias, err := buildAlias(aliasCfg)
		if err != nil {
			return nil, fmt.Errorf("alias %q: %w", name, err)
		}
		out[name] = alias
	}
	return out, nil
}

func buildAlias(aliasCfg llmconfig.AliasConfig) (llmengine.Alias, error) {
	target, err := parseEngineTarget(aliasCfg.Target)
	if err != nil {
		return llmengine.Alias{}, err
	}
	fallbacks := make([]llmengine.Target, 0, len(aliasCfg.Fallbacks))
	for _, fallback := range aliasCfg.Fallbacks {
		converted, err := parseEngineTarget(fallback)
		if err != nil {
			return llmengine.Alias{}, err
		}
		fallbacks = append(fallbacks, converted)
	}
	return llmengine.Alias{Target: target, Fallbacks: fallbacks}, nil
}

func parseEngineTarget(ref string) (llmengine.Target, error) {
	providerID, modelID, err := llmdomain.ParseTarget(ref)
	if err != nil {
		return llmengine.Target{}, err
	}
	return llmengine.Target{ProviderID: providerID, Model: modelID}, nil
}

func newHTTPClient(timeout time.Duration, transport *http.Transport) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		CheckRedirect: rejectRedirects,
		Transport:     transport,
	}
}

func newStreamingHTTPClient() *http.Client {
	return newHTTPClient(0, newTransport())
}

func newUnaryHTTPClient() *http.Client {
	return newHTTPClient(unaryTimeout, newTransport())
}

func newMetadataHTTPClient() *http.Client {
	return newHTTPClient(metadataTimeout, httpkit.NewPublicTransport())
}

func newCopilotStreamingHTTPClient() *http.Client {
	return newHTTPClient(0, httpkit.NewPublicTransport())
}

func newCopilotUnaryHTTPClient() *http.Client {
	return newHTTPClient(unaryTimeout, httpkit.NewPublicTransport())
}

func rejectRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func newTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ForceAttemptHTTP2:     true,
		DisableCompression:    true,
		ResponseHeaderTimeout: responseHeaderTimeout,
		MaxIdleConns:          maxIdleConns,
		MaxIdleConnsPerHost:   maxIdleConnsPerHost,
		IdleConnTimeout:       idleConnTimeout,
	}
}
