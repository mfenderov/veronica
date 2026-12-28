package llmcli

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/mfenderov/veronica/internal/llmconfig"
	"github.com/mfenderov/veronica/internal/llmdomain"
	"github.com/mfenderov/veronica/internal/llmstore"
)

const (
	defaultDrainGrace = 30 * time.Second
	drainGraceEnv     = "VERONICA_LLM_DRAIN_GRACE"
	workerLockSuffix  = ".worker.lock"
	checkpointTimeout = 5 * time.Second
)

// ServeOptions configures BuildServeRuntime.
type ServeOptions struct {
	ConfigDir  string // state/config dir; default DefaultPaths when empty
	ConfigPath string // optional explicit llm.yaml path
	Keystore   string
	KeyFile    string
	Version    string
	DrainGrace time.Duration // 0 -> env VERONICA_LLM_DRAIN_GRACE -> 30s
}

// ServeRuntime is the running LLM gateway runtime with HTTP and service hooks.
type ServeRuntime struct {
	Handler     http.Handler
	Read        llmdomain.ReadService
	Control     llmdomain.ControlService
	Addr        string
	CommitToken func() error
	Drain       func(ctx context.Context) error
	Shutdown    func()
	Close       func() error
}

// serveRuntime is a compatibility alias for existing internal helpers.
type serveRuntime = ServeRuntime

type runtimeSettings struct {
	paths        Paths
	configPath   string
	version      string
	loopback     bool
	gatewayToken string
	drainGrace   time.Duration
	lock         *workerLock
}

// BuildServeRuntime validates configuration, opens the encrypted store under a
// shared worker lock, and returns the assembled LLM runtime.
func BuildServeRuntime(ctx context.Context, opts ServeOptions) (*ServeRuntime, error) {
	if ctx == nil {
		return nil, errors.New("llmcli: context is required")
	}
	paths, err := resolveServePaths(opts)
	if err != nil {
		return nil, err
	}
	cfg, err := llmconfig.Load(paths.LLMConfig)
	if err != nil {
		return nil, err
	}
	loopback, gatewayToken, err := resolveServeAuth(cfg)
	if err != nil {
		return nil, err
	}
	return buildLoadedRuntime(ctx, opts, cfg, paths, loopback, gatewayToken)
}

func resolveServePaths(opts ServeOptions) (Paths, error) {
	dir := opts.ConfigDir
	if dir == "" && opts.ConfigPath != "" {
		dir = filepath.Dir(opts.ConfigPath)
	}
	paths, err := pathsForServeDir(dir)
	if err != nil {
		return Paths{}, err
	}
	if opts.ConfigPath != "" {
		paths.LLMConfig = opts.ConfigPath
	}
	return paths, nil
}

func pathsForServeDir(dir string) (Paths, error) {
	if dir == "" {
		return DefaultPaths()
	}
	return PathsForDir(dir)
}

func buildLoadedRuntime(ctx context.Context, opts ServeOptions, cfg *llmconfig.Config, paths Paths, loopback bool, gatewayToken string) (*ServeRuntime, error) {
	lock, err := acquireWorkerLock(paths.DB + workerLockSuffix)
	if err != nil {
		return nil, err
	}
	store, err := openStore(ctx, globalOptions{configDir: paths.ConfigDir, keystore: opts.Keystore, keyFile: opts.KeyFile})
	if err != nil {
		_ = lock.Release()
		return nil, err
	}
	rt, err := newServeRuntime(ctx, cfg, store, runtimeSettings{
		paths:        paths,
		configPath:   paths.LLMConfig,
		version:      opts.Version,
		loopback:     loopback,
		gatewayToken: gatewayToken,
		drainGrace:   parseDrainGrace(opts.DrainGrace, os.Getenv(drainGraceEnv)),
		lock:         lock,
	})
	if err != nil {
		_ = store.Close()
		_ = lock.Release()
		return nil, err
	}
	return rt, nil
}

func parseDrainGrace(override time.Duration, envValue string) time.Duration {
	if override > 0 {
		return override
	}
	if envValue == "" {
		return defaultDrainGrace
	}
	grace, err := time.ParseDuration(envValue)
	if err != nil {
		slog.Warn("invalid llm drain grace, using default", "env", drainGraceEnv, "value", envValue, "default", defaultDrainGrace, "error", err)
		return defaultDrainGrace
	}
	if grace <= 0 {
		slog.Warn("non-positive llm drain grace, using default", "env", drainGraceEnv, "value", envValue, "default", defaultDrainGrace)
		return defaultDrainGrace
	}
	return grace
}

func newRuntimeClose(ctx context.Context, store *llmstore.Store, lock *workerLock, shutdown, stopPrune func()) func() error {
	var once sync.Once
	return func() error {
		var err error
		once.Do(func() {
			err = closeRuntimeResources(ctx, store, lock, shutdown, stopPrune)
		})
		return err
	}
}

func closeRuntimeResources(ctx context.Context, store *llmstore.Store, lock *workerLock, shutdown, stopPrune func()) error {
	shutdown()
	stopPrune()
	checkpointCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), checkpointTimeout)
	defer cancel()
	_ = checkpointIfExclusive(checkpointCtx, lock, store)
	closeErr := store.Close()
	releaseErr := lock.Release()
	return errors.Join(closeErr, releaseErr)
}
