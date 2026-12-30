package llmstore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/secret"
)

type entryPathErrKeyStore struct {
	err error
}

func (entryPathErrKeyStore) Get(context.Context, string) ([]byte, error) {
	return nil, secret.ErrKeyNotFound
}

func (entryPathErrKeyStore) Set(context.Context, string, []byte) error { return nil }

func (entryPathErrKeyStore) Delete(context.Context, string) error { return nil }

func (s entryPathErrKeyStore) EntryLockPath() (string, error) { return "", s.err }

func TestAcquireInitLockHonorsContextCancellation(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "llm.db")
	holder, err := acquireInitLock(t.Context(), dbPath, failingKeyStore{})
	if err != nil {
		t.Fatalf("acquireInitLock holder: %v", err)
	}
	t.Cleanup(func() { _ = holder.release() })

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := acquireInitLock(ctx, dbPath, failingKeyStore{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("acquireInitLock canceled error = %v, want context.DeadlineExceeded", err)
	}
}

func TestAcquireInitLockReleasesDirLockOnEntryPathError(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "llm.db")
	ks := entryPathErrKeyStore{err: errors.New("cache unavailable")}
	if _, err := acquireInitLock(t.Context(), dbPath, ks); err == nil {
		t.Fatal("acquireInitLock with entry path error succeeded")
	}
	lock, err := acquireInitLock(t.Context(), dbPath, failingKeyStore{})
	if err != nil {
		t.Fatalf("directory lock still held after entry path error: %v", err)
	}
	if err := lock.release(); err != nil {
		t.Fatalf("release directory lock: %v", err)
	}
}

func TestAcquireInitLockReleasesDirLockOnEntryLockError(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "llm.db")
	entryPath := filepath.Join(t.TempDir(), "entry.lock")
	if err := os.Mkdir(entryPath, 0o700); err != nil {
		t.Fatal(err)
	}
	ks := newGatedKeyStore()
	ks.entryLockPath = entryPath
	if _, err := acquireInitLock(t.Context(), dbPath, ks); err == nil {
		t.Fatal("acquireInitLock with directory entry lock succeeded")
	}
	lock, err := acquireInitLock(t.Context(), dbPath, failingKeyStore{})
	if err != nil {
		t.Fatalf("directory lock still held after entry lock error: %v", err)
	}
	if err := lock.release(); err != nil {
		t.Fatalf("release directory lock: %v", err)
	}
}
