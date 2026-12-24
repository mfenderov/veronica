package mcpapp

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mfenderov/veronica/internal/config"
)

func TestSetupAppPersistsDefaultConfig(t *testing.T) {
	t.Parallel()
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if _, err := setupApp(cfgPath); err != nil {
		t.Fatalf("setupApp: %v", err)
	}
	info, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatalf("Stat seeded config: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("seeded config mode = %o, want 600", info.Mode().Perm())
	}
	loaded, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("Load seeded config: %v", err)
	}
	if _, ok := loaded.GetModule("mark42"); !ok {
		t.Fatal("expected seeded mark42 module")
	}
}
