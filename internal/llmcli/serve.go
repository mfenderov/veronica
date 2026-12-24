package llmcli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/mfenderov/veronica/internal/httpkit"
	"github.com/mfenderov/veronica/internal/llmconfig"
	"github.com/mfenderov/veronica/internal/llmdomain"
	"github.com/mfenderov/veronica/internal/llmengine"
	"github.com/mfenderov/veronica/internal/llmprovider/anthropiccompat"
	"github.com/mfenderov/veronica/internal/llmstore"
	"github.com/mfenderov/veronica/internal/osutil"
	"github.com/spf13/cobra"
)

const (
	shutdownTimeout       = 10 * time.Second
	readHeaderTimeout     = 30 * time.Second
	serverIdleTimeout     = 5 * time.Minute
	unaryTimeout          = 15 * time.Second
	responseHeaderTimeout = 90 * time.Second
	idleConnTimeout       = 90 * time.Second
	maxIdleConns          = 100
	maxIdleConnsPerHost   = 16
	pruneInterval         = time.Hour
)

type serveRuntime struct {
	Handler http.Handler
	Close   func() error
	Addr    string
}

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
	return serveListener(ctx, ln, rt.Handler)
}

func closeServeRuntime(rt *serveRuntime) {
	if err := rt.Close(); err != nil {
		slog.Error("close llm runtime failed", "error", err)
	}
}

func serveListener(ctx context.Context, ln net.Listener, handler http.Handler) error {
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       serverIdleTimeout,
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	select {
	case err := <-errCh:
		return normalizeServeError(err)
	case <-ctx.Done():
		return shutdownServer(ctx, srv, errCh)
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
	cfg, err := loadLLMConfig(opts, configPath)
	if err != nil {
		return nil, err
	}
	loopback, gatewayToken, err := resolveServeAuth(cfg)
	if err != nil {
		return nil, err
	}
	store, err := openStore(ctx, opts)
	if err != nil {
		return nil, err
	}
	rt, err := newServeRuntime(ctx, cfg, store, version, loopback, gatewayToken)
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	return rt, nil
}

func loadLLMConfig(opts globalOptions, configPath string) (*llmconfig.Config, error) {
	paths, err := resolvePaths(opts)
	if err != nil {
		return nil, err
	}
	if configPath == "" {
		configPath = paths.LLMConfig
	}
	return llmconfig.Load(configPath)
}

func resolveServeAuth(cfg *llmconfig.Config) (bool, string, error) {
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

func newServeRuntime(ctx context.Context, cfg *llmconfig.Config, store *llmstore.Store, version string, loopback bool, gatewayToken string) (*serveRuntime, error) {
	pruneRequestLogs(ctx, store)
	providers, err := buildProviders(cfg, store)
	if err != nil {
		return nil, err
	}
	aliases, err := buildAliases(cfg)
	if err != nil {
		return nil, err
	}
	engine, err := newEngine(cfg, providers, aliases, store, version, loopback, gatewayToken)
	if err != nil {
		return nil, fmt.Errorf("build engine: %w", err)
	}
	stopPrune := startPruneLoop(ctx, store)
	return &serveRuntime{
		Handler: wrapServeHandler(engine.Handler(), loopback),
		Close: func() error {
			stopPrune()
			return store.Close()
		},
		Addr: cfg.Server.Addr,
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

func newEngine(cfg *llmconfig.Config, providers []llmdomain.Provider, aliases map[llmdomain.Zone]map[string]llmengine.Alias, store *llmstore.Store, version string, loopback bool, gatewayToken string) (*llmengine.Engine, error) {
	return llmengine.New(llmengine.Config{
		Version:             version,
		DefaultZone:         llmdomain.Zone(cfg.DefaultZone),
		Zones:               cfg.ZoneList(),
		Providers:           providers,
		Aliases:             aliases,
		Logs:                store,
		ModelCache:          store,
		Cooldowns:           store,
		Now:                 time.Now,
		MaxBodyBytes:        cfg.Server.MaxBodyBytes,
		TTFTTimeout:         60 * time.Second,
		MaxTransientRetries: 1,
		IdleTimeout:         120 * time.Second,
		PreambleMaxEvents:   64,
		PreambleMaxBytes:    256 << 10,
		ZoneTokens:          store,
		GatewayToken:        gatewayToken,
		Loopback:            loopback,
	})
}

func buildProviders(cfg *llmconfig.Config, store *llmstore.Store) ([]llmdomain.Provider, error) {
	ids := slices.Sorted(maps.Keys(cfg.Providers))
	providers := make([]llmdomain.Provider, 0, len(ids))
	for _, id := range ids {
		provider, err := buildProvider(id, cfg.Providers[id], store)
		if err != nil {
			return nil, err
		}
		providers = append(providers, provider)
	}
	return providers, nil
}

func buildProvider(id string, pc llmconfig.ProviderConfig, store *llmstore.Store) (llmdomain.Provider, error) {
	if pc.Dialect != anthropiccompat.Dialect {
		return nil, fmt.Errorf("provider %q: unsupported dialect %q", id, pc.Dialect)
	}
	provider, err := anthropiccompat.New(anthropiccompat.Config{
		ID:           id,
		Zone:         llmdomain.Zone(pc.Zone),
		BaseURL:      pc.BaseURL,
		SecretKey:    pc.Credential.Secret,
		SecretStore:  store,
		StreamClient: newStreamingHTTPClient(),
		UnaryClient:  newUnaryHTTPClient(),
		Now:          time.Now,
	})
	if err != nil {
		return nil, fmt.Errorf("provider %q: %w", id, err)
	}
	return provider, nil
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

func newStreamingHTTPClient() *http.Client {
	return &http.Client{
		Timeout:       0,
		CheckRedirect: rejectRedirects,
		Transport:     newTransport(),
	}
}

func newUnaryHTTPClient() *http.Client {
	return &http.Client{
		Timeout:       unaryTimeout,
		CheckRedirect: rejectRedirects,
		Transport:     newTransport(),
	}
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
