package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mfenderov/veronica/internal/auth"
	"github.com/mfenderov/veronica/internal/client"
	"github.com/mfenderov/veronica/internal/config"
	"github.com/mfenderov/veronica/internal/domain"
	"github.com/mfenderov/veronica/internal/meta"
	"github.com/mfenderov/veronica/internal/registry"
	"github.com/mfenderov/veronica/internal/transport"
	"github.com/mfenderov/veronica/internal/tui"
	"github.com/spf13/cobra"
)

// Version is the current release version of Veronica.
var Version = "0.1.0"

const (
	readyFDEnv         = "VERONICA_READY_FD"
	listenerFDEnv      = "VERONICA_LISTENER_FD"
	workerDrainTimeout = 10 * time.Second
)

type downstreamFactory struct {
	tokenProvider domain.TokenProvider
}

func (f *downstreamFactory) CreateClient(ctx context.Context, cfg domain.ModuleConfig) (domain.DownstreamClient, error) {
	return transport.NewDownstreamClient(ctx, cfg, f.tokenProvider)
}

func main() {
	markInheritedFDsCloseOnExec()
	rootCmd := newRootCmd()
	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func newRootCmd() *cobra.Command {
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

	rootCmd.AddCommand(newServeCmd())
	rootCmd.AddCommand(newUpgradeCmd())
	rootCmd.AddCommand(newListCmd())
	rootCmd.AddCommand(newVersionCmd())
	rootCmd.AddCommand(newTUICmd())
	rootCmd.AddCommand(newDoctorCmd())
	rootCmd.AddCommand(newInstallServiceCmd())
	return rootCmd
}

func defaultPaths() (string, string) {
	home, _ := os.UserHomeDir()
	configDir := filepath.Join(home, ".config", "veronica")
	return filepath.Join(configDir, "config.yaml"), filepath.Join(configDir, "auth.json")
}

type appContext struct {
	cfg         *config.Config
	cfgPath     string
	reg         *registry.Registry
	factory     *downstreamFactory
	metaHandler *meta.Handler
}

func setupApp(cfgPath string) (*appContext, error) {
	defaultCfg, defaultAuth := defaultPaths()
	if cfgPath == "" {
		cfgPath = defaultCfg
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load config: %w", err)
	}

	populateDefaultModules(cfg)
	_ = cfg.Save(cfgPath)

	commandPolicy, err := meta.NewCommandPolicy(cfg.Server.AllowedCommands)
	if err != nil {
		return nil, fmt.Errorf("failed to configure command policy: %w", err)
	}

	authStore, err := auth.NewFileStore(defaultAuth)
	if err != nil {
		return nil, fmt.Errorf("failed to init auth store: %w", err)
	}

	home, _ := os.UserHomeDir()
	opencodeAuth := filepath.Join(home, ".local", "share", "opencode", "mcp-auth.json")
	_ = authStore.ImportFromOpenCode(opencodeAuth)

	oauthMgr := auth.NewOAuthManager(authStore, http.DefaultClient)
	reg := registry.New()
	factory := &downstreamFactory{tokenProvider: oauthMgr}
	metaHandler := meta.NewHandler(reg, authStore, factory)
	metaHandler.SetTokenProvider(oauthMgr)
	metaHandler.SetCommandPolicy(commandPolicy)

	return &appContext{
		cfg:         cfg,
		cfgPath:     cfgPath,
		reg:         reg,
		factory:     factory,
		metaHandler: metaHandler,
	}, nil
}

func newServeCmd() *cobra.Command {
	var cfgPath string
	var stdioMode bool
	var workerMode bool

	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Start the Veronica MCP gateway server",
		Long:  "Start the Veronica MCP gateway server in HTTP/SSE daemon mode (default) or stdio mode for direct client integration.",
		RunE: func(cmd *cobra.Command, args []string) error {
			if !stdioMode && !workerMode {
				return runSupervisor(cfgPath)
			}
			app, err := setupApp(cfgPath)
			if err != nil {
				return err
			}
			if workerMode {
				fmt.Printf("[veronica] worker starting (version %s)\n", Version)
			}
			return runServer(app, stdioMode)
		},
	}

	cmd.Flags().StringVarP(&cfgPath, "config", "c", "", "path to config file (default: ~/.config/veronica/config.yaml)")
	cmd.Flags().BoolVar(&stdioMode, "stdio", false, "run MCP gateway over stdio instead of HTTP/SSE")
	cmd.Flags().BoolVar(&workerMode, "worker", false, "run as an internal worker process")
	_ = cmd.Flags().MarkHidden("worker")
	return cmd
}

func runServer(app *appContext, stdioMode bool) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	warnMissingPrerequisites(app.cfg.Modules, exec.LookPath, os.Stderr)

	mountAllModules(ctx, app.cfg, app.factory, app.reg, stdioMode)
	startSupervisor(ctx, app.metaHandler, meta.DefaultSupervisorConfig())

	upstream := transport.NewUpstreamServer(app.reg)
	upstream.SetToolDiscovery(app.cfg.Server.ToolDiscovery)
	registerMetaTools(upstream, app.metaHandler, app.cfg, app.cfgPath)

	if stdioMode {
		return upstream.ServeStdio()
	}
	return runHTTPServer(app, upstream, cancel)
}

func runHTTPServer(app *appContext, upstream *transport.UpstreamServer, cancel context.CancelFunc) error {
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigChan)
	return serveHTTP(app, upstream, cancel, sigChan)
}

func serveHTTP(app *appContext, upstream *transport.UpstreamServer, cancel context.CancelFunc, signals <-chan os.Signal) error {
	handler, err := buildGatewayHandler(upstream, app.cfg.Server)
	if err != nil {
		return fmt.Errorf("failed to configure gateway handler: %w", err)
	}

	ln, err := workerListener(app.cfg.Server.Addr)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", app.cfg.Server.Addr, err)
	}

	tracker := newConnTracker()
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- upstream.ServeListenerWithConnState(ln, handler, tracker.connState)
	}()

	fmt.Printf("[veronica] 🛰️ Veronica gateway listening on %s/sse\n", app.cfg.Server.Addr)
	if err := notifyReady(); err != nil {
		_ = upstream.Close()
		_ = ln.Close()
		<-serveErr
		return fmt.Errorf("failed to signal readiness: %w", err)
	}

	select {
	case err := <-serveErr:
		return err
	case <-signals:
		return drainAndServeHTTP(app, upstream, cancel, ln, serveErr, tracker)
	case <-watchParentLoss():
		return drainAndServeHTTP(app, upstream, cancel, ln, serveErr, tracker)
	}
}

// watchParentLoss watches stdin for EOF when running as a supervised worker.
// The supervisor holds the write end of the worker's stdin pipe for the worker
// lifetime, so EOF means the supervisor died and the worker must drain.
func watchParentLoss() <-chan struct{} {
	if os.Getenv(readyFDEnv) == "" {
		return nil
	}
	stdin := os.Stdin
	lost := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, stdin)
		close(lost)
	}()
	return lost
}

func drainAndServeHTTP(app *appContext, upstream *transport.UpstreamServer, cancel context.CancelFunc, ln net.Listener, serveErr <-chan error, tracker *connTracker) error {
	fmt.Println("\n[veronica] Shutting down...")
	_ = ln.Close()
	<-serveErr
	drainGateway(app, upstream, cancel, tracker)
	return nil
}

func drainGateway(app *appContext, upstream *transport.UpstreamServer, cancel context.CancelFunc, tracker *connTracker) {
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), workerDrainTimeout)
	defer shutdownCancel()

	upstream.CloseSSESessions()
	if tracker != nil {
		_ = tracker.waitIdle(shutdownCtx)
	}
	if err := upstream.Shutdown(shutdownCtx); err != nil && !errors.Is(err, net.ErrClosed) {
		_ = upstream.Close()
	}
	for _, mod := range app.reg.ListModules() {
		if downstream := app.reg.GetClient(mod.Name); downstream != nil {
			_ = downstream.Stop(shutdownCtx)
		}
	}
	cancel()
}

// workerListener returns the listening socket the worker serves HTTP on. A
// supervised worker inherits the supervisor-owned shared socket via
// VERONICA_LISTENER_FD; direct runs bind their own SO_REUSEPORT listener.
func workerListener(addr string) (net.Listener, error) {
	raw := os.Getenv(listenerFDEnv)
	if raw == "" {
		return transport.ListenReusePort(addr)
	}
	fd, err := strconv.Atoi(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid %s: %w", listenerFDEnv, err)
	}
	if fd < 3 {
		return nil, fmt.Errorf("invalid %s: fd %d must be >= 3", listenerFDEnv, fd)
	}
	ln, err := transport.ListenerFromFD(fd)
	if err != nil {
		return nil, fmt.Errorf("inherit listener: %w", err)
	}
	return ln, nil
}

// markInheritedFDsCloseOnExec marks the supervisor readiness pipe and listener
// close-on-exec before the worker mounts modules. Child processes spawned by
// the worker (for example stdio module servers) must not inherit them, or the
// supervisor blocks waiting for EOF after the worker exits and module children
// keep the shared listening socket open past worker exit.
func markInheritedFDsCloseOnExec() {
	for _, env := range []string{readyFDEnv, listenerFDEnv} {
		if fd, ok := inheritedFD(env); ok {
			syscall.CloseOnExec(fd)
		}
	}
}

func inheritedFD(env string) (int, bool) {
	raw := os.Getenv(env)
	if raw == "" {
		return 0, false
	}
	fd, err := strconv.Atoi(raw)
	if err != nil || fd < 3 {
		return 0, false
	}
	return fd, true
}

func notifyReady() error {
	raw := os.Getenv(readyFDEnv)
	if raw == "" {
		return nil
	}
	fd, err := strconv.Atoi(raw)
	if err != nil {
		return fmt.Errorf("invalid %s: %w", readyFDEnv, err)
	}
	if fd < 3 {
		return fmt.Errorf("invalid %s: fd %d must be >= 3", readyFDEnv, fd)
	}
	f := os.NewFile(uintptr(fd), "ready-pipe")
	if f == nil {
		return fmt.Errorf("invalid ready fd %d", fd)
	}
	_, writeErr := f.WriteString("ready\n")
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

func buildGatewayHandler(upstream *transport.UpstreamServer, cfg config.ServerConfig) (http.Handler, error) {
	handler := upstream.Handler()
	requiresAuth, err := config.RequiresGatewayAuth(cfg.Addr)
	if err != nil {
		return nil, err
	}
	if !requiresAuth {
		return handler, nil
	}

	token, err := auth.LoadGatewayToken(cfg.AuthTokenFile)
	if err != nil {
		return nil, fmt.Errorf("failed to load gateway token: %w", err)
	}
	return transport.WithBearerAuth(handler, token), nil
}

// startSupervisor runs the module supervision loop in the background for the lifetime
// of ctx, restarting modules that stop responding. It returns the supervisor so callers
// can inspect its configuration.
func startSupervisor(ctx context.Context, handler *meta.Handler, cfg meta.SupervisorConfig) *meta.Supervisor {
	sup := meta.NewSupervisor(handler, cfg)
	go func() {
		_ = sup.Run(ctx)
	}()
	return sup
}

func enabledModule(modCfg domain.ModuleConfig) bool {
	return !modCfg.Disabled && strings.TrimSpace(modCfg.Name) != ""
}

func mountModule(ctx context.Context, modCfg domain.ModuleConfig, factory meta.ClientFactory, reg *registry.Registry) (int, error) {
	mod := domain.NewModule(modCfg)
	cli, err := startModuleClient(ctx, modCfg, factory)
	if err != nil {
		reg.RegisterError(mod, err)
		return 0, err
	}
	if err := reg.Register(mod, cli); err != nil {
		reg.RegisterError(mod, err)
		return 0, fmt.Errorf("register %s: %w", modCfg.Name, err)
	}
	return len(mod.Tools), nil
}

func mountAllModules(ctx context.Context, cfg *config.Config, factory meta.ClientFactory, reg *registry.Registry, quiet bool) {
	names := make([]string, 0, len(cfg.Modules))
	for name, modCfg := range cfg.Modules {
		if enabledModule(modCfg) {
			names = append(names, name)
		}
	}
	slices.Sort(names)

	type outcome struct {
		toolCount int
		err       error
	}
	results := make([]outcome, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		modCfg := cfg.Modules[name]
		wg.Go(func() {
			toolCount, err := mountModule(ctx, modCfg, factory, reg)
			results[i] = outcome{toolCount: toolCount, err: err}
		})
	}
	wg.Wait()

	for i, name := range names {
		if results[i].err != nil {
			logModuleWarn(quiet, results[i].err)
			continue
		}
		if !quiet {
			logMountedModule(os.Stdout, cfg.Modules[name].Name, results[i].toolCount)
		}
	}
}

func mountSingleModule(ctx context.Context, modCfg domain.ModuleConfig, factory meta.ClientFactory, reg *registry.Registry, quiet bool) {
	if !enabledModule(modCfg) {
		return
	}
	toolCount, err := mountModule(ctx, modCfg, factory, reg)
	if err != nil {
		logModuleWarn(quiet, err)
		return
	}
	if !quiet {
		logMountedModule(os.Stdout, modCfg.Name, toolCount)
	}
}

func startModuleClient(ctx context.Context, modCfg domain.ModuleConfig, factory meta.ClientFactory) (domain.DownstreamClient, error) {
	cli, err := factory.CreateClient(ctx, modCfg)
	if err != nil {
		return nil, fmt.Errorf("create client %s: %w", modCfg.Name, err)
	}
	if err := cli.Start(ctx); err != nil {
		return nil, fmt.Errorf("start %s: %w", modCfg.Name, err)
	}
	return cli, nil
}

func logMountedModule(w io.Writer, name string, toolCount int) {
	fmt.Fprintf(w, "[veronica] Mounted module %s (%d tools)\n", name, toolCount)
}

func logModuleWarn(quiet bool, err error) {
	if !quiet {
		fmt.Printf("[veronica] Warn: %v\n", err)
	}
}

func registerMetaTools(upstream *transport.UpstreamServer, h *meta.Handler, cfg *config.Config, cfgPath string) {
	registerStatusTool(upstream, h)
	registerListModulesTool(upstream, h)
	registerDeployModuleTool(upstream, h, cfg, cfgPath)
	registerRecallModuleTool(upstream, h, cfg, cfgPath)
	registerToggleModuleTool(upstream, h, cfg, cfgPath)
	registerSetWatchBinaryTool(upstream, h)
	registerReauthModuleTool(upstream, h)
	registerRestartDaemonTool(upstream, h)
	registerTracesTool(upstream, h)
	if cfg.Server.ToolDiscovery {
		registerSearchToolsTool(upstream, h)
		registerCallToolTool(upstream, h)
	}
}

func registerSearchToolsTool(upstream *transport.UpstreamServer, h *meta.Handler) {
	upstream.RegisterCustomTool(
		domain.Tool{
			Name:        "veronica_search_tools",
			Description: "Search the tool catalog by intent or keywords. Returns matching tools with their exact names, descriptions, and input schemas. Use this first when the capability you need is not among your visible tools, then run the match with veronica_call_tool.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type":        "string",
						"description": "What you want to do, as keywords or a short natural-language phrase",
					},
					"limit": map[string]any{
						"type":        "integer",
						"description": "Maximum number of tools to return (default 5, max 20)",
					},
				},
				"required": []string{"query"},
			},
		},
		func(ctx context.Context, args any) (domain.ToolResult, error) {
			return handleSearchTools(ctx, h, args)
		},
	)
}

func decodeArgs(args any, out any) {
	b, _ := json.Marshal(args)
	_ = json.Unmarshal(b, out)
}

func intArg(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case json.Number:
		i, err := n.Int64()
		if err == nil {
			return int(i)
		}
	}
	return 0
}

func parseSearchToolsArgs(args any) (string, int) {
	if m, ok := args.(map[string]any); ok {
		query, _ := m["query"].(string)
		return query, intArg(m["limit"])
	}
	var p struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	decodeArgs(args, &p)
	return p.Query, p.Limit
}

func parseCallToolArgs(args any) (string, any) {
	if m, ok := args.(map[string]any); ok {
		name, _ := m["name"].(string)
		return name, m["arguments"]
	}
	var p struct {
		Name      string `json:"name"`
		Arguments any    `json:"arguments"`
	}
	decodeArgs(args, &p)
	return p.Name, p.Arguments
}

func handleSearchTools(ctx context.Context, h *meta.Handler, args any) (domain.ToolResult, error) {
	query, limit := parseSearchToolsArgs(args)
	res, err := h.SearchTools(ctx, query, limit)
	if err != nil {
		return transport.ResultError(err), nil
	}
	return transport.ResultJSON(res), nil
}

func registerCallToolTool(upstream *transport.UpstreamServer, h *meta.Handler) {
	upstream.RegisterCustomTool(
		domain.Tool{
			Name:        "veronica_call_tool",
			Description: "Execute a tool discovered with veronica_search_tools by its exact name, passing the arguments object that matches its input schema. Returns the tool's result unchanged. Use veronica_search_tools if you do not know the exact name.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{
						"type":        "string",
						"description": "Exact tool name as returned by veronica_search_tools (for example slack_search_public)",
					},
					"arguments": map[string]any{
						"type":        "object",
						"description": "Arguments for the tool, matching its inputSchema",
					},
				},
				"required": []string{"name"},
			},
		},
		func(ctx context.Context, args any) (domain.ToolResult, error) {
			return handleCallTool(ctx, h, args)
		},
	)
}

func handleCallTool(ctx context.Context, h *meta.Handler, args any) (domain.ToolResult, error) {
	name, arguments := parseCallToolArgs(args)
	res, err := h.InvokeTool(ctx, name, arguments)
	if err != nil {
		return transport.ResultError(toolCallError(err, name)), nil
	}
	return res, nil
}

func toolCallError(err error, name string) error {
	if errors.Is(err, domain.ErrToolNotFound) {
		return fmt.Errorf("tool %q not found; call veronica_search_tools to find the exact name", name)
	}
	return err
}

func registerTracesTool(upstream *transport.UpstreamServer, h *meta.Handler) {
	upstream.RegisterCustomTool(
		domain.Tool{
			Name:        "veronica_traces",
			Description: "Get recent tool execution traces with latency and status metrics",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"limit": map[string]any{
						"type":        "integer",
						"description": "Maximum number of traces to return (default 20)",
					},
				},
			},
		},
		func(ctx context.Context, args any) (domain.ToolResult, error) {
			limit := parseTracesLimit(args)
			traces, err := h.RecentTraces(ctx, limit)
			if err != nil {
				return transport.ResultError(err), nil
			}
			return transport.ResultJSON(traces), nil
		},
	)
}

func parseTracesLimit(args any) int {
	var p struct {
		Limit int `json:"limit"`
	}
	if args != nil {
		b, _ := json.Marshal(args)
		_ = json.Unmarshal(b, &p)
	}
	if p.Limit <= 0 {
		return 20
	}
	return p.Limit
}

func registerRestartDaemonTool(upstream *transport.UpstreamServer, h *meta.Handler) {
	upstream.RegisterCustomTool(
		domain.Tool{Name: "veronica_restart_daemon", Description: "Reload all active downstream MCP modules"},
		func(ctx context.Context, args any) (domain.ToolResult, error) {
			res, err := h.RestartDaemon(ctx)
			if err != nil {
				return transport.ResultError(err), nil
			}
			return transport.ResultJSON(res), nil
		},
	)
}

func registerReauthModuleTool(upstream *transport.UpstreamServer, h *meta.Handler) {
	upstream.RegisterCustomTool(
		domain.Tool{
			Name:        "veronica_reauth_module",
			Description: "Re-trigger and refresh authentication for an MCP module",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{
						"type":        "string",
						"description": "Name of the module to re-authenticate (e.g. atlassian, slack)",
					},
				},
				"required": []string{"name"},
			},
		},
		func(ctx context.Context, args any) (domain.ToolResult, error) {
			var p struct {
				Name string `json:"name"`
			}
			b, _ := json.Marshal(args)
			_ = json.Unmarshal(b, &p)

			res, err := h.ReauthModule(ctx, p.Name)
			if err != nil {
				return transport.ResultError(err), nil
			}
			return transport.ResultJSON(res), nil
		},
	)
}

func registerStatusTool(upstream *transport.UpstreamServer, h *meta.Handler) {
	upstream.RegisterCustomTool(
		domain.Tool{Name: "veronica_status", Description: "Get Veronica gateway health and resource metrics"},
		func(ctx context.Context, args any) (domain.ToolResult, error) {
			st, err := h.Status(ctx)
			if err != nil {
				return transport.ResultError(err), nil
			}
			return transport.ResultJSON(st), nil
		},
	)
}

func registerListModulesTool(upstream *transport.UpstreamServer, h *meta.Handler) {
	upstream.RegisterCustomTool(
		domain.Tool{Name: "veronica_list_modules", Description: "List all active and available MCP modules in Veronica"},
		func(ctx context.Context, args any) (domain.ToolResult, error) {
			list, err := h.ListModules(ctx)
			if err != nil {
				return transport.ResultError(err), nil
			}
			return transport.ResultJSON(list), nil
		},
	)
}

func registerDeployModuleTool(upstream *transport.UpstreamServer, h *meta.Handler, cfg *config.Config, cfgPath string) {
	upstream.RegisterCustomTool(
		domain.Tool{Name: "veronica_deploy_module", Description: "Dynamically deploy and mount an MCP module into Veronica"},
		func(ctx context.Context, args any) (domain.ToolResult, error) {
			var p meta.DeployParams
			b, _ := json.Marshal(args)
			_ = json.Unmarshal(b, &p)

			res, err := h.DeployModule(ctx, p)
			if err != nil {
				return transport.ResultError(err), nil
			}

			cfg.AddModule(domain.ModuleConfig{
				Name:      p.Name,
				Transport: domain.TransportType(p.Transport),
				Command:   p.Command,
				Args:      p.Args,
				URL:       p.URL,
				Env:       p.Env,
				Headers:   p.Headers,
			})
			_ = cfg.Save(cfgPath)

			logMountedModule(os.Stdout, res.Name, len(res.Tools))
			return transport.ResultJSON(res), nil
		},
	)
}

func registerRecallModuleTool(upstream *transport.UpstreamServer, h *meta.Handler, cfg *config.Config, cfgPath string) {
	upstream.RegisterCustomTool(
		domain.Tool{
			Name:        "veronica_recall_module",
			Description: "Recall and unmount an MCP module from Veronica",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{
						"type":        "string",
						"description": "Name of the module to recall",
					},
				},
				"required": []string{"name"},
			},
		},
		func(ctx context.Context, args any) (domain.ToolResult, error) {
			var p struct {
				Name string `json:"name"`
			}
			b, _ := json.Marshal(args)
			_ = json.Unmarshal(b, &p)

			res, err := h.RecallModule(ctx, p.Name)
			if err != nil {
				return transport.ResultError(err), nil
			}

			cfg.RemoveModule(p.Name)
			_ = cfg.Save(cfgPath)

			return transport.ResultJSON(res), nil
		},
	)
}

func registerToggleModuleTool(upstream *transport.UpstreamServer, h *meta.Handler, cfg *config.Config, cfgPath string) {
	upstream.RegisterCustomTool(
		domain.Tool{
			Name:        "veronica_toggle_module",
			Description: "Enable or disable an MCP module in Veronica",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{
						"type":        "string",
						"description": "Name of the module to toggle",
					},
					"enable": map[string]any{
						"type":        "boolean",
						"description": "Whether to enable (true) or disable (false)",
					},
				},
				"required": []string{"name", "enable"},
			},
		},
		func(ctx context.Context, args any) (domain.ToolResult, error) {
			var p struct {
				Name   string `json:"name"`
				Enable bool   `json:"enable"`
			}
			b, _ := json.Marshal(args)
			_ = json.Unmarshal(b, &p)

			res, err := h.ToggleModule(ctx, p.Name, p.Enable)
			if err != nil {
				return transport.ResultError(err), nil
			}

			updateConfigModuleDisabled(cfg, p.Name, !p.Enable)
			_ = cfg.Save(cfgPath)

			return transport.ResultJSON(res), nil
		},
	)
}

// registerSetWatchBinaryTool exposes the runtime binary-watch flag flip. Unlike the
// toggle tool, it never writes to the config file: the flag is runtime-only.
func registerSetWatchBinaryTool(upstream *transport.UpstreamServer, h *meta.Handler) {
	upstream.RegisterCustomTool(
		domain.Tool{
			Name:        "veronica_set_watch_binary",
			Description: "Flip a module's binary-watch flag at runtime (not persisted to config)",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{
						"type":        "string",
						"description": "Name of the module whose binary watch to flip",
					},
					"enable": map[string]any{
						"type":        "boolean",
						"description": "Whether to watch (true) or stop watching (false) the module binary for changes",
					},
				},
				"required": []string{"name", "enable"},
			},
		},
		func(ctx context.Context, args any) (domain.ToolResult, error) {
			var p struct {
				Name   string `json:"name"`
				Enable bool   `json:"enable"`
			}
			b, _ := json.Marshal(args)
			_ = json.Unmarshal(b, &p)

			if err := h.SetWatchBinary(ctx, p.Name, p.Enable); err != nil {
				return transport.ResultError(err), nil
			}
			return transport.ResultJSON(map[string]any{"name": p.Name, "enabled": p.Enable}), nil
		},
	)
}

func updateConfigModuleDisabled(cfg *config.Config, name string, disabled bool) {
	if mod, ok := cfg.Modules[name]; ok {
		mod.Disabled = disabled
		cfg.Modules[name] = mod
	}
}

func populateDefaultModules(cfg *config.Config) {
	if len(cfg.Modules) > 0 {
		return
	}

	home, _ := os.UserHomeDir()

	cfg.AddModule(domain.ModuleConfig{
		Name:      "mark42",
		Transport: domain.TransportStdio,
		Command:   "/opt/homebrew/bin/mark42-server",
	})
	cfg.AddModule(domain.ModuleConfig{
		Name:      "atlassian",
		Transport: domain.TransportHTTP,
		URL:       "https://mcp.atlassian.com/v2/mcp",
		OAuth: &domain.OAuthClientConfig{
			ServerName:  "atlassian",
			AuthURL:     "https://auth.atlassian.com/authorize",
			TokenURL:    "https://auth.atlassian.com/oauth/token",
			RedirectURL: "http://localhost:9091/oauth/callback",
			AuthParams: map[string]string{
				"audience": "api.atlassian.com",
				"prompt":   "consent",
			},
			Scopes: []string{
				"email",
				"offline_access",
				"read:account",
				"read:me",
				"read:jira:agent-interface",
				"write:jira:agent-interface",
				"search:jira:agent-interface",
				"delete:jira:agent-interface",
				"manage:jira:agent-interface",
				"read:confluence:agent-interface",
				"write:confluence:agent-interface",
				"search:confluence:agent-interface",
				"search:rovo:agent-interface",
				"search:code:agent-interface",
			},
		},
	})
	cfg.AddModule(domain.ModuleConfig{
		Name:      "markitdown",
		Transport: domain.TransportStdio,
		Command:   filepath.Join(home, ".local", "bin", "uvx"),
		Args:      []string{"markitdown-mcp==0.0.1a4"},
	})
	cfg.AddModule(domain.ModuleConfig{
		Name:      "honeycomb",
		Transport: domain.TransportStdio,
		Command:   "npx",
		Args:      []string{"-y", "mcp-remote", "https://mcp.honeycomb.io/mcp"},
		Disabled:  true,
	})
	cfg.AddModule(domain.ModuleConfig{
		Name:      "context7",
		Transport: domain.TransportStdio,
		Command:   "npx",
		Args:      []string{"--yes", "@upstash/context7-mcp@3.1.0"},
	})
	cfg.AddModule(domain.ModuleConfig{
		Name:      "slack",
		Transport: domain.TransportHTTP,
		URL:       "https://mcp.slack.com/mcp",
		OAuth: &domain.OAuthClientConfig{
			ServerName:  "slack",
			AuthURL:     "https://slack.com/oauth/v2_user/authorize",
			TokenURL:    "https://slack.com/api/oauth.v2.user.access",
			RedirectURL: "http://localhost:3118/callback",
			Scopes: []string{
				"identify",
				"channels:history",
				"channels:read",
				"channels:write",
				"chat:write",
				"groups:history",
				"groups:read",
				"groups:write",
				"im:history",
				"im:read",
				"im:write",
				"mpim:history",
				"mpim:read",
				"mpim:write",
				"users:read",
				"users:read.email",
				"emoji:read",
				"files:read",
				"canvases:read",
				"canvases:write",
				"reactions:read",
				"reactions:write",
				"search:read.public",
				"search:read.private",
				"search:read.files",
				"search:read.users",
			},
		},
	})
}

func newListCmd() *cobra.Command {
	var cfgPath string

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List configured Veronica MCP modules",
		Long:  "List all configured Veronica MCP modules, their transports, and target commands/URLs.",
		RunE: func(cmd *cobra.Command, args []string) error {
			defaultCfg, _ := defaultPaths()
			if cfgPath == "" {
				cfgPath = defaultCfg
			}
			cfg, err := config.Load(cfgPath)
			if err != nil {
				return err
			}
			printModulesList(cmd.OutOrStdout(), cfg)
			return nil
		},
	}

	cmd.Flags().StringVarP(&cfgPath, "config", "c", "", "path to config file (default: ~/.config/veronica/config.yaml)")
	return cmd
}

func printModulesList(w io.Writer, cfg *config.Config) {
	fmt.Fprintf(w, "%-15s %-10s %s\n", "NAME", "TRANSPORT", "TARGET")
	fmt.Fprintln(w, "-----------------------------------------------------------------")

	names := make([]string, 0, len(cfg.Modules))
	for name := range cfg.Modules {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		m := cfg.Modules[name]
		target := m.Command
		if m.URL != "" {
			target = m.URL
		}
		fmt.Fprintf(w, "%-15s %-10s %s\n", m.Name, m.Transport, target)
	}
}

func newDoctorCmd() *cobra.Command {
	var cfgPath string
	var authPath string

	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Diagnose configuration, credentials, and health of Veronica modules",
		Long: "Check every configured module for configuration mistakes and credential problems\n" +
			"using the on-disk config and token store. Exits with a non-zero status when any\n" +
			"module reports an error.",
		RunE: func(cmd *cobra.Command, args []string) error {
			defaultCfg, defaultAuth := defaultPaths()
			if cfgPath == "" {
				cfgPath = defaultCfg
			}
			if authPath == "" {
				authPath = defaultAuth
			}
			return runDoctor(cfgPath, authPath, cmd.OutOrStdout())
		},
	}

	cmd.Flags().StringVarP(&cfgPath, "config", "c", "", "path to config file (default: ~/.config/veronica/config.yaml)")
	cmd.Flags().StringVar(&authPath, "auth", "", "path to token store (default: ~/.config/veronica/auth.json)")
	return cmd
}

// runDoctor diagnoses every configured module against the on-disk config and token
// store, prints the findings, and returns an error when any finding is an error.
func runDoctor(cfgPath, authPath string, out io.Writer) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}

	store, err := auth.NewFileStore(authPath)
	if err != nil {
		return fmt.Errorf("failed to open token store: %w", err)
	}

	handler := meta.NewHandler(registry.New(), store, nil)
	diags := handler.Diagnose(context.Background(), moduleConfigsInOrder(cfg), time.Now())
	printDiagnostics(out, diags)
	printPrerequisites(out, missingPrerequisites(cfg.Modules, exec.LookPath))

	if n := countDiagnosticErrors(diags); n > 0 {
		return fmt.Errorf("doctor found %d problem(s) that need attention", n)
	}
	return nil
}

// moduleConfigsInOrder returns the configured modules sorted by name so doctor output
// is stable across runs.
func moduleConfigsInOrder(cfg *config.Config) []domain.ModuleConfig {
	names := make([]string, 0, len(cfg.Modules))
	for name := range cfg.Modules {
		names = append(names, name)
	}
	sort.Strings(names)

	modules := make([]domain.ModuleConfig, 0, len(names))
	for _, name := range names {
		modules = append(modules, cfg.Modules[name])
	}
	return modules
}

func countDiagnosticErrors(diags []meta.Diagnostic) int {
	n := 0
	for _, d := range diags {
		if d.Severity == meta.DiagnosticError {
			n++
		}
	}
	return n
}

func printDiagnostics(w io.Writer, diags []meta.Diagnostic) {
	if len(diags) == 0 {
		fmt.Fprintln(w, "No modules configured - nothing to check.")
		return
	}
	for _, d := range diags {
		fmt.Fprintf(w, "%-9s %-15s %-10s %s\n", d.Severity, d.Module, d.Check, d.Message)
	}
}

type prerequisite struct {
	Module  string
	Command string
}

func missingPrerequisites(mods map[string]domain.ModuleConfig, lookPath func(string) (string, error)) []prerequisite {
	names := make([]string, 0, len(mods))
	for name := range mods {
		names = append(names, name)
	}
	sort.Strings(names)

	var missing []prerequisite
	for _, name := range names {
		m := mods[name]
		if m.Disabled || m.Transport != domain.TransportStdio || strings.TrimSpace(m.Command) == "" {
			continue
		}
		if _, err := lookPath(m.Command); err != nil {
			missing = append(missing, prerequisite{Module: m.Name, Command: m.Command})
		}
	}
	return missing
}

func printPrerequisites(w io.Writer, missing []prerequisite) {
	if len(missing) == 0 {
		return
	}
	fmt.Fprintln(w, "Missing prerequisites:")
	for _, p := range missing {
		hint := installHint(p.Command)
		if hint != "" {
			hint = " " + hint
		}
		fmt.Fprintf(w, "- %s: command %q not found.%s\n", p.Module, p.Command, hint)
	}
}

func installHint(command string) string {
	switch filepath.Base(command) {
	case "uvx":
		return "Install with: brew install uv (then uvx markitdown-mcp)."
	case "npx":
		return "Install with: brew install node (then npx -y mcp-remote)."
	case "mark42-server":
		return "Install with: brew install mark42-server (or check /opt/homebrew/bin/mark42-server)."
	default:
		return ""
	}
}

func warnMissingPrerequisites(mods map[string]domain.ModuleConfig, lookPath func(string) (string, error), w io.Writer) {
	printPrerequisites(w, missingPrerequisites(mods, lookPath))
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print Veronica version",
		Long:  "Print the current version of the Veronica binary.",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Fprintf(cmd.OutOrStdout(), "veronica version %s\n", Version)
		},
	}
}

func newTUICmd() *cobra.Command {
	var endpoint string

	cmd := &cobra.Command{
		Use:   "tui",
		Short: "Launch the interactive Veronica TUI dashboard",
		Long:  "Launch the interactive Veronica TUI dashboard to monitor, deploy, toggle, and manage MCP modules.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTUI(endpoint)
		},
	}

	cmd.Flags().StringVarP(&endpoint, "endpoint", "e", "http://localhost:9090/sse", "Veronica gateway SSE endpoint URL")
	return cmd
}

func runTUI(endpoint string) error {
	remote, err := connectRemotePod(endpoint)
	if err != nil {
		return err
	}
	defer remote.Close()
	return launchTUIProgram(remote)
}

func connectRemotePod(endpoint string) (*client.RemotePodClient, error) {
	if endpoint == "" {
		endpoint = "http://localhost:9090/sse"
	}

	remote, err := client.NewRemotePodClient(endpoint)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize client: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	if err := remote.Connect(ctx); err != nil {
		remote.Close()
		return nil, fmt.Errorf("could not connect to Veronica gateway on %s: %w\nMake sure the daemon is running ('veronica serve' or launchd)", endpoint, err)
	}
	return remote, nil
}

func launchTUIProgram(remote *client.RemotePodClient) error {
	prog := tea.NewProgram(tui.NewModel(remote), tea.WithAltScreen())
	_, err := prog.Run()
	return err
}

func runDefaultApp(endpoint string) error {
	resolvedEndpoint := resolveEndpoint(endpoint)
	if err := checkAndStartDaemon(resolvedEndpoint); err != nil {
		return err
	}
	return runTUI(resolvedEndpoint)
}

func resolveEndpoint(endpoint string) string {
	if endpoint == "" {
		return "http://localhost:9090/sse"
	}
	return endpoint
}

func checkAndStartDaemon(endpoint string) error {
	if isDaemonReachable(endpoint) {
		return nil
	}
	return ensureDaemonStarted(endpoint)
}

func ensureDaemonStarted(endpoint string) error {
	if err := startDetachedDaemon(); err != nil {
		return fmt.Errorf("failed to auto-start Veronica daemon: %w", err)
	}
	return waitForDaemon(endpoint, 3*time.Second)
}

func isDaemonReachable(endpoint string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return false
	}
	if token := strings.TrimSpace(os.Getenv(auth.GatewayTokenEnv)); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func waitForDaemon(endpoint string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if isDaemonReachable(endpoint) {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return errors.New("timed out waiting for background daemon to become ready")
}

func startDetachedDaemon() error {
	binPath := resolveBinaryPath()
	cmd := buildDaemonCommand(binPath)
	return cmd.Start()
}

func resolveBinaryPath() string {
	binPath, err := os.Executable()
	if err != nil {
		return "veronica"
	}
	return binPath
}

func buildDaemonCommand(binPath string) *exec.Cmd {
	cmd := exec.Command(binPath, "serve")
	cmd.SysProcAttr = detachedProcAttr()
	attachDaemonLogs(cmd)
	return cmd
}

func attachDaemonLogs(cmd *exec.Cmd) {
	home, _ := os.UserHomeDir()
	logDir := filepath.Join(home, ".config", "veronica")
	_ = os.MkdirAll(logDir, 0755)
	logFile, err := os.OpenFile(filepath.Join(logDir, "daemon.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err == nil {
		cmd.Stdout = logFile
		cmd.Stderr = logFile
	}
}

func detachedProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		Setsid: true,
	}
}
