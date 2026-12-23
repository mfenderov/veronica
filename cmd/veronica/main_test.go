package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mfenderov/veronica/internal/auth"
	"github.com/mfenderov/veronica/internal/config"
	"github.com/mfenderov/veronica/internal/domain"
	"github.com/mfenderov/veronica/internal/meta"
	"github.com/mfenderov/veronica/internal/registry"
	"github.com/mfenderov/veronica/internal/transport"
)

func TestNewRootCmd_Subcommands(t *testing.T) {
	t.Parallel()

	rootCmd := newRootCmd()
	cmds := rootCmd.Commands()

	names := make(map[string]bool)
	for _, c := range cmds {
		names[c.Name()] = true
	}

	for _, expected := range []string{"serve", "list", "version", "tui", "doctor", "install-service", "upgrade"} {
		if !names[expected] {
			t.Errorf("expected command %s to exist", expected)
		}
	}
}

func TestNewTUICmd_Config(t *testing.T) {
	t.Parallel()

	cmd := newTUICmd()
	if cmd.Use != "tui" {
		t.Fatalf("expected command use tui, got %s", cmd.Use)
	}

	endpointFlag := cmd.Flag("endpoint")
	if endpointFlag == nil {
		t.Fatal("expected endpoint flag to exist")
	}
	if endpointFlag.DefValue != "http://localhost:9090/sse" {
		t.Fatalf("unexpected default endpoint: %s", endpointFlag.DefValue)
	}
	if !strings.Contains(endpointFlag.Usage, "SSE") {
		t.Fatalf("expected endpoint flag usage to mention SSE, got: %s", endpointFlag.Usage)
	}
}

func TestConnectRemotePod_Error(t *testing.T) {
	t.Parallel()

	// An unreachable endpoint should return error within timeout
	_, err := connectRemotePod("http://127.0.0.1:54321/sse")
	if err == nil {
		t.Fatal("expected error connecting to nonexistent gateway")
	}

	// runTUI should fail gracefully on bad endpoint
	err = runTUI("http://127.0.0.1:54321/sse")
	if err == nil {
		t.Fatal("expected error running TUI on bad endpoint")
	}
}

func TestVersionCmd_Output(t *testing.T) {
	t.Parallel()

	rootCmd := newRootCmd()
	buf := new(bytes.Buffer)
	rootCmd.SetOut(buf)
	rootCmd.SetArgs([]string{"version"})

	err := rootCmd.Execute()
	if err != nil {
		t.Fatalf("version command failed: %v", err)
	}
	if !strings.Contains(buf.String(), "veronica version "+Version) {
		t.Fatalf("expected version output to contain version string, got: %s", buf.String())
	}
}

func TestListCmd_Execution(t *testing.T) {
	t.Parallel()

	rootCmd := newRootCmd()
	buf := new(bytes.Buffer)
	rootCmd.SetOut(buf)
	rootCmd.SetArgs([]string{"list"})

	err := rootCmd.Execute()
	if err != nil {
		t.Fatalf("list command failed: %v", err)
	}
	output := buf.String()
	if !strings.Contains(output, "NAME") || !strings.Contains(output, "TRANSPORT") {
		t.Fatalf("expected header columns in list output, got: %s", output)
	}
}

func TestListCmd_Flags(t *testing.T) {
	t.Parallel()

	cmd := newListCmd()
	cfgFlag := cmd.Flag("config")
	if cfgFlag == nil {
		t.Fatal("expected config flag on list command")
	}
	if !strings.Contains(cfgFlag.Usage, "config.yaml") {
		t.Fatalf("expected config flag usage to mention default, got: %s", cfgFlag.Usage)
	}

	// Test list with a custom config file
	tmpDir := t.TempDir()
	customPath := filepath.Join(tmpDir, "custom.yaml")
	customCfg := config.DefaultConfig()
	customCfg.AddModule(domain.ModuleConfig{
		Name:      "custom-mod",
		Transport: domain.TransportStdio,
		Command:   "/bin/echo",
	})
	if err := customCfg.Save(customPath); err != nil {
		t.Fatalf("failed to save custom config: %v", err)
	}

	rootCmd := newRootCmd()
	buf := new(bytes.Buffer)
	rootCmd.SetOut(buf)
	rootCmd.SetArgs([]string{"list", "-c", customPath})

	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("list -c failed: %v", err)
	}
	if !strings.Contains(buf.String(), "custom-mod") {
		t.Fatalf("expected custom-mod in list output, got: %s", buf.String())
	}
}

func TestServeCmd_Flags(t *testing.T) {
	t.Parallel()

	cmd := newServeCmd()
	if cmd.Use != "serve" {
		t.Fatalf("expected serve command use, got %s", cmd.Use)
	}
	cfgFlag := cmd.Flag("config")
	if cfgFlag == nil {
		t.Fatal("expected config flag on serve command")
	}
	if !strings.Contains(cfgFlag.Usage, "config.yaml") {
		t.Fatalf("expected config flag usage to mention default, got: %s", cfgFlag.Usage)
	}
	stdioFlag := cmd.Flag("stdio")
	if stdioFlag == nil {
		t.Fatal("expected stdio flag on serve command")
	}
	if !strings.Contains(stdioFlag.Usage, "stdio") {
		t.Fatalf("expected stdio flag usage to mention stdio, got: %s", stdioFlag.Usage)
	}
}

func TestBuildGatewayHandlerProtectsSharedListener(t *testing.T) {
	t.Setenv(auth.GatewayTokenEnv, "test-gateway-token")

	for _, addr := range []string{"0.0.0.0:9090", ":9090"} {
		t.Run(addr, func(t *testing.T) {
			upstream := transport.NewUpstreamServer(registry.New())
			handler, err := buildGatewayHandler(upstream, config.ServerConfig{Addr: addr})
			if err != nil {
				t.Fatalf("buildGatewayHandler failed: %v", err)
			}

			srv := httptest.NewServer(handler)
			t.Cleanup(srv.Close)

			unauthorizedReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/sse", http.NoBody)
			unauthorizedResp, err := http.DefaultClient.Do(unauthorizedReq)
			if err != nil {
				t.Fatalf("unauthorized request failed: %v", err)
			}
			_ = unauthorizedResp.Body.Close()
			if unauthorizedResp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("unauthorized status = %d, want %d", unauthorizedResp.StatusCode, http.StatusUnauthorized)
			}

			authorizedReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/sse", http.NoBody)
			authorizedReq.Header.Set("Authorization", "Bearer test-gateway-token")
			authorizedResp, err := http.DefaultClient.Do(authorizedReq)
			if err != nil {
				t.Fatalf("authorized request failed: %v", err)
			}
			_ = authorizedResp.Body.Close()
			if authorizedResp.StatusCode != http.StatusOK {
				t.Fatalf("authorized status = %d, want %d", authorizedResp.StatusCode, http.StatusOK)
			}
		})
	}
}

func TestPrintModulesList(t *testing.T) {
	t.Parallel()

	cfg := config.DefaultConfig()
	cfg.AddModule(domain.ModuleConfig{
		Name:      "test-cli",
		Transport: domain.TransportStdio,
		Command:   "/bin/echo",
	})
	cfg.AddModule(domain.ModuleConfig{
		Name:      "test-url",
		Transport: domain.TransportHTTP,
		URL:       "http://example.com/mcp",
	})

	buf := new(bytes.Buffer)
	printModulesList(buf, cfg)

	output := buf.String()
	if output == "" {
		t.Fatal("expected non-empty output from printModulesList")
	}
}

func TestDoctorCmd_Flags(t *testing.T) {
	t.Parallel()

	cmd := newDoctorCmd()
	cfgFlag := cmd.Flag("config")
	if cfgFlag == nil {
		t.Fatal("expected config flag on doctor command")
	}
	if !strings.Contains(cfgFlag.Usage, "config.yaml") {
		t.Fatalf("expected config flag usage to mention default, got: %s", cfgFlag.Usage)
	}
}

func TestDoctorCmd_ExecutionWithHealthyConfig(t *testing.T) {
	t.Parallel()

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	cfg := config.DefaultConfig()
	cfg.AddModule(domain.ModuleConfig{
		Name:      "echo-mod",
		Transport: domain.TransportStdio,
		Command:   "/bin/echo",
	})
	if err := cfg.Save(cfgPath); err != nil {
		t.Fatalf("failed to save config: %v", err)
	}

	rootCmd := newRootCmd()
	buf := new(bytes.Buffer)
	rootCmd.SetOut(buf)
	rootCmd.SetArgs([]string{"doctor", "-c", cfgPath})

	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("doctor failed for a healthy config: %v (output: %s)", err, buf.String())
	}
	if !strings.Contains(buf.String(), "echo-mod") {
		t.Fatalf("expected module name in doctor output, got: %s", buf.String())
	}
}

func TestDoctorCmd_FailsWhenAModuleIsMisconfigured(t *testing.T) {
	t.Parallel()

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	cfg := config.DefaultConfig()
	cfg.AddModule(domain.ModuleConfig{
		Name:      "broken-mod",
		Transport: domain.TransportStdio,
	})
	if err := cfg.Save(cfgPath); err != nil {
		t.Fatalf("failed to save config: %v", err)
	}

	rootCmd := newRootCmd()
	buf := new(bytes.Buffer)
	rootCmd.SetOut(buf)
	rootCmd.SetErr(buf)
	rootCmd.SetArgs([]string{"doctor", "-c", cfgPath})

	if err := rootCmd.Execute(); err == nil {
		t.Fatal("expected doctor to fail for a module with no command")
	}
	if !strings.Contains(buf.String(), "broken-mod") {
		t.Fatalf("expected module name in doctor output, got: %s", buf.String())
	}
}

func TestDoctorCmd_ReportsMissingOAuthToken(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := config.DefaultConfig()
	cfg.AddModule(domain.ModuleConfig{
		Name:      "atlassian",
		Transport: domain.TransportHTTP,
		URL:       "https://mcp.atlassian.com/v1/sse",
		OAuth:     &domain.OAuthClientConfig{ServerName: "atlassian", ClientID: "test-client-id"},
	})
	if err := cfg.Save(cfgPath); err != nil {
		t.Fatalf("failed to save config: %v", err)
	}

	buf := new(bytes.Buffer)
	err := runDoctor(cfgPath, filepath.Join(dir, "auth.json"), buf)
	if err == nil {
		t.Fatal("expected doctor to fail when an OAuth module has no stored token")
	}
	if !strings.Contains(buf.String(), "atlassian") {
		t.Fatalf("expected module name in doctor output, got: %s", buf.String())
	}
}

func TestRunDoctorWithNoModulesReportsNoProblems(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := config.DefaultConfig().Save(cfgPath); err != nil {
		t.Fatalf("failed to save config: %v", err)
	}

	buf := new(bytes.Buffer)
	if err := runDoctor(cfgPath, filepath.Join(dir, "auth.json"), buf); err != nil {
		t.Fatalf("expected no problems for an empty config, got: %v (output: %s)", err, buf.String())
	}
}

func TestPrintDiagnostics(t *testing.T) {
	t.Parallel()

	diags := []meta.Diagnostic{
		{Module: "atlassian", Check: "auth", Severity: meta.DiagnosticError, Message: "no token stored"},
		{Module: "mark42", Check: "transport", Severity: meta.DiagnosticOK, Message: "stdio target is configured"},
	}

	buf := new(bytes.Buffer)
	printDiagnostics(buf, diags)

	output := buf.String()
	for _, want := range []string{"atlassian", "auth", "no token stored", "mark42", "transport"} {
		if !strings.Contains(output, want) {
			t.Fatalf("expected %q in diagnostics output, got: %s", want, output)
		}
	}
}

// supervisorFakeClient is a controllable downstream client used to exercise the
// background supervisor wiring without spawning real processes.
type supervisorFakeClient struct {
	mu        sync.Mutex
	unhealthy bool
	tools     []domain.Tool
}

func (c *supervisorFakeClient) Start(context.Context) error { return nil }
func (c *supervisorFakeClient) Stop(context.Context) error  { return nil }
func (c *supervisorFakeClient) Status() domain.ModuleStatus { return domain.StatusActive }

func (c *supervisorFakeClient) ListTools(context.Context) ([]domain.Tool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.unhealthy {
		return nil, errors.New("write |1: broken pipe")
	}
	return c.tools, nil
}

func (c *supervisorFakeClient) CallTool(context.Context, domain.ToolCall) (domain.ToolResult, error) {
	return domain.ToolResult{}, nil
}

func (c *supervisorFakeClient) markUnhealthy() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.unhealthy = true
}

// supervisorFakeFactory hands out fresh clients and signals on restarted every time
// the supervisor asks for one, which is how a background restart is observed.
type supervisorFakeFactory struct {
	restarted chan struct{}
}

func newSupervisorFakeFactory() *supervisorFakeFactory {
	return &supervisorFakeFactory{restarted: make(chan struct{}, 1)}
}

func (f *supervisorFakeFactory) CreateClient(_ context.Context, cfg domain.ModuleConfig) (domain.DownstreamClient, error) {
	select {
	case f.restarted <- struct{}{}:
	default:
	}

	return &supervisorFakeClient{tools: []domain.Tool{{Name: cfg.Name + "_query"}}}, nil
}

func TestStartSupervisorRestartsUnresponsiveModulesInBackground(t *testing.T) {
	t.Parallel()

	store, err := auth.NewFileStore(filepath.Join(t.TempDir(), "auth.json"))
	if err != nil {
		t.Fatalf("creating auth store: %v", err)
	}

	reg := registry.New()
	factory := newSupervisorFakeFactory()
	handler := meta.NewHandler(reg, store, factory)

	modCfg := domain.ModuleConfig{
		Name:        "flaky",
		Transport:   domain.TransportStdio,
		Command:     "/bin/echo",
		AutoRestart: true,
	}
	client := &supervisorFakeClient{tools: []domain.Tool{{Name: "flaky_query"}}}
	if regErr := reg.Register(domain.NewModule(modCfg), client); regErr != nil {
		t.Fatalf("mounting module: %v", regErr)
	}
	client.markUnhealthy()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	sup := startSupervisor(ctx, handler, meta.SupervisorConfig{
		Interval:       10 * time.Millisecond,
		ProbeTimeout:   time.Second,
		RestartTimeout: time.Second,
	})
	if sup == nil {
		t.Fatal("startSupervisor returned nil supervisor")
	}

	select {
	case <-factory.restarted:
	case <-time.After(3 * time.Second):
		t.Fatal("background supervisor never restarted the unresponsive module")
	}
}

func TestPopulateDefaultModules(t *testing.T) {
	t.Parallel()

	cfg := config.DefaultConfig()
	populateDefaultModules(cfg)

	if len(cfg.Modules) == 0 {
		t.Fatal("expected default modules to be populated")
	}

	// Calling again should be no-op
	count := len(cfg.Modules)
	populateDefaultModules(cfg)
	if len(cfg.Modules) != count {
		t.Errorf("expected count %d, got %d", count, len(cfg.Modules))
	}
}

func TestPopulateDefaultModules_OAuthEndpointsValid(t *testing.T) {
	t.Parallel()

	cfg := config.DefaultConfig()
	populateDefaultModules(cfg)

	atlassian, ok := cfg.Modules["atlassian"]
	if !ok {
		t.Fatal("expected atlassian module in default config")
	}
	if atlassian.URL != "https://mcp.atlassian.com/v2/mcp" {
		t.Fatalf("expected atlassian URL https://mcp.atlassian.com/v2/mcp, got %s", atlassian.URL)
	}
	if atlassian.OAuth == nil {
		t.Fatal("expected atlassian OAuth config")
	}
	if atlassian.OAuth.AuthURL != "https://auth.atlassian.com/authorize" {
		t.Fatalf("expected atlassian AuthURL https://auth.atlassian.com/authorize, got %s", atlassian.OAuth.AuthURL)
	}
	if atlassian.OAuth.TokenURL != "https://auth.atlassian.com/oauth/token" {
		t.Fatalf("expected atlassian TokenURL https://auth.atlassian.com/oauth/token, got %s", atlassian.OAuth.TokenURL)
	}
	if atlassian.OAuth.ClientID != "" || atlassian.OAuth.ClientSecret != "" {
		t.Fatal("expected no hardcoded ClientID or ClientSecret in defaults; users supply their own via config.yaml")
	}
	if atlassian.OAuth.AuthParams == nil || atlassian.OAuth.AuthParams["audience"] != "api.atlassian.com" {
		t.Fatalf("expected audience param api.atlassian.com, got %v", atlassian.OAuth.AuthParams)
	}

	slack, ok := cfg.Modules["slack"]
	if !ok {
		t.Fatal("expected slack module in default config")
	}
	if slack.OAuth == nil {
		t.Fatal("expected slack OAuth config")
	}
	if slack.OAuth.AuthURL != "https://slack.com/oauth/v2_user/authorize" {
		t.Fatalf("expected slack AuthURL https://slack.com/oauth/v2_user/authorize, got %s", slack.OAuth.AuthURL)
	}
	if slack.OAuth.RedirectURL != "http://localhost:3118/callback" {
		t.Fatalf("expected slack RedirectURL http://localhost:3118/callback, got %s", slack.OAuth.RedirectURL)
	}
}

func TestDefaultPaths(t *testing.T) {
	t.Parallel()

	cfgPath, authPath := defaultPaths()
	if filepath.Base(cfgPath) != "config.yaml" {
		t.Errorf("unexpected cfgPath: %s", cfgPath)
	}
	if filepath.Base(authPath) != "auth.json" {
		t.Errorf("unexpected authPath: %s", authPath)
	}
}

func TestSetupApp_WithTempConfig(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.yaml")

	app, err := setupApp(cfgPath)
	if err != nil {
		t.Fatalf("setupApp failed: %v", err)
	}

	if app.cfg == nil || app.reg == nil || app.metaHandler == nil {
		t.Fatal("expected app fields to be initialized")
	}
}

func TestSetupApp_RejectsInvalidAllowedCommand(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.yaml")
	cfg := config.DefaultConfig()
	cfg.Server.AllowedCommands = []string{filepath.Join(tmpDir, "missing-command")}
	if err := cfg.Save(cfgPath); err != nil {
		t.Fatalf("save config failed: %v", err)
	}

	if _, err := setupApp(cfgPath); err == nil {
		t.Fatal("expected setupApp to reject an invalid allowed command")
	}
}

func TestMountSingleModule_Disabled(t *testing.T) {
	t.Parallel()

	cfg := domain.ModuleConfig{
		Name:      "disabled-mod",
		Transport: domain.TransportStdio,
		Command:   "/bin/echo",
		Disabled:  true,
	}

	reg := registry.New()
	factory := &downstreamFactory{}

	mountSingleModule(t.Context(), cfg, factory, reg, true)

	if len(reg.ListModules()) != 0 {
		t.Fatalf("expected 0 modules mounted when disabled, got %d", len(reg.ListModules()))
	}
}

func TestMountSingleModule_Enabled_Error(t *testing.T) {
	t.Parallel()

	cfg := domain.ModuleConfig{
		Name:      "test-mod",
		Transport: domain.TransportStdio,
		Command:   "/nonexistent-bin-xyz",
	}

	reg := registry.New()
	factory := &downstreamFactory{}

	mountSingleModule(t.Context(), cfg, factory, reg, true)

	modules := reg.ListModules()
	if len(modules) != 1 {
		t.Fatalf("expected 1 module registered in error state, got %d", len(modules))
	}
	if modules[0].Status != domain.StatusError {
		t.Fatalf("expected module status error, got %s", modules[0].Status)
	}
}

func TestMountSingleModule_InvalidConfig(t *testing.T) {
	t.Parallel()

	cfg := domain.ModuleConfig{
		Name:      "",
		Transport: "invalid",
	}

	reg := registry.New()
	factory := &downstreamFactory{}

	mountSingleModule(t.Context(), cfg, factory, reg, true)
}

func TestLogModuleWarn(t *testing.T) {
	t.Parallel()

	// Should not panic with quiet=true or quiet=false
	logModuleWarn(true, os.ErrNotExist)
	logModuleWarn(false, os.ErrNotExist)
}

func TestIsDaemonReachable(t *testing.T) {
	t.Parallel()

	// Unreachable endpoint
	if isDaemonReachable("http://127.0.0.1:59999/sse") {
		t.Fatal("expected unreachable for nonexistent server")
	}

	// Reachable endpoint
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	if !isDaemonReachable(srv.URL) {
		t.Fatal("expected reachable for active mock server")
	}
}

func TestIsDaemonReachableUsesGatewayToken(t *testing.T) {
	t.Setenv(auth.GatewayTokenEnv, "test-gateway-token")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-gateway-token" {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	if !isDaemonReachable(srv.URL) {
		t.Fatal("expected protected daemon to be reachable with the configured gateway token")
	}
}

func TestWaitForDaemon(t *testing.T) {
	t.Parallel()

	// Unreachable should timeout
	err := waitForDaemon("http://127.0.0.1:59999/sse", 100*time.Millisecond)
	if err == nil {
		t.Fatal("expected timeout waiting for nonexistent daemon")
	}

	// Active server should resolve immediately
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	if err := waitForDaemon(srv.URL, 500*time.Millisecond); err != nil {
		t.Fatalf("expected active server to be detected: %v", err)
	}
}

func TestDetachedProcAttr(t *testing.T) {
	t.Parallel()

	attr := detachedProcAttr()
	if attr == nil || !attr.Setsid {
		t.Fatal("expected non-nil SysProcAttr with Setsid=true")
	}
}

func TestResolveEndpoint(t *testing.T) {
	t.Parallel()

	if resolveEndpoint("") != "http://localhost:9090/sse" {
		t.Fatalf("expected default endpoint, got: %s", resolveEndpoint(""))
	}
	custom := "http://127.0.0.1:8080/sse"
	if resolveEndpoint(custom) != custom {
		t.Fatalf("expected custom endpoint, got: %s", resolveEndpoint(custom))
	}
}

func TestResolveBinaryPath(t *testing.T) {
	t.Parallel()

	path := resolveBinaryPath()
	if path == "" {
		t.Fatal("expected non-empty binary path")
	}
}

func TestRegisterTracesTool(t *testing.T) {
	t.Parallel()

	reg := registry.New()
	store, _ := auth.NewFileStore(t.TempDir() + "/auth.json")
	h := meta.NewHandler(reg, store, nil)
	upstream := transport.NewUpstreamServer(reg)

	registerTracesTool(upstream, h)

	reg.RecordTrace(domain.ToolTrace{
		ID:         "test-trace",
		ModuleName: "mod",
		ToolName:   "echo",
		Duration:   time.Millisecond,
	})

	traces, err := h.RecentTraces(t.Context(), 10)
	if err != nil {
		t.Fatalf("RecentTraces failed: %v", err)
	}
	if len(traces) != 1 || traces[0].ID != "test-trace" {
		t.Fatalf("expected trace to be returned, got %+v", traces)
	}

	if parseTracesLimit(nil) != 20 {
		t.Errorf("expected default limit 20, got %d", parseTracesLimit(nil))
	}
	if parseTracesLimit(map[string]any{"limit": 5}) != 5 {
		t.Errorf("expected limit 5, got %d", parseTracesLimit(map[string]any{"limit": 5}))
	}
}

func TestBuildDaemonCommand(t *testing.T) {
	t.Parallel()

	cmd := buildDaemonCommand("veronica")
	if cmd == nil || len(cmd.Args) != 2 || cmd.Args[1] != "serve" {
		t.Fatalf("unexpected daemon command args: %+v", cmd)
	}
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setsid {
		t.Fatal("expected Setsid=true in daemon command")
	}
}

func TestCheckAndStartDaemon_Reachable(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	if err := checkAndStartDaemon(srv.URL); err != nil {
		t.Fatalf("expected no error when daemon is already reachable: %v", err)
	}
}

// stubLookPath returns a lookPath implementation that resolves exactly the
// commands present in resolvable and reports an error for everything else.
func stubLookPath(resolvable ...string) func(string) (string, error) {
	return func(command string) (string, error) {
		for _, candidate := range resolvable {
			if candidate == command {
				return "/fake/bin/" + command, nil
			}
		}
		return "", errors.New("executable file not found in $PATH")
	}
}

func TestMissingPrerequisitesReportsUnresolvableCommands(t *testing.T) {
	t.Parallel()

	mods := map[string]domain.ModuleConfig{
		"present": {Name: "present", Transport: domain.TransportStdio, Command: "uvx"},
		"absent":  {Name: "absent", Transport: domain.TransportStdio, Command: "definitely-not-installed"},
	}

	missing := missingPrerequisites(mods, stubLookPath("uvx"))

	if len(missing) != 1 {
		t.Fatalf("got %d missing prerequisites, want 1: %+v", len(missing), missing)
	}
	if missing[0].Module != "absent" || missing[0].Command != "definitely-not-installed" {
		t.Fatalf("unexpected prerequisite: %+v", missing[0])
	}
}

func TestMissingPrerequisitesSkipsModulesNeedingNoLocalCommand(t *testing.T) {
	t.Parallel()

	mods := map[string]domain.ModuleConfig{
		"paused":  {Name: "paused", Transport: domain.TransportStdio, Command: "missing-paused", Disabled: true},
		"remote":  {Name: "remote", Transport: domain.TransportHTTP, URL: "https://example.com/mcp"},
		"invalid": {Name: "invalid", Transport: domain.TransportStdio},
	}

	if missing := missingPrerequisites(mods, stubLookPath()); len(missing) != 0 {
		t.Fatalf("got %d missing prerequisites, want 0: %+v", len(missing), missing)
	}
}

func TestMissingPrerequisitesSortsByModuleName(t *testing.T) {
	t.Parallel()

	mods := map[string]domain.ModuleConfig{
		"zeta":  {Name: "zeta", Transport: domain.TransportStdio, Command: "missing-zeta"},
		"alpha": {Name: "alpha", Transport: domain.TransportStdio, Command: "missing-alpha"},
	}

	missing := missingPrerequisites(mods, stubLookPath())

	if len(missing) != 2 {
		t.Fatalf("got %d missing prerequisites, want 2: %+v", len(missing), missing)
	}
	if missing[0].Module != "alpha" || missing[1].Module != "zeta" {
		t.Fatalf("prerequisites are not name-sorted: %+v", missing)
	}
}

func TestPrintPrerequisites(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	printPrerequisites(&out, []prerequisite{{Module: "markitdown", Command: "uvx"}})

	printed := out.String()
	for _, want := range []string{"markitdown", "uvx", installHint("uvx")} {
		if !strings.Contains(printed, want) {
			t.Fatalf("printed output %q does not mention %q", printed, want)
		}
	}

	out.Reset()
	printPrerequisites(&out, nil)
	if out.Len() != 0 {
		t.Fatalf("expected no output when nothing is missing, got: %q", out.String())
	}
}

func TestInstallHint(t *testing.T) {
	t.Parallel()

	for _, command := range []string{"uvx", "npx", "mark42-server"} {
		if installHint(command) == "" {
			t.Fatalf("expected an install hint for %q", command)
		}
	}
	if installHint("some-random-binary") != "" {
		t.Fatalf("expected no install hint for an unknown command, got: %q", installHint("some-random-binary"))
	}
}

type cmdStubClient struct {
	tools []domain.Tool
}

func (s *cmdStubClient) Start(context.Context) error { return nil }
func (s *cmdStubClient) Stop(context.Context) error  { return nil }
func (s *cmdStubClient) ListTools(context.Context) ([]domain.Tool, error) {
	return s.tools, nil
}
func (s *cmdStubClient) CallTool(context.Context, domain.ToolCall) (domain.ToolResult, error) {
	return domain.ToolResult{Content: []domain.ToolContent{{Type: "text", Text: "stub result"}}}, nil
}
func (s *cmdStubClient) Status() domain.ModuleStatus { return domain.StatusActive }

func TestHandleSearchTools(t *testing.T) {
	t.Parallel()
	reg := registry.New()
	mod := domain.NewModule(domain.ModuleConfig{Name: "slack", Transport: domain.TransportStdio, Command: "/bin/slack"})
	if err := reg.Register(mod, &cmdStubClient{tools: []domain.Tool{
		{Name: "search_public", Description: "Searches Slack messages"},
	}}); err != nil {
		t.Fatalf("Register failed: %v", err)
	}
	h := meta.NewHandler(reg, nil, nil)

	res, err := handleSearchTools(t.Context(), h, map[string]any{"query": "slack messages", "limit": 3})
	if err != nil {
		t.Fatalf("handleSearchTools failed: %v", err)
	}
	if res.IsError {
		t.Fatalf("unexpected error result: %+v", res)
	}
	var out meta.ToolSearchResult
	if err := json.Unmarshal([]byte(res.Content[0].Text), &out); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}
	if out.Total != 1 || len(out.Tools) != 1 || out.Tools[0].Name != "slack_search_public" {
		t.Fatalf("unexpected search payload: %+v", out)
	}

	errRes, err := handleSearchTools(t.Context(), h, map[string]any{"query": "  "})
	if err != nil {
		t.Fatalf("handleSearchTools failed: %v", err)
	}
	if !errRes.IsError {
		t.Fatal("expected error result for empty query")
	}
}

func TestHandleCallTool(t *testing.T) {
	t.Parallel()
	reg := registry.New()
	mod := domain.NewModule(domain.ModuleConfig{Name: "slack", Transport: domain.TransportStdio, Command: "/bin/slack"})
	if err := reg.Register(mod, &cmdStubClient{tools: []domain.Tool{
		{Name: "search_public", Description: "Searches Slack messages"},
	}}); err != nil {
		t.Fatalf("Register failed: %v", err)
	}
	h := meta.NewHandler(reg, nil, nil)

	res, err := handleCallTool(t.Context(), h, map[string]any{
		"name":      "slack_search_public",
		"arguments": map[string]any{"query": "x"},
	})
	if err != nil {
		t.Fatalf("handleCallTool failed: %v", err)
	}
	if res.IsError || len(res.Content) == 0 || res.Content[0].Text != "stub result" {
		t.Fatalf("unexpected call result: %+v", res)
	}

	missing, err := handleCallTool(t.Context(), h, map[string]any{"name": "nope_tool"})
	if err != nil {
		t.Fatalf("handleCallTool failed: %v", err)
	}
	if !missing.IsError || len(missing.Content) == 0 || !strings.Contains(missing.Content[0].Text, "veronica_search_tools") {
		t.Fatalf("expected error result pointing at veronica_search_tools, got %+v", missing)
	}

	empty, err := handleCallTool(t.Context(), h, map[string]any{"name": " "})
	if err != nil {
		t.Fatalf("handleCallTool failed: %v", err)
	}
	if !empty.IsError {
		t.Fatalf("expected error result for empty name, got %+v", empty)
	}
}

func TestParseSearchToolsArgs(t *testing.T) {
	t.Parallel()

	type fallback struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}

	cases := []struct {
		name      string
		args      any
		wantQuery string
		wantLimit int
	}{
		{name: "nil", args: nil},
		{name: "map string and float limit", args: map[string]any{"query": "echo", "limit": float64(7)}, wantQuery: "echo", wantLimit: 7},
		{name: "map string and int limit", args: map[string]any{"query": "echo", "limit": 3}, wantQuery: "echo", wantLimit: 3},
		{name: "wrong types", args: map[string]any{"query": 42, "limit": "x"}},
		{name: "missing limit", args: map[string]any{"query": "echo"}, wantQuery: "echo"},
		{name: "fallback struct", args: fallback{Query: "echo", Limit: 4}, wantQuery: "echo", wantLimit: 4},
	}
	for _, tc := range cases {
		query, limit := parseSearchToolsArgs(tc.args)
		if query != tc.wantQuery || limit != tc.wantLimit {
			t.Errorf("%s: got (%q, %d), want (%q, %d)", tc.name, query, limit, tc.wantQuery, tc.wantLimit)
		}
	}
}

func TestParseCallToolArgs(t *testing.T) {
	t.Parallel()

	type fallback struct {
		Name      string `json:"name"`
		Arguments any    `json:"arguments"`
	}

	inner := map[string]any{"query": "x"}
	if name, args := parseCallToolArgs(map[string]any{"name": "slack_search_public", "arguments": inner}); name != "slack_search_public" || !reflect.DeepEqual(args, inner) {
		t.Fatalf("map args parsed as (%q, %v)", name, args)
	}
	if name, args := parseCallToolArgs(fallback{Name: "echo", Arguments: inner}); name != "echo" || !reflect.DeepEqual(args, any(inner)) {
		t.Fatalf("fallback args parsed as (%q, %v)", name, args)
	}
	if name, args := parseCallToolArgs(nil); name != "" || args != nil {
		t.Fatalf("nil args parsed as (%q, %v)", name, args)
	}
	if name, _ := parseCallToolArgs(map[string]any{"name": 123}); name != "" {
		t.Fatalf("wrong-typed name parsed as %q", name)
	}
}

func TestIntArg(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   any
		want int
	}{
		{float64(5), 5},
		{int(6), 6},
		{int64(7), 7},
		{json.Number("8"), 8},
		{"bad", 0},
		{nil, 0},
	}
	for _, tc := range cases {
		if got := intArg(tc.in); got != tc.want {
			t.Errorf("intArg(%v) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestRegisterMetaTools_ToolDiscoveryFlag(t *testing.T) {
	t.Parallel()

	run := func(t *testing.T, discovery bool) ([]string, *mcpclient.Client, context.Context) {
		t.Helper()
		cfg := config.DefaultConfig()
		cfg.Server.ToolDiscovery = discovery
		reg := registry.New()
		store, err := auth.NewFileStore(filepath.Join(t.TempDir(), "auth.json"))
		if err != nil {
			t.Fatalf("NewFileStore failed: %v", err)
		}
		h := meta.NewHandler(reg, store, nil)
		upstream := transport.NewUpstreamServer(reg)
		upstream.SetToolDiscovery(cfg.Server.ToolDiscovery)
		registerMetaTools(upstream, h, cfg, filepath.Join(t.TempDir(), "config.yaml"))

		httpSrv := httptest.NewServer(upstream.Handler())
		t.Cleanup(httpSrv.Close)
		cli, err := mcpclient.NewSSEMCPClient(httpSrv.URL + "/sse")
		if err != nil {
			t.Fatalf("NewSSEMCPClient failed: %v", err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		t.Cleanup(cancel)
		if err := cli.Start(ctx); err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		t.Cleanup(func() { _ = cli.Close() })
		if _, err := cli.Initialize(ctx, mcp.InitializeRequest{
			Params: mcp.InitializeParams{ClientInfo: mcp.Implementation{Name: "meta-tools-test", Version: "1.0"}},
		}); err != nil {
			t.Fatalf("Initialize failed: %v", err)
		}
		res, err := cli.ListTools(ctx, mcp.ListToolsRequest{})
		if err != nil {
			t.Fatalf("ListTools failed: %v", err)
		}
		names := make([]string, 0, len(res.Tools))
		for _, tool := range res.Tools {
			names = append(names, tool.Name)
		}
		return names, cli, ctx
	}

	names, cli, ctx := run(t, true)
	foundSearch, foundCall := false, false
	for _, name := range names {
		if name == "veronica_search_tools" {
			foundSearch = true
		}
		if name == "veronica_call_tool" {
			foundCall = true
		}
	}
	if !foundSearch || !foundCall {
		t.Fatalf("expected discovery meta-tools listed, got %v", names)
	}

	searchRes, err := cli.CallTool(ctx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "veronica_search_tools", Arguments: map[string]any{"query": "anything"}},
	})
	if err != nil || searchRes.IsError {
		t.Fatalf("veronica_search_tools call failed: err=%v res=%+v", err, searchRes)
	}

	callRes, err := cli.CallTool(ctx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "veronica_call_tool", Arguments: map[string]any{"name": "missing_tool"}},
	})
	if err != nil {
		t.Fatalf("veronica_call_tool call errored at transport level: %v", err)
	}
	if !callRes.IsError {
		t.Fatalf("expected IsError for unknown tool, got %+v", callRes)
	}

	names, _, _ = run(t, false)
	for _, name := range names {
		if name == "veronica_search_tools" || name == "veronica_call_tool" {
			t.Fatalf("expected discovery meta-tools absent when disabled, got %v", names)
		}
	}
}

type gatedMountClient struct {
	name    string
	started chan<- string
	release <-chan struct{}
}

func (c *gatedMountClient) Start(ctx context.Context) error {
	c.started <- c.name
	select {
	case <-c.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (c *gatedMountClient) Stop(context.Context) error { return nil }
func (c *gatedMountClient) ListTools(context.Context) ([]domain.Tool, error) {
	return []domain.Tool{{Name: "echo"}}, nil
}
func (c *gatedMountClient) CallTool(context.Context, domain.ToolCall) (domain.ToolResult, error) {
	return transport.ResultText("ok"), nil
}
func (c *gatedMountClient) Status() domain.ModuleStatus { return domain.StatusActive }

type failingMountClient struct{ err error }

func (c *failingMountClient) Start(context.Context) error { return c.err }
func (c *failingMountClient) Stop(context.Context) error  { return nil }
func (c *failingMountClient) ListTools(context.Context) ([]domain.Tool, error) {
	return nil, c.err
}
func (c *failingMountClient) CallTool(context.Context, domain.ToolCall) (domain.ToolResult, error) {
	return domain.ToolResult{}, c.err
}
func (c *failingMountClient) Status() domain.ModuleStatus { return domain.StatusError }

type mountTestFactory struct {
	started chan<- string
	release <-chan struct{}
	fail    map[string]error
}

func (f *mountTestFactory) CreateClient(_ context.Context, cfg domain.ModuleConfig) (domain.DownstreamClient, error) {
	if err := f.fail[cfg.Name]; err != nil {
		return &failingMountClient{err: err}, nil
	}
	return &gatedMountClient{name: cfg.Name, started: f.started, release: f.release}, nil
}

func TestMountAllModulesConcurrent(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	cfg := config.DefaultConfig()
	for _, name := range []string{"alpha", "beta", "gamma"} {
		cfg.AddModule(domain.ModuleConfig{Name: name, Transport: domain.TransportStdio, Command: "/bin/" + name})
	}
	cfg.AddModule(domain.ModuleConfig{Name: "off", Transport: domain.TransportStdio, Command: "/bin/off", Disabled: true})

	started := make(chan string, 3)
	release := make(chan struct{})
	factory := &mountTestFactory{started: started, release: release}
	reg := registry.New()

	done := make(chan struct{})
	go func() {
		mountAllModules(ctx, cfg, factory, reg, true)
		close(done)
	}()

	seen := make(map[string]bool)
	for len(seen) < 3 {
		select {
		case name := <-started:
			seen[name] = true
		case <-ctx.Done():
			close(release)
			t.Fatalf("expected 3 modules to start concurrently, saw %v", seen)
		}
	}
	close(release)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("mountAllModules did not finish after release")
	}

	if len(reg.ListModules()) != 3 {
		t.Fatalf("expected 3 registered modules, got %d", len(reg.ListModules()))
	}
	for _, mod := range reg.ListModules() {
		if mod.Status != domain.StatusActive {
			t.Fatalf("expected %s active, got %s", mod.Name, mod.Status)
		}
	}
}

func TestMountAllModulesPartialFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	cfg := config.DefaultConfig()
	cfg.AddModule(domain.ModuleConfig{Name: "good", Transport: domain.TransportStdio, Command: "/bin/good"})
	cfg.AddModule(domain.ModuleConfig{Name: "bad", Transport: domain.TransportStdio, Command: "/bin/bad"})

	started := make(chan string, 1)
	release := make(chan struct{})
	factory := &mountTestFactory{
		started: started,
		release: release,
		fail:    map[string]error{"bad": errors.New("boom")},
	}
	reg := registry.New()

	done := make(chan struct{})
	go func() {
		mountAllModules(ctx, cfg, factory, reg, true)
		close(done)
	}()

	select {
	case name := <-started:
		if name != "good" {
			t.Fatalf("unexpected started module %q", name)
		}
	case <-ctx.Done():
		t.Fatal("good module did not start")
	}
	close(release)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("mountAllModules did not finish after release")
	}

	modules := reg.ListModules()
	if len(modules) != 2 {
		t.Fatalf("expected 2 registered modules, got %d", len(modules))
	}
	byName := map[string]domain.ModuleStatus{}
	for _, mod := range modules {
		byName[mod.Name] = mod.Status
	}
	if byName["good"] != domain.StatusActive || byName["bad"] != domain.StatusError {
		t.Fatalf("expected good active and bad error, got %v", byName)
	}
}

func TestMarkInheritedFDsCloseOnExecMarksReadyAndListenerFDs(t *testing.T) {
	readyR, readyW, err := os.Pipe()
	if err != nil {
		t.Fatalf("Pipe failed: %v", err)
	}
	defer func() { _ = readyR.Close() }()
	defer func() { _ = readyW.Close() }()
	listenerR, listenerW, err := os.Pipe()
	if err != nil {
		t.Fatalf("Pipe failed: %v", err)
	}
	defer func() { _ = listenerR.Close() }()
	defer func() { _ = listenerW.Close() }()
	readyFD := int(readyW.Fd())
	listenerFD := int(listenerW.Fd())
	t.Setenv(readyFDEnv, strconv.Itoa(readyFD))
	t.Setenv(listenerFDEnv, strconv.Itoa(listenerFD))
	clearFDCloseOnExec(t, readyFD)
	clearFDCloseOnExec(t, listenerFD)

	markInheritedFDsCloseOnExec()

	if !hasFDCloseOnExec(t, readyFD) {
		t.Fatalf("ready fd %d does not have FD_CLOEXEC set", readyFD)
	}
	if !hasFDCloseOnExec(t, listenerFD) {
		t.Fatalf("listener fd %d does not have FD_CLOEXEC set", listenerFD)
	}
	if _, err := readyW.WriteString("ready\n"); err != nil {
		t.Fatalf("write ready after close-on-exec: %v", err)
	}
	if _, err := listenerW.WriteString("listener\n"); err != nil {
		t.Fatalf("write listener after close-on-exec: %v", err)
	}
	readyBuf := make([]byte, 16)
	n, err := readyR.Read(readyBuf)
	if err != nil {
		t.Fatalf("Read failed: %v", err)
	}
	if string(readyBuf[:n]) != "ready\n" {
		t.Fatalf("ready payload = %q, want %q", readyBuf[:n], "ready\n")
	}
	listenerBuf := make([]byte, 16)
	n, err = listenerR.Read(listenerBuf)
	if err != nil {
		t.Fatalf("Read listener marker failed: %v", err)
	}
	if string(listenerBuf[:n]) != "listener\n" {
		t.Fatalf("listener payload = %q, want %q", listenerBuf[:n], "listener\n")
	}
}

func TestMarkInheritedFDsCloseOnExecIgnoresInvalidEnv(t *testing.T) {
	for _, env := range []string{readyFDEnv, listenerFDEnv} {
		for _, raw := range []string{"", "not-a-number", "2"} {
			t.Setenv(readyFDEnv, "")
			t.Setenv(listenerFDEnv, "")
			t.Setenv(env, raw)
			markInheritedFDsCloseOnExec()
		}
	}
}

func TestWorkerListenerFallsBackToReusePort(t *testing.T) {
	t.Setenv(listenerFDEnv, "")
	ln, err := workerListener("127.0.0.1:0")
	if err != nil {
		t.Fatalf("workerListener fallback failed: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	if ln.Addr() == nil {
		t.Fatal("fallback listener has nil address")
	}
}

func TestWorkerListenerRejectsInvalidFDEnv(t *testing.T) {
	for _, raw := range []string{"not-a-number", "0", "2"} {
		t.Setenv(listenerFDEnv, raw)
		_, err := workerListener("127.0.0.1:0")
		if err == nil || !strings.Contains(err.Error(), listenerFDEnv) {
			t.Fatalf("workerListener with %s=%q error = %v, want error mentioning %s", listenerFDEnv, raw, err, listenerFDEnv)
		}
	}
}

func TestWorkerListenerUsesInheritedFD(t *testing.T) {
	original, err := transport.ListenReusePort("127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenReusePort failed: %v", err)
	}
	t.Cleanup(func() { _ = original.Close() })
	tcpLn, ok := original.(*net.TCPListener)
	if !ok {
		t.Fatalf("listener type = %T, want *net.TCPListener", original)
	}
	file, err := tcpLn.File()
	if err != nil {
		t.Fatalf("listener File failed: %v", err)
	}
	fd, err := syscall.Dup(int(file.Fd()))
	_ = file.Close()
	if err != nil {
		t.Fatalf("dup listener fd: %v", err)
	}
	t.Setenv(listenerFDEnv, strconv.Itoa(fd))

	ln, err := workerListener("127.0.0.1:1")
	if err != nil {
		t.Fatalf("workerListener with inherited fd failed: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	if ln.Addr().String() != original.Addr().String() {
		t.Fatalf("inherited listener addr = %s, want %s", ln.Addr(), original.Addr())
	}
}

func clearFDCloseOnExec(t *testing.T, fd int) {
	t.Helper()
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0)
	if errno != 0 {
		t.Fatalf("fcntl F_GETFD fd %d: %v", fd, errno)
	}
	if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_SETFD, flags&^syscall.FD_CLOEXEC); errno != 0 {
		t.Fatalf("fcntl F_SETFD fd %d: %v", fd, errno)
	}
}

func hasFDCloseOnExec(t *testing.T, fd int) bool {
	t.Helper()
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0)
	if errno != 0 {
		t.Fatalf("fcntl F_GETFD fd %d: %v", fd, errno)
	}
	return flags&syscall.FD_CLOEXEC != 0
}

func TestNotifyReadyWritesToPipe(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("Pipe failed: %v", err)
	}
	defer func() { _ = r.Close() }()
	defer func() { _ = w.Close() }()
	t.Setenv("VERONICA_READY_FD", strconv.Itoa(int(w.Fd())))

	if err := notifyReady(); err != nil {
		t.Fatalf("notifyReady failed: %v", err)
	}
	buf := make([]byte, 16)
	n, err := r.Read(buf)
	if err != nil {
		t.Fatalf("Read failed: %v", err)
	}
	if string(buf[:n]) != "ready\n" {
		t.Fatalf("ready payload = %q, want %q", buf[:n], "ready\n")
	}
}

func TestNotifyReadyNoOpsWithoutEnv(t *testing.T) {
	t.Setenv("VERONICA_READY_FD", "")
	if err := notifyReady(); err != nil {
		t.Fatalf("notifyReady without env failed: %v", err)
	}
}

func TestNotifyReadyRejectsInvalidFD(t *testing.T) {
	for _, raw := range []string{"not-a-number", "0", "2"} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv("VERONICA_READY_FD", raw)
			if err := notifyReady(); err == nil {
				t.Fatalf("expected error for ready fd %q", raw)
			}
		})
	}
}

func TestServeCmd_WorkerFlagHidden(t *testing.T) {
	t.Parallel()
	cmd := newServeCmd()
	flag := cmd.Flag("worker")
	if flag == nil {
		t.Fatal("expected --worker flag on serve")
	}
	if !flag.Hidden {
		t.Fatal("expected --worker flag to be hidden")
	}
}

type drainRecordingClient struct {
	tools   []domain.Tool
	stopped chan context.Context
}

func (c *drainRecordingClient) Start(context.Context) error { return nil }
func (c *drainRecordingClient) Stop(ctx context.Context) error {
	c.stopped <- ctx
	return errors.New("stop failed")
}
func (c *drainRecordingClient) ListTools(context.Context) ([]domain.Tool, error) {
	return c.tools, nil
}
func (c *drainRecordingClient) CallTool(context.Context, domain.ToolCall) (domain.ToolResult, error) {
	return domain.ToolResult{}, nil
}
func (c *drainRecordingClient) Status() domain.ModuleStatus { return domain.StatusActive }

// replaceStdinWithPipe replaces os.Stdin with a pipe read end and returns the
// write end. Closing the write end simulates the supervisor losing its lifetime
// pipe. Not parallel-safe: os.Stdin is process-global.
func replaceStdinWithPipe(t *testing.T) *os.File {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("Pipe failed: %v", err)
	}
	oldStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() {
		os.Stdin = oldStdin
		_ = r.Close()
		_ = w.Close()
	})
	return w
}

func TestServeHTTPNotifiesReadyAndDrainsOnSignal(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("Pipe failed: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })
	t.Cleanup(func() { _ = w.Close() })
	t.Setenv(readyFDEnv, strconv.Itoa(int(w.Fd())))
	_ = replaceStdinWithPipe(t)

	reg := registry.New()
	client := &drainRecordingClient{stopped: make(chan context.Context, 1)}
	if err := reg.Register(domain.NewModule(domain.ModuleConfig{
		Name: "drainable", Transport: domain.TransportStdio, Command: "/bin/echo",
	}), client); err != nil {
		t.Fatalf("Register failed: %v", err)
	}
	reg.RegisterError(domain.NewModule(domain.ModuleConfig{Name: "broken"}), errors.New("boom"))

	app := &appContext{
		cfg: &config.Config{Server: config.ServerConfig{Addr: "127.0.0.1:0"}},
		reg: reg,
	}
	upstream := transport.NewUpstreamServer(reg)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	signals := make(chan os.Signal, 1)
	done := make(chan error, 1)
	go func() { done <- serveHTTP(app, upstream, cancel, signals) }()

	ready := make(chan string, 1)
	go func() {
		buf := make([]byte, 16)
		n, _ := r.Read(buf)
		ready <- string(buf[:n])
	}()

	timeout, stopTimeout := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopTimeout()
	select {
	case got := <-ready:
		if got != "ready\n" {
			t.Fatalf("ready payload = %q, want %q", got, "ready\n")
		}
	case <-timeout.Done():
		t.Fatalf("gateway never signalled ready: %v", timeout.Err())
	}

	signals <- syscall.SIGTERM

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serveHTTP returned %v after signal", err)
		}
	case <-timeout.Done():
		t.Fatalf("serveHTTP did not drain after signal: %v", timeout.Err())
	}

	select {
	case stopCtx := <-client.stopped:
		if _, ok := stopCtx.Deadline(); !ok {
			t.Fatal("module client Stop did not receive the drain context")
		}
	default:
		t.Fatal("module client was not stopped during drain")
	}
	if ctx.Err() != context.Canceled {
		t.Fatalf("app context err = %v, want context.Canceled", ctx.Err())
	}
}

func TestWatchParentLossNoopsWithoutReadyEnv(t *testing.T) {
	t.Setenv(readyFDEnv, "")
	if ch := watchParentLoss(); ch != nil {
		t.Fatal("expected nil parent-loss channel without ready fd env")
	}
}

func TestServeHTTPDrainsWhenSupervisorStdinCloses(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("Pipe failed: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })
	t.Cleanup(func() { _ = w.Close() })
	t.Setenv(readyFDEnv, strconv.Itoa(int(w.Fd())))
	supervisorW := replaceStdinWithPipe(t)

	reg := registry.New()
	client := &drainRecordingClient{stopped: make(chan context.Context, 1)}
	if err := reg.Register(domain.NewModule(domain.ModuleConfig{
		Name: "drainable", Transport: domain.TransportStdio, Command: "/bin/echo",
	}), client); err != nil {
		t.Fatalf("Register failed: %v", err)
	}

	app := &appContext{
		cfg: &config.Config{Server: config.ServerConfig{Addr: "127.0.0.1:0"}},
		reg: reg,
	}
	upstream := transport.NewUpstreamServer(reg)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	signals := make(chan os.Signal, 1)
	done := make(chan error, 1)
	go func() { done <- serveHTTP(app, upstream, cancel, signals) }()

	ready := make(chan string, 1)
	go func() {
		buf := make([]byte, 16)
		n, _ := r.Read(buf)
		ready <- string(buf[:n])
	}()
	timeout, stopTimeout := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopTimeout()
	select {
	case got := <-ready:
		if got != "ready\n" {
			t.Fatalf("ready payload = %q, want %q", got, "ready\n")
		}
	case <-timeout.Done():
		t.Fatalf("gateway never signalled ready: %v", timeout.Err())
	}

	if err := supervisorW.Close(); err != nil {
		t.Fatalf("close supervisor pipe: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serveHTTP returned %v after parent loss", err)
		}
	case <-timeout.Done():
		t.Fatalf("serveHTTP did not drain after parent stdin EOF: %v", timeout.Err())
	}
	select {
	case stopCtx := <-client.stopped:
		if _, ok := stopCtx.Deadline(); !ok {
			t.Fatal("module client Stop did not receive the drain context")
		}
	default:
		t.Fatal("module client was not stopped during parent-loss drain")
	}
	if ctx.Err() != context.Canceled {
		t.Fatalf("app context err = %v, want context.Canceled", ctx.Err())
	}
}

func TestServeHTTPServesInheritedListenerAndKeepsSharedSocketOpen(t *testing.T) {
	original, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	t.Cleanup(func() { _ = original.Close() })
	file, err := original.(*net.TCPListener).File()
	if err != nil {
		t.Fatalf("listener File failed: %v", err)
	}
	fd, err := syscall.Dup(int(file.Fd()))
	_ = file.Close()
	if err != nil {
		t.Fatalf("dup listener fd: %v", err)
	}
	t.Setenv(listenerFDEnv, strconv.Itoa(fd))

	readyR, readyW, err := os.Pipe()
	if err != nil {
		t.Fatalf("Pipe failed: %v", err)
	}
	t.Cleanup(func() { _ = readyR.Close() })
	t.Cleanup(func() { _ = readyW.Close() })
	t.Setenv(readyFDEnv, strconv.Itoa(int(readyW.Fd())))
	_ = replaceStdinWithPipe(t)

	reg := registry.New()
	app := &appContext{
		cfg: &config.Config{Server: config.ServerConfig{Addr: "127.0.0.1:1"}},
		reg: reg,
	}
	upstream := transport.NewUpstreamServer(reg)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	signals := make(chan os.Signal, 1)
	done := make(chan error, 1)
	go func() { done <- serveHTTP(app, upstream, cancel, signals) }()

	ready := make(chan string, 1)
	go func() {
		buf := make([]byte, 16)
		n, _ := readyR.Read(buf)
		ready <- string(buf[:n])
	}()
	timeout, stopTimeout := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopTimeout()
	select {
	case got := <-ready:
		if got != "ready\n" {
			t.Fatalf("ready payload = %q, want %q", got, "ready\n")
		}
	case <-timeout.Done():
		t.Fatalf("gateway never signalled ready: %v", timeout.Err())
	}

	client := &http.Client{
		Timeout:   2 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	t.Cleanup(client.CloseIdleConnections)
	resp, err := client.Post("http://"+original.Addr().String()+"/mcp", "application/json", strings.NewReader(initializeRequestPayload))
	if err != nil {
		t.Fatalf("POST to inherited listener failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	signals <- syscall.SIGTERM
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serveHTTP returned %v after signal", err)
		}
	case <-timeout.Done():
		t.Fatalf("serveHTTP did not drain after signal: %v", timeout.Err())
	}
	if ctx.Err() != context.Canceled {
		t.Fatalf("app context err = %v, want context.Canceled", ctx.Err())
	}

	replacement := transport.NewUpstreamServer(registry.New())
	serveErr := make(chan error, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	go func() { serveErr <- replacement.ServeListener(original, handler) }()
	resp, err = client.Get("http://" + original.Addr().String() + "/")
	if err != nil {
		t.Fatalf("shared socket stopped serving after worker drain: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("replacement status = %d, want 204", resp.StatusCode)
	}
	if err := replacement.Close(); err != nil {
		t.Fatalf("close replacement: %v", err)
	}
	select {
	case err := <-serveErr:
		if err != nil {
			t.Fatalf("replacement ServeListener returned %v", err)
		}
	case <-timeout.Done():
		t.Fatalf("replacement ServeListener did not stop: %v", timeout.Err())
	}
}

const initializeRequestPayload = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"serve-http-test","version":"1.0.0"}}}`

func TestServeHTTPFailsWhenReadyFDIsInvalid(t *testing.T) {
	t.Setenv(readyFDEnv, "not-a-number")

	reg := registry.New()
	app := &appContext{
		cfg: &config.Config{Server: config.ServerConfig{Addr: "127.0.0.1:0"}},
		reg: reg,
	}
	_, cancel := context.WithCancel(t.Context())
	defer cancel()

	err := serveHTTP(app, transport.NewUpstreamServer(reg), cancel, make(chan os.Signal, 1))
	if err == nil || !strings.Contains(err.Error(), readyFDEnv) {
		t.Fatalf("serveHTTP error = %v, want error mentioning %s", err, readyFDEnv)
	}
}

func TestServeHTTPFailsWhenListenFailsWithoutReadySignal(t *testing.T) {
	t.Setenv(auth.GatewayTokenEnv, "test-token")

	readyR, readyW, err := os.Pipe()
	if err != nil {
		t.Fatalf("Pipe failed: %v", err)
	}
	t.Cleanup(func() { _ = readyR.Close() })
	t.Cleanup(func() { _ = readyW.Close() })
	t.Setenv(readyFDEnv, strconv.Itoa(int(readyW.Fd())))

	reg := registry.New()
	app := &appContext{
		cfg: &config.Config{Server: config.ServerConfig{Addr: "203.0.113.1:0"}},
		reg: reg,
	}
	_, cancel := context.WithCancel(t.Context())
	defer cancel()

	if err := serveHTTP(app, transport.NewUpstreamServer(reg), cancel, make(chan os.Signal, 1)); err == nil {
		t.Fatal("expected listen error for unassignable address")
	}
	assertNoReadyBytes(t, readyR, readyW)
}

func assertNoReadyBytes(t *testing.T, r, w *os.File) {
	t.Helper()
	if err := w.Close(); err != nil {
		t.Fatalf("close ready write end: %v", err)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read ready pipe: %v", err)
	}
	if len(data) != 0 {
		t.Fatalf("unexpected ready bytes %q on listen failure", data)
	}
}

func TestDrainGatewayWaitsForInFlightRequest(t *testing.T) {
	upstream := transport.NewUpstreamServer(registry.New())
	ln, err := transport.ListenReusePort("127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenReusePort failed: %v", err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusNoContent)
	})
	serveErr := make(chan error, 1)
	go func() { serveErr <- upstream.ServeListener(ln, handler) }()

	client := &http.Client{
		Timeout:   2 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	t.Cleanup(client.CloseIdleConnections)
	statusCh := make(chan int, 1)
	reqErrCh := make(chan error, 1)
	go func() {
		resp, err := client.Get("http://" + ln.Addr().String() + "/")
		if err != nil {
			reqErrCh <- err
			return
		}
		_ = resp.Body.Close()
		statusCh <- resp.StatusCode
	}()
	waitClosedCh(t, started, 2*time.Second, "in-flight request never reached handler")

	app := &appContext{reg: registry.New()}
	ctx, cancel := context.WithCancel(t.Context())
	drainDone := make(chan struct{})
	go func() {
		drainGateway(app, upstream, cancel, nil)
		close(drainDone)
	}()

	timer := time.NewTimer(50 * time.Millisecond)
	select {
	case <-drainDone:
		timer.Stop()
		t.Fatal("drainGateway returned while request was in flight")
	case <-timer.C:
	}

	close(release)
	select {
	case status := <-statusCh:
		if status != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", status)
		}
	case err := <-reqErrCh:
		t.Fatalf("in-flight request failed during drain: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight request did not complete after release")
	}
	waitClosedCh(t, drainDone, 2*time.Second, "drainGateway did not return after request completed")
	if ctx.Err() != context.Canceled {
		t.Fatalf("app context err = %v, want context.Canceled", ctx.Err())
	}
	select {
	case err := <-serveErr:
		if err != nil {
			t.Fatalf("ServeListener returned %v after drain", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ServeListener did not return after drain")
	}
}

func TestServeHTTPFailsWhenGatewayHandlerConfigInvalid(t *testing.T) {
	reg := registry.New()
	app := &appContext{
		cfg: &config.Config{Server: config.ServerConfig{Addr: "invalid-addr"}},
		reg: reg,
	}
	_, cancel := context.WithCancel(t.Context())
	defer cancel()

	if err := serveHTTP(app, transport.NewUpstreamServer(reg), cancel, make(chan os.Signal, 1)); err == nil {
		t.Fatal("expected gateway handler configuration error")
	}
}
