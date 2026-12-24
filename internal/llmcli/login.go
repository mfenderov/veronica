package llmcli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/mfenderov/veronica/internal/llmconfig"
	"github.com/mfenderov/veronica/internal/llmdomain"
	"github.com/mfenderov/veronica/internal/llmprovider/githubcopilot"
	"github.com/mfenderov/veronica/internal/llmstore"
	"github.com/mfenderov/veronica/internal/osutil"
	"github.com/spf13/cobra"
)

const (
	copilotLoginDefaultInterval = 5
	copilotLoginSlowDownStep    = 5
)

var (
	newLoginAuthFlow = newCopilotAuthFlow
	openLoginBrowser = osutil.OpenBrowser
	waitLoginPoll    = waitForLoginPoll
)

type loginDeps struct {
	cfg         *llmconfig.Config
	store       *llmstore.Store
	flow        *copilotAuthFlow
	openBrowser func(ctx context.Context, targetURL string) error
	wait        func(ctx context.Context, d time.Duration) error
}

func newLoginCmd(opts *globalOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "login",
		Short: "Authenticate providers with device login",
	}
	cmd.AddCommand(newLoginCopilotCmd(opts))
	return cmd
}

func newLoginCopilotCmd(opts *globalOptions) *cobra.Command {
	var providerID string
	cmd := &cobra.Command{
		Use:   "copilot",
		Short: "Log in to a GitHub Copilot provider with the device flow",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runLoginCopilot(cmd, *opts, providerID)
		},
	}
	cmd.Flags().StringVar(&providerID, "provider", "", "githubcopilot provider ID (required when multiple are configured)")
	return cmd
}

func runLoginCopilot(cmd *cobra.Command, opts globalOptions, providerID string) error {
	paths, err := resolvePaths(opts)
	if err != nil {
		return err
	}
	cfg, err := llmconfig.Load(paths.LLMConfig)
	if err != nil {
		return err
	}
	store, err := openStore(cmd.Context(), opts)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	deps := loginDeps{
		cfg:         cfg,
		store:       store,
		flow:        newLoginAuthFlow(cfg, store),
		openBrowser: openLoginBrowser,
		wait:        waitLoginPoll,
	}
	return runCopilotLogin(cmd.Context(), deps, providerID, cmd.OutOrStdout())
}

func selectCopilotProvider(cfg *llmconfig.Config, providerID string) (string, error) {
	if providerID != "" {
		return selectExplicitCopilotProvider(cfg, providerID)
	}
	candidates := copilotLoginCandidates(cfg)
	switch len(candidates) {
	case 1:
		return candidates[0], nil
	case 0:
		return "", errors.New("no githubcopilot provider supports login: set oauth.client_id in llm.yaml")
	default:
		return "", fmt.Errorf("multiple githubcopilot providers support login (%s): pass --provider <id>", strings.Join(candidates, ", "))
	}
}

func selectExplicitCopilotProvider(cfg *llmconfig.Config, providerID string) (string, error) {
	pc, ok := cfg.Providers[providerID]
	if !ok {
		return "", fmt.Errorf("%w: %s", llmdomain.ErrProviderNotFound, providerID)
	}
	if !copilotLoginEligible(pc) {
		return "", fmt.Errorf("%w: %s", llmdomain.ErrCopilotLoginUnsupported, providerID)
	}
	return providerID, nil
}

func copilotLoginCandidates(cfg *llmconfig.Config) []string {
	candidates := make([]string, 0)
	for id, pc := range cfg.Providers {
		if copilotLoginEligible(pc) {
			candidates = append(candidates, id)
		}
	}
	slices.Sort(candidates)
	return candidates
}

func copilotLoginEligible(pc llmconfig.ProviderConfig) bool {
	return pc.Dialect == githubcopilot.Dialect && pc.OAuth != nil && pc.OAuth.ClientID != ""
}

func runCopilotLogin(ctx context.Context, deps loginDeps, providerID string, out io.Writer) error {
	deps = ensureLoginFlow(deps)
	selected, login, err := beginCopilotLogin(ctx, deps, providerID, out)
	if err != nil {
		return err
	}
	return pollCopilotLogin(ctx, deps, selected, login, out)
}

func ensureLoginFlow(deps loginDeps) loginDeps {
	if deps.flow == nil {
		deps.flow = newLoginAuthFlow(deps.cfg, deps.store)
	}
	return deps
}

func beginCopilotLogin(ctx context.Context, deps loginDeps, providerID string, out io.Writer) (string, llmdomain.CopilotLoginStart, error) {
	selected, err := selectCopilotProvider(deps.cfg, providerID)
	if err != nil {
		return "", llmdomain.CopilotLoginStart{}, err
	}
	login, err := deps.flow.StartCopilotLogin(ctx, selected)
	if err != nil {
		return "", llmdomain.CopilotLoginStart{}, err
	}
	fmt.Fprintf(out, "Open %s and enter code %s\n", login.VerificationURI, login.UserCode)
	_ = deps.openBrowser(ctx, login.VerificationURI)
	return selected, login, nil
}

func pollCopilotLogin(ctx context.Context, deps loginDeps, providerID string, login llmdomain.CopilotLoginStart, out io.Writer) error {
	interval := loginInterval(login.Interval)
	for {
		poll, err := waitAndPoll(ctx, deps, providerID, login.DeviceCode, interval)
		if err != nil {
			return err
		}
		next, done, err := nextLoginWait(interval, poll)
		if err != nil {
			return err
		}
		if done {
			fmt.Fprintf(out, "copilot login complete for provider %s\n", providerID)
			return nil
		}
		interval = next
	}
}

func loginInterval(interval int) int {
	if interval <= 0 {
		return copilotLoginDefaultInterval
	}
	return interval
}

func waitAndPoll(ctx context.Context, deps loginDeps, providerID, deviceCode string, interval int) (llmdomain.CopilotLoginPoll, error) {
	if err := deps.wait(ctx, time.Duration(interval)*time.Second); err != nil {
		return llmdomain.CopilotLoginPoll{}, err
	}
	return deps.flow.PollCopilotLogin(ctx, providerID, deviceCode)
}

func nextLoginWait(interval int, poll llmdomain.CopilotLoginPoll) (int, bool, error) {
	switch poll.Status {
	case llmdomain.CopilotLoginPending:
		return interval, false, nil
	case llmdomain.CopilotLoginSlowDown:
		return interval + copilotLoginSlowDownStep, false, nil
	case llmdomain.CopilotLoginComplete:
		return interval, true, nil
	case llmdomain.CopilotLoginExpired:
		return interval, false, errors.New("copilot login expired")
	case llmdomain.CopilotLoginDenied:
		return interval, false, errors.New("copilot login denied")
	default:
		return interval, false, fmt.Errorf("copilot login unexpected status %q", poll.Status)
	}
}

func waitForLoginPoll(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
