package llmcli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/mfenderov/veronica/internal/llmstore"
)

const (
	workerLockFileMode = 0o600
	workerLockDirMode  = 0o700
)

type workerLock struct {
	file *os.File
	once sync.Once
	err  error
}

func acquireWorkerLock(path string) (*workerLock, error) {
	file, err := openWorkerLockFile(path)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("llmcli: acquire worker lock %s: %w", path, err)
	}
	return &workerLock{file: file}, nil
}

func acquireExclusiveWorkerLock(path string) (*workerLock, error) {
	file, err := openWorkerLockFile(path)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, fmt.Errorf("llmcli: database is in use by a running LLM worker (%s)", path)
		}
		return nil, fmt.Errorf("llmcli: acquire exclusive worker lock %s: %w", path, err)
	}
	return &workerLock{file: file}, nil
}

func openWorkerLockFile(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), workerLockDirMode); err != nil {
		return nil, fmt.Errorf("llmcli: create worker lock directory: %w", err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, workerLockFileMode)
	if err != nil {
		return nil, fmt.Errorf("llmcli: open worker lock %s: %w", path, err)
	}
	if err := file.Chmod(workerLockFileMode); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("llmcli: chmod worker lock %s: %w", path, err)
	}
	return file, nil
}

// TryExclusive attempts a non-blocking upgrade to an exclusive flock.
func (l *workerLock) TryExclusive() bool {
	if l == nil || l.file == nil {
		return false
	}
	return syscall.Flock(int(l.file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil
}

// Release unlocks and closes the locked file once.
func (l *workerLock) Release() error {
	if l == nil {
		return nil
	}
	l.once.Do(func() {
		l.err = l.close()
	})
	return l.err
}

func (l *workerLock) close() error {
	if l.file == nil {
		return nil
	}
	unlockErr := syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	closeErr := l.file.Close()
	if unlockErr != nil {
		unlockErr = fmt.Errorf("llmcli: release worker lock: %w", unlockErr)
	}
	if closeErr != nil {
		closeErr = fmt.Errorf("llmcli: close worker lock file: %w", closeErr)
	}
	return errors.Join(unlockErr, closeErr)
}

func checkpointIfExclusive(ctx context.Context, lock *workerLock, store *llmstore.Store) bool {
	if lock == nil || store == nil || !lock.TryExclusive() {
		return false
	}
	if err := store.CheckpointTruncate(ctx); err != nil {
		slog.Warn("llm checkpoint truncate failed", "error", err)
	}
	return true
}
