package llmcli

import (
	"context"
	"fmt"

	"github.com/mfenderov/veronica/internal/llmstore"
	"github.com/mfenderov/veronica/internal/secret"
	"github.com/spf13/cobra"
)

type globalOptions struct {
	configDir string
	keystore  string
	keyFile   string
}

// NewRootCmd builds the veronica-llm root command with a fresh command tree.
func NewRootCmd(version string) *cobra.Command {
	opts := &globalOptions{}
	root := &cobra.Command{
		Use:           "veronica-llm",
		Short:         "Veronica LLM gateway",
		SilenceUsage:  true,
		SilenceErrors: true,
		CompletionOptions: cobra.CompletionOptions{
			DisableDefaultCmd: true,
		},
	}
	root.PersistentFlags().StringVar(&opts.configDir, "config-dir", "", "configuration directory (default ~/.config/veronica)")
	root.PersistentFlags().StringVar(&opts.keystore, "keystore", "", "keystore backend (auto, keychain, security-cli, secret-service, key-file)")
	root.PersistentFlags().StringVar(&opts.keyFile, "key-file", "", "path to read-only 32-byte key file")
	root.AddCommand(newVersionCmd(version), newSecretCmd(opts))
	return root
}

func newVersionCmd(version string) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print veronica-llm version",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, _ []string) {
			fmt.Fprintf(cmd.OutOrStdout(), "veronica-llm version %s\n", version)
		},
	}
}

func resolvePaths(opts globalOptions) (Paths, error) {
	if opts.configDir != "" {
		return PathsForDir(opts.configDir)
	}
	return DefaultPaths()
}

func newKeyStore(opts globalOptions) (secret.KeyStore, error) {
	ks, err := secret.NewKeyStore(secret.KeyStoreConfig{
		Backend: secret.Backend(opts.keystore),
		KeyFile: opts.keyFile,
	})
	if err != nil {
		return nil, fmt.Errorf("configure keystore: %w", err)
	}
	return ks, nil
}

func openStore(ctx context.Context, opts globalOptions) (*llmstore.Store, error) {
	paths, err := resolvePaths(opts)
	if err != nil {
		return nil, err
	}
	ks, err := newKeyStore(opts)
	if err != nil {
		return nil, err
	}
	store, err := llmstore.Open(ctx, llmstore.Options{
		Path:     paths.DB,
		KeyStore: ks,
	})
	if err != nil {
		return nil, fmt.Errorf("open database %s: %w", paths.DB, err)
	}
	return store, nil
}

func closeStore(store *llmstore.Store) error {
	if err := store.Close(); err != nil {
		return fmt.Errorf("close database: %w", err)
	}
	return nil
}
