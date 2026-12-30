package mcpapp

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/mfenderov/veronica/internal/supervisor"
)

func holdPidLock(t *testing.T, cfgPath string, pid int) {
	t.Helper()
	pidPath, err := supervisor.PidFilePath(cfgPath, "veronica.pid")
	if err != nil {
		t.Fatalf("PidFilePath failed: %v", err)
	}
	lock, err := supervisor.AcquirePidLock(pidPath)
	if err != nil {
		t.Fatalf("AcquirePidLock failed: %v", err)
	}
	t.Cleanup(func() { _ = lock.Release() })
	if err := lock.WritePID(pid); err != nil {
		t.Fatalf("WritePID failed: %v", err)
	}
}

func TestRunUpgradeSignalsSupervisor(t *testing.T) {
	t.Parallel()

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	holdPidLock(t, cfgPath, 4242)

	var gotPID int
	var gotSig os.Signal
	var out bytes.Buffer
	err := runUpgrade(cfgPath, func(pid int, sig os.Signal) error {
		gotPID = pid
		gotSig = sig
		return nil
	}, &out)
	if err != nil {
		t.Fatalf("runUpgrade failed: %v", err)
	}
	if gotPID != 4242 || gotSig != syscall.SIGUSR2 {
		t.Fatalf("signaled pid=%d sig=%v, want 4242 SIGUSR2", gotPID, gotSig)
	}
	if !strings.Contains(out.String(), "4242") {
		t.Fatalf("output %q does not mention pid", out.String())
	}
}

func TestRunUpgradeMissingOrStalePidfileReturnsMigrationHint(t *testing.T) {
	t.Parallel()

	t.Run("missing pidfile", func(t *testing.T) {
		t.Parallel()
		cfgPath := filepath.Join(t.TempDir(), "missing", "config.yaml")
		assertUpgradeHintError(t, cfgPath)
	})
	t.Run("stale pidfile without held lock", func(t *testing.T) {
		t.Parallel()
		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		pidPath, err := supervisor.PidFilePath(cfgPath, "veronica.pid")
		if err != nil {
			t.Fatalf("PidFilePath failed: %v", err)
		}
		if err := os.WriteFile(pidPath, []byte("4242"), 0o600); err != nil {
			t.Fatalf("WriteFile failed: %v", err)
		}
		assertUpgradeHintError(t, cfgPath)
	})
	t.Run("pidfile path is a directory", func(t *testing.T) {
		t.Parallel()
		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		pidPath, err := supervisor.PidFilePath(cfgPath, "veronica.pid")
		if err != nil {
			t.Fatalf("PidFilePath failed: %v", err)
		}
		if err := os.Mkdir(pidPath, 0o700); err != nil {
			t.Fatalf("Mkdir failed: %v", err)
		}
		assertUpgradeHintError(t, cfgPath)
	})
}

func assertUpgradeHintError(t *testing.T, cfgPath string) {
	t.Helper()
	signaled := false
	err := runUpgrade(cfgPath, func(int, os.Signal) error {
		signaled = true
		return nil
	}, &bytes.Buffer{})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "restart the service once to migrate") {
		t.Fatalf("error = %q, want migration hint", err)
	}
	if signaled {
		t.Fatal("did not expect signal to be sent")
	}
}

func TestRunUpgradeErrors(t *testing.T) {
	t.Parallel()

	t.Run("invalid pidfile under held lock", func(t *testing.T) {
		t.Parallel()
		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		pidPath, err := supervisor.PidFilePath(cfgPath, "veronica.pid")
		if err != nil {
			t.Fatalf("PidFilePath failed: %v", err)
		}
		if err := os.WriteFile(pidPath, []byte("not-a-pid"), 0o600); err != nil {
			t.Fatalf("WriteFile failed: %v", err)
		}
		lock, err := supervisor.AcquirePidLock(pidPath)
		if err != nil {
			t.Fatalf("AcquirePidLock failed: %v", err)
		}
		defer func() { _ = lock.Release() }()
		signaled := false
		err = runUpgrade(cfgPath, func(int, os.Signal) error {
			signaled = true
			return nil
		}, &bytes.Buffer{})
		if err == nil {
			t.Fatal("expected error")
		}
		if strings.Contains(err.Error(), "no running supervisor found") {
			t.Fatalf("error = %q, must not claim no supervisor is running", err)
		}
		if !strings.Contains(err.Error(), "pidfile") {
			t.Fatalf("error = %q, want invalid pidfile message", err)
		}
		if signaled {
			t.Fatal("did not expect signal to be sent")
		}
	})

	t.Run("signal error propagates", func(t *testing.T) {
		t.Parallel()
		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		holdPidLock(t, cfgPath, 999)
		sendErr := errors.New("denied")
		err := runUpgrade(cfgPath, func(pid int, sig os.Signal) error {
			if pid != 999 || sig != syscall.SIGUSR2 {
				t.Fatalf("signal called with pid=%d sig=%v, want 999 SIGUSR2", pid, sig)
			}
			return sendErr
		}, &bytes.Buffer{})
		if !errors.Is(err, sendErr) {
			t.Fatalf("error = %v, want wrapped send error", err)
		}
	})
}

func TestUpgradeCmdHasConfigFlag(t *testing.T) {
	t.Parallel()
	cmd := NewUpgradeCmd()
	if cmd.Flag("config") == nil {
		t.Fatal("expected --config flag on upgrade command")
	}
}
