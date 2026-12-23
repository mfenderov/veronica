package transport_test

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mfenderov/veronica/internal/domain"
	"github.com/mfenderov/veronica/internal/registry"
	"github.com/mfenderov/veronica/internal/transport"
)

func TestUpstreamServer_ToolDiscoveryMode(t *testing.T) {
	t.Parallel()

	reg := registry.New()
	upstream := transport.NewUpstreamServer(reg)
	upstream.RegisterCustomTool(
		domain.Tool{Name: "veronica_search_tools", Description: "search"},
		func(ctx context.Context, args any) (domain.ToolResult, error) {
			return transport.ResultText("ok"), nil
		},
	)

	demo := domain.NewModule(domain.ModuleConfig{Name: "demo", Transport: domain.TransportStdio, Command: "/bin/demo"})
	if err := reg.Register(demo, &stubDownstreamClient{tools: []domain.Tool{{Name: "visible_tool", OriginModule: "demo"}}}); err != nil {
		t.Fatalf("Register failed: %v", err)
	}

	upstream.SetToolDiscovery(true)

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
		Params: mcp.InitializeParams{ClientInfo: mcp.Implementation{Name: "discovery-client", Version: "1.0"}},
	}); err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}

	listNames := func() []string {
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
	contains := func(names []string, want string) bool {
		for _, name := range names {
			if name == want {
				return true
			}
		}
		return false
	}

	names := listNames()
	if !contains(names, "veronica_search_tools") {
		t.Fatalf("expected custom meta-tool, got %v", names)
	}
	if contains(names, "demo_visible_tool") {
		t.Fatalf("expected downstream tool hidden, got %v", names)
	}

	later := domain.NewModule(domain.ModuleConfig{Name: "later", Transport: domain.TransportStdio, Command: "/bin/later"})
	if err := reg.Register(later, &stubDownstreamClient{tools: []domain.Tool{{Name: "late_tool", OriginModule: "later"}}}); err != nil {
		t.Fatalf("Register later failed: %v", err)
	}
	names = listNames()
	if len(names) != 1 || names[0] != "veronica_search_tools" {
		t.Fatalf("expected only meta-tools after catalog change, got %v", names)
	}

	if _, err := cli.CallTool(ctx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: "demo_visible_tool"},
	}); err == nil {
		t.Fatal("expected direct call to hidden tool to fail")
	}

	upstream.SetToolDiscovery(false)
	names = listNames()
	if !contains(names, "demo_visible_tool") || !contains(names, "later_late_tool") {
		t.Fatalf("expected downstream tools visible again, got %v", names)
	}
}
