package supervisor

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

type fakeWorker struct {
	proc    *WorkerProc
	signals chan os.Signal
	ready   chan struct{}
	exited  chan struct{}
}

func newFakeWorker(pid int) *fakeWorker {
	ready := make(chan struct{})
	exited := make(chan struct{})
	signals := make(chan os.Signal, 4)
	return &fakeWorker{
		proc: &WorkerProc{
			PID:    pid,
			Ready:  ready,
			Exited: exited,
			Signal: func(sig os.Signal) error {
				signals <- sig
				return nil
			},
		},
		signals: signals,
		ready:   ready,
		exited:  exited,
	}
}

func TestPidLockWriteReadRelease(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "veronica.pid")
	lock, err := AcquirePidLock(path)
	if err != nil {
		t.Fatalf("AcquirePidLock failed: %v", err)
	}
	if err := lock.WritePID(4321); err != nil {
		t.Fatalf("WritePID failed: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat failed: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("pidfile mode = %o, want 600", info.Mode().Perm())
	}
	pid, err := ReadPID(path)
	if err != nil {
		t.Fatalf("ReadPID failed: %v", err)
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
	if err := lock.Release(); err != nil {
		t.Fatalf("Release failed: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected pidfile removed on release, stat err: %v", err)
	}
}

func TestPidLockExclusiveAndReacquirable(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "veronica.pid")
	first, err := AcquirePidLock(path)
	if err != nil {
		t.Fatalf("first AcquirePidLock failed: %v", err)
	}
	if err := first.WritePID(4242); err != nil {
		t.Fatalf("WritePID failed: %v", err)
	}
	second, err := AcquirePidLock(path)
	if err == nil {
		_ = second.Release()
		t.Fatal("expected second AcquirePidLock to fail while held")
	}
	if !strings.Contains(err.Error(), "another supervisor is already running (pid 4242)") {
		t.Fatalf("error = %q, want running pid message", err)
	}
	if err := first.Release(); err != nil {
		t.Fatalf("Release failed: %v", err)
	}
	third, err := AcquirePidLock(path)
	if err != nil {
		t.Fatalf("AcquirePidLock after release failed: %v", err)
	}
	if err := third.Release(); err != nil {
		t.Fatalf("third Release failed: %v", err)
	}
}

func TestAcquirePidLockRetriesBriefProbeContention(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "veronica.pid")
	holder, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatalf("OpenFile failed: %v", err)
	}
	fd := int(holder.Fd())
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("holder flock failed: %v", err)
	}
	unlocked := make(chan struct{})
	go func() {
		defer close(unlocked)
		timer := time.NewTimer(20 * time.Millisecond)
		<-timer.C
		_ = syscall.Flock(fd, syscall.LOCK_UN)
		_ = holder.Close()
	}()
	lock, err := AcquirePidLock(path)
	if err != nil {
		t.Fatalf("AcquirePidLock during brief probe contention failed: %v", err)
	}
	<-unlocked
	if err := lock.Release(); err != nil {
		t.Fatalf("Release failed: %v", err)
	}
}

func TestPidLockHeldRequiresValidPIDForMessage(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "veronica.pid")
	if err := os.WriteFile(path, []byte("not-a-pid"), 0o600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	holder, err := AcquirePidLock(path)
	if err != nil {
		t.Fatalf("AcquirePidLock failed: %v", err)
	}
	defer func() { _ = holder.Release() }()
	if _, err := AcquirePidLock(path); err == nil || err.Error() != "another supervisor is already running" {
		t.Fatalf("error = %v, want plain already-running error", err)
	}
}

func TestPidFilePathBesideConfig(t *testing.T) {
	t.Parallel()
	cfgPath := filepath.Join(t.TempDir(), "custom.yaml")
	pidPath, err := PidFilePath(cfgPath, "veronica.pid")
	if err != nil {
		t.Fatalf("PidFilePath failed: %v", err)
	}
	if pidPath != filepath.Join(filepath.Dir(cfgPath), "veronica.pid") {
		t.Fatalf("pidPath = %q", pidPath)
	}
}

func TestPidFilePathDefaultConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	pidPath, err := PidFilePath("", "veronica.pid")
	if err != nil {
		t.Fatalf("PidFilePath failed: %v", err)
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
			if _, err := ReadPID(path); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestPidLockHeld(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "veronica.pid")

	held, err := PidLockHeld(path)
	if err != nil {
		t.Fatalf("PidLockHeld missing failed: %v", err)
	}
	if held {
		t.Fatal("PidLockHeld reported held for missing pidfile")
	}

	lock, err := AcquirePidLock(path)
	if err != nil {
		t.Fatalf("AcquirePidLock failed: %v", err)
	}
	held, err = PidLockHeld(path)
	if err != nil {
		t.Fatalf("PidLockHeld while held failed: %v", err)
	}
	if !held {
		t.Fatal("PidLockHeld reported not held while lock is held")
	}
	if err := lock.Release(); err != nil {
		t.Fatalf("Release failed: %v", err)
	}

	if err := os.WriteFile(path, []byte("4242"), 0o600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	held, err = PidLockHeld(path)
	if err != nil {
		t.Fatalf("PidLockHeld stale failed: %v", err)
	}
	if held {
		t.Fatal("PidLockHeld reported held for stale pidfile")
	}

	dirPath := filepath.Join(dir, "pid-dir")
	if err := os.Mkdir(dirPath, 0o700); err != nil {
		t.Fatalf("Mkdir failed: %v", err)
	}
	if _, err := PidLockHeld(dirPath); err == nil {
		t.Fatal("expected error when pidfile path is a directory")
	}
}

func TestAcquirePidLockErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	if _, err := AcquirePidLock(filepath.Join(blocker, "veronica.pid")); err == nil {
		t.Fatal("expected mkdir error")
	}
	if _, err := AcquirePidLock(dir); err == nil {
		t.Fatal("expected open error when pidfile path is a directory")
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
			got, err := ResolveExecutablePath(tc.arg0, tc.lookPath, tc.abs)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveExecutablePath failed: %v", err)
			}
			if got != tc.want {
				t.Fatalf("path = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResolveWorkerExecPath(t *testing.T) {
	t.Parallel()
	path, err := ResolveWorkerExecPath()
	if err != nil {
		t.Fatalf("ResolveWorkerExecPath failed: %v", err)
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

func TestSpawnWorkerReadyAndArgs(t *testing.T) {
	t.Parallel()
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	script := writeWorkerScript(t, `dir=$(dirname "$4")
printf '%s\n' "$@" > "$dir/args"
printf '%s' "$VERONICA_READY_FD" > "$dir/fd"
printf '%s' "$VERONICA_LISTENER_FD" > "$dir/listener-fd"
echo noise >&3
echo ready >&3
exit 0
`)

	proc, err := SpawnWorker(script, []string{"serve", "--worker", "--config", cfgPath}, nil)
	if err != nil {
		t.Fatalf("SpawnWorker failed: %v", err)
	}
	if proc.PID <= 0 {
		t.Fatalf("pid = %d, want positive", proc.PID)
	}

	waitClosedCh(t, proc.Ready, 5*time.Second, "worker did not signal ready")
	waitClosedCh(t, proc.Exited, 5*time.Second, "worker did not exit")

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
		t.Fatalf("%s = %q, want %q", ReadyFDEnv, string(fdRaw), "3")
	}
	listenerFDRaw, err := os.ReadFile(filepath.Join(cfgDir, "listener-fd"))
	if err != nil {
		t.Fatalf("read listener fd marker: %v", err)
	}
	if len(listenerFDRaw) != 0 {
		t.Fatalf("%s = %q, want empty without shared listener", ListenerFDEnv, string(listenerFDRaw))
	}
}

func TestSpawnWorkerPassesSharedListenerFD(t *testing.T) {
	t.Parallel()
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	sourcePath := filepath.Join(cfgDir, "listener-source")
	if err := os.WriteFile(sourcePath, []byte("shared-listener"), 0o600); err != nil {
		t.Fatalf("write listener source: %v", err)
	}
	listenerFile, err := os.Open(sourcePath)
	if err != nil {
		t.Fatalf("open listener source: %v", err)
	}
	t.Cleanup(func() { _ = listenerFile.Close() })

	script := writeWorkerScript(t, `dir=$(dirname "$4")
printf '%s' "$VERONICA_LISTENER_FD" > "$dir/listener-fd"
cat <&4 > "$dir/listener-data"
echo ready >&3
exit 0
`)

	proc, err := SpawnWorker(script, []string{"serve", "--worker", "--config", cfgPath}, listenerFile)
	if err != nil {
		t.Fatalf("SpawnWorker failed: %v", err)
	}
	waitClosedCh(t, proc.Ready, 5*time.Second, "worker did not signal ready")
	waitClosedCh(t, proc.Exited, 5*time.Second, "worker did not exit")

	listenerFDRaw, err := os.ReadFile(filepath.Join(cfgDir, "listener-fd"))
	if err != nil {
		t.Fatalf("read listener fd marker: %v", err)
	}
	if string(listenerFDRaw) != "4" {
		t.Fatalf("%s = %q, want %q", ListenerFDEnv, string(listenerFDRaw), "4")
	}
	data, err := os.ReadFile(filepath.Join(cfgDir, "listener-data"))
	if err != nil {
		t.Fatalf("read listener data: %v", err)
	}
	if string(data) != "shared-listener" {
		t.Fatalf("child read fd 4 = %q, want %q", data, "shared-listener")
	}
	if _, err := listenerFile.Stat(); err != nil {
		t.Fatalf("parent listener file was closed before supervisor exit: %v", err)
	}
}

func TestSpawnWorkerStartError(t *testing.T) {
	t.Parallel()
	if _, err := SpawnWorker(filepath.Join(t.TempDir(), "missing"), []string{"serve", "--worker", "--config", "/tmp/config.yaml"}, nil); err == nil {
		t.Fatal("expected error starting missing worker binary")
	}
}

func TestWaitReadyAcceptsReadyThenImmediateExit(t *testing.T) {
	t.Parallel()
	script := writeWorkerScript(t, `echo ready >&3
exit 0
`)
	proc, err := SpawnWorker(script, []string{"serve", "--worker", "--config", filepath.Join(t.TempDir(), "config.yaml")}, nil)
	if err != nil {
		t.Fatalf("SpawnWorker failed: %v", err)
	}
	if err := waitReady(proc, 5*time.Second, nil); err != nil {
		t.Fatalf("waitReady rejected worker that signalled ready then exited: %v", err)
	}
	waitClosedCh(t, proc.Exited, 5*time.Second, "worker did not exit")
}

func TestWaitReadyRejectsExitBeforeReady(t *testing.T) {
	t.Parallel()
	script := writeWorkerScript(t, `exit 0
`)
	proc, err := SpawnWorker(script, []string{"serve", "--worker", "--config", filepath.Join(t.TempDir(), "config.yaml")}, nil)
	if err != nil {
		t.Fatalf("SpawnWorker failed: %v", err)
	}
	if err := waitReady(proc, 5*time.Second, nil); err == nil || !strings.Contains(err.Error(), "exited before ready") {
		t.Fatalf("waitReady error = %v, want exited before ready", err)
	}
	waitClosedCh(t, proc.Exited, 5*time.Second, "worker did not exit")
}

func TestWaitReadyExitBeforeReadyWithLingeringChildTimesOut(t *testing.T) {
	t.Parallel()
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	script := writeWorkerScript(t, `sleep 30 &
printf '%s\n' "$!" > "$(dirname "$4")/child.pid"
exit 1
`)
	proc, err := SpawnWorker(script, []string{"serve", "--worker", "--config", cfgPath}, nil)
	if err != nil {
		t.Fatalf("SpawnWorker failed: %v", err)
	}
	t.Cleanup(func() { _ = proc.Signal(os.Kill) })

	start := time.Now()
	err = waitReady(proc, 100*time.Millisecond, nil)
	if err == nil || !strings.Contains(err.Error(), "did not become ready within") {
		t.Fatalf("waitReady error = %v, want readiness timeout", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("waitReady took %s with lingering child holding ready pipe", elapsed)
	}
	waitClosedCh(t, proc.Exited, 5*time.Second, "worker did not exit")

	raw, readErr := os.ReadFile(filepath.Join(cfgDir, "child.pid"))
	if readErr != nil {
		t.Fatalf("read lingering child pid: %v", readErr)
	}
	childPID, convErr := strconv.Atoi(strings.TrimSpace(string(raw)))
	if convErr != nil {
		t.Fatalf("parse child pid %q: %v", raw, convErr)
	}
	t.Cleanup(func() {
		_ = proc.Signal(os.Kill)
		waitProcessGone(t, childPID)
	})
	if killErr := syscall.Kill(childPID, 0); killErr != nil {
		t.Fatalf("lingering child %d was not alive: %v", childPID, killErr)
	}
}

func TestReadyAfterExitReturnsOnShutdown(t *testing.T) {
	t.Parallel()
	w := &WorkerProc{
		PID:       100,
		Ready:     make(chan struct{}),
		ReadyDone: make(chan struct{}),
	}
	timer := time.NewTimer(time.Minute)
	defer timer.Stop()
	shutdown := make(chan struct{})
	close(shutdown)
	err := readyAfterExit(w, time.Minute, timer.C, shutdown)
	if !errors.Is(err, errShutdownRequested) {
		t.Fatalf("readyAfterExit error = %v, want errShutdownRequested", err)
	}
}

func TestReadyAfterExitTimesOut(t *testing.T) {
	t.Parallel()
	w := &WorkerProc{
		PID:       100,
		Ready:     make(chan struct{}),
		ReadyDone: make(chan struct{}),
	}
	timer := time.NewTimer(20 * time.Millisecond)
	defer timer.Stop()
	err := readyAfterExit(w, 20*time.Millisecond, timer.C, nil)
	if err == nil || !strings.Contains(err.Error(), "did not become ready within") {
		t.Fatalf("readyAfterExit error = %v, want readiness timeout", err)
	}
}

func TestSignalRelayIgnoresSIGUSR2AfterShutdown(t *testing.T) {
	t.Parallel()
	relay := &signalRelay{
		shutdown: make(chan struct{}),
		upgrade:  make(chan struct{}, 1),
	}
	close(relay.shutdown)
	relay.dispatch(syscall.SIGUSR2)
	select {
	case <-relay.upgrade:
		t.Fatal("SIGUSR2 was queued after shutdown")
	default:
	}
}

func TestLaunchWorkerDoesNotSpawnAfterShutdown(t *testing.T) {
	t.Parallel()
	spawned := 0
	cfg := Config{
		ExecPath:     "/bin/veronica",
		ReadyTimeout: time.Second,
		DrainTimeout: time.Second,
		spawn: func(Config) (*WorkerProc, error) {
			spawned++
			return newFakeWorker(100).proc, nil
		},
	}
	shutdown := make(chan struct{})
	close(shutdown)
	if _, err := launchWorker(cfg, shutdown); !errors.Is(err, errShutdownRequested) {
		t.Fatalf("launchWorker error = %v, want errShutdownRequested", err)
	}
	if spawned != 0 {
		t.Fatalf("spawned %d workers after shutdown, want 0", spawned)
	}
}

func TestSupervisorLoopBufferedSIGUSR2AfterShutdownDoesNotSpawn(t *testing.T) {
	t.Parallel()
	active := newFakeWorker(100)
	close(active.ready)
	spawnCount := 0
	cfg := Config{
		ExecPath:     "/bin/veronica",
		ReadyTimeout: time.Second,
		DrainTimeout: time.Second,
		spawn: func(Config) (*WorkerProc, error) {
			spawnCount++
			return active.proc, nil
		},
	}
	signals := make(chan os.Signal, 2)
	done := make(chan error, 1)
	go func() { done <- runSupervisorLoop(cfg, signals) }()

	signals <- syscall.SIGTERM
	signals <- syscall.SIGUSR2
	select {
	case sig := <-active.signals:
		if sig != syscall.SIGTERM {
			t.Fatalf("active worker signal = %v, want SIGTERM", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("active worker was not signaled on shutdown")
	}
	close(active.exited)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runSupervisorLoop returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("supervisor loop did not finish")
	}
	if spawnCount != 1 {
		t.Fatalf("spawn count = %d, want 1", spawnCount)
	}
}

func TestSupervisorLoopSIGTERMDuringReadyAfterExitKillsWorker(t *testing.T) {
	t.Parallel()
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	script := writeWorkerScript(t, `sleep 30 &
printf '%s\n' "$!" > "$(dirname "$4")/child.pid"
exit 1
`)
	spawned := make(chan *WorkerProc, 1)
	cfg := Config{
		ExecPath:     script,
		WorkerArgs:   []string{"serve", "--worker", "--config", cfgPath},
		ReadyTimeout: time.Minute,
		DrainTimeout: time.Second,
		spawn: func(cfg Config) (*WorkerProc, error) {
			proc, err := SpawnWorker(cfg.ExecPath, cfg.WorkerArgs, nil)
			if err != nil {
				return nil, err
			}
			spawned <- proc
			return proc, nil
		},
	}
	signals := make(chan os.Signal, 2)
	done := make(chan error, 1)
	go func() { done <- runSupervisorLoop(cfg, signals) }()

	var proc *WorkerProc
	select {
	case proc = <-spawned:
	case <-time.After(10 * time.Second):
		t.Fatal("worker was not spawned")
	}
	t.Cleanup(func() { _ = proc.Signal(os.Kill) })
	waitClosedCh(t, proc.Exited, 5*time.Second, "worker did not exit")

	signals <- syscall.SIGTERM
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runSupervisorLoop returned %v after SIGTERM during readyAfterExit", err)
		}
	case <-time.After(time.Second):
		t.Fatal("supervisor loop hung after SIGTERM during readyAfterExit")
	}
	raw, err := os.ReadFile(filepath.Join(cfgDir, "child.pid"))
	if err != nil {
		t.Fatalf("read child pid: %v", err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("parse child pid %q: %v", raw, err)
	}
	waitProcessGone(t, childPID)
}

func TestSpawnWorkerOwnProcessGroupAndGroupKill(t *testing.T) {
	t.Parallel()
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	script := writeWorkerScript(t, `dir=$(dirname "$4")
sleep 30 &
echo $! > "$dir/child.pid"
printf 'ready\n' >&3
wait
`)

	proc, err := SpawnWorker(script, []string{"serve", "--worker", "--config", cfgPath}, nil)
	if err != nil {
		t.Fatalf("SpawnWorker failed: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-proc.PID, syscall.SIGKILL)
		_ = syscall.Kill(proc.PID, syscall.SIGKILL)
	})
	waitClosedCh(t, proc.Ready, 5*time.Second, "worker did not signal ready")

	pgid, err := syscall.Getpgid(proc.PID)
	if err != nil {
		t.Fatalf("Getpgid failed: %v", err)
	}
	if pgid != proc.PID {
		t.Fatalf("worker pgid = %d, want own pid %d", pgid, proc.PID)
	}
	raw, err := os.ReadFile(filepath.Join(cfgDir, "child.pid"))
	if err != nil {
		t.Fatalf("read child pid: %v", err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("parse child pid %q: %v", raw, err)
	}
	childPgid, err := syscall.Getpgid(childPID)
	if err != nil {
		t.Fatalf("child Getpgid failed: %v", err)
	}
	if childPgid != proc.PID {
		t.Fatalf("child pgid = %d, want worker pgid %d", childPgid, proc.PID)
	}

	if err := proc.Signal(os.Kill); err != nil {
		t.Fatalf("group kill failed: %v", err)
	}
	waitClosedCh(t, proc.Exited, 5*time.Second, "worker did not exit after group kill")
	waitProcessGone(t, childPID)
}

func waitProcessGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("process %d still alive", pid)
		}
		timer := time.NewTimer(10 * time.Millisecond)
		<-timer.C
		timer.Stop()
	}
}

func TestDuplicateListenerFileErrors(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	if _, err := duplicateListenerFile(struct{ net.Listener }{ln}); err == nil {
		t.Fatal("expected error for non-TCP listener")
	}
	if _, err := duplicateListenerFile(&net.TCPListener{}); err == nil {
		t.Fatal("expected error for closed listener")
	}
}

func TestSupervisorLoopUpgradeHandsOffAfterReady(t *testing.T) {
	t.Parallel()

	oldWorker := newFakeWorker(100)
	newWorker := newFakeWorker(200)
	spawned := []*fakeWorker{oldWorker, newWorker}
	spawnCount := 0
	cfg := Config{
		ExecPath:     "/bin/veronica",
		ReadyTimeout: time.Second,
		DrainTimeout: time.Second,
		RestartDelay: 0,
		spawn: func(Config) (*WorkerProc, error) {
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
	cfg := Config{
		ExecPath:     "/bin/veronica",
		ReadyTimeout: 30 * time.Millisecond,
		DrainTimeout: time.Second,
		spawn: func(Config) (*WorkerProc, error) {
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
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runSupervisorLoop returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("supervisor loop did not finish")
	}
}

func TestSupervisorLoopRestartsCrashedWorker(t *testing.T) {
	t.Parallel()

	first := newFakeWorker(100)
	second := newFakeWorker(200)
	spawned := []*fakeWorker{first, second}
	spawnCount := 0
	spawnedCh := make(chan int, 2)
	cfg := Config{
		ExecPath:     "/bin/veronica",
		ReadyTimeout: time.Second,
		DrainTimeout: time.Second,
		spawn: func(Config) (*WorkerProc, error) {
			w := spawned[spawnCount]
			spawnCount++
			spawnedCh <- w.proc.PID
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
	cfg := Config{
		ExecPath:     "/bin/veronica",
		ReadyTimeout: time.Second,
		DrainTimeout: time.Second,
		spawn: func(Config) (*WorkerProc, error) {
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
	cfg := Config{
		ExecPath:     "/bin/veronica",
		ReadyTimeout: time.Second,
		DrainTimeout: time.Second,
		spawn: func(Config) (*WorkerProc, error) {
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
	cfg := Config{
		ExecPath:     "/bin/veronica",
		ReadyTimeout: 20 * time.Millisecond,
		DrainTimeout: time.Second,
		spawn: func(Config) (*WorkerProc, error) {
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
	cfg := Config{
		ExecPath:     "/bin/veronica",
		ReadyTimeout: time.Second,
		DrainTimeout: 25 * time.Millisecond,
		spawn: func(Config) (*WorkerProc, error) {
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
	cfg := Config{
		ExecPath:     "/bin/veronica",
		ReadyTimeout: time.Second,
		DrainTimeout: time.Second,
		spawn: func(Config) (*WorkerProc, error) {
			w := spawned[spawnCount]
			spawnCount++
			spawnedCh <- w.proc.PID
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
	cfg := Config{
		ExecPath:     "/bin/veronica",
		ReadyTimeout: time.Second,
		DrainTimeout: time.Second,
		RestartDelay: 20 * time.Millisecond,
		spawn: func(Config) (*WorkerProc, error) {
			w := spawned[spawnCount]
			spawnCount++
			spawnedCh <- w.proc.PID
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

func TestWaitReadyPrefersReadyOverClosedShutdown(t *testing.T) {
	t.Parallel()

	for range 100 {
		ready := make(chan struct{})
		exited := make(chan struct{})
		shutdown := make(chan struct{})
		w := &WorkerProc{PID: 100, Ready: ready, Exited: exited}
		errCh := make(chan error, 1)
		go func() { errCh <- waitReady(w, time.Second, shutdown) }()
		close(ready)
		close(shutdown)
		if err := <-errCh; err != nil {
			t.Fatalf("waitReady with ready + shutdown closed = %v, want nil", err)
		}
	}
}

func TestSupervisorLoopIgnoresUnknownSignal(t *testing.T) {
	t.Parallel()

	worker := newFakeWorker(100)
	close(worker.ready)
	cfg := Config{
		ExecPath:     "/bin/veronica",
		ReadyTimeout: time.Second,
		DrainTimeout: time.Second,
		spawn: func(Config) (*WorkerProc, error) {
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

func TestSupervisorLoopSIGTERMDuringReadyWaitKillsPending(t *testing.T) {
	t.Parallel()

	unready := newFakeWorker(100)
	spawned := make(chan struct{}, 1)
	cfg := Config{
		ExecPath:     "/bin/veronica",
		ReadyTimeout: time.Minute,
		DrainTimeout: time.Second,
		spawn: func(Config) (*WorkerProc, error) {
			spawned <- struct{}{}
			return unready.proc, nil
		},
	}
	signals := make(chan os.Signal, 2)
	done := make(chan error, 1)
	go func() { done <- runSupervisorLoop(cfg, signals) }()

	waitClosedCh(t, spawned, time.Second, "initial worker was not spawned")
	signals <- syscall.SIGTERM

	select {
	case sig := <-unready.signals:
		if sig != os.Kill {
			t.Fatalf("pending worker signal = %v, want os.Kill", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("unready worker was not killed on SIGTERM")
	}
	close(unready.exited)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runSupervisorLoop returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("supervisor loop did not exit promptly after SIGTERM during ready wait")
	}
}

func TestSupervisorLoopSIGTERMDuringHandoffStopsPendingAndActive(t *testing.T) {
	t.Parallel()

	oldWorker := newFakeWorker(100)
	newWorker := newFakeWorker(200)
	close(oldWorker.ready)
	spawned := []*fakeWorker{oldWorker, newWorker}
	spawnCount := 0
	spawnedCh := make(chan int, 2)
	cfg := Config{
		ExecPath:     "/bin/veronica",
		ReadyTimeout: time.Minute,
		DrainTimeout: time.Second,
		spawn: func(Config) (*WorkerProc, error) {
			w := spawned[spawnCount]
			spawnCount++
			spawnedCh <- w.proc.PID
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
	signals <- syscall.SIGUSR2
	select {
	case pid := <-spawnedCh:
		if pid != 200 {
			t.Fatalf("replacement worker pid = %d, want 200", pid)
		}
	case <-time.After(time.Second):
		t.Fatal("replacement worker was not spawned")
	}
	signals <- syscall.SIGTERM

	select {
	case sig := <-newWorker.signals:
		if sig != os.Kill {
			t.Fatalf("pending replacement signal = %v, want os.Kill", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("pending replacement worker was not killed")
	}
	close(newWorker.exited)
	select {
	case sig := <-oldWorker.signals:
		if sig != syscall.SIGTERM {
			t.Fatalf("active worker signal = %v, want SIGTERM", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("active worker was not stopped during shutdown")
	}
	close(oldWorker.exited)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runSupervisorLoop returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("supervisor loop did not exit promptly after SIGTERM during handoff")
	}
}

func TestSupervisorLoopSIGTERMDuringRestartDelaySkipsRespawn(t *testing.T) {
	t.Parallel()

	first := newFakeWorker(100)
	close(first.ready)
	spawnCount := 0
	cfg := Config{
		ExecPath:     "/bin/veronica",
		ReadyTimeout: time.Second,
		DrainTimeout: time.Second,
		RestartDelay: time.Minute,
		spawn: func(Config) (*WorkerProc, error) {
			spawnCount++
			return first.proc, nil
		},
	}
	signals := make(chan os.Signal, 2)
	done := make(chan error, 1)
	go func() { done <- runSupervisorLoop(cfg, signals) }()

	close(first.exited)
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	// Wait until the supervisor has observed the exit by polling the spawn count
	// only after sending SIGTERM; the signal is buffered if not yet consumed.
	signals <- syscall.SIGTERM
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runSupervisorLoop returned %v", err)
		}
	case <-timer.C:
		t.Fatal("supervisor loop did not exit promptly after SIGTERM during restart delay")
	}
	if spawnCount != 1 {
		t.Fatalf("spawn count = %d, want 1 (no respawn after shutdown signal)", spawnCount)
	}
}

func TestRunWritesPidfileReleasesOnShutdown(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	pidPath := filepath.Join(dir, "veronica.pid")
	cfgPath := filepath.Join(dir, "config.yaml")
	addr := freeLoopbackAddr(t)
	script := writeWorkerScript(t, `printf 'ready\n' >&3
exec sleep 30
`)
	signals := make(chan os.Signal, 1)
	done := make(chan error, 1)
	go func() {
		done <- Run(Config{
			ListenAddr:   addr,
			PidPath:      pidPath,
			ExecPath:     script,
			WorkerArgs:   []string{"serve", "--worker", "--config", cfgPath},
			ReadyTimeout: 5 * time.Second,
			DrainTimeout: 5 * time.Second,
			RestartDelay: time.Second,
			Signals:      signals,
		})
	}()

	pid := waitPidfilePID(t, pidPath, 5*time.Second)
	if pid != os.Getpid() {
		t.Fatalf("pidfile pid = %d, want supervisor pid %d", pid, os.Getpid())
	}

	signals <- syscall.SIGTERM
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v after SIGTERM", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after SIGTERM")
	}
	if _, err := os.Stat(pidPath); !os.IsNotExist(err) {
		t.Fatalf("expected pidfile removed after Run, stat err: %v", err)
	}
}

func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve loopback port: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("release loopback port: %v", err)
	}
	return addr
}

func waitPidfilePID(t *testing.T, path string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		raw, err := os.ReadFile(path)
		if err == nil {
			if pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw))); convErr == nil && pid > 0 {
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("pidfile %s did not contain a pid within %s: %v", path, timeout, err)
		}
		timer := time.NewTimer(5 * time.Millisecond)
		<-timer.C
		timer.Stop()
	}
}
