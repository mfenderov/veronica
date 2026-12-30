package mcpapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/mfenderov/veronica/internal/auth"
	"github.com/mfenderov/veronica/internal/config"
	"github.com/mfenderov/veronica/internal/httpkit"
	"github.com/mfenderov/veronica/internal/meta"
	"github.com/mfenderov/veronica/internal/supervisor"
	"github.com/mfenderov/veronica/internal/transport"
	"github.com/spf13/cobra"
)

// workerLLMDrainTimeout bounds the LLM drain phase of the 44s worker drain
// budget: 30s LLM drain + 2s engine abort wait + 10s MCP drain (main.go
// workerDrainTimeout) + 2s llmcli checkpoint < 45s supervisor DrainTimeout.
const workerLLMDrainTimeout = 30 * time.Second

var llmRoutePatterns = []string{"/v1/", "/z/", "/control/v1/", "/healthz", "/readyz"}

// LLMOptions carries LLM runtime settings from CLI flags and the unified
// listener configuration. ListenAddr and GatewayToken are populated by mcpapp
// from config.yaml server settings; GatewayToken must never be logged.
type LLMOptions struct {
	Keystore     string
	KeyFile      string
	ListenAddr   string
	GatewayToken string
}

// LLMRuntime is the optional LLM gateway runtime mounted behind the outer mux.
type LLMRuntime interface {
	Handler() http.Handler
	RegisterTools(u *transport.UpstreamServer)
	CommitToken() error
	Drain(ctx context.Context) error
	Shutdown()
	Close() error
}

// LLMHooks lets cmd/veronica inject the LLM gateway without coupling mcpapp to
// the LLM packages.
type LLMHooks interface {
	// StartRuntime returns (nil, nil) when llm.yaml is absent.
	StartRuntime(ctx context.Context, cfgPath string, opts LLMOptions) (LLMRuntime, error)
	DegradedHandler() http.Handler
}

type llmWorkerState struct {
	handler http.Handler
	runtime LLMRuntime
	hooks   LLMHooks
}

// NewRootCmdWithHooks builds the root Veronica MCP gateway command with its
// subcommands and optional LLM hooks.
func NewRootCmdWithHooks(version string, hooks LLMHooks) *cobra.Command {
	var endpoint string

	rootCmd := &cobra.Command{
		Use:   "veronica",
		Short: "Veronica — Autonomous Local MCP Gateway & Dynamic Tool Pod",
		Long:  "Veronica is an autonomous local MCP gateway and dynamic tool pod that unifies MCP tool administration across AI coding assistants.",
		CompletionOptions: cobra.CompletionOptions{
			DisableDefaultCmd: true,
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDefaultApp(endpoint)
		},
	}

	rootCmd.Flags().StringVarP(&endpoint, "endpoint", "e", "http://localhost:9090/sse", "Veronica gateway SSE endpoint URL")

	rootCmd.AddCommand(NewServeCmdWithHooks(version, hooks))
	rootCmd.AddCommand(NewUpgradeCmd())
	rootCmd.AddCommand(NewListCmd())
	rootCmd.AddCommand(NewVersionCmd(version))
	rootCmd.AddCommand(NewTUICmd())
	rootCmd.AddCommand(NewDoctorCmd())
	rootCmd.AddCommand(NewInstallServiceCmd())
	return rootCmd
}

// NewServeCmdWithHooks builds the "serve" command with optional LLM hooks and
// keystore flags.
func NewServeCmdWithHooks(version string, hooks LLMHooks) *cobra.Command {
	var cfgPath string
	var stdioMode bool
	var workerMode bool
	var llmOpts LLMOptions

	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Start the Veronica MCP gateway server",
		Long:  "Start the Veronica MCP gateway server in HTTP/SSE daemon mode (default) or stdio mode for direct client integration.",
		RunE: func(cmd *cobra.Command, args []string) error {
			if !stdioMode && !workerMode {
				return runSupervisorWithHooks(cfgPath, llmOpts, hooks)
			}
			app, err := setupApp(cfgPath)
			if err != nil {
				return err
			}
			if workerMode {
				fmt.Printf("[veronica] worker starting (version %s)\n", version)
			}
			return runServeServer(app, stdioMode, hooks, llmOpts)
		},
	}

	cmd.Flags().StringVarP(&cfgPath, "config", "c", "", "path to config file (default: ~/.config/veronica/config.yaml)")
	cmd.Flags().BoolVar(&stdioMode, "stdio", false, "run MCP gateway over stdio instead of HTTP/SSE")
	cmd.Flags().BoolVar(&workerMode, "worker", false, "run as an internal worker process")
	_ = cmd.Flags().MarkHidden("worker")
	cmd.Flags().StringVar(&llmOpts.Keystore, "keystore", "", "keystore backend for the LLM gateway (auto, keychain, security-cli, secret-service, key-file)")
	cmd.Flags().StringVar(&llmOpts.KeyFile, "key-file", "", "path to read-only 32-byte key file for the LLM gateway")
	return cmd
}

func runServeServer(app *appContext, stdioMode bool, hooks LLMHooks, llmOpts LLMOptions) error {
	if hooks == nil {
		return runServer(app, stdioMode)
	}
	return runServerWithHooks(app, stdioMode, hooks, llmOpts)
}

func runServerWithHooks(app *appContext, stdioMode bool, hooks LLMHooks, llmOpts LLMOptions) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	upstream := prepareMCPServer(ctx, app, stdioMode)
	state, err := initializeLLMState(ctx, app, hooks, llmOpts, !stdioMode)
	if err != nil {
		return err
	}
	return serveMode(app, upstream, cancel, stdioMode, state)
}

func prepareMCPServer(ctx context.Context, app *appContext, quiet bool) *transport.UpstreamServer {
	warnMissingPrerequisites(app.cfg.Modules, exec.LookPath, os.Stderr)
	mountAllModules(ctx, app.cfg, app.factory, app.reg, quiet)
	startSupervisor(ctx, app.metaHandler, meta.DefaultSupervisorConfig())

	upstream := transport.NewUpstreamServer(app.reg)
	upstream.SetToolDiscovery(app.cfg.Server.ToolDiscovery)
	registerMetaTools(upstream, app.metaHandler, app.cfg, app.cfgPath)
	return upstream
}

type listenerAuth struct {
	requiresAuth bool
	gatewayToken string
}

func initializeLLMState(ctx context.Context, app *appContext, hooks LLMHooks, llmOpts LLMOptions, forHTTP bool) (llmWorkerState, error) {
	if hooks == nil {
		return llmWorkerState{}, nil
	}
	requiresAuth := false
	if forHTTP {
		resolved, err := resolveListenerAuth(app.cfg.Server)
		if err != nil {
			return llmWorkerState{}, err
		}
		requiresAuth = resolved.requiresAuth
		llmOpts.ListenAddr = app.cfg.Server.Addr
		llmOpts.GatewayToken = resolved.gatewayToken
	}
	return prepareLLMState(ctx, app.cfgPath, hooks, llmOpts, requiresAuth, os.Stderr), nil
}

func resolveListenerAuth(server config.ServerConfig) (listenerAuth, error) {
	requiresAuth, err := config.RequiresGatewayAuth(server.Addr)
	if err != nil {
		return listenerAuth{}, fmt.Errorf("failed to configure gateway handler: %w", err)
	}
	token, loadErr := auth.LoadGatewayToken(server.AuthTokenFile)
	if loadErr != nil {
		if requiresAuth {
			return listenerAuth{}, fmt.Errorf("failed to configure gateway handler: failed to load gateway token: %w", loadErr)
		}
		token = ""
	}
	return listenerAuth{requiresAuth: requiresAuth, gatewayToken: token}, nil
}

func serveMode(app *appContext, upstream *transport.UpstreamServer, cancel context.CancelFunc, stdioMode bool, state llmWorkerState) error {
	if stdioMode {
		return serveStdioWithHooks(upstream, state)
	}
	return runHTTPServerWithHooks(app, upstream, cancel, state)
}

func serveStdioWithHooks(upstream *transport.UpstreamServer, state llmWorkerState) error {
	if state.runtime != nil {
		state.runtime.RegisterTools(upstream)
		defer cleanupLLMRuntime(state.runtime)
	}
	return upstream.ServeStdio()
}

func runHTTPServerWithHooks(app *appContext, upstream *transport.UpstreamServer, cancel context.CancelFunc, state llmWorkerState) error {
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigChan)
	return serveHTTPWithHooks(app, upstream, cancel, sigChan, state)
}

func prepareLLMState(ctx context.Context, cfgPath string, hooks LLMHooks, opts LLMOptions, requiresAuth bool, logw io.Writer) llmWorkerState {
	runtime, err := hooks.StartRuntime(ctx, cfgPath, opts)
	if err != nil {
		logLLMStartupError(logw, err)
		return degradedLLMState(hooks, requiresAuth)
	}
	if runtime == nil {
		return llmWorkerState{}
	}
	return llmWorkerState{handler: runtime.Handler(), runtime: runtime, hooks: hooks}
}

func degradedLLMState(hooks LLMHooks, requiresAuth bool) llmWorkerState {
	if hooks == nil {
		return llmWorkerState{}
	}
	return llmWorkerState{
		handler: wrapDegradedHandler(hooks.DegradedHandler(), !requiresAuth),
		hooks:   hooks,
	}
}

func serveHTTPWithHooks(app *appContext, upstream *transport.UpstreamServer, cancel context.CancelFunc, signals <-chan os.Signal, state llmWorkerState) error {
	requiresAuth, err := config.RequiresGatewayAuth(app.cfg.Server.Addr)
	if err != nil {
		cleanupLLMRuntime(state.runtime)
		return fmt.Errorf("failed to configure gateway handler: %w", err)
	}

	mcpHandler, err := buildGatewayHandler(upstream, app.cfg.Server)
	if err != nil {
		cleanupLLMRuntime(state.runtime)
		return fmt.Errorf("failed to configure gateway handler: %w", err)
	}

	ln, err := supervisor.WorkerListener(app.cfg.Server.Addr)
	if err != nil {
		cleanupLLMRuntime(state.runtime)
		return fmt.Errorf("failed to listen on %s: %w", app.cfg.Server.Addr, err)
	}

	llmHandler := activateLLMState(&state, upstream, requiresAuth)
	handler := buildUnifiedHandler(mcpHandler, llmHandler)

	tracker := supervisor.NewConnTracker()
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- upstream.ServeListenerWithConnState(ln, handler, tracker.ConnState)
	}()

	fmt.Printf("[veronica] 🛰️ Veronica gateway listening on %s/sse\n", app.cfg.Server.Addr)
	if err := supervisor.NotifyReady(); err != nil {
		return failReady(upstream, ln, serveErr, state.runtime, err)
	}

	select {
	case err := <-serveErr:
		cleanupLLMRuntime(state.runtime)
		return err
	case <-signals:
		return drainAndServeHTTPWithHooks(app, upstream, cancel, ln, serveErr, tracker, state.runtime)
	case <-supervisor.WatchParentLoss():
		return drainAndServeHTTPWithHooks(app, upstream, cancel, ln, serveErr, tracker, state.runtime)
	}
}

func failReady(upstream *transport.UpstreamServer, ln net.Listener, serveErr <-chan error, runtime LLMRuntime, err error) error {
	_ = upstream.Close()
	_ = ln.Close()
	serveResult := <-serveErr
	cleanupLLMRuntime(runtime)
	if serveResult != nil && !errors.Is(serveResult, net.ErrClosed) {
		return errors.Join(fmt.Errorf("failed to signal readiness: %w", err), serveResult)
	}
	return fmt.Errorf("failed to signal readiness: %w", err)
}

func activateLLMState(state *llmWorkerState, upstream *transport.UpstreamServer, requiresAuth bool) http.Handler {
	if state.runtime == nil {
		return state.handler
	}
	if err := state.runtime.CommitToken(); err != nil {
		return fallbackDegradedState(state, requiresAuth, err)
	}
	state.runtime.RegisterTools(upstream)
	state.handler = state.runtime.Handler()
	return state.handler
}

func fallbackDegradedState(state *llmWorkerState, requiresAuth bool, cause error) http.Handler {
	logLLMStartupError(os.Stderr, cause)
	cleanupLLMRuntime(state.runtime)
	*state = degradedLLMState(state.hooks, requiresAuth)
	return state.handler
}

func drainAndServeHTTPWithHooks(app *appContext, upstream *transport.UpstreamServer, cancel context.CancelFunc, ln net.Listener, serveErr <-chan error, tracker *supervisor.ConnTracker, runtime LLMRuntime) error {
	fmt.Println("\n[veronica] Shutting down...")
	_ = ln.Close()
	err := <-serveErr
	drainGatewayWithHooks(app, upstream, cancel, tracker, runtime)
	if err != nil && !errors.Is(err, net.ErrClosed) {
		return err
	}
	return nil
}

func drainGatewayWithHooks(app *appContext, upstream *transport.UpstreamServer, cancel context.CancelFunc, tracker *supervisor.ConnTracker, runtime LLMRuntime) {
	drainGatewayWithHooksTimeout(app, upstream, cancel, tracker, runtime, workerDrainTimeout)
}

func drainGatewayWithHooksTimeout(app *appContext, upstream *transport.UpstreamServer, cancel context.CancelFunc, tracker *supervisor.ConnTracker, runtime LLMRuntime, mcpTimeout time.Duration) {
	drainLLMRuntime(runtime)
	drainMCPServer(app, upstream, tracker, mcpTimeout)
	closeLLMRuntime(runtime)
	cancel()
}

func drainLLMRuntime(runtime LLMRuntime) {
	if runtime == nil {
		return
	}
	drainCtx, drainCancel := context.WithTimeout(context.Background(), workerLLMDrainTimeout)
	defer drainCancel()
	if err := runtime.Drain(drainCtx); err != nil {
		logLLMWarning(os.Stderr, "drain LLM runtime", err)
	}
	runtime.Shutdown()
}

func drainMCPServer(app *appContext, upstream *transport.UpstreamServer, tracker *supervisor.ConnTracker, timeout time.Duration) {
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), timeout)
	defer shutdownCancel()

	upstream.CloseSSESessions()
	if tracker != nil {
		_ = tracker.WaitIdle(shutdownCtx)
	}
	if err := upstream.Shutdown(shutdownCtx); err != nil && !errors.Is(err, net.ErrClosed) {
		_ = upstream.Close()
	}
	for _, mod := range app.reg.ListModules() {
		if downstream := app.reg.GetClient(mod.Name); downstream != nil {
			_ = downstream.Stop(shutdownCtx)
		}
	}
}

func cleanupLLMRuntime(runtime LLMRuntime) {
	if runtime == nil {
		return
	}
	runtime.Shutdown()
	closeLLMRuntime(runtime)
}

func closeLLMRuntime(runtime LLMRuntime) {
	if runtime == nil {
		return
	}
	if err := runtime.Close(); err != nil {
		logLLMWarning(os.Stderr, "close LLM runtime", err)
	}
}

func logLLMStartupError(w io.Writer, err error) {
	fmt.Fprintf(w, "[veronica] LLM startup failed: %v\n", err)
}

func logLLMWarning(w io.Writer, action string, err error) {
	fmt.Fprintf(w, "[veronica] Warn: %s: %v\n", action, err)
}

func buildUnifiedHandler(mcpHandler, llmHandler http.Handler) http.Handler {
	if llmHandler == nil {
		return mcpHandler
	}
	mux := http.NewServeMux()
	for _, pattern := range llmRoutePatterns {
		mux.Handle(pattern, llmHandler)
	}
	mux.Handle("/", mcpHandler)
	return mux
}

func wrapDegradedHandler(handler http.Handler, loopback bool) http.Handler {
	if !loopback {
		return handler
	}
	return httpkit.LoopbackGuard(handler)
}
