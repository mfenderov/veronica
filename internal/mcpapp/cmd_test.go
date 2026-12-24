package mcpapp

import "testing"

func TestNewRootCmdSubcommands(t *testing.T) {
	t.Parallel()
	root := NewRootCmd("test-version")
	names := map[string]bool{}
	for _, c := range root.Commands() {
		names[c.Name()] = true
	}
	for _, want := range []string{"serve", "upgrade", "list", "version", "tui", "doctor", "install-service"} {
		if !names[want] {
			t.Errorf("missing subcommand %q", want)
		}
	}
}
