//go:build !darwin && !linux

package secret

import (
	"errors"
	"strings"
	"testing"
)

func TestNewOSKeyStoreOtherPlatformUnavailable(t *testing.T) {
	t.Parallel()
	_, err := newOSKeyStore(KeyStoreConfig{Service: "svc", Name: "kek"})
	if !errors.Is(err, ErrKeyStoreUnavailable) {
		t.Fatalf("newOSKeyStore = %v, want ErrKeyStoreUnavailable", err)
	}
	if !strings.Contains(err.Error(), "--key-file") {
		t.Fatalf("error = %q, want --key-file hint", err)
	}
}
