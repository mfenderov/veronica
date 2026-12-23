package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestRunUpgradeSignalsSupervisor(t *testing.T) {
	t.Parallel()

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	pidPath, err := pidFilePath(cfgPath)
	if err != nil {
		t.Fatalf("pidFilePath failed: %v", err)
	}
	if err := writePidFile(pidPath, 4242); err != nil {
		t.Fatalf("writePidFile failed: %v", err)
	}

	var gotPID int
	var gotSig os.Signal
	var out bytes.Buffer
	err = runUpgrade(cfgPath, func(pid int, sig os.Signal) error {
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

func TestRunUpgradeErrors(t *testing.T) {
	t.Parallel()

	cfgPath := filepath.Join(t.TempDir(), "missing", "config.yaml")
	if err := runUpgrade(cfgPath, func(int, os.Signal) error { return nil }, &bytes.Buffer{}); err == nil {
		t.Fatal("expected error for missing pidfile")
	}

	badDir := t.TempDir()
	badCfg := filepath.Join(badDir, "config.yaml")
	pidPath, _ := pidFilePath(badCfg)
	if err := os.WriteFile(pidPath, []byte("not-a-pid"), 0o600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	if err := runUpgrade(badCfg, func(int, os.Signal) error { return nil }, &bytes.Buffer{}); err == nil {
		t.Fatal("expected error for invalid pidfile")
	}

	goodDir := t.TempDir()
	goodCfg := filepath.Join(goodDir, "config.yaml")
	goodPid, _ := pidFilePath(goodCfg)
	if err := writePidFile(goodPid, 999); err != nil {
		t.Fatalf("writePidFile failed: %v", err)
	}
	if err := runUpgrade(goodCfg, func(int, os.Signal) error { return errors.New("denied") }, &bytes.Buffer{}); err == nil {
		t.Fatal("expected signal error to propagate")
	}
}

func TestUpgradeCmdHasConfigFlag(t *testing.T) {
	t.Parallel()
	cmd := newUpgradeCmd()
	if cmd.Flag("config") == nil {
		t.Fatal("expected --config flag on upgrade command")
	}
}
