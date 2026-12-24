package mcpapp

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/supervisor"
)

func writeWorkerScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-worker.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatalf("write fake worker script: %v", err)
	}
	return path
}

func writeSupervisorConfig(t *testing.T, path, addr string) {
	t.Helper()
	content := fmt.Sprintf("server:\n  addr: %s\n  oauth_callback_addr: 127.0.0.1:0\n", addr)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("create config dir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write supervisor config: %v", err)
	}
}

func waitClosedCh(t *testing.T, ch <-chan struct{}, timeout time.Duration, msg string) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
		t.Fatal(msg)
	}
}

func TestRunSupervisorRejectsSecondInstance(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	pidPath, err := supervisor.PidFilePath(cfgPath, "veronica.pid")
	if err != nil {
		t.Fatalf("PidFilePath failed: %v", err)
	}
	holder, err := supervisor.AcquirePidLock(pidPath)
	if err != nil {
		t.Fatalf("AcquirePidLock failed: %v", err)
	}
	t.Cleanup(func() { _ = holder.Release() })
	if err := holder.WritePID(4242); err != nil {
		t.Fatalf("WritePID failed: %v", err)
	}
	marker := filepath.Join(dir, "spawned")
	script := writeWorkerScript(t, `touch "`+marker+`"
exit 0
`)
	oldArg0 := os.Args[0]
	os.Args[0] = script
	defer func() { os.Args[0] = oldArg0 }()

	err = runSupervisor(cfgPath)
	if err == nil || !strings.Contains(err.Error(), "another supervisor is already running (pid 4242)") {
		t.Fatalf("runSupervisor error = %v, want already-running pid message", err)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("worker was spawned despite held pidfile lock: %v", statErr)
	}
}

func TestRunSupervisorWritesAndRemovesPidFile(t *testing.T) {
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	writeSupervisorConfig(t, cfgPath, "127.0.0.1:0")
	script := writeWorkerScript(t, `cat "$(dirname "$4")/veronica.pid" > "$(dirname "$4")/pid-copy"
printf '%s' "$VERONICA_LISTENER_FD" > "$(dirname "$4")/listener-fd"
exit 1
`)
	oldArg0 := os.Args[0]
	os.Args[0] = script
	defer func() { os.Args[0] = oldArg0 }()

	if err := runSupervisor(cfgPath); err == nil {
		t.Fatal("expected error when initial worker exits before ready")
	}

	raw, err := os.ReadFile(filepath.Join(cfgDir, "pid-copy"))
	if err != nil {
		t.Fatalf("read pid copy: %v", err)
	}
	if string(raw) != strconv.Itoa(os.Getpid()) {
		t.Fatalf("pidfile contents = %q, want %q", string(raw), strconv.Itoa(os.Getpid()))
	}
	listenerFDRaw, err := os.ReadFile(filepath.Join(cfgDir, "listener-fd"))
	if err != nil {
		t.Fatalf("read listener fd: %v", err)
	}
	if string(listenerFDRaw) != "4" {
		t.Fatalf("%s = %q, want %q", supervisor.ListenerFDEnv, string(listenerFDRaw), "4")
	}
	if _, statErr := os.Stat(filepath.Join(cfgDir, "veronica.pid")); !os.IsNotExist(statErr) {
		t.Fatalf("pidfile was not removed: %v", statErr)
	}
}

func TestRunSupervisorDefaultConfigPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgDir := filepath.Join(home, ".config", "veronica")
	writeSupervisorConfig(t, filepath.Join(cfgDir, "config.yaml"), "127.0.0.1:0")
	script := writeWorkerScript(t, `cat "$(dirname "$4")/veronica.pid" > "$(dirname "$4")/pid-copy"
exit 1
`)
	oldArg0 := os.Args[0]
	os.Args[0] = script
	defer func() { os.Args[0] = oldArg0 }()

	if err := runSupervisor(""); err == nil {
		t.Fatal("expected error when initial worker exits before ready")
	}

	raw, err := os.ReadFile(filepath.Join(cfgDir, "pid-copy"))
	if err != nil {
		t.Fatalf("read pid copy: %v", err)
	}
	if string(raw) != strconv.Itoa(os.Getpid()) {
		t.Fatalf("pidfile contents = %q, want %q", string(raw), strconv.Itoa(os.Getpid()))
	}
	if _, statErr := os.Stat(filepath.Join(cfgDir, "veronica.pid")); !os.IsNotExist(statErr) {
		t.Fatalf("pidfile was not removed: %v", statErr)
	}
}

func TestRunSupervisorErrorsBeforeLoop(t *testing.T) {
	t.Run("unresolvable executable", func(t *testing.T) {
		oldArg0 := os.Args[0]
		os.Args[0] = ""
		defer func() { os.Args[0] = oldArg0 }()

		if err := runSupervisor(filepath.Join(t.TempDir(), "config.yaml")); err == nil {
			t.Fatal("expected error for empty invocation path")
		}
	})
	t.Run("pidfile write failure", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "config.yaml")
		writeSupervisorConfig(t, cfgPath, "127.0.0.1:0")
		if err := os.Mkdir(filepath.Join(dir, "veronica.pid"), 0o700); err != nil {
			t.Fatalf("create pidfile directory: %v", err)
		}
		if err := runSupervisor(cfgPath); err == nil {
			t.Fatal("expected error for pidfile write failure")
		}
	})
	t.Run("config load failure", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(cfgPath, []byte("server: [\n"), 0o600); err != nil {
			t.Fatalf("write invalid config: %v", err)
		}
		err := runSupervisor(cfgPath)
		if err == nil || !strings.Contains(err.Error(), "failed to load config") {
			t.Fatalf("runSupervisor error = %v, want config load error", err)
		}
	})
	t.Run("listen failure", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		writeSupervisorConfig(t, cfgPath, "invalid-addr")
		err := runSupervisor(cfgPath)
		if err == nil || !strings.Contains(err.Error(), "failed to listen") {
			t.Fatalf("runSupervisor error = %v, want listen error", err)
		}
	})
}
