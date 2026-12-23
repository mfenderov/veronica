package main

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mfenderov/veronica/internal/config"
	"github.com/mfenderov/veronica/internal/transport"
)

const (
	pidFileName = "veronica.pid"

	pidLockRetryWindow = 100 * time.Millisecond
	pidLockRetryDelay  = 5 * time.Millisecond

	supervisorReadyTimeout = 60 * time.Second
	supervisorDrainTimeout = 15 * time.Second
	supervisorRestartDelay = time.Second
	supervisorKillWait     = 5 * time.Second
)

var errShutdownRequested = errors.New("supervisor shutdown requested")

type workerProc struct {
	pid       int
	ready     <-chan struct{}
	readyDone <-chan struct{}
	exited    <-chan struct{}
	signal    func(os.Signal) error
}

type supervisorConfig struct {
	cfgPath      string
	execPath     string
	readyTimeout time.Duration
	drainTimeout time.Duration
	restartDelay time.Duration
	spawn        func(cfgPath, execPath string) (*workerProc, error)
}

// pidLock holds an exclusive flock on the supervisor pidfile for the lifetime
// of the supervisor. The kernel releases the lock automatically if the process
// dies, so a held lock means a live supervisor owns the pidfile and stale
// pidfiles can be detected without trusting the recorded PID.
type pidLock struct {
	file *os.File
	path string
}

func pidFilePath(cfgPath string) (string, error) {
	if cfgPath == "" {
		defaultCfg, _ := defaultPaths()
		cfgPath = defaultCfg
	}
	absPath, err := filepath.Abs(cfgPath)
	if err != nil {
		return "", fmt.Errorf("resolve config path: %w", err)
	}
	return filepath.Join(filepath.Dir(absPath), pidFileName), nil
}

func acquirePidLock(path string) (*pidLock, error) {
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
	return &pidLock{file: f, path: path}, nil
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
	if pid, err := readPidFile(path); err == nil {
		return fmt.Errorf("another supervisor is already running (pid %d)", pid)
	}
	return errors.New("another supervisor is already running")
}

func (l *pidLock) WritePID(pid int) error {
	if err := l.file.Truncate(0); err != nil {
		return fmt.Errorf("truncate pidfile: %w", err)
	}
	if _, err := l.file.WriteAt([]byte(strconv.Itoa(pid)), 0); err != nil {
		return fmt.Errorf("write pidfile: %w", err)
	}
	return nil
}

func (l *pidLock) Release() error {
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

// pidLockHeld reports whether a live supervisor currently holds the pidfile
// lock. It opens the existing pidfile without creating it and probes with a
// shared lock so concurrent probes do not block each other; the supervisor's
// exclusive lock still conflicts. acquirePidLock retries this brief probe.
func pidLockHeld(path string) (bool, error) {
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

func readPidFile(path string) (int, error) {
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

func runSupervisor(cfgPath string) error {
	if cfgPath == "" {
		cfgPath, _ = defaultPaths()
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGUSR2, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)

	pidPath, err := pidFilePath(cfgPath)
	if err != nil {
		return err
	}
	execPath, err := resolveWorkerExecPath()
	if err != nil {
		return err
	}
	lock, err := acquirePidLock(pidPath)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()
	if err := lock.WritePID(os.Getpid()); err != nil {
		return err
	}

	ln, err := transport.ListenReusePort(cfg.Server.Addr)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", cfg.Server.Addr, err)
	}
	defer func() { _ = ln.Close() }()
	listenerFile, err := duplicateListenerFile(ln)
	if err != nil {
		return err
	}
	defer func() { _ = listenerFile.Close() }()

	return runSupervisorLoop(supervisorConfig{
		cfgPath:      cfgPath,
		execPath:     execPath,
		readyTimeout: supervisorReadyTimeout,
		drainTimeout: supervisorDrainTimeout,
		restartDelay: supervisorRestartDelay,
		spawn: func(cfgPath, execPath string) (*workerProc, error) {
			return spawnWorker(cfgPath, execPath, listenerFile)
		},
	}, signals)
}

// duplicateListenerFile returns a duplicate of the supervisor-owned listener
// for passing to workers. The duplicate stays open for the supervisor lifetime.
func duplicateListenerFile(ln net.Listener) (*os.File, error) {
	tcpLn, ok := ln.(*net.TCPListener)
	if !ok {
		return nil, fmt.Errorf("listener %T cannot be shared with workers", ln)
	}
	file, err := tcpLn.File()
	if err != nil {
		return nil, fmt.Errorf("duplicate listener: %w", err)
	}
	return file, nil
}

func runSupervisorLoop(cfg supervisorConfig, signals <-chan os.Signal) error {
	relay := newSignalRelay(signals)
	defer relay.Close()

	active, err := launchWorker(cfg, relay.shutdown)
	if errors.Is(err, errShutdownRequested) {
		return nil
	}
	if err != nil {
		return err
	}
	logWorkerReady(active.pid)
	return superviseLoop(cfg, active, relay)
}

type signalRelay struct {
	shutdown chan struct{}
	upgrade  chan struct{}
	done     chan struct{}
}

func newSignalRelay(signals <-chan os.Signal) *signalRelay {
	r := &signalRelay{
		shutdown: make(chan struct{}),
		upgrade:  make(chan struct{}, 1),
		done:     make(chan struct{}),
	}
	go func() {
		for {
			select {
			case sig, ok := <-signals:
				if !ok {
					return
				}
				r.dispatch(sig)
			case <-r.done:
				return
			}
		}
	}()
	return r
}

func (r *signalRelay) dispatch(sig os.Signal) {
	switch {
	case isShutdownSignal(sig):
		if !isClosed(r.shutdown) {
			close(r.shutdown)
		}
	case sig == syscall.SIGUSR2 && !isClosed(r.shutdown):
		select {
		case r.upgrade <- struct{}{}:
		default:
		}
	}
}

func (r *signalRelay) Close() {
	close(r.done)
}

func superviseLoop(cfg supervisorConfig, active *workerProc, relay *signalRelay) error {
	for {
		select {
		case <-relay.shutdown:
			stopActiveOnShutdown(active, cfg.drainTimeout)
			return nil
		case <-relay.upgrade:
			next, ok := handoff(cfg, active, relay)
			if !ok {
				return nil
			}
			active = next
		case <-active.exited:
			next, err := restartWorker(cfg, relay)
			if errors.Is(err, errShutdownRequested) {
				return nil
			}
			if err != nil {
				return err
			}
			active = next
		}
	}
}

func isShutdownSignal(sig os.Signal) bool {
	return sig == os.Interrupt || sig == syscall.SIGTERM
}

func handoff(cfg supervisorConfig, active *workerProc, relay *signalRelay) (*workerProc, bool) {
	next, err := launchWorker(cfg, relay.shutdown)
	if errors.Is(err, errShutdownRequested) {
		stopActiveOnShutdown(active, cfg.drainTimeout)
		return nil, false
	}
	if err != nil {
		fmt.Printf("[veronica] Warn: upgrade failed: %v\n", err)
		return active, true
	}
	if err := stopWorker(active, cfg.drainTimeout, relay.shutdown); err != nil {
		if errors.Is(err, errShutdownRequested) {
			stopActiveOnShutdown(next, cfg.drainTimeout)
			return nil, false
		}
		fmt.Printf("[veronica] Warn: %v\n", err)
	}
	fmt.Printf("[veronica] upgrade complete (worker pid %d)\n", next.pid)
	return next, true
}

func stopActiveOnShutdown(w *workerProc, drainTimeout time.Duration) {
	if err := stopWorker(w, drainTimeout, nil); err != nil {
		fmt.Printf("[veronica] Warn: %v\n", err)
	}
}

func restartWorker(cfg supervisorConfig, relay *signalRelay) (*workerProc, error) {
	fmt.Printf("[veronica] Warn: worker exited; restarting\n")
	if !waitDelay(cfg.restartDelay, relay.shutdown) {
		return nil, errShutdownRequested
	}
	if isClosed(relay.shutdown) {
		return nil, errShutdownRequested
	}
	next, err := launchWorker(cfg, relay.shutdown)
	if err != nil {
		if errors.Is(err, errShutdownRequested) {
			return nil, err
		}
		return nil, fmt.Errorf("restart worker: %w", err)
	}
	logWorkerReady(next.pid)
	return next, nil
}

func waitDelay(delay time.Duration, shutdown <-chan struct{}) bool {
	if delay <= 0 {
		return !isClosed(shutdown)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-shutdown:
		return false
	}
}

func launchWorker(cfg supervisorConfig, shutdown <-chan struct{}) (*workerProc, error) {
	if isClosed(shutdown) {
		return nil, errShutdownRequested
	}
	w, err := cfg.spawn(cfg.cfgPath, cfg.execPath)
	if err != nil {
		return nil, fmt.Errorf("spawn worker: %w", err)
	}
	if err := waitReady(w, cfg.readyTimeout, shutdown); err != nil {
		killWorker(w)
		return nil, err
	}
	return w, nil
}

func waitReady(w *workerProc, timeout time.Duration, shutdown <-chan struct{}) error {
	if isClosed(w.ready) {
		return nil
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-w.ready:
		return nil
	case <-w.exited:
		return readyAfterExit(w, timeout, timer.C, shutdown)
	case <-timer.C:
		return readyTimeoutError(w, timeout)
	case <-shutdown:
		return errShutdownRequested
	}
}

// readyAfterExit waits for watchReady to settle after the worker exited so a
// ready line already in the pipe is accepted. It stays bounded by the
// remaining readiness timeout and the supervisor shutdown channel so a
// lingering child holding the ready pipe cannot hang the supervisor.
func readyAfterExit(w *workerProc, timeout time.Duration, timeoutC <-chan time.Time, shutdown <-chan struct{}) error {
	if isClosed(w.ready) {
		return nil
	}
	if w.readyDone == nil {
		return fmt.Errorf("worker %d exited before ready", w.pid)
	}
	select {
	case <-w.ready:
		return nil
	case <-w.readyDone:
		if isClosed(w.ready) {
			return nil
		}
		return fmt.Errorf("worker %d exited before ready", w.pid)
	case <-timeoutC:
		return readyTimeoutError(w, timeout)
	case <-shutdown:
		return errShutdownRequested
	}
}

func readyTimeoutError(w *workerProc, timeout time.Duration) error {
	return fmt.Errorf("worker %d did not become ready within %s", w.pid, timeout)
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func killWorker(w *workerProc) {
	_ = w.signal(os.Kill)
	waitExitedFor(w.exited, supervisorKillWait)
}

func stopWorker(w *workerProc, drainTimeout time.Duration, shutdown <-chan struct{}) error {
	_ = w.signal(syscall.SIGTERM)
	exited, interrupted := waitExited(w.exited, drainTimeout, shutdown)
	if exited {
		return nil
	}
	_ = w.signal(os.Kill)
	waitExitedFor(w.exited, supervisorKillWait)
	if interrupted {
		return errShutdownRequested
	}
	return fmt.Errorf("worker %d did not exit within %s; killed", w.pid, drainTimeout)
}

func waitExited(exited <-chan struct{}, timeout time.Duration, shutdown <-chan struct{}) (bool, bool) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-exited:
		return true, false
	case <-timer.C:
		return false, false
	case <-shutdown:
		return false, true
	}
}

func waitExitedFor(exited <-chan struct{}, timeout time.Duration) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-exited:
	case <-timer.C:
	}
}

func logWorkerReady(pid int) {
	fmt.Printf("[veronica] worker ready (pid %d)\n", pid)
}

// resolveWorkerExecPath resolves the binary a supervisor spawns workers from
// using the supervisor's invocation path (os.Args[0]), not os.Executable, so a
// symlinked install path picks up a newly installed binary on the next spawn.
func resolveWorkerExecPath() (string, error) {
	return resolveExecutablePath(os.Args[0], exec.LookPath, filepath.Abs)
}

// resolveExecutablePath resolves arg0 to an absolute path without resolving
// symlinks (unlike os.Executable): bare names go through lookPath, paths are
// made absolute by abs. Used for worker/supervisor invocation paths.
func resolveExecutablePath(arg0 string, lookPath func(string) (string, error), abs func(string) (string, error)) (string, error) {
	if arg0 == "" {
		return "", errors.New("cannot resolve worker executable: empty invocation path")
	}
	path := arg0
	if !strings.ContainsRune(path, os.PathSeparator) {
		found, err := lookPath(path)
		if err != nil {
			return "", fmt.Errorf("resolve worker executable %q: %w", path, err)
		}
		path = found
	}
	resolved, err := abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve worker executable %q: %w", path, err)
	}
	return resolved, nil
}

func spawnWorker(cfgPath, execPath string, listener *os.File) (*workerProc, error) {
	readyR, readyW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create ready pipe: %w", err)
	}
	lifeR, lifeW, err := os.Pipe()
	if err != nil {
		_ = readyR.Close()
		_ = readyW.Close()
		return nil, fmt.Errorf("create worker lifetime pipe: %w", err)
	}

	cmd := exec.Command(execPath, "serve", "--worker", "--config", cfgPath)
	cmd.Stdin = lifeR
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.ExtraFiles = []*os.File{readyW}
	env := append(os.Environ(), readyFDEnv+"=3")
	if listener != nil {
		cmd.ExtraFiles = append(cmd.ExtraFiles, listener)
		env = append(env, listenerFDEnv+"=4")
	}
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		_ = readyR.Close()
		_ = readyW.Close()
		_ = lifeR.Close()
		_ = lifeW.Close()
		return nil, fmt.Errorf("start worker: %w", err)
	}
	_ = readyW.Close()
	_ = lifeR.Close()

	pid := cmd.Process.Pid
	ready := make(chan struct{})
	readyDone := make(chan struct{})
	exited := make(chan struct{})
	go watchReady(readyR, ready, readyDone)
	go func() {
		_ = cmd.Wait()
		_ = lifeW.Close()
		close(exited)
	}()

	return &workerProc{
		pid:       pid,
		ready:     ready,
		readyDone: readyDone,
		exited:    exited,
		signal: func(sig os.Signal) error {
			if sig == os.Kill {
				return syscall.Kill(-pid, syscall.SIGKILL)
			}
			return cmd.Process.Signal(sig)
		},
	}, nil
}

func watchReady(r *os.File, ready chan<- struct{}, done chan<- struct{}) {
	defer close(done)
	defer r.Close()
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		if strings.TrimSpace(scanner.Text()) != "ready" {
			continue
		}
		close(ready)
		return
	}
}
