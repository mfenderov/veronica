package supervisor

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/mfenderov/veronica/internal/httpkit"
)

var errShutdownRequested = errors.New("supervisor shutdown requested")

// Config describes the supervisor runtime configuration.
type Config struct {
	ListenAddr   string
	PidPath      string
	ExecPath     string
	WorkerArgs   []string
	ReadyTimeout time.Duration
	DrainTimeout time.Duration
	RestartDelay time.Duration
	Signals      <-chan os.Signal

	spawn        func(Config) (*WorkerProc, error)
	listenerFile *os.File
}

// Run acquires the pidfile lock, binds the shared listener, and supervises
// worker processes until a shutdown signal or fatal error.
func Run(cfg Config) error {
	signals, stopSignals := resolveSignals(cfg.Signals)
	defer stopSignals()

	lock, err := AcquirePidLock(cfg.PidPath)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()
	if err := lock.WritePID(os.Getpid()); err != nil {
		return err
	}

	ln, err := httpkit.ListenReusePort(cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", cfg.ListenAddr, err)
	}
	defer func() { _ = ln.Close() }()
	listenerFile, err := duplicateListenerFile(ln)
	if err != nil {
		return err
	}
	defer func() { _ = listenerFile.Close() }()
	cfg.listenerFile = listenerFile
	return runSupervisorLoop(cfg, signals)
}

func resolveSignals(configured <-chan os.Signal) (<-chan os.Signal, func()) {
	if configured != nil {
		return configured, func() {}
	}
	ch := make(chan os.Signal, 4)
	signal.Notify(ch, syscall.SIGUSR2, syscall.SIGINT, syscall.SIGTERM)
	return ch, func() { signal.Stop(ch) }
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

func runSupervisorLoop(cfg Config, signals <-chan os.Signal) error {
	relay := newSignalRelay(signals)
	defer relay.Close()

	active, err := launchWorker(cfg, relay.shutdown)
	if errors.Is(err, errShutdownRequested) {
		return nil
	}
	if err != nil {
		return err
	}
	logWorkerReady(active.PID)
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

func superviseLoop(cfg Config, active *WorkerProc, relay *signalRelay) error {
	for {
		select {
		case <-relay.shutdown:
			stopActiveOnShutdown(active, cfg.DrainTimeout)
			return nil
		case <-relay.upgrade:
			next, ok := handoff(cfg, active, relay)
			if !ok {
				return nil
			}
			active = next
		case <-active.Exited:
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

func handoff(cfg Config, active *WorkerProc, relay *signalRelay) (*WorkerProc, bool) {
	next, err := launchWorker(cfg, relay.shutdown)
	if errors.Is(err, errShutdownRequested) {
		stopActiveOnShutdown(active, cfg.DrainTimeout)
		return nil, false
	}
	if err != nil {
		fmt.Printf("[veronica] Warn: upgrade failed: %v\n", err)
		return active, true
	}
	if err := stopWorker(active, cfg.DrainTimeout, relay.shutdown); err != nil {
		if errors.Is(err, errShutdownRequested) {
			stopActiveOnShutdown(next, cfg.DrainTimeout)
			return nil, false
		}
		fmt.Printf("[veronica] Warn: %v\n", err)
	}
	fmt.Printf("[veronica] upgrade complete (worker pid %d)\n", next.PID)
	return next, true
}

func stopActiveOnShutdown(w *WorkerProc, drainTimeout time.Duration) {
	if err := stopWorker(w, drainTimeout, nil); err != nil {
		fmt.Printf("[veronica] Warn: %v\n", err)
	}
}

func restartWorker(cfg Config, relay *signalRelay) (*WorkerProc, error) {
	fmt.Printf("[veronica] Warn: worker exited; restarting\n")
	if !waitDelay(cfg.RestartDelay, relay.shutdown) {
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
	logWorkerReady(next.PID)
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

func launchWorker(cfg Config, shutdown <-chan struct{}) (*WorkerProc, error) {
	if isClosed(shutdown) {
		return nil, errShutdownRequested
	}
	spawn := cfg.spawn
	if spawn == nil {
		spawn = func(cfg Config) (*WorkerProc, error) {
			return SpawnWorker(cfg.ExecPath, cfg.WorkerArgs, cfg.listenerFile)
		}
	}
	w, err := spawn(cfg)
	if err != nil {
		return nil, fmt.Errorf("spawn worker: %w", err)
	}
	if err := waitReady(w, cfg.ReadyTimeout, shutdown); err != nil {
		killWorker(w)
		return nil, err
	}
	return w, nil
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func logWorkerReady(pid int) {
	fmt.Printf("[veronica] worker ready (pid %d)\n", pid)
}
