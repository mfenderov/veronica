package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	pidFileName = "veronica.pid"

	supervisorReadyTimeout = 60 * time.Second
	supervisorDrainTimeout = 15 * time.Second
	supervisorRestartDelay = time.Second
	supervisorKillWait     = 5 * time.Second
)

type workerProc struct {
	pid    int
	ready  <-chan struct{}
	exited <-chan struct{}
	signal func(os.Signal) error
}

type supervisorConfig struct {
	cfgPath      string
	execPath     string
	pidPath      string
	readyTimeout time.Duration
	drainTimeout time.Duration
	restartDelay time.Duration
	spawn        func(cfgPath, execPath string) (*workerProc, error)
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

func writePidFile(path string, pid int) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create pidfile directory: %w", err)
	}
	if err := os.WriteFile(path, []byte(strconv.Itoa(pid)), 0o600); err != nil {
		return fmt.Errorf("write pidfile: %w", err)
	}
	return nil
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

func removePidFile(path string) {
	_ = os.Remove(path)
}

func runSupervisor(cfgPath string) error {
	if cfgPath == "" {
		cfgPath, _ = defaultPaths()
	}
	pidPath, err := pidFilePath(cfgPath)
	if err != nil {
		return err
	}
	execPath, err := resolveWorkerExecPath()
	if err != nil {
		return err
	}
	if err := writePidFile(pidPath, os.Getpid()); err != nil {
		return err
	}
	defer removePidFile(pidPath)

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGUSR2, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)

	return runSupervisorLoop(supervisorConfig{
		cfgPath:      cfgPath,
		execPath:     execPath,
		pidPath:      pidPath,
		readyTimeout: supervisorReadyTimeout,
		drainTimeout: supervisorDrainTimeout,
		restartDelay: supervisorRestartDelay,
		spawn:        spawnWorker,
	}, signals)
}

func runSupervisorLoop(cfg supervisorConfig, signals <-chan os.Signal) error {
	active, err := launchWorker(cfg)
	if err != nil {
		return err
	}
	logWorkerReady(active.pid)
	return superviseLoop(cfg, active, signals)
}

func superviseLoop(cfg supervisorConfig, active *workerProc, signals <-chan os.Signal) error {
	for {
		select {
		case sig := <-signals:
			next, done := handleSignal(cfg, active, sig)
			if done {
				return nil
			}
			active = next
		case <-active.exited:
			next, err := restartWorker(cfg)
			if err != nil {
				return err
			}
			active = next
		}
	}
}

func handleSignal(cfg supervisorConfig, active *workerProc, sig os.Signal) (*workerProc, bool) {
	switch sig {
	case syscall.SIGUSR2:
		return handoff(cfg, active), false
	case os.Interrupt, syscall.SIGTERM:
		if err := stopWorker(active, cfg.drainTimeout); err != nil {
			fmt.Printf("[veronica] Warn: %v\n", err)
		}
		return nil, true
	default:
		return active, false
	}
}

func handoff(cfg supervisorConfig, active *workerProc) *workerProc {
	next, err := launchWorker(cfg)
	if err != nil {
		fmt.Printf("[veronica] Warn: upgrade failed: %v\n", err)
		return active
	}
	if err := stopWorker(active, cfg.drainTimeout); err != nil {
		fmt.Printf("[veronica] Warn: %v\n", err)
	}
	fmt.Printf("[veronica] upgrade complete (worker pid %d)\n", next.pid)
	return next
}

func restartWorker(cfg supervisorConfig) (*workerProc, error) {
	fmt.Printf("[veronica] Warn: worker exited; restarting\n")
	waitDelay(cfg.restartDelay)
	next, err := launchWorker(cfg)
	if err != nil {
		return nil, fmt.Errorf("restart worker: %w", err)
	}
	logWorkerReady(next.pid)
	return next, nil
}

func waitDelay(delay time.Duration) {
	if delay <= 0 {
		return
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	<-timer.C
}

func launchWorker(cfg supervisorConfig) (*workerProc, error) {
	w, err := cfg.spawn(cfg.cfgPath, cfg.execPath)
	if err != nil {
		return nil, fmt.Errorf("spawn worker: %w", err)
	}
	if err := waitReady(w, cfg.readyTimeout); err != nil {
		killWorker(w)
		return nil, err
	}
	return w, nil
}

func waitReady(w *workerProc, timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-w.ready:
		return nil
	case <-w.exited:
		if isClosed(w.ready) {
			return nil
		}
		return fmt.Errorf("worker %d exited before ready", w.pid)
	case <-timer.C:
		return fmt.Errorf("worker %d did not become ready within %s", w.pid, timeout)
	}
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
	_ = waitExited(w.exited, supervisorKillWait)
}

func stopWorker(w *workerProc, drainTimeout time.Duration) error {
	_ = w.signal(syscall.SIGTERM)
	if waitExited(w.exited, drainTimeout) {
		return nil
	}
	_ = w.signal(os.Kill)
	_ = waitExited(w.exited, drainTimeout)
	return fmt.Errorf("worker %d did not exit within %s; killed", w.pid, drainTimeout)
}

func waitExited(exited <-chan struct{}, timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-exited:
		return true
	case <-timer.C:
		return false
	}
}

func logWorkerReady(pid int) {
	fmt.Printf("[veronica] worker ready (pid %d)\n", pid)
}

func resolveWorkerExecPath() (string, error) {
	return resolveExecutablePath(os.Args[0], exec.LookPath, filepath.Abs)
}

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

func spawnWorker(cfgPath, execPath string) (*workerProc, error) {
	readyR, readyW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create ready pipe: %w", err)
	}

	cmd := exec.Command(execPath, "serve", "--worker", "--config", cfgPath)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.ExtraFiles = []*os.File{readyW}
	cmd.Env = append(os.Environ(), readyFDEnv+"=3")
	if err := cmd.Start(); err != nil {
		_ = readyR.Close()
		_ = readyW.Close()
		return nil, fmt.Errorf("start worker: %w", err)
	}
	_ = readyW.Close()

	ready := make(chan struct{})
	exited := make(chan struct{})
	go watchReady(readyR, ready)
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()

	return &workerProc{
		pid:    cmd.Process.Pid,
		ready:  ready,
		exited: exited,
		signal: cmd.Process.Signal,
	}, nil
}

func watchReady(r *os.File, ready chan<- struct{}) {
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
