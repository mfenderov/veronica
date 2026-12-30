package osutil

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadGatewayTokenEnvWins(t *testing.T) {
	t.Setenv(GatewayTokenEnv, "  env-tok  ")
	f := filepath.Join(t.TempDir(), "tok")
	if err := os.WriteFile(f, []byte("file-tok"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadGatewayToken(f)
	if err != nil || got != "env-tok" {
		t.Fatalf("LoadGatewayToken = %q, %v; want env-tok nil", got, err)
	}
}

func TestLoadGatewayTokenFileAndErrors(t *testing.T) {
	t.Setenv(GatewayTokenEnv, "")
	dir := t.TempDir()
	f := filepath.Join(dir, "tok")
	if err := os.WriteFile(f, []byte(" file-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadGatewayToken(f)
	if err != nil || got != "file-tok" {
		t.Fatalf("LoadGatewayToken = %q, %v; want file-tok nil", got, err)
	}
	if _, err := LoadGatewayToken(""); !errors.Is(err, ErrGatewayTokenMissing) {
		t.Fatalf("empty path = %v, want ErrGatewayTokenMissing", err)
	}
	if _, err := LoadGatewayToken(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing token file should error")
	}
}
