package llmcli

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"time"

	"github.com/mfenderov/veronica/internal/llmconfig"
	"github.com/mfenderov/veronica/internal/llmdomain"
	"github.com/spf13/cobra"
)

const (
	zoneTokenPrefix = "vt_"
	zoneTokenBytes  = 32
)

func newTokenCmd(opts *globalOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "token",
		Short: "Manage zone inference tokens in the local state database",
	}
	cmd.AddCommand(newTokenCreateCmd(opts), newTokenListCmd(opts), newTokenRevokeCmd(opts))
	return cmd
}

func newTokenCreateCmd(opts *globalOptions) *cobra.Command {
	var label string
	cmd := &cobra.Command{
		Use:   "create <zone>",
		Short: "Create a zone inference token and print it once",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTokenCreate(cmd, *opts, args[0], label)
		},
	}
	cmd.Flags().StringVar(&label, "label", "", "token label (for example a device name)")
	return cmd
}

func newTokenListCmd(opts *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List zone tokens without printing token values",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runTokenList(cmd, *opts)
		},
	}
}

func newTokenRevokeCmd(opts *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "revoke <id>",
		Short: "Revoke a zone token",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTokenRevoke(cmd, *opts, args[0])
		},
	}
}

func runTokenCreate(cmd *cobra.Command, opts globalOptions, zone, label string) error {
	if err := checkTokenZone(opts, zone); err != nil {
		return err
	}
	raw, err := generateZoneToken()
	if err != nil {
		return err
	}
	tok, err := storeZoneToken(cmd.Context(), opts, zone, label, raw)
	if err != nil {
		return err
	}
	writeTokenCreated(cmd.OutOrStdout(), tok, raw)
	return nil
}

func checkTokenZone(opts globalOptions, zone string) error {
	paths, err := resolvePaths(opts)
	if err != nil {
		return err
	}
	cfg, err := llmconfig.Load(paths.LLMConfig)
	if err != nil {
		return err
	}
	if err := llmdomain.Zone(zone).Validate(); err != nil {
		return err
	}
	if _, ok := cfg.Zones[zone]; !ok {
		return fmt.Errorf("zone %q is not configured", zone)
	}
	return nil
}

func generateZoneToken() (string, error) {
	entropy := make([]byte, zoneTokenBytes)
	defer clear(entropy)
	if _, err := rand.Read(entropy); err != nil {
		return "", fmt.Errorf("generate zone token: %w", err)
	}
	return zoneTokenPrefix + base64.RawURLEncoding.EncodeToString(entropy), nil
}

func storeZoneToken(ctx context.Context, opts globalOptions, zone, label, raw string) (llmdomain.ZoneToken, error) {
	store, err := openStore(ctx, opts)
	if err != nil {
		return llmdomain.ZoneToken{}, err
	}
	defer func() { _ = store.Close() }()
	hash := sha256.Sum256([]byte(raw))
	defer clear(hash[:])
	tok, err := store.CreateZoneToken(ctx, llmdomain.Zone(zone), hash[:], label, time.Now())
	if err != nil {
		return llmdomain.ZoneToken{}, err
	}
	return tok, nil
}

func writeTokenCreated(w io.Writer, tok llmdomain.ZoneToken, raw string) {
	fmt.Fprintf(w, "created zone token %s\n", tok.ID)
	fmt.Fprintf(w, "zone: %s\n", tok.Zone)
	fmt.Fprintf(w, "label: %s\n", tok.Label)
	fmt.Fprintf(w, "token: %s\n", raw)
	fmt.Fprintln(w, "store it now; it is not shown again")
}

func runTokenList(cmd *cobra.Command, opts globalOptions) error {
	store, err := openStore(cmd.Context(), opts)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	tokens, err := store.ListZoneTokens(cmd.Context())
	if err != nil {
		return err
	}
	writeZoneTokenTable(cmd.OutOrStdout(), tokens)
	return nil
}

func writeZoneTokenTable(w io.Writer, tokens []llmdomain.ZoneToken) {
	if len(tokens) == 0 {
		fmt.Fprintln(w, "no zone tokens")
		return
	}
	fmt.Fprintln(w, "ID\tZONE\tLABEL\tCREATED_AT\tREVOKED_AT")
	for _, tok := range tokens {
		revoked := "no"
		if tok.RevokedAt != nil {
			revoked = tok.RevokedAt.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n",
			tok.ID, tok.Zone, tok.Label, tok.CreatedAt.UTC().Format(time.RFC3339), revoked)
	}
}

func runTokenRevoke(cmd *cobra.Command, opts globalOptions, id string) error {
	store, err := openStore(cmd.Context(), opts)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	if err := store.RevokeZoneToken(cmd.Context(), id, time.Now()); err != nil {
		return fmt.Errorf("revoke zone token: %w", err)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "revoked zone token %s\n", id)
	return nil
}
