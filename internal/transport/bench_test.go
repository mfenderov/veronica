package transport_test

import (
	"fmt"
	"net/http/httptest"
	"testing"

	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mfenderov/veronica/internal/domain"
	"github.com/mfenderov/veronica/internal/registry"
	"github.com/mfenderov/veronica/internal/transport"
)

func newBenchGatewayClient(b *testing.B, modName string, tools []domain.Tool) *mcpclient.Client {
	b.Helper()
	reg := registry.New()
	upstream := transport.NewUpstreamServer(reg)
	mod := domain.NewModule(domain.ModuleConfig{Name: modName, Transport: domain.TransportStdio, Command: "/bin/" + modName})
	if err := reg.Register(mod, &stubDownstreamClient{tools: tools}); err != nil {
		b.Fatalf("Register failed: %v", err)
	}
	srv := httptest.NewServer(upstream.Handler())
	b.Cleanup(srv.Close)
	cli, err := mcpclient.NewStreamableHttpClient(srv.URL + "/mcp")
	if err != nil {
		b.Fatalf("NewStreamableHttpClient failed: %v", err)
	}
	if err := cli.Start(b.Context()); err != nil {
		b.Fatalf("Start failed: %v", err)
	}
	b.Cleanup(func() { _ = cli.Close() })
	if _, err := cli.Initialize(b.Context(), mcp.InitializeRequest{
		Params: mcp.InitializeParams{ClientInfo: mcp.Implementation{Name: "bench", Version: "1.0"}},
	}); err != nil {
		b.Fatalf("Initialize failed: %v", err)
	}
	return cli
}

func BenchmarkUpstreamProxyCall(b *testing.B) {
	cli := newBenchGatewayClient(b, "bench", []domain.Tool{{Name: "echo", Description: "echo tool"}})
	req := mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "bench_echo", Arguments: map[string]any{"msg": "hi"}}}
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		res, err := cli.CallTool(ctx, req)
		if err != nil || res.IsError {
			b.Fatalf("CallTool failed: %v %+v", err, res)
		}
	}
}

func BenchmarkUpstreamToolsList(b *testing.B) {
	tools := make([]domain.Tool, 0, 160)
	for i := 0; i < 160; i++ {
		tools = append(tools, domain.Tool{
			Name:        fmt.Sprintf("tool_%d", i),
			Description: "benchmark tool with a description and parameter schema",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}},
		})
	}
	cli := newBenchGatewayClient(b, "bench", tools)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := cli.ListTools(ctx, mcp.ListToolsRequest{}); err != nil {
			b.Fatalf("ListTools failed: %v", err)
		}
	}
}
