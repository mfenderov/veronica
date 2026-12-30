package secret

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zalando/go-keyring"
)

func TestNewKeyStoreUsesMemoryUnderTests(t *testing.T) {
	t.Parallel()
	ks, err := NewKeyStore(KeyStoreConfig{})
	if err != nil {
		t.Fatalf("NewKeyStore: %v", err)
	}
	if _, err := ks.Get(t.Context(), "kek"); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("Get missing = %v, want ErrKeyNotFound", err)
	}
	if err := ks.Set(t.Context(), "kek", []byte("value")); err != nil {
		t.Fatalf("Set: %v", err)
	}
	got, err := ks.Get(t.Context(), "kek")
	if err != nil || string(got) != "value" {
		t.Fatalf("Get = %q, %v", got, err)
	}
	if err := ks.Delete(t.Context(), "kek"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := ks.Get(t.Context(), "kek"); !errors.Is(err, ErrKeyNotFound) {
		t.Fatal("Get after Delete should be ErrKeyNotFound")
	}
}

func TestNewKeyStoreRejectsUnknownBackend(t *testing.T) {
	t.Parallel()
	if _, err := NewKeyStore(KeyStoreConfig{Backend: "bogus"}); err == nil {
		t.Fatal("expected error for unknown backend")
	}
}

func TestNewKeyStoreAcceptsKnownBackendsUnderTests(t *testing.T) {
	t.Parallel()
	for _, backend := range []Backend{BackendAuto, BackendKeychain, BackendSecurityCLI, BackendSecretService} {
		ks, err := NewKeyStore(KeyStoreConfig{Backend: backend, Service: "svc", Name: "kek"})
		if err != nil {
			t.Fatalf("NewKeyStore(%q): %v", backend, err)
		}
		if _, ok := ks.(*memoryKeyStore); !ok {
			t.Fatalf("NewKeyStore(%q) = %T, want memory store under tests", backend, ks)
		}
	}
}

func TestKeyStoreConfigDefaults(t *testing.T) {
	t.Parallel()
	cfg := KeyStoreConfig{}.withDefaults()
	if cfg.Service != "com.mfenderov.veronica.llm" || cfg.Name != "kek" {
		t.Fatalf("defaults = %+v, want service com.mfenderov.veronica.llm and name kek", cfg)
	}
	custom := KeyStoreConfig{Service: "svc", Name: "other"}.withDefaults()
	if custom.Service != "svc" || custom.Name != "other" {
		t.Fatalf("custom config overwritten: %+v", custom)
	}
}

func TestMemoryKeyStoreDefaultNameAndCopyIsolation(t *testing.T) {
	t.Parallel()
	ks, err := NewKeyStore(KeyStoreConfig{Name: "custom"})
	if err != nil {
		t.Fatal(err)
	}
	value := []byte("secret-value")
	if err := ks.Set(t.Context(), "", value); err != nil {
		t.Fatalf("Set with default name: %v", err)
	}
	value[0] = 'X'
	got, err := ks.Get(t.Context(), "custom")
	if err != nil || string(got) != "secret-value" {
		t.Fatalf("Get default name = %q, %v; want stored copy", got, err)
	}
	got[0] = 'Y'
	again, err := ks.Get(t.Context(), "custom")
	if err != nil || string(again) != "secret-value" {
		t.Fatalf("Get after caller mutation = %q, %v", again, err)
	}
	if err := ks.Delete(t.Context(), "missing"); err != nil {
		t.Fatalf("Delete missing = %v, want nil", err)
	}
}

func TestKeyFileStoreReadOnlyAndMissing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "kek.bin")
	key := make([]byte, KeySize)
	for i := range key {
		key[i] = byte(i)
	}
	if err := os.WriteFile(path, key, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, cfg := range []KeyStoreConfig{
		{KeyFile: path},
		{Backend: BackendKeyFile, KeyFile: path},
	} {
		ks, err := NewKeyStore(cfg)
		if err != nil {
			t.Fatalf("NewKeyStore(%+v): %v", cfg, err)
		}
		got, err := ks.Get(t.Context(), "anything")
		if err != nil || !bytes.Equal(got, key) {
			t.Fatalf("Get = %x, %v; want file bytes", got, err)
		}
		if err := ks.Set(t.Context(), "kek", key); !errors.Is(err, ErrKeyStoreUnavailable) {
			t.Fatalf("Set = %v, want ErrKeyStoreUnavailable", err)
		}
		if err := ks.Delete(t.Context(), "kek"); !errors.Is(err, ErrKeyStoreUnavailable) {
			t.Fatalf("Delete = %v, want ErrKeyStoreUnavailable", err)
		}
	}
	missing, err := NewKeyStore(KeyStoreConfig{KeyFile: filepath.Join(dir, "missing.bin")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := missing.Get(t.Context(), "kek"); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("missing key file Get = %v, want ErrKeyNotFound", err)
	}
}

type stubKeyringClient struct {
	get    func(service, user string) (string, error)
	set    func(service, user, password string) error
	delete func(service, user string) error
}

func (s stubKeyringClient) Get(service, user string) (string, error) {
	if s.get != nil {
		return s.get(service, user)
	}
	return "", keyring.ErrNotFound
}

func (s stubKeyringClient) Set(service, user, password string) error {
	if s.set != nil {
		return s.set(service, user, password)
	}
	return nil
}

func (s stubKeyringClient) Delete(service, user string) error {
	if s.delete != nil {
		return s.delete(service, user)
	}
	return nil
}

func TestKeyringStoreRoundTripAndErrors(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	items := map[string]string{}
	client := stubKeyringClient{
		get: func(service, user string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			if service != "svc" {
				return "", errors.New("wrong service")
			}
			value, ok := items[user]
			if !ok {
				return "", keyring.ErrNotFound
			}
			return value, nil
		},
		set: func(service, user, password string) error {
			mu.Lock()
			defer mu.Unlock()
			if service != "svc" {
				return errors.New("wrong service")
			}
			items[user] = password
			return nil
		},
		delete: func(service, user string) error {
			mu.Lock()
			defer mu.Unlock()
			if _, ok := items[user]; !ok {
				return keyring.ErrNotFound
			}
			delete(items, user)
			return nil
		},
	}
	ks := newKeyringStore(client, KeyStoreConfig{Service: "svc", Name: "kek"}, 0)
	if _, err := ks.Get(t.Context(), "kek"); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("Get missing = %v, want ErrKeyNotFound", err)
	}
	if err := ks.Set(t.Context(), "", []byte("secret-value")); err != nil {
		t.Fatalf("Set default name: %v", err)
	}
	got, err := ks.Get(t.Context(), "kek")
	if err != nil || string(got) != "secret-value" {
		t.Fatalf("Get = %q, %v; want secret-value", got, err)
	}
	if err := ks.Delete(t.Context(), "kek"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := ks.Delete(t.Context(), "kek"); err != nil {
		t.Fatalf("Delete missing = %v, want nil", err)
	}

	boom := errors.New("boom")
	failing := newKeyringStore(stubKeyringClient{
		get:    func(string, string) (string, error) { return "", boom },
		set:    func(string, string, string) error { return boom },
		delete: func(string, string) error { return boom },
	}, KeyStoreConfig{Service: "svc", Name: "kek"}, 0)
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

func TestKeyringStoreContextHandling(t *testing.T) {
	t.Parallel()

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	called := false
	ks := newKeyringStore(stubKeyringClient{
		get: func(string, string) (string, error) {
			called = true
			return "value", nil
		},
	}, KeyStoreConfig{Service: "svc", Name: "kek"}, time.Minute)
	if _, err := ks.Get(canceled, "kek"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Get with canceled ctx = %v, want context.Canceled", err)
	}
	if called {
		t.Fatal("keyring client called after ctx was already canceled")
	}

	ctx, cancelInFlight := context.WithCancel(t.Context())
	started := make(chan struct{})
	block := make(chan struct{})
	blocking := newKeyringStore(stubKeyringClient{
		get: func(string, string) (string, error) {
			close(started)
			<-block
			return "value", nil
		},
	}, KeyStoreConfig{Service: "svc", Name: "kek"}, time.Minute)
	done := make(chan error, 1)
	go func() {
		_, err := blocking.Get(ctx, "kek")
		done <- err
	}()
	<-started
	cancelInFlight()
	err := <-done
	close(block)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("in-flight Get = %v, want context.Canceled", err)
	}
}

func TestKeyringStoreDoesNotLeakSecretInErrors(t *testing.T) {
	t.Parallel()
	ks := newKeyringStore(stubKeyringClient{
		set: func(string, string, string) error {
			return errors.New("backend failure")
		},
	}, KeyStoreConfig{Service: "svc", Name: "kek"}, 0)
	err := ks.Set(t.Context(), "kek", []byte("sk-never-print-me"))
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "sk-never-print-me") {
		t.Fatalf("error leaked secret: %v", err)
	}
}
