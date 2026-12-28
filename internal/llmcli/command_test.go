package llmcli

import (
	"bytes"
	"testing"

	"github.com/spf13/cobra"
)

func TestNewLLMCommandExposesCommands(t *testing.T) {
	t.Parallel()
	cmd := NewLLMCommand("v9.9.9")
	if cmd.Use != "llm" {
		t.Fatalf("Use = %q, want llm", cmd.Use)
	}
	if cmd.Short != "Manage the Veronica LLM gateway" {
		t.Errorf("Short = %q, want Manage the Veronica LLM gateway", cmd.Short)
	}
	if !cmd.SilenceUsage || !cmd.SilenceErrors {
		t.Error("SilenceUsage/SilenceErrors = false, want true")
	}
	if !cmd.CompletionOptions.DisableDefaultCmd {
		t.Error("CompletionOptions.DisableDefaultCmd = false, want true")
	}
	for _, name := range []string{"config-dir", "keystore", "key-file"} {
		if cmd.PersistentFlags().Lookup(name) == nil {
			t.Errorf("llm command missing persistent flag --%s", name)
		}
	}
	assertCommandNames(t, cmd, []string{"serve", "secret", "token", "cooldown", "doctor", "login", "tui"})
	serveCmd, _, err := cmd.Find([]string{"serve"})
	if err != nil {
		t.Fatalf("find serve: %v", err)
	}
	if serveCmd.Name() != "serve" || serveCmd.Flags().Lookup("config") == nil {
		t.Error("serve subcommand missing --config flag")
	}
}

func TestNewRootCmdUnchanged(t *testing.T) {
	t.Parallel()
	root := NewRootCmd("v9.9.9")
	if root.Use != "veronica-llm" {
		t.Fatalf("Use = %q, want veronica-llm", root.Use)
	}
	if root.Short != "Veronica LLM gateway" {
		t.Errorf("Short = %q, want Veronica LLM gateway", root.Short)
	}
	if !root.SilenceUsage || !root.SilenceErrors {
		t.Error("SilenceUsage/SilenceErrors = false, want true")
	}
	if !root.CompletionOptions.DisableDefaultCmd {
		t.Error("CompletionOptions.DisableDefaultCmd = false, want true")
	}
	for _, name := range []string{"config-dir", "keystore", "key-file"} {
		if root.PersistentFlags().Lookup(name) == nil {
			t.Errorf("root command missing persistent flag --%s", name)
		}
	}
	assertCommandNames(t, root, []string{"version", "serve", "secret", "token", "cooldown", "doctor", "login", "tui"})
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"version"})
	if err := root.Execute(); err != nil {
		t.Fatalf("version: %v", err)
	}
	if got := out.String(); got != "veronica-llm version v9.9.9\n" {
		t.Errorf("version output = %q", got)
	}
}

func assertCommandNames(t *testing.T, parent *cobra.Command, want []string) {
	t.Helper()
	got := make(map[string]bool)
	for _, sub := range parent.Commands() {
		got[sub.Name()] = true
	}
	if len(got) != len(want) {
		t.Errorf("%s subcommands = %v, want %v", parent.Name(), got, want)
	}
	for _, name := range want {
		if !got[name] {
			t.Errorf("%s missing subcommand %q", parent.Name(), name)
		}
	}
}
