//go:build linux

package secret

import (
	"errors"
	"strings"
	"testing"
)

func TestNewOSKeyStoreLinuxRejectsUnsupportedBackends(t *testing.T) {
	t.Parallel()
	for _, backend := range []Backend{BackendKeychain, BackendSecurityCLI} {
		_, err := newOSKeyStore(KeyStoreConfig{Backend: backend, Service: "svc", Name: "kek"})
		if !errors.Is(err, ErrKeyStoreUnavailable) {
			t.Fatalf("backend %q = %v, want ErrKeyStoreUnavailable", backend, err)
		}
		if !strings.Contains(err.Error(), "--key-file") {
			t.Fatalf("backend %q error = %q, want --key-file hint", backend, err)
		}
	}
}

func TestNewOSKeyStoreLinuxRequiresSessionBus(t *testing.T) {
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	_, err := newOSKeyStore(KeyStoreConfig{Service: "svc", Name: "kek"})
	if !errors.Is(err, ErrKeyStoreUnavailable) {
		t.Fatalf("missing session bus = %v, want ErrKeyStoreUnavailable", err)
	}
	if !strings.Contains(err.Error(), "DBUS_SESSION_BUS_ADDRESS") {
		t.Fatalf("error = %q, want DBUS_SESSION_BUS_ADDRESS hint", err)
	}
}

func TestNewOSKeyStoreLinuxBuildsSecretServiceStore(t *testing.T) {
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/tmp/fake-dbus")
	for _, backend := range []Backend{BackendAuto, BackendSecretService} {
		ks, err := newOSKeyStore(KeyStoreConfig{Backend: backend, Service: "svc", Name: "kek"})
		if err != nil {
			t.Fatalf("backend %q: %v", backend, err)
		}
		store, ok := ks.(*keyringStore)
		if !ok {
			t.Fatalf("backend %q store = %T, want *keyringStore", backend, ks)
		}
		if store.callTimeout != keyringCallTimeout {
			t.Fatalf("backend %q timeout = %s, want %s", backend, store.callTimeout, keyringCallTimeout)
		}
	}
}
