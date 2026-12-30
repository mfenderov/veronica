package llmcli

import (
	"context"
	"fmt"
	"net"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mfenderov/veronica/internal/llmclient"
	"github.com/mfenderov/veronica/internal/llmconfig"
	"github.com/mfenderov/veronica/internal/llmtui"
	"github.com/spf13/cobra"
)

var runTUIProgram = defaultRunTUIProgram

func newTUICmd(opts *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "tui",
		Short: "Open the interactive control dashboard",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runTUI(cmd.Context(), *opts)
		},
	}
}

func runTUI(ctx context.Context, opts globalOptions) error {
	paths, err := resolvePaths(opts)
	if err != nil {
		return err
	}
	cfg, err := llmconfig.Load(paths.LLMConfig)
	if err != nil {
		return err
	}
	baseURL, err := tuiBaseURL(cfg.Server.Addr)
	if err != nil {
		return err
	}
	token, err := loadControlToken(opts, cfg)
	if err != nil {
		return err
	}
	client, err := llmclient.New(llmclient.Config{BaseURL: baseURL, Token: token})
	if err != nil {
		return err
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	model := llmtui.NewModel(llmtui.Deps{Ctx: runCtx, Read: client, Control: client, Events: client})
	return runTUIProgram(runCtx, model)
}

func tuiBaseURL(addr string) (string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("invalid server addr %q: %w", addr, err)
	}
	if port == "" {
		return "", fmt.Errorf("invalid server addr %q: port is required", addr)
	}
	if tuiLoopbackHost(host) {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port), nil
}

func tuiLoopbackHost(host string) bool {
	switch host {
	case "", "0.0.0.0", "::", "127.0.0.1", "localhost":
		return true
	default:
		return false
	}
}

func defaultRunTUIProgram(_ context.Context, model llmtui.Model) error {
	_, err := tea.NewProgram(model).Run()
	return err
}
