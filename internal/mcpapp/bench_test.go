package mcpapp

import (
	"strings"
	"testing"

	"github.com/mfenderov/veronica/internal/domain"
	"github.com/mfenderov/veronica/internal/meta"
	"github.com/mfenderov/veronica/internal/registry"
)

func newBenchDiscoveryHandler(b *testing.B) (*meta.Handler, map[string]any) {
	b.Helper()
	reg := registry.New()
	mod := domain.NewModule(domain.ModuleConfig{Name: "bench", Transport: domain.TransportStdio, Command: "/bin/bench"})
	if err := reg.Register(mod, &cmdStubClient{tools: []domain.Tool{{Name: "echo", Description: "echo tool"}}}); err != nil {
		b.Fatalf("Register failed: %v", err)
	}
	h := meta.NewHandler(reg, nil, nil)
	args := map[string]any{
		"name":      "bench_echo",
		"arguments": map[string]any{"msg": strings.Repeat("x", 1024)},
	}
	return h, args
}

func BenchmarkHandleCallTool(b *testing.B) {
	h, args := newBenchDiscoveryHandler(b)
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		res, err := handleCallTool(ctx, h, args)
		if err != nil || res.IsError {
			b.Fatalf("handleCallTool failed: %v %+v", err, res)
		}
	}
}

func BenchmarkHandleSearchTools(b *testing.B) {
	h, _ := newBenchDiscoveryHandler(b)
	args := map[string]any{"query": "echo", "limit": 5}
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		res, err := handleSearchTools(ctx, h, args)
		if err != nil || res.IsError {
			b.Fatalf("handleSearchTools failed: %v %+v", err, res)
		}
	}
}
