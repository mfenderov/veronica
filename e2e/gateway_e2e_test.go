package e2e_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/mfenderov/veronica/internal/auth"
	"github.com/mfenderov/veronica/internal/client"
	"github.com/mfenderov/veronica/internal/config"
	"github.com/mfenderov/veronica/internal/domain"
	"github.com/mfenderov/veronica/internal/meta"
	"github.com/mfenderov/veronica/internal/registry"
	"github.com/mfenderov/veronica/internal/transport"
)

type testClientFactory struct {
	tokenProvider domain.TokenProvider
}

func (f *testClientFactory) CreateClient(ctx context.Context, cfg domain.ModuleConfig) (domain.DownstreamClient, error) {
	return transport.NewDownstreamClient(ctx, cfg, f.tokenProvider)
}

func buildMockStdioBinary(t *testing.T) string {
	t.Helper()
	tmpDir := t.TempDir()
	binPath := filepath.Join(tmpDir, "mock-stdio-mcp")

	srcCode := `package main

import (
	"context"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func main() {
	s := server.NewMCPServer("mock-stdio", "1.0.0")
	s.AddTool(
		mcp.NewTool("echo", mcp.WithDescription("echo tool"), mcp.WithString("msg", mcp.Required())),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			args, _ := req.Params.Arguments.(map[string]any)
			m, _ := args["msg"].(string)
			return mcp.NewToolResultText("echo: " + m), nil
		},
	)
	_ = server.ServeStdio(s)
}
`
	srcFile := filepath.Join(tmpDir, "main.go")
	if err := os.WriteFile(srcFile, []byte(srcCode), 0o600); err != nil {
		t.Fatalf("failed to write mock src: %v", err)
	}

	cmd := exec.Command("go", "build", "-o", binPath, srcFile)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("failed to build mock binary: %v, out: %s", err, string(out))
	}
	return binPath
}

func setupMockRemoteMCPServer(t *testing.T) *httptest.Server {
	t.Helper()
	mcpSrv := server.NewMCPServer("mock-remote", "1.0.0")
	mcpSrv.AddTool(
		mcp.NewTool("remote_query", mcp.WithDescription("remote query tool")),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("remote response: ok"), nil
		},
	)

	streamableSrv := server.NewStreamableHTTPServer(mcpSrv)
	authEnforcingHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")
		if authHeader != "Bearer valid-token" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_token"}`))
			return
		}
		streamableSrv.ServeHTTP(w, r)
	})

	srv := httptest.NewServer(authEnforcingHandler)
	t.Cleanup(srv.Close)
	return srv
}

func setupMockOAuthServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"access_token": "valid-token",
			"refresh_token": "valid-refresh",
			"expires_in": 3600,
			"token_type": "Bearer"
		}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func registerGatewayMetaTools(u *transport.UpstreamServer, h *meta.Handler) {
	u.RegisterCustomTool(domain.Tool{Name: "veronica_status"}, func(ctx context.Context, args any) (domain.ToolResult, error) {
		st, err := h.Status(ctx)
		if err != nil {
			return transport.ResultError(err), nil
		}
		return transport.ResultJSON(st), nil
	})
	u.RegisterCustomTool(domain.Tool{Name: "veronica_list_modules"}, func(ctx context.Context, args any) (domain.ToolResult, error) {
		list, err := h.ListModules(ctx)
		if err != nil {
			return transport.ResultError(err), nil
		}
		return transport.ResultJSON(list), nil
	})
	u.RegisterCustomTool(domain.Tool{Name: "veronica_deploy_module"}, func(ctx context.Context, args any) (domain.ToolResult, error) {
		var p meta.DeployParams
		b, _ := json.Marshal(args)
		_ = json.Unmarshal(b, &p)
		res, err := h.DeployModule(ctx, p)
		if err != nil {
			return transport.ResultError(err), nil
		}
		return transport.ResultJSON(res), nil
	})
	u.RegisterCustomTool(domain.Tool{Name: "veronica_recall_module"}, func(ctx context.Context, args any) (domain.ToolResult, error) {
		var p struct {
			Name string `json:"name"`
		}
		b, _ := json.Marshal(args)
		_ = json.Unmarshal(b, &p)
		res, err := h.RecallModule(ctx, p.Name)
		if err != nil {
			return transport.ResultError(err), nil
		}
		return transport.ResultJSON(res), nil
	})
	u.RegisterCustomTool(domain.Tool{Name: "veronica_toggle_module"}, func(ctx context.Context, args any) (domain.ToolResult, error) {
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
		return transport.ResultJSON(res), nil
	})
	u.RegisterCustomTool(domain.Tool{Name: "veronica_reauth_module"}, func(ctx context.Context, args any) (domain.ToolResult, error) {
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
	})
}

func TestUltimateGatewayE2E(t *testing.T) {
	stdioBin := buildMockStdioBinary(t)
	remoteMCPSrv := setupMockRemoteMCPServer(t)
	oauthSrv := setupMockOAuthServer(t)

	tmpDir := t.TempDir()
	authStore, err := auth.NewFileStore(filepath.Join(tmpDir, "auth.json"))
	if err != nil {
		t.Fatalf("failed to init auth store: %v", err)
	}

	// Prime auth store with an invalid token for remote-mod
	_ = authStore.SaveToken(t.Context(), domain.AuthToken{
		ServerName:  "remote-mod",
		AccessToken: "expired-token",
		ExpiresAt:   time.Now().Add(-1 * time.Hour),
	})

	reg := registry.New()
	oauthMgr := auth.NewOAuthManager(authStore, http.DefaultClient)
	factory := &testClientFactory{tokenProvider: oauthMgr}
	metaHandler := meta.NewHandler(reg, authStore, factory)
	metaHandler.SetTokenProvider(oauthMgr)

	cfg := config.DefaultConfig()
	cfg.AddModule(domain.ModuleConfig{
		Name:      "stdio-mod",
		Transport: domain.TransportStdio,
		Command:   stdioBin,
	})
	cfg.AddModule(domain.ModuleConfig{
		Name:      "remote-mod",
		Transport: domain.TransportHTTP,
		URL:       remoteMCPSrv.URL,
		OAuth: &domain.OAuthClientConfig{
			ServerName:  "remote-mod",
			ClientID:    "test-client-id",
			AuthURL:     oauthSrv.URL + "/authorize",
			TokenURL:    oauthSrv.URL + "/token",
			RedirectURL: "http://127.0.0.1:0/oauth/callback",
		},
	})

	// Mount stdio-mod (must succeed and become active)
	stdioCli, err := factory.CreateClient(t.Context(), cfg.Modules["stdio-mod"])
	if err != nil || stdioCli.Start(t.Context()) != nil {
		t.Fatalf("failed to start stdio mod: %v", err)
	}
	_ = reg.Register(domain.NewModule(cfg.Modules["stdio-mod"]), stdioCli)

	// Mount remote-mod (fails due to invalid token -> must register in StatusError)
	remoteCli, _ := factory.CreateClient(t.Context(), cfg.Modules["remote-mod"])
	if err := remoteCli.Start(t.Context()); err != nil {
		reg.RegisterError(domain.NewModule(cfg.Modules["remote-mod"]), err)
	}

	upstream := transport.NewUpstreamServer(reg)
	registerGatewayMetaTools(upstream, metaHandler)

	gatewaySrv := httptest.NewServer(upstream.Handler())
	t.Cleanup(gatewaySrv.Close)

	// Intercept browser launch and simulate user approving consent in browser
	restoreBrowser := auth.SetOpenBrowserFnForTesting(func(targetURL string) error {
		u, err := url.Parse(targetURL)
		if err != nil {
			return err
		}
		redirectURI := u.Query().Get("redirect_uri")
		state := u.Query().Get("state")

		go func() {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, redirectURI+"?code=valid-code-123&state="+state, http.NoBody)
			if err != nil {
				return
			}
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				_ = resp.Body.Close()
			}
		}()
		return nil
	})
	t.Cleanup(restoreBrowser)

	// Connect external MCP client to Veronica gateway
	mcpClient, err := mcpclient.NewSSEMCPClient(gatewaySrv.URL + "/sse")
	if err != nil {
		t.Fatalf("NewSSEMCPClient failed: %v", err)
	}

	initCtx, initCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer initCancel()

	if err := mcpClient.Start(initCtx); err != nil {
		t.Fatalf("client.Start failed: %v", err)
	}
	t.Cleanup(func() { _ = mcpClient.Close() })

	_, err = mcpClient.Initialize(initCtx, mcp.InitializeRequest{
		Params: mcp.InitializeParams{
			ClientInfo: mcp.Implementation{Name: "e2e-tester", Version: "1.0.0"},
		},
	})
	if err != nil {
		t.Fatalf("mcpClient.Initialize failed: %v", err)
	}

	// 1. Verify Initial Tools & Status
	toolsRes, err := mcpClient.ListTools(initCtx, mcp.ListToolsRequest{})
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	foundStdioEcho := false
	for _, tool := range toolsRes.Tools {
		if tool.Name == "stdio-mod_echo" {
			foundStdioEcho = true
		}
	}
	if !foundStdioEcho {
		t.Fatal("expected stdio-mod_echo in initial tools list")
	}

	// 2. Call stdio-mod tool through gateway
	echoRes, err := mcpClient.CallTool(initCtx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name:      "stdio-mod_echo",
			Arguments: map[string]any{"msg": "ultimate-test"},
		},
	})
	if err != nil {
		t.Fatalf("CallTool stdio-mod_echo failed: %v", err)
	}
	if len(echoRes.Content) == 0 {
		t.Fatal("expected non-empty echo content")
	}

	// 3. Trigger Reauth for remote-mod
	reauthRes, err := mcpClient.CallTool(initCtx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name:      "veronica_reauth_module",
			Arguments: map[string]any{"name": "remote-mod"},
		},
	})
	if err != nil {
		t.Fatalf("CallTool veronica_reauth_module failed: %v", err)
	}
	if reauthRes.IsError {
		t.Fatalf("veronica_reauth_module returned error: %+v", reauthRes)
	}

	// 4. Verify remote-mod is now active and its tool is callable
	remoteQueryRes, err := mcpClient.CallTool(initCtx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name:      "remote-mod_remote_query",
			Arguments: map[string]any{},
		},
	})
	if err != nil {
		t.Fatalf("CallTool remote-mod_remote_query failed: %v", err)
	}
	if remoteQueryRes.IsError {
		t.Fatalf("remote_query returned error: %+v", remoteQueryRes)
	}

	// 5. Dynamic Module Lifecycle (Deploy -> Toggle -> Recall)
	deployRes, err := mcpClient.CallTool(initCtx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name: "veronica_deploy_module",
			Arguments: map[string]any{
				"name":      "dynamic-stdio",
				"transport": "stdio",
				"command":   stdioBin,
			},
		},
	})
	if err != nil || deployRes.IsError {
		t.Fatalf("deploy dynamic-stdio failed: %v, res=%+v", err, deployRes)
	}

	toggleRes, err := mcpClient.CallTool(initCtx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name: "veronica_toggle_module",
			Arguments: map[string]any{
				"name":   "dynamic-stdio",
				"enable": false,
			},
		},
	})
	if err != nil || toggleRes.IsError {
		t.Fatalf("toggle disable dynamic-stdio failed: %v, res=%+v", err, toggleRes)
	}

	recallRes, err := mcpClient.CallTool(initCtx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name: "veronica_recall_module",
			Arguments: map[string]any{
				"name": "dynamic-stdio",
			},
		},
	})
	if err != nil || recallRes.IsError {
		t.Fatalf("recall dynamic-stdio failed: %v, res=%+v", err, recallRes)
	}
}

func TestAuthenticatedSharedGateway(t *testing.T) {
	t.Setenv(auth.GatewayTokenEnv, "test-shared-gateway-token")

	stdioBin := buildMockStdioBinary(t)
	reg := registry.New()
	store, err := auth.NewFileStore(filepath.Join(t.TempDir(), "auth.json"))
	if err != nil {
		t.Fatalf("failed to init auth store: %v", err)
	}
	factory := &testClientFactory{}
	metaHandler := meta.NewHandler(reg, store, factory)
	policy, err := meta.NewCommandPolicy([]string{stdioBin})
	if err != nil {
		t.Fatalf("failed to configure command policy: %v", err)
	}
	metaHandler.SetCommandPolicy(policy)

	cfg := config.DefaultConfig()
	cfg.Server.Addr = ":9090"
	cfg.AddModule(domain.ModuleConfig{
		Name:      "stdio-mod",
		Transport: domain.TransportStdio,
		Command:   stdioBin,
	})

	moduleCfg := cfg.Modules["stdio-mod"]
	stdioClient, err := factory.CreateClient(t.Context(), moduleCfg)
	if err != nil {
		t.Fatalf("failed to create stdio module: %v", err)
	}
	if err := stdioClient.Start(t.Context()); err != nil {
		t.Fatalf("failed to start stdio module: %v", err)
	}
	t.Cleanup(func() { _ = stdioClient.Stop(t.Context()) })
	if err := reg.Register(domain.NewModule(moduleCfg), stdioClient); err != nil {
		t.Fatalf("failed to register stdio module: %v", err)
	}

	upstream := transport.NewUpstreamServer(reg)
	registerGatewayMetaTools(upstream, metaHandler)

	requiresAuth, err := config.RequiresGatewayAuth(cfg.Server.Addr)
	if err != nil {
		t.Fatalf("failed to classify shared listener: %v", err)
	}
	if !requiresAuth {
		t.Fatal("expected shared listener to require authentication")
	}
	gatewaySrv := httptest.NewServer(transport.WithBearerAuth(upstream.Handler(), "test-shared-gateway-token"))
	t.Cleanup(gatewaySrv.Close)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	unauthenticated, err := mcpclient.NewSSEMCPClient(gatewaySrv.URL + "/sse")
	if err != nil {
		t.Fatalf("NewSSEMCPClient unauthenticated failed: %v", err)
	}
	startErr := unauthenticated.Start(ctx)
	if startErr == nil {
		_, initErr := unauthenticated.Initialize(ctx, mcp.InitializeRequest{
			Params: mcp.InitializeParams{
				ClientInfo: mcp.Implementation{Name: "unauthenticated", Version: "1.0.0"},
			},
		})
		if initErr == nil {
			t.Fatal("expected unauthenticated MCP client initialization to fail")
		}
	}
	_ = unauthenticated.Close()
	if traces := reg.RecentTraces(10); len(traces) != 0 {
		t.Fatalf("unauthenticated request produced downstream traces: %+v", traces)
	}

	authenticated, err := client.NewRemotePodClient(gatewaySrv.URL + "/sse")
	if err != nil {
		t.Fatalf("NewRemotePodClient failed: %v", err)
	}
	t.Cleanup(authenticated.Close)
	if err := authenticated.Connect(ctx); err != nil {
		t.Fatalf("authenticated client failed to connect: %v", err)
	}

	modules, err := authenticated.ListModules(ctx)
	if err != nil {
		t.Fatalf("authenticated ListModules failed: %v", err)
	}
	if len(modules) != 1 || modules[0].Name != "stdio-mod" {
		t.Fatalf("unexpected authenticated module list: %+v", modules)
	}
	status, err := authenticated.Status(ctx)
	if err != nil {
		t.Fatalf("authenticated Status failed: %v", err)
	}
	if status.ActiveModules != 1 {
		t.Fatalf("expected one active module, got %d", status.ActiveModules)
	}
}

func registerGatewayDiscoveryTools(u *transport.UpstreamServer, h *meta.Handler) {
	u.RegisterCustomTool(
		domain.Tool{Name: "veronica_search_tools", Description: "Search the tool catalog"},
		func(ctx context.Context, args any) (domain.ToolResult, error) {
			var p struct {
				Query string `json:"query"`
				Limit int    `json:"limit"`
			}
			b, _ := json.Marshal(args)
			_ = json.Unmarshal(b, &p)
			res, err := h.SearchTools(ctx, p.Query, p.Limit)
			if err != nil {
				return transport.ResultError(err), nil
			}
			return transport.ResultJSON(res), nil
		},
	)
	u.RegisterCustomTool(
		domain.Tool{Name: "veronica_call_tool", Description: "Call a tool found by search"},
		func(ctx context.Context, args any) (domain.ToolResult, error) {
			var p struct {
				Name      string `json:"name"`
				Arguments any    `json:"arguments"`
			}
			b, _ := json.Marshal(args)
			_ = json.Unmarshal(b, &p)
			res, err := h.InvokeTool(ctx, p.Name, p.Arguments)
			if err != nil {
				return transport.ResultError(err), nil
			}
			return res, nil
		},
	)
}

func e2eResultText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if len(res.Content) == 0 {
		t.Fatal("expected non-empty tool result content")
	}
	text, ok := res.Content[0].(mcp.TextContent)
	if !ok {
		t.Fatalf("result content[0] = %T, want mcp.TextContent", res.Content[0])
	}
	return text.Text
}

func e2eToolNames(t *testing.T, cli *mcpclient.Client, ctx context.Context) []string {
	t.Helper()
	res, err := cli.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	names := make([]string, 0, len(res.Tools))
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	return names
}

func e2eHasToolName(names []string, want string) bool {
	for _, name := range names {
		if name == want {
			return true
		}
	}
	return false
}

func TestToolDiscoveryE2E(t *testing.T) {
	stdioBin := buildMockStdioBinary(t)

	reg := registry.New()
	store, err := auth.NewFileStore(filepath.Join(t.TempDir(), "auth.json"))
	if err != nil {
		t.Fatalf("failed to init auth store: %v", err)
	}
	factory := &testClientFactory{}
	metaHandler := meta.NewHandler(reg, store, factory)

	moduleCfg := domain.ModuleConfig{
		Name:      "stdio-mod",
		Transport: domain.TransportStdio,
		Command:   stdioBin,
	}
	stdioClient, err := factory.CreateClient(t.Context(), moduleCfg)
	if err != nil {
		t.Fatalf("failed to create stdio module client: %v", err)
	}
	if err := stdioClient.Start(t.Context()); err != nil {
		t.Fatalf("failed to start stdio module: %v", err)
	}
	t.Cleanup(func() { _ = stdioClient.Stop(t.Context()) })
	if err := reg.Register(domain.NewModule(moduleCfg), stdioClient); err != nil {
		t.Fatalf("failed to register stdio module: %v", err)
	}

	upstream := transport.NewUpstreamServer(reg)
	upstream.SetToolDiscovery(true)
	registerGatewayMetaTools(upstream, metaHandler)
	registerGatewayDiscoveryTools(upstream, metaHandler)

	gatewaySrv := httptest.NewServer(upstream.Handler())
	t.Cleanup(gatewaySrv.Close)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)

	cli, err := mcpclient.NewStreamableHttpClient(gatewaySrv.URL + "/mcp")
	if err != nil {
		t.Fatalf("NewStreamableHttpClient failed: %v", err)
	}
	if err := cli.Start(ctx); err != nil {
		t.Fatalf("client.Start failed: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	if _, err := cli.Initialize(ctx, mcp.InitializeRequest{
		Params: mcp.InitializeParams{
			ClientInfo: mcp.Implementation{Name: "discovery-e2e", Version: "1.0.0"},
		},
	}); err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}

	names := e2eToolNames(t, cli, ctx)
	for _, want := range []string{"veronica_search_tools", "veronica_call_tool", "veronica_status"} {
		if !e2eHasToolName(names, want) {
			t.Fatalf("expected %s in tools/list, got %v", want, names)
		}
	}
	if e2eHasToolName(names, "stdio-mod_echo") {
		t.Fatalf("expected downstream tool hidden in discovery mode, got %v", names)
	}

	searchRes, err := cli.CallTool(ctx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name:      "veronica_search_tools",
			Arguments: map[string]any{"query": "echo"},
		},
	})
	if err != nil || searchRes.IsError {
		t.Fatalf("veronica_search_tools failed: err=%v res=%+v", err, searchRes)
	}
	var searchPayload meta.ToolSearchResult
	if err := json.Unmarshal([]byte(e2eResultText(t, searchRes)), &searchPayload); err != nil {
		t.Fatalf("failed to decode search payload: %v", err)
	}
	foundEcho := false
	for _, tool := range searchPayload.Tools {
		if tool.Name == "stdio-mod_echo" {
			foundEcho = true
			if tool.InputSchema == nil {
				t.Fatal("expected inputSchema in search result")
			}
		}
	}
	if !foundEcho {
		t.Fatalf("expected stdio-mod_echo in search results, got %+v", searchPayload.Tools)
	}

	callRes, err := cli.CallTool(ctx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name: "veronica_call_tool",
			Arguments: map[string]any{
				"name":      "stdio-mod_echo",
				"arguments": map[string]any{"msg": "discovery-e2e"},
			},
		},
	})
	if err != nil || callRes.IsError {
		t.Fatalf("veronica_call_tool failed: err=%v res=%+v", err, callRes)
	}
	if got := e2eResultText(t, callRes); got != "echo: discovery-e2e" {
		t.Fatalf("unexpected proxied result %q", got)
	}

	if _, err := cli.CallTool(ctx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "stdio-mod_echo"},
	}); err == nil {
		t.Fatal("expected direct call to hidden tool to fail")
	}

	deployRes, err := cli.CallTool(ctx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name: "veronica_deploy_module",
			Arguments: map[string]any{
				"name":      "dynamic-stdio",
				"transport": "stdio",
				"command":   stdioBin,
			},
		},
	})
	if err != nil || deployRes.IsError {
		t.Fatalf("deploy dynamic-stdio failed: err=%v res=%+v", err, deployRes)
	}

	names = e2eToolNames(t, cli, ctx)
	if e2eHasToolName(names, "dynamic-stdio_echo") {
		t.Fatalf("expected deployed downstream tool hidden, got %v", names)
	}

	searchRes, err = cli.CallTool(ctx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name:      "veronica_search_tools",
			Arguments: map[string]any{"query": "dynamic-stdio_echo"},
		},
	})
	if err != nil || searchRes.IsError {
		t.Fatalf("veronica_search_tools after deploy failed: err=%v res=%+v", err, searchRes)
	}
	var dynamicPayload meta.ToolSearchResult
	if err := json.Unmarshal([]byte(e2eResultText(t, searchRes)), &dynamicPayload); err != nil {
		t.Fatalf("failed to decode search payload: %v", err)
	}
	if len(dynamicPayload.Tools) == 0 || dynamicPayload.Tools[0].Name != "dynamic-stdio_echo" {
		t.Fatalf("expected dynamic-stdio_echo first after deploy, got %+v", dynamicPayload.Tools)
	}

	dynamicCall, err := cli.CallTool(ctx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name: "veronica_call_tool",
			Arguments: map[string]any{
				"name":      "dynamic-stdio_echo",
				"arguments": map[string]any{"msg": "dynamic"},
			},
		},
	})
	if err != nil || dynamicCall.IsError {
		t.Fatalf("veronica_call_tool dynamic failed: err=%v res=%+v", err, dynamicCall)
	}
	if got := e2eResultText(t, dynamicCall); got != "echo: dynamic" {
		t.Fatalf("unexpected dynamic proxied result %q", got)
	}

	recallRes, err := cli.CallTool(ctx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name:      "veronica_recall_module",
			Arguments: map[string]any{"name": "dynamic-stdio"},
		},
	})
	if err != nil || recallRes.IsError {
		t.Fatalf("recall dynamic-stdio failed: err=%v res=%+v", err, recallRes)
	}

	searchRes, err = cli.CallTool(ctx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name:      "veronica_search_tools",
			Arguments: map[string]any{"query": "dynamic-stdio_echo"},
		},
	})
	if err != nil || searchRes.IsError {
		t.Fatalf("veronica_search_tools after recall failed: err=%v res=%+v", err, searchRes)
	}
	var afterRecall meta.ToolSearchResult
	if err := json.Unmarshal([]byte(e2eResultText(t, searchRes)), &afterRecall); err != nil {
		t.Fatalf("failed to decode search payload: %v", err)
	}
	for _, tool := range afterRecall.Tools {
		if tool.Name == "dynamic-stdio_echo" {
			t.Fatalf("expected recalled tool gone from search, got %+v", afterRecall.Tools)
		}
	}
}
