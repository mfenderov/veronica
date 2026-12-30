package supervisor

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const supervisorKillWait = 5 * time.Second

// WorkerProc is a spawned worker process with its readiness and exit signals.
type WorkerProc struct {
	PID       int
	Ready     <-chan struct{}
	ReadyDone <-chan struct{}
	Exited    <-chan struct{}
	Signal    func(os.Signal) error
}

// ResolveWorkerExecPath resolves the binary a supervisor spawns workers from
// using the supervisor's invocation path (os.Args[0]), not os.Executable, so a
// symlinked install path picks up a newly installed binary on the next spawn.
func ResolveWorkerExecPath() (string, error) {
	return ResolveExecutablePath(os.Args[0], exec.LookPath, filepath.Abs)
}

// ResolveExecutablePath resolves arg0 to an absolute path without resolving
// symlinks (unlike os.Executable): bare names go through lookPath, paths are
// made absolute by abs. Used for worker/supervisor invocation paths.
func ResolveExecutablePath(arg0 string, lookPath func(string) (string, error), abs func(string) (string, error)) (string, error) {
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

// SpawnWorker starts a worker with the readiness pipe on fd 3 and the
// optional shared listener on fd 4, in its own process group.
func SpawnWorker(execPath string, workerArgs []string, listener *os.File) (*WorkerProc, error) {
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

	cmd := exec.Command(execPath, workerArgs...)
	cmd.Stdin = lifeR
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.ExtraFiles = []*os.File{readyW}
	env := append(os.Environ(), ReadyFDEnv+"=3")
	if listener != nil {
		cmd.ExtraFiles = append(cmd.ExtraFiles, listener)
		env = append(env, ListenerFDEnv+"=4")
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

	return &WorkerProc{
		PID:       pid,
		Ready:     ready,
		ReadyDone: readyDone,
		Exited:    exited,
		Signal: func(sig os.Signal) error {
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

func waitReady(w *WorkerProc, timeout time.Duration, shutdown <-chan struct{}) error {
	if isClosed(w.Ready) {
		return nil
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-w.Ready:
		return nil
	case <-w.Exited:
		return readyAfterExit(w, timeout, timer.C, shutdown)
	case <-timer.C:
		return readyTimeoutError(w, timeout)
	case <-shutdown:
		if isClosed(w.Ready) {
			return nil
		}
		return errShutdownRequested
	}
}

// readyAfterExit waits for watchReady to settle after the worker exited so a
// ready line already in the pipe is accepted. It stays bounded by the
// remaining readiness timeout and the supervisor shutdown channel so a
// lingering child holding the ready pipe cannot hang the supervisor.
func readyAfterExit(w *WorkerProc, timeout time.Duration, timeoutC <-chan time.Time, shutdown <-chan struct{}) error {
	if isClosed(w.Ready) {
		return nil
	}
	if w.ReadyDone == nil {
		return fmt.Errorf("worker %d exited before ready", w.PID)
	}
	select {
	case <-w.Ready:
		return nil
	case <-w.ReadyDone:
		if isClosed(w.Ready) {
			return nil
		}
		return fmt.Errorf("worker %d exited before ready", w.PID)
	case <-timeoutC:
		return readyTimeoutError(w, timeout)
	case <-shutdown:
		return errShutdownRequested
	}
}

func readyTimeoutError(w *WorkerProc, timeout time.Duration) error {
	return fmt.Errorf("worker %d did not become ready within %s", w.PID, timeout)
}

func killWorker(w *WorkerProc) {
	_ = w.Signal(os.Kill)
	waitExitedFor(w.Exited, supervisorKillWait)
}

func stopWorker(w *WorkerProc, drainTimeout time.Duration, shutdown <-chan struct{}) error {
	_ = w.Signal(syscall.SIGTERM)
	exited, interrupted := waitExited(w.Exited, drainTimeout, shutdown)
	if exited {
		return nil
	}
	_ = w.Signal(os.Kill)
	waitExitedFor(w.Exited, supervisorKillWait)
	if interrupted {
		return errShutdownRequested
	}
	return fmt.Errorf("worker %d did not exit within %s; killed", w.PID, drainTimeout)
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
