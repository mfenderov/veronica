package supervisor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	pidLockRetryWindow = 100 * time.Millisecond
	pidLockRetryDelay  = 5 * time.Millisecond
)

// PidLock holds an exclusive flock on the supervisor pidfile for the lifetime
// of the supervisor. The kernel releases the lock automatically if the process
// dies, so a held lock means a live supervisor owns the pidfile and stale
// pidfiles can be detected without trusting the recorded PID.
type PidLock struct {
	file *os.File
	path string
}

// PidFilePath returns the pidfile path beside the resolved config file path.
func PidFilePath(configPath, pidFileName string) (string, error) {
	if configPath == "" {
		configPath = defaultConfigPath()
	}
	absPath, err := filepath.Abs(configPath)
	if err != nil {
		return "", fmt.Errorf("resolve config path: %w", err)
	}
	return filepath.Join(filepath.Dir(absPath), pidFileName), nil
}

func defaultConfigPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "veronica", "config.yaml")
}

// AcquirePidLock creates and exclusively locks the pidfile at path.
func AcquirePidLock(path string) (*PidLock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create pidfile directory: %w", err)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open pidfile: %w", err)
	}
	if err := flockExclusiveRetry(f, pidLockRetryWindow); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, pidLockHeldError(path)
		}
		return nil, fmt.Errorf("lock pidfile: %w", err)
	}
	return &PidLock{file: f, path: path}, nil
}

// flockExclusiveRetry acquires an exclusive flock, retrying briefly on
// contention. A concurrent upgrade probe holds a short-lived shared lock; a
// live supervisor holds the exclusive lock for its lifetime, so a real
// instance is still reported after the retry window.
func flockExclusiveRetry(f *os.File, window time.Duration) error {
	deadline := time.Now().Add(window)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
		if time.Now().After(deadline) {
			return err
		}
		time.Sleep(pidLockRetryDelay)
	}
}

func pidLockHeldError(path string) error {
	if pid, err := ReadPID(path); err == nil {
		return fmt.Errorf("another supervisor is already running (pid %d)", pid)
	}
	return errors.New("another supervisor is already running")
}

// WritePID truncates the locked pidfile and writes pid to it.
func (l *PidLock) WritePID(pid int) error {
	if err := l.file.Truncate(0); err != nil {
		return fmt.Errorf("truncate pidfile: %w", err)
	}
	if _, err := l.file.WriteAt([]byte(strconv.Itoa(pid)), 0); err != nil {
		return fmt.Errorf("write pidfile: %w", err)
	}
	return nil
}

// Release removes the pidfile while still holding the lock, then unlocks and
// closes it.
func (l *PidLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	// Remove the path while still holding the lock so a new supervisor that
	// acquires the path after unlink cannot have its pidfile removed by us.
	removeErr := os.Remove(l.path)
	unlockErr := syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	closeErr := l.file.Close()
	l.file = nil
	return errors.Join(removeErr, unlockErr, closeErr)
}

// PidLockHeld reports whether a live supervisor currently holds the pidfile
// lock. It opens the existing pidfile without creating it and probes with a
// shared lock so concurrent probes do not block each other; the supervisor's
// exclusive lock still conflicts. AcquirePidLock retries this brief probe.
func PidLockHeld(path string) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open pidfile: %w", err)
	}
	defer func() { _ = f.Close() }()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("probe pidfile lock: %w", err)
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false, nil
}

// ReadPID reads and validates the positive process ID stored in path.
func ReadPID(path string) (int, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("read pidfile: %w", err)
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return 0, fmt.Errorf("pidfile %s is empty", path)
	}
	pid, err := strconv.Atoi(trimmed)
	if err != nil {
		return 0, fmt.Errorf("invalid pid in %s: %w", path, err)
	}
	if pid <= 0 {
		return 0, fmt.Errorf("invalid pid %d in %s", pid, path)
	}
	return pid, nil
}
