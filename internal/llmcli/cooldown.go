package llmcli

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
	"github.com/mfenderov/veronica/internal/llmstore"
	"github.com/spf13/cobra"
)

type cooldownScope struct {
	zone     llmdomain.Zone
	provider string
	model    string
}

func newCooldownCmd(opts *globalOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cooldown",
		Short: "Inspect and clear active provider cooldowns",
	}
	cmd.AddCommand(newCooldownListCmd(opts), newCooldownClearCmd(opts))
	return cmd
}

func newCooldownListCmd(opts *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List active cooldowns",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runCooldownList(cmd, *opts)
		},
	}
}

func newCooldownClearCmd(opts *globalOptions) *cobra.Command {
	var tokenDigest string
	cmd := &cobra.Command{
		Use:   "clear <zone>/<provider>[/<model>]",
		Short: "Clear matching active cooldowns",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runCooldownClear(cmd, *opts, args[0], tokenDigest)
		},
	}
	cmd.Flags().StringVar(&tokenDigest, "token-digest", "", "only clear cooldowns for this credential digest")
	return cmd
}

func runCooldownList(cmd *cobra.Command, opts globalOptions) error {
	store, err := openStore(cmd.Context(), opts)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	cooldowns, err := store.ListCooldowns(cmd.Context(), time.Now())
	if err != nil {
		return err
	}
	writeCooldownTable(cmd.OutOrStdout(), cooldowns)
	return nil
}

func writeCooldownTable(w io.Writer, cooldowns []llmdomain.Cooldown) {
	if len(cooldowns) == 0 {
		fmt.Fprintln(w, "no active cooldowns")
		return
	}
	fmt.Fprintln(w, "ZONE\tPROVIDER\tMODEL\tKIND\tREASON\tUNTIL\tTOKEN_DIGEST")
	for _, cd := range cooldowns {
		model := cd.ModelID
		if model == "" {
			model = "*"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			cd.Zone, cd.Provider, model, cd.Kind, cd.Reason,
			cd.Until.UTC().Format(time.RFC3339), cd.TokenDigest)
	}
}

func runCooldownClear(cmd *cobra.Command, opts globalOptions, scope, tokenDigest string) error {
	parsed, err := parseCooldownScope(scope)
	if err != nil {
		return err
	}
	store, err := openStore(cmd.Context(), opts)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	cooldowns, err := store.ListCooldowns(cmd.Context(), time.Now())
	if err != nil {
		return err
	}
	cleared, err := clearMatchingCooldowns(cmd.Context(), store, cooldowns, parsed, tokenDigest)
	if err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "cleared %d cooldown(s)\n", cleared)
	return nil
}

func parseCooldownScope(scope string) (cooldownScope, error) {
	parts := strings.SplitN(scope, "/", 3)
	if err := validateScopeParts(scope, parts); err != nil {
		return cooldownScope{}, err
	}
	zone := llmdomain.Zone(parts[0])
	if err := zone.Validate(); err != nil {
		return cooldownScope{}, fmt.Errorf("invalid cooldown scope %q: %w", scope, err)
	}
	return cooldownScope{zone: zone, provider: parts[1], model: scopeModel(parts)}, nil
}

func validateScopeParts(scope string, parts []string) error {
	if len(parts) < 2 {
		return fmt.Errorf("invalid cooldown scope %q: expected <zone>/<provider>[/<model>]", scope)
	}
	if parts[0] == "" || parts[1] == "" {
		return fmt.Errorf("invalid cooldown scope %q: zone and provider are required", scope)
	}
	return validateScopeModel(scope, parts)
}

func validateScopeModel(scope string, parts []string) error {
	if len(parts) == 3 && parts[2] == "" {
		return fmt.Errorf("invalid cooldown scope %q: model is empty", scope)
	}
	return nil
}

func scopeModel(parts []string) string {
	if len(parts) == 3 {
		return parts[2]
	}
	return ""
}

func clearMatchingCooldowns(ctx context.Context, store *llmstore.Store, cooldowns []llmdomain.Cooldown, scope cooldownScope, tokenDigest string) (int, error) {
	cleared := 0
	for _, cd := range cooldowns {
		if !cooldownMatches(cd, scope, tokenDigest) {
			continue
		}
		query := llmdomain.CooldownQuery{
			Zone:        cd.Zone,
			Provider:    cd.Provider,
			TokenDigest: cd.TokenDigest,
			ModelID:     cd.ModelID,
		}
		if err := store.ClearCooldown(ctx, query); err != nil {
			return cleared, fmt.Errorf("clear cooldown: %w", err)
		}
		cleared++
	}
	return cleared, nil
}

func cooldownMatches(cd llmdomain.Cooldown, scope cooldownScope, tokenDigest string) bool {
	return cd.Zone == scope.zone &&
		cd.Provider == scope.provider &&
		cooldownModelMatches(cd, scope) &&
		cooldownDigestMatches(cd, tokenDigest)
}

func cooldownModelMatches(cd llmdomain.Cooldown, scope cooldownScope) bool {
	return scope.model == "" || cd.ModelID == scope.model
}

func cooldownDigestMatches(cd llmdomain.Cooldown, tokenDigest string) bool {
	return tokenDigest == "" || cd.TokenDigest == tokenDigest
}
