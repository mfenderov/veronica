package secret

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestKeyringStoreEntryLockPath(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("HOME", cache)
	t.Setenv("XDG_CACHE_HOME", cache)

	first := newKeyringStore(stubKeyringClient{}, KeyStoreConfig{Service: "svc-a", Name: "kek"}.withDefaults(), 0)
	path, err := first.EntryLockPath()
	if err != nil {
		t.Fatalf("keyringStore.EntryLockPath: %v", err)
	}
	same := newKeyringStore(stubKeyringClient{}, KeyStoreConfig{Service: "svc-a", Name: "other"}.withDefaults(), 0)
	samePath, err := same.EntryLockPath()
	if err != nil || samePath != path {
		t.Fatalf("same service kek entry lock = (%q, %v), want %q", samePath, err, path)
	}
	other := newKeyringStore(stubKeyringClient{}, KeyStoreConfig{Service: "svc-b", Name: "kek"}.withDefaults(), 0)
	otherPath, err := other.EntryLockPath()
	if err != nil {
		t.Fatalf("keyringStore other EntryLockPath: %v", err)
	}
	if otherPath == path {
		t.Fatalf("distinct keyring services share lock path %q", path)
	}
}

func TestSharedEntryLockPath(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("HOME", cache)
	t.Setenv("XDG_CACHE_HOME", cache)

	path, err := sharedEntryLockPath("svc")
	if err != nil {
		t.Fatalf("sharedEntryLockPath: %v", err)
	}
	if !strings.HasPrefix(path, cache) || filepath.Ext(path) != ".lock" {
		t.Fatalf("lock path = %q, want path under cache with .lock suffix", path)
	}
	info, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatalf("stat lock dir: %v", err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("lock dir mode = %o, want 700", info.Mode().Perm())
	}
	again, err := sharedEntryLockPath("svc")
	if err != nil || again != path {
		t.Fatalf("sharedEntryLockPath repeat = (%q, %v), want %q", again, err, path)
	}
	other, err := sharedEntryLockPath("other-svc")
	if err != nil {
		t.Fatalf("sharedEntryLockPath other: %v", err)
	}
	if other == path {
		t.Fatalf("distinct service entries share lock path %q", path)
	}
}
