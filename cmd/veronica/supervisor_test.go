package main

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

type fakeWorker struct {
	proc    *workerProc
	signals chan os.Signal
	ready   chan struct{}
	exited  chan struct{}
}

func newFakeWorker(pid int) *fakeWorker {
	ready := make(chan struct{})
	exited := make(chan struct{})
	signals := make(chan os.Signal, 4)
	return &fakeWorker{
		proc: &workerProc{
			pid:    pid,
			ready:  ready,
			exited: exited,
			signal: func(sig os.Signal) error {
				signals <- sig
				return nil
			},
		},
		signals: signals,
		ready:   ready,
		exited:  exited,
	}
}

func TestPidFileRoundTrip(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "veronica.pid")
	if err := writePidFile(path, 4321); err != nil {
		t.Fatalf("writePidFile failed: %v", err)
	}
	pid, err := readPidFile(path)
	if err != nil {
		t.Fatalf("readPidFile failed: %v", err)
	}
	if pid != 4321 {
		t.Fatalf("pid = %d, want 4321", pid)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile failed: %v", err)
	}
	if strings.TrimSpace(string(raw)) != strconv.Itoa(4321) {
		t.Fatalf("unexpected pidfile contents %q", string(raw))
	}
}

func TestPidFilePathBesideConfig(t *testing.T) {
	t.Parallel()
	cfgPath := filepath.Join(t.TempDir(), "custom.yaml")
	pidPath, err := pidFilePath(cfgPath)
	if err != nil {
		t.Fatalf("pidFilePath failed: %v", err)
	}
	if pidPath != filepath.Join(filepath.Dir(cfgPath), "veronica.pid") {
		t.Fatalf("pidPath = %q", pidPath)
	}
}

func TestPidFilePathDefaultConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	pidPath, err := pidFilePath("")
	if err != nil {
		t.Fatalf("pidFilePath failed: %v", err)
	}
	want := filepath.Join(home, ".config", "veronica", "veronica.pid")
	if pidPath != want {
		t.Fatalf("pidPath = %q, want %q", pidPath, want)
	}
}

func TestReadPidFileErrors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		content string
		write   bool
	}{
		{name: "missing"},
		{name: "empty", content: " \n", write: true},
		{name: "not a number", content: "abc", write: true},
		{name: "non positive", content: "0", write: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "veronica.pid")
			if tc.write {
				if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
					t.Fatalf("WriteFile failed: %v", err)
				}
			}
			if _, err := readPidFile(path); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestWritePidFileErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	if err := writePidFile(filepath.Join(blocker, "veronica.pid"), 1); err == nil {
		t.Fatal("expected mkdir error")
	}
	if err := writePidFile(dir, 1); err == nil {
		t.Fatal("expected write error")
	}
}

func TestResolveExecutablePath(t *testing.T) {
	t.Parallel()
	lookErr := errors.New("not found")
	absErr := errors.New("abs failed")
	cases := []struct {
		name     string
		arg0     string
		lookPath func(string) (string, error)
		abs      func(string) (string, error)
		want     string
		wantErr  bool
	}{
		{
			name:     "empty invocation path",
			arg0:     "",
			lookPath: func(string) (string, error) { return "", lookErr },
			abs:      func(p string) (string, error) { return p, nil },
			wantErr:  true,
		},
		{
			name: "bare name resolved via lookpath",
			arg0: "veronica",
			lookPath: func(name string) (string, error) {
				if name != "veronica" {
					return "", lookErr
				}
				return "/opt/homebrew/bin/veronica", nil
			},
			abs:  func(p string) (string, error) { return p, nil },
			want: "/opt/homebrew/bin/veronica",
		},
		{
			name:     "bare name not found",
			arg0:     "veronica",
			lookPath: func(string) (string, error) { return "", lookErr },
			abs:      func(p string) (string, error) { return p, nil },
			wantErr:  true,
		},
		{
			name:     "explicit path skips lookpath",
			arg0:     "/usr/local/bin/veronica",
			lookPath: func(string) (string, error) { return "", lookErr },
			abs: func(p string) (string, error) {
				if p != "/usr/local/bin/veronica" {
					return "", absErr
				}
				return "/resolved/veronica", nil
			},
			want: "/resolved/veronica",
		},
		{
			name:     "abs failure",
			arg0:     "/usr/local/bin/veronica",
			lookPath: func(string) (string, error) { return "", lookErr },
			abs:      func(string) (string, error) { return "", absErr },
			wantErr:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := resolveExecutablePath(tc.arg0, tc.lookPath, tc.abs)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveExecutablePath failed: %v", err)
			}
			if got != tc.want {
				t.Fatalf("path = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResolveWorkerExecPath(t *testing.T) {
	t.Parallel()
	path, err := resolveWorkerExecPath()
	if err != nil {
		t.Fatalf("resolveWorkerExecPath failed: %v", err)
	}
	if !filepath.IsAbs(path) {
		t.Fatalf("path = %q, want absolute path", path)
	}
}

func writeWorkerScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-worker.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatalf("write fake worker script: %v", err)
	}
	return path
}

func TestSpawnWorkerReadyAndArgs(t *testing.T) {
	t.Parallel()
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	script := writeWorkerScript(t, `dir=$(dirname "$4")
printf '%s\n' "$@" > "$dir/args"
printf '%s' "$VERONICA_READY_FD" > "$dir/fd"
echo noise >&3
echo ready >&3
exit 0
`)

	proc, err := spawnWorker(cfgPath, script)
	if err != nil {
		t.Fatalf("spawnWorker failed: %v", err)
	}
	if proc.pid <= 0 {
		t.Fatalf("pid = %d, want positive", proc.pid)
	}

	timeout := time.NewTimer(time.Second)
	defer timeout.Stop()
	select {
	case <-proc.ready:
	case <-timeout.C:
		t.Fatal("worker did not signal ready")
	}
	select {
	case <-proc.exited:
	case <-timeout.C:
		t.Fatal("worker did not exit")
	}

	argsRaw, err := os.ReadFile(filepath.Join(cfgDir, "args"))
	if err != nil {
		t.Fatalf("read args marker: %v", err)
	}
	wantArgs := "serve\n--worker\n--config\n" + cfgPath + "\n"
	if string(argsRaw) != wantArgs {
		t.Fatalf("worker args = %q, want %q", string(argsRaw), wantArgs)
	}

	fdRaw, err := os.ReadFile(filepath.Join(cfgDir, "fd"))
	if err != nil {
		t.Fatalf("read fd marker: %v", err)
	}
	if string(fdRaw) != "3" {
		t.Fatalf("%s = %q, want %q", readyFDEnv, string(fdRaw), "3")
	}
}

func TestSpawnWorkerStartError(t *testing.T) {
	t.Parallel()
	if _, err := spawnWorker("/tmp/config.yaml", filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("expected error starting missing worker binary")
	}
}

func TestRunSupervisorWritesAndRemovesPidFile(t *testing.T) {
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	script := writeWorkerScript(t, `cat "$(dirname "$4")/veronica.pid" > "$(dirname "$4")/pid-copy"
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
	if _, statErr := os.Stat(filepath.Join(cfgDir, "veronica.pid")); !os.IsNotExist(statErr) {
		t.Fatalf("pidfile was not removed: %v", statErr)
	}
}

func TestRunSupervisorDefaultConfigPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	script := writeWorkerScript(t, `cat "$(dirname "$4")/veronica.pid" > "$(dirname "$4")/pid-copy"
exit 1
`)
	oldArg0 := os.Args[0]
	os.Args[0] = script
	defer func() { os.Args[0] = oldArg0 }()

	if err := runSupervisor(""); err == nil {
		t.Fatal("expected error when initial worker exits before ready")
	}

	cfgDir := filepath.Join(home, ".config", "veronica")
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
		blocker := filepath.Join(dir, "blocker")
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatalf("WriteFile failed: %v", err)
		}
		if err := runSupervisor(filepath.Join(blocker, "config.yaml")); err == nil {
			t.Fatal("expected error for pidfile write failure")
		}
	})
}

func TestSupervisorLoopUpgradeHandsOffAfterReady(t *testing.T) {
	t.Parallel()

	oldWorker := newFakeWorker(100)
	newWorker := newFakeWorker(200)
	spawned := []*fakeWorker{oldWorker, newWorker}
	spawnCount := 0
	cfg := supervisorConfig{
		cfgPath:      "/tmp/config.yaml",
		execPath:     "/bin/veronica",
		readyTimeout: time.Second,
		drainTimeout: time.Second,
		restartDelay: 0,
		spawn: func(_, _ string) (*workerProc, error) {
			w := spawned[spawnCount]
			spawnCount++
			return w.proc, nil
		},
	}
	signals := make(chan os.Signal, 2)
	done := make(chan error, 1)
	go func() { done <- runSupervisorLoop(cfg, signals) }()

	close(oldWorker.ready)
	// Wait until old is active: send upgrade after a sync trick — send SIGUSR2 is
	// accepted only once loop is running; the buffered signal channel handles it.
	signals <- syscall.SIGUSR2

	// New worker must report ready before old receives SIGTERM.
	select {
	case sig := <-oldWorker.signals:
		t.Fatalf("old worker received %v before new worker became ready", sig)
	case <-time.After(50 * time.Millisecond):
	}
	close(newWorker.ready)

	select {
	case sig := <-oldWorker.signals:
		if sig != syscall.SIGTERM {
			t.Fatalf("old worker signal = %v, want SIGTERM", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("old worker was not asked to drain")
	}
	close(oldWorker.exited)

	// New worker is active; supervisor shutdown should signal it.
	signals <- syscall.SIGTERM
	select {
	case sig := <-newWorker.signals:
		if sig != syscall.SIGTERM {
			t.Fatalf("new worker signal = %v, want SIGTERM", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("new worker was not signaled on shutdown")
	}
	close(newWorker.exited)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runSupervisorLoop returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("supervisor loop did not finish")
	}
}

func TestSupervisorLoopFailedUpgradeKeepsOldWorker(t *testing.T) {
	t.Parallel()

	oldWorker := newFakeWorker(100)
	newWorker := newFakeWorker(200)
	spawned := []*fakeWorker{oldWorker, newWorker}
	spawnCount := 0
	cfg := supervisorConfig{
		cfgPath:      "/tmp/config.yaml",
		execPath:     "/bin/veronica",
		readyTimeout: 30 * time.Millisecond,
		drainTimeout: time.Second,
		spawn: func(_, _ string) (*workerProc, error) {
			w := spawned[spawnCount]
			spawnCount++
			return w.proc, nil
		},
	}
	signals := make(chan os.Signal, 2)
	done := make(chan error, 1)
	go func() { done <- runSupervisorLoop(cfg, signals) }()

	close(oldWorker.ready)
	signals <- syscall.SIGUSR2
	// New worker dies before ready.
	close(newWorker.exited)

	// Old worker must stay alive (no SIGTERM).
	select {
	case sig := <-oldWorker.signals:
		if sig != os.Kill {
			t.Fatalf("old worker unexpectedly signaled with %v", sig)
		}
	case <-time.After(100 * time.Millisecond):
	}

	signals <- syscall.SIGTERM
	select {
	case sig := <-oldWorker.signals:
		if sig != syscall.SIGTERM {
			t.Fatalf("old worker signal = %v, want SIGTERM", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("old worker was not signaled on shutdown")
	}
	close(oldWorker.exited)
	<-done
}

func TestSupervisorLoopRestartsCrashedWorker(t *testing.T) {
	t.Parallel()

	first := newFakeWorker(100)
	second := newFakeWorker(200)
	spawned := []*fakeWorker{first, second}
	spawnCount := 0
	spawnedCh := make(chan int, 2)
	cfg := supervisorConfig{
		cfgPath:      "/tmp/config.yaml",
		execPath:     "/bin/veronica",
		readyTimeout: time.Second,
		drainTimeout: time.Second,
		spawn: func(_, _ string) (*workerProc, error) {
			w := spawned[spawnCount]
			spawnCount++
			spawnedCh <- w.proc.pid
			return w.proc, nil
		},
	}
	signals := make(chan os.Signal, 2)
	done := make(chan error, 1)
	go func() { done <- runSupervisorLoop(cfg, signals) }()

	select {
	case pid := <-spawnedCh:
		if pid != 100 {
			t.Fatalf("initial worker pid = %d, want 100", pid)
		}
	case <-time.After(time.Second):
		t.Fatal("initial worker was not spawned")
	}
	close(first.ready)
	close(first.exited) // crash

	select {
	case pid := <-spawnedCh:
		if pid != 200 {
			t.Fatalf("replacement worker pid = %d, want 200", pid)
		}
	case <-time.After(time.Second):
		t.Fatal("replacement worker was not spawned")
	}
	close(second.ready)

	signals <- syscall.SIGTERM
	select {
	case sig := <-second.signals:
		if sig != syscall.SIGTERM {
			t.Fatalf("replacement signal = %v, want SIGTERM", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("replacement worker not signaled")
	}
	close(second.exited)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runSupervisorLoop returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("supervisor loop did not finish")
	}
}

func TestSupervisorLoopInitialWorkerFailureReturnsError(t *testing.T) {
	t.Parallel()

	failing := newFakeWorker(100)
	cfg := supervisorConfig{
		cfgPath:      "/tmp/config.yaml",
		execPath:     "/bin/veronica",
		readyTimeout: time.Second,
		drainTimeout: time.Second,
		spawn: func(_, _ string) (*workerProc, error) {
			return failing.proc, nil
		},
	}
	signals := make(chan os.Signal, 1)
	done := make(chan error, 1)
	go func() { done <- runSupervisorLoop(cfg, signals) }()
	close(failing.exited)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error from initial worker failure")
		}
	case <-time.After(time.Second):
		t.Fatal("supervisor loop did not return on initial failure")
	}
}

func TestSupervisorLoopSpawnErrorReturnsError(t *testing.T) {
	t.Parallel()

	spawnErr := errors.New("spawn failed")
	cfg := supervisorConfig{
		cfgPath:      "/tmp/config.yaml",
		execPath:     "/bin/veronica",
		readyTimeout: time.Second,
		drainTimeout: time.Second,
		spawn: func(_, _ string) (*workerProc, error) {
			return nil, spawnErr
		},
	}
	err := runSupervisorLoop(cfg, make(chan os.Signal, 1))
	if !errors.Is(err, spawnErr) {
		t.Fatalf("error = %v, want wrapped spawn error", err)
	}
}

func TestSupervisorLoopReadyTimeoutKillsWorker(t *testing.T) {
	t.Parallel()

	worker := newFakeWorker(100)
	cfg := supervisorConfig{
		cfgPath:      "/tmp/config.yaml",
		execPath:     "/bin/veronica",
		readyTimeout: 20 * time.Millisecond,
		drainTimeout: time.Second,
		spawn: func(_, _ string) (*workerProc, error) {
			return worker.proc, nil
		},
	}
	done := make(chan error, 1)
	go func() { done <- runSupervisorLoop(cfg, make(chan os.Signal, 1)) }()

	select {
	case sig := <-worker.signals:
		if sig != os.Kill {
			t.Fatalf("worker signal = %v, want os.Kill", sig)
		}
		close(worker.exited)
	case <-time.After(time.Second):
		t.Fatal("worker was not killed after ready timeout")
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected ready timeout error")
		}
	case <-time.After(time.Second):
		t.Fatal("supervisor loop did not return after ready timeout")
	}
}

func TestSupervisorLoopForcedKillOnUpgrade(t *testing.T) {
	t.Parallel()

	oldWorker := newFakeWorker(100)
	newWorker := newFakeWorker(200)
	close(oldWorker.ready)
	close(newWorker.ready)
	spawned := []*fakeWorker{oldWorker, newWorker}
	spawnCount := 0
	cfg := supervisorConfig{
		cfgPath:      "/tmp/config.yaml",
		execPath:     "/bin/veronica",
		readyTimeout: time.Second,
		drainTimeout: 25 * time.Millisecond,
		spawn: func(_, _ string) (*workerProc, error) {
			w := spawned[spawnCount]
			spawnCount++
			return w.proc, nil
		},
	}
	signals := make(chan os.Signal, 2)
	done := make(chan error, 1)
	go func() { done <- runSupervisorLoop(cfg, signals) }()

	signals <- syscall.SIGUSR2
	select {
	case sig := <-oldWorker.signals:
		if sig != syscall.SIGTERM {
			t.Fatalf("old worker signal = %v, want SIGTERM", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("old worker was not asked to drain")
	}
	select {
	case sig := <-oldWorker.signals:
		if sig != os.Kill {
			t.Fatalf("old worker signal = %v, want os.Kill", sig)
		}
		close(oldWorker.exited)
	case <-time.After(time.Second):
		t.Fatal("timed out old worker was not killed")
	}

	signals <- syscall.SIGTERM
	select {
	case sig := <-newWorker.signals:
		if sig != syscall.SIGTERM {
			t.Fatalf("new worker signal = %v, want SIGTERM", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("new worker was not signaled on shutdown")
	}
	close(newWorker.exited)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runSupervisorLoop returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("supervisor loop did not finish")
	}
}

func TestSupervisorLoopRestartFailureReturnsError(t *testing.T) {
	t.Parallel()

	first := newFakeWorker(100)
	second := newFakeWorker(200)
	spawned := []*fakeWorker{first, second}
	spawnCount := 0
	spawnedCh := make(chan int, 2)
	cfg := supervisorConfig{
		cfgPath:      "/tmp/config.yaml",
		execPath:     "/bin/veronica",
		readyTimeout: time.Second,
		drainTimeout: time.Second,
		spawn: func(_, _ string) (*workerProc, error) {
			w := spawned[spawnCount]
			spawnCount++
			spawnedCh <- w.proc.pid
			return w.proc, nil
		},
	}
	done := make(chan error, 1)
	go func() { done <- runSupervisorLoop(cfg, make(chan os.Signal, 1)) }()

	select {
	case <-spawnedCh:
	case <-time.After(time.Second):
		t.Fatal("initial worker was not spawned")
	}
	close(first.ready)
	close(first.exited)
	select {
	case pid := <-spawnedCh:
		if pid != 200 {
			t.Fatalf("replacement worker pid = %d, want 200", pid)
		}
	case <-time.After(time.Second):
		t.Fatal("replacement worker was not spawned")
	}
	close(second.exited)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error when replacement worker fails")
		}
	case <-time.After(time.Second):
		t.Fatal("supervisor loop did not return after replacement failure")
	}
}

func TestSupervisorLoopRestartDelay(t *testing.T) {
	t.Parallel()

	first := newFakeWorker(100)
	second := newFakeWorker(200)
	spawned := []*fakeWorker{first, second}
	spawnCount := 0
	spawnedCh := make(chan int, 2)
	cfg := supervisorConfig{
		cfgPath:      "/tmp/config.yaml",
		execPath:     "/bin/veronica",
		readyTimeout: time.Second,
		drainTimeout: time.Second,
		restartDelay: 20 * time.Millisecond,
		spawn: func(_, _ string) (*workerProc, error) {
			w := spawned[spawnCount]
			spawnCount++
			spawnedCh <- w.proc.pid
			return w.proc, nil
		},
	}
	signals := make(chan os.Signal, 2)
	done := make(chan error, 1)
	go func() { done <- runSupervisorLoop(cfg, signals) }()

	select {
	case <-spawnedCh:
	case <-time.After(time.Second):
		t.Fatal("initial worker was not spawned")
	}
	close(first.ready)
	close(first.exited)
	select {
	case pid := <-spawnedCh:
		if pid != 200 {
			t.Fatalf("replacement worker pid = %d, want 200", pid)
		}
	case <-time.After(time.Second):
		t.Fatal("replacement worker was not spawned")
	}
	close(second.ready)
	signals <- syscall.SIGTERM
	select {
	case sig := <-second.signals:
		if sig != syscall.SIGTERM {
			t.Fatalf("replacement signal = %v, want SIGTERM", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("replacement worker not signaled")
	}
	close(second.exited)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runSupervisorLoop returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("supervisor loop did not finish")
	}
}

func TestSupervisorLoopIgnoresUnknownSignal(t *testing.T) {
	t.Parallel()

	worker := newFakeWorker(100)
	close(worker.ready)
	cfg := supervisorConfig{
		cfgPath:      "/tmp/config.yaml",
		execPath:     "/bin/veronica",
		readyTimeout: time.Second,
		drainTimeout: time.Second,
		spawn: func(_, _ string) (*workerProc, error) {
			return worker.proc, nil
		},
	}
	signals := make(chan os.Signal, 2)
	done := make(chan error, 1)
	go func() { done <- runSupervisorLoop(cfg, signals) }()

	signals <- syscall.SIGHUP
	signals <- syscall.SIGTERM
	select {
	case sig := <-worker.signals:
		if sig != syscall.SIGTERM {
			t.Fatalf("worker signal = %v, want SIGTERM", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("worker was not signaled on shutdown")
	}
	close(worker.exited)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runSupervisorLoop returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("supervisor loop did not finish")
	}
}
