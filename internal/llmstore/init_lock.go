package llmstore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/mfenderov/veronica/internal/secret"
)

const (
	initLockFilename   = ".llm-init.lock"
	initLockMode       = 0o600
	initLockDirMode    = 0o700
	initLockRetryDelay = 5 * time.Millisecond
)

type initLock struct {
	files []*os.File
}

// acquireInitLock serializes first-time store initialization for the database
// directory and, when the keystore exposes one, for the shared keystore entry.
func acquireInitLock(ctx context.Context, dbPath string, ks secret.KeyStore) (*initLock, error) {
	dirFile, err := acquireLockFile(ctx, filepath.Join(filepath.Dir(dbPath), initLockFilename))
	if err != nil {
		return nil, err
	}
	lock := &initLock{files: []*os.File{dirFile}}
	locker, ok := ks.(secret.EntryLocker)
	if !ok {
		return lock, nil
	}
	entryPath, err := locker.EntryLockPath()
	if err != nil {
		_ = lock.release()
		return nil, fmt.Errorf("llmstore: resolve keystore lock: %w", err)
	}
	if entryPath == "" {
		return lock, nil
	}
	entryFile, err := acquireLockFile(ctx, entryPath)
	if err != nil {
		_ = lock.release()
		return nil, err
	}
	lock.files = append(lock.files, entryFile)
	return lock, nil
}

func acquireLockFile(ctx context.Context, lockPath string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), initLockDirMode); err != nil {
		return nil, fmt.Errorf("llmstore: create init lock directory: %w", err)
	}
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, initLockMode)
	if err != nil {
		return nil, fmt.Errorf("llmstore: open init lock %s: %w", lockPath, err)
	}
	if err := file.Chmod(initLockMode); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("llmstore: chmod init lock %s: %w", lockPath, err)
	}
	if err := waitInitLock(ctx, file, lockPath); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

func waitInitLock(ctx context.Context, file *os.File, lockPath string) error {
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return fmt.Errorf("llmstore: acquire init lock %s: %w", lockPath, err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("llmstore: wait for init lock %s: %w", lockPath, ctx.Err())
		case <-time.After(initLockRetryDelay):
		}
	}
}

func (l *initLock) release() error {
	var errs []error
	for i := len(l.files) - 1; i >= 0; i-- {
		file := l.files[i]
		if err := syscall.Flock(int(file.Fd()), syscall.LOCK_UN); err != nil {
			errs = append(errs, fmt.Errorf("llmstore: release init lock: %w", err))
		}
		if err := file.Close(); err != nil {
			errs = append(errs, fmt.Errorf("llmstore: close init lock: %w", err))
		}
	}
	return errors.Join(errs...)
}
