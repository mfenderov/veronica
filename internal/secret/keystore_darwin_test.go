//go:build darwin

package secret

import (
	"bytes"
	"errors"
	"testing"

	"lds.li/keychain"
)

type stubKeychainPasswordStore struct {
	get    func(account string) ([]byte, error)
	set    func(account string, password []byte) error
	remove func(account string) error
}

func (s stubKeychainPasswordStore) Get(account string) ([]byte, error) {
	if s.get != nil {
		return s.get(account)
	}
	return nil, keychain.ErrItemNotFound
}

func (s stubKeychainPasswordStore) Set(account string, password []byte) error {
	if s.set != nil {
		return s.set(account, password)
	}
	return nil
}

func (s stubKeychainPasswordStore) Delete(account string) error {
	if s.remove != nil {
		return s.remove(account)
	}
	return nil
}

func TestDarwinKeychainStoreRoundTripAndErrors(t *testing.T) {
	t.Parallel()
	items := map[string][]byte{}
	store := &darwinKeychainStore{
		store: stubKeychainPasswordStore{
			get: func(account string) ([]byte, error) {
				value, ok := items[account]
				if !ok {
					return nil, keychain.ErrItemNotFound
				}
				return value, nil
			},
			set: func(account string, password []byte) error {
				items[account] = bytes.Clone(password)
				return nil
			},
			remove: func(account string) error {
				if _, ok := items[account]; !ok {
					return keychain.ErrItemNotFound
				}
				delete(items, account)
				return nil
			},
		},
		defaultName: "kek",
	}
	if _, err := store.Get(t.Context(), "kek"); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("Get missing = %v, want ErrKeyNotFound", err)
	}
	if err := store.Set(t.Context(), "", []byte("secret-value")); err != nil {
		t.Fatalf("Set default name: %v", err)
	}
	got, err := store.Get(t.Context(), "kek")
	if err != nil || string(got) != "secret-value" {
		t.Fatalf("Get = %q, %v; want secret-value", got, err)
	}
	got[0] = 'X'
	again, err := store.Get(t.Context(), "kek")
	if err != nil || string(again) != "secret-value" {
		t.Fatalf("Get after caller mutation = %q, %v", again, err)
	}
	if err := store.Delete(t.Context(), "kek"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := store.Delete(t.Context(), "kek"); err != nil {
		t.Fatalf("Delete missing = %v, want nil", err)
	}

	boom := errors.New("boom")
	failing := &darwinKeychainStore{
		store: stubKeychainPasswordStore{
			get:    func(string) ([]byte, error) { return nil, boom },
			set:    func(string, []byte) error { return boom },
			remove: func(string) error { return boom },
		},
		defaultName: "kek",
	}
	if _, err := failing.Get(t.Context(), "kek"); !errors.Is(err, boom) {
		t.Fatalf("Get error = %v, want wrapped boom", err)
	}
	if err := failing.Set(t.Context(), "kek", []byte("v")); !errors.Is(err, boom) {
		t.Fatalf("Set error = %v, want wrapped boom", err)
	}
	if err := failing.Delete(t.Context(), "kek"); !errors.Is(err, boom) {
		t.Fatalf("Delete error = %v, want wrapped boom", err)
	}
}

func TestDarwinKeychainStoreEntryLockPath(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("HOME", cache)
	t.Setenv("XDG_CACHE_HOME", cache)

	first := &darwinKeychainStore{store: stubKeychainPasswordStore{}, service: "svc-a", defaultName: "kek"}
	path, err := first.EntryLockPath()
	if err != nil {
		t.Fatalf("darwinKeychainStore.EntryLockPath: %v", err)
	}
	same := &darwinKeychainStore{store: stubKeychainPasswordStore{}, service: "svc-a", defaultName: "other"}
	samePath, err := same.EntryLockPath()
	if err != nil || samePath != path {
		t.Fatalf("same service kek entry lock = (%q, %v), want %q", samePath, err, path)
	}
	other := &darwinKeychainStore{store: stubKeychainPasswordStore{}, service: "svc-b", defaultName: "kek"}
	otherPath, err := other.EntryLockPath()
	if err != nil {
		t.Fatalf("darwinKeychainStore other EntryLockPath: %v", err)
	}
	if otherPath == path {
		t.Fatalf("distinct keychain services share lock path %q", path)
	}
}

func TestDarwinNewOSKeyStoreBackends(t *testing.T) {
	t.Parallel()
	if _, err := newOSKeyStore(KeyStoreConfig{Backend: BackendSecretService, Service: "svc", Name: "kek"}); !errors.Is(err, ErrKeyStoreUnavailable) {
		t.Fatalf("secret-service on darwin = %v, want ErrKeyStoreUnavailable", err)
	}
	if _, err := newOSKeyStore(KeyStoreConfig{Backend: BackendAuto}); err == nil {
		t.Fatal("expected error for empty keychain service")
	}
	ks, err := newOSKeyStore(KeyStoreConfig{Backend: BackendSecurityCLI, Service: "svc", Name: "kek"})
	if err != nil {
		t.Fatalf("security-cli on darwin: %v", err)
	}
	keyringStore, ok := ks.(*keyringStore)
	if !ok {
		t.Fatalf("security-cli store = %T, want *keyringStore", ks)
	}
	if keyringStore.service != "svc" || keyringStore.defaultName != "kek" || keyringStore.callTimeout != 0 {
		t.Fatalf("security-cli store config = %+v", keyringStore)
	}
}
