package llmcli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWorkerLockSharedCoexistenceAndExclusiveUpgrade(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "llm.db.worker.lock")
	first, err := acquireWorkerLock(path)
	if err != nil {
		t.Fatalf("acquire first: %v", err)
	}
	t.Cleanup(func() { _ = first.Release() })
	second, err := acquireWorkerLock(path)
	if err != nil {
		t.Fatalf("acquire second shared lock: %v", err)
	}
	t.Cleanup(func() { _ = second.Release() })

	if first.TryExclusive() {
		t.Fatal("TryExclusive succeeded while second shared holder open")
	}
	if err := second.Release(); err != nil {
		t.Fatalf("release second: %v", err)
	}
	if err := second.Release(); err != nil {
		t.Fatalf("release second again: %v", err)
	}
	if !first.TryExclusive() {
		t.Fatal("TryExclusive failed after second shared holder released")
	}
	if _, err := acquireWorkerLock(path); err == nil {
		t.Fatal("acquire shared lock succeeded while exclusive lock held")
	}
	if err := first.Release(); err != nil {
		t.Fatalf("release first: %v", err)
	}
	if err := first.Release(); err != nil {
		t.Fatalf("release first again: %v", err)
	}
	third, err := acquireWorkerLock(path)
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	if !third.TryExclusive() {
		t.Fatal("TryExclusive failed after all locks released")
	}
	if err := third.Release(); err != nil {
		t.Fatalf("release third: %v", err)
	}
}

func TestWorkerLockFileMode0600(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "nested")
	lockPath := filepath.Join(dir, "llm.db.worker.lock")
	lock, err := acquireWorkerLock(lockPath)
	if err != nil {
		t.Fatalf("acquireWorkerLock: %v", err)
	}
	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat lock dir: %v", err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Errorf("lock dir mode = %o, want 700", dirInfo.Mode().Perm())
	}
	info, err := os.Stat(lockPath)
	if err != nil {
		t.Fatalf("stat lock: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("lock mode = %o, want 600", info.Mode().Perm())
	}
	if err := lock.Release(); err != nil {
		t.Fatalf("release lock: %v", err)
	}
	if err := os.Chmod(lockPath, 0o644); err != nil {
		t.Fatalf("chmod loose: %v", err)
	}
	relocked, err := acquireWorkerLock(lockPath)
	if err != nil {
		t.Fatalf("re-acquire worker lock: %v", err)
	}
	defer func() { _ = relocked.Release() }()
	info, err = os.Stat(lockPath)
	if err != nil {
		t.Fatalf("stat re-acquired lock: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("re-acquired lock mode = %o, want 600", info.Mode().Perm())
	}
}

func TestWorkerLockAcquireErrorsAndNilGuards(t *testing.T) {
	t.Parallel()
	if _, err := acquireWorkerLock(t.TempDir()); err == nil {
		t.Fatal("acquireWorkerLock on directory = nil, want error")
	}
	var nilLock *workerLock
	if nilLock.TryExclusive() {
		t.Fatal("nil lock TryExclusive = true, want false")
	}
	if err := nilLock.Release(); err != nil {
		t.Fatalf("nil lock Release = %v, want nil", err)
	}
	if err := (&workerLock{}).Release(); err != nil {
		t.Fatalf("empty lock Release = %v, want nil", err)
	}
}

func TestCheckpointIfExclusiveGuards(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "llm.db.worker.lock")
	lock, err := acquireWorkerLock(lockPath)
	if err != nil {
		t.Fatalf("acquireWorkerLock: %v", err)
	}
	defer func() { _ = lock.Release() }()
	if checkpointIfExclusive(t.Context(), nil, nil) {
		t.Fatal("checkpointIfExclusive(nil, nil) = true, want false")
	}
	if checkpointIfExclusive(t.Context(), lock, nil) {
		t.Fatal("checkpointIfExclusive(nil store) = true, want false")
	}
	store, err := openStore(t.Context(), runtimeTestOpts(t, dir))
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if !checkpointIfExclusive(t.Context(), lock, store) {
		t.Fatal("checkpointIfExclusive(closed store) = false, want true after exclusive upgrade")
	}
}
