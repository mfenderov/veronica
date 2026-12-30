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
	unified   bool
}

// NewRootCmd builds the veronica-llm root command with a fresh command tree.
func NewRootCmd(version string) *cobra.Command {
	root, opts := newLLMCommandTree("veronica-llm", "Veronica LLM gateway")
	addLLMCommands(root, opts, version)
	root.AddCommand(newVersionCmd(version))
	return root
}

// NewLLMCommand builds the veronica llm command group with a fresh command tree.
func NewLLMCommand(version string) *cobra.Command {
	return newLLMCommand(version, false)
}

// NewUnifiedLLMCommand builds the veronica llm command group for the unified
// binary, where the listener and gateway authentication come from config.yaml.
func NewUnifiedLLMCommand(version string) *cobra.Command {
	return newLLMCommand(version, true)
}

func newLLMCommand(version string, unified bool) *cobra.Command {
	cmd, opts := newLLMCommandTree("llm", "Manage the Veronica LLM gateway")
	opts.unified = unified
	addLLMCommands(cmd, opts, version)
	return cmd
}

func newLLMCommandTree(use, short string) (*cobra.Command, *globalOptions) {
	opts := &globalOptions{}
	cmd := &cobra.Command{
		Use:           use,
		Short:         short,
		SilenceUsage:  true,
		SilenceErrors: true,
		CompletionOptions: cobra.CompletionOptions{
			DisableDefaultCmd: true,
		},
	}
	cmd.PersistentFlags().StringVar(&opts.configDir, "config-dir", "", "configuration directory (default ~/.config/veronica)")
	cmd.PersistentFlags().StringVar(&opts.keystore, "keystore", "", "keystore backend (auto, keychain, security-cli, secret-service, key-file)")
	cmd.PersistentFlags().StringVar(&opts.keyFile, "key-file", "", "path to read-only 32-byte key file")
	return cmd, opts
}

func addLLMCommands(cmd *cobra.Command, opts *globalOptions, version string) {
	cmd.AddCommand(
		newSecretCmd(opts),
		newServeCmd(opts, version),
		newTokenCmd(opts),
		newCooldownCmd(opts),
		newDoctorCmd(opts, version),
		newLoginCmd(opts),
		newTUICmd(opts),
	)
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
