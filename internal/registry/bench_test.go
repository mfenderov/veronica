package registry_test

import (
	"context"
	"testing"

	"github.com/mfenderov/veronica/internal/domain"
	"github.com/mfenderov/veronica/internal/registry"
)

type perfBenchClient struct{}

func (perfBenchClient) Start(context.Context) error { return nil }
func (perfBenchClient) Stop(context.Context) error  { return nil }
func (perfBenchClient) ListTools(context.Context) ([]domain.Tool, error) {
	return []domain.Tool{{Name: "echo", Description: "echo tool"}}, nil
}
func (perfBenchClient) CallTool(context.Context, domain.ToolCall) (domain.ToolResult, error) {
	return domain.ToolResult{Content: []domain.ToolContent{{Type: domain.ContentTypeText, Text: "ok"}}}, nil
}
func (perfBenchClient) Status() domain.ModuleStatus { return domain.StatusActive }

func BenchmarkRegistryCallTool(b *testing.B) {
	reg := registry.New()
	mod := domain.NewModule(domain.ModuleConfig{Name: "bench", Transport: domain.TransportStdio, Command: "/bin/bench"})
	if err := reg.Register(mod, perfBenchClient{}); err != nil {
		b.Fatalf("Register failed: %v", err)
	}
	call := domain.ToolCall{ToolName: "bench_echo", Arguments: map[string]any{"msg": "hi"}}
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := reg.CallTool(ctx, call); err != nil {
			b.Fatalf("CallTool failed: %v", err)
		}
	}
}
