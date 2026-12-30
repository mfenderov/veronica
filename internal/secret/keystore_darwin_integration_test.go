//go:build darwin && keychain_integration

package secret

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
	"time"
)

// TestDarwinKeychainIntegration exercises the real macOS Keychain adapter.
// It calls newOSKeyStore directly because testing.Testing() deliberately forces
// NewKeyStore to return the in-memory store during tests.
func TestDarwinKeychainIntegration(t *testing.T) {
	cfg := KeyStoreConfig{
		Backend: BackendKeychain,
		Service: fmt.Sprintf("com.mfenderov.veronica.llm.integration.%d", time.Now().UnixNano()),
		Name:    "kek-integration",
	}
	ks, err := newOSKeyStore(cfg)
	if err != nil {
		t.Fatalf("newOSKeyStore: %v", err)
	}
	ctx := t.Context()
	t.Cleanup(func() { _ = ks.Delete(t.Context(), cfg.Name) })
	if _, err := ks.Get(ctx, cfg.Name); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("Get missing = %v, want ErrKeyNotFound", err)
	}
	key := bytes.Repeat([]byte{0x42}, KeySize)
	if err := ks.Set(ctx, cfg.Name, key); err != nil {
		t.Fatalf("Set: %v", err)
	}
	got, err := ks.Get(ctx, cfg.Name)
	if err != nil || !bytes.Equal(got, key) {
		t.Fatalf("Get = %x, %v; want %x", got, err, key)
	}
	if err := ks.Delete(ctx, cfg.Name); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := ks.Get(ctx, cfg.Name); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("Get after Delete = %v, want ErrKeyNotFound", err)
	}
}
