package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"

	"github.com/mfenderov/veronica/internal/llmcli"
	"github.com/mfenderov/veronica/internal/llmmeta"
	"github.com/mfenderov/veronica/internal/mcpapp"
	"github.com/mfenderov/veronica/internal/transport"
	"github.com/spf13/cobra"
)

type unifiedHook struct {
	version string
}

func (h unifiedHook) StartRuntime(ctx context.Context, cfgPath string, opts mcpapp.LLMOptions) (mcpapp.LLMRuntime, error) {
	dir := filepath.Dir(cfgPath)
	llmPath := filepath.Join(dir, "llm.yaml")
	rt, err := llmcli.BuildServeRuntime(ctx, llmcli.ServeOptions{
		ConfigDir:    dir,
		ConfigPath:   llmPath,
		Keystore:     opts.Keystore,
		KeyFile:      opts.KeyFile,
		Version:      h.version,
		ListenerAddr: opts.ListenAddr,
		GatewayToken: opts.GatewayToken,
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &unifiedRuntime{rt: rt}, nil
}

func (h unifiedHook) DegradedHandler() http.Handler {
	return llmcli.DegradedHandler(h.version)
}

type unifiedRuntime struct {
	rt *llmcli.ServeRuntime
}

// Handler returns the LLM gateway HTTP handler.
func (r *unifiedRuntime) Handler() http.Handler {
	return r.rt.Handler
}

// RegisterTools registers the veronica_llm_* MCP meta-tools on the upstream server.
func (r *unifiedRuntime) RegisterTools(u *transport.UpstreamServer) {
	llmmeta.Register(u.MCPServer(), r.rt.Read, r.rt.Control)
}

// CommitToken installs the control token when the runtime provides a commit hook.
func (r *unifiedRuntime) CommitToken() error {
	if r.rt.CommitToken == nil {
		return nil
	}
	return r.rt.CommitToken()
}

// Drain drains active LLM SSE streams and rejects new requests.
func (r *unifiedRuntime) Drain(ctx context.Context) error {
	if r.rt.Drain == nil {
		return nil
	}
	return r.rt.Drain(ctx)
}

// Shutdown cancels the control API event streams.
func (r *unifiedRuntime) Shutdown() {
	if r.rt.Shutdown != nil {
		r.rt.Shutdown()
	}
}

// Close checkpoints the store if exclusive and releases runtime resources.
func (r *unifiedRuntime) Close() error {
	if r.rt.Close == nil {
		return nil
	}
	return r.rt.Close()
}

func newUnifiedRootCmd(version string) *cobra.Command {
	root := mcpapp.NewRootCmdWithHooks(version, unifiedHook{version: version})
	root.AddCommand(llmcli.NewUnifiedLLMCommand(version))
	return root
}
