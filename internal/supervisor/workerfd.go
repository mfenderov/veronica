package supervisor

import (
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"syscall"

	"github.com/mfenderov/veronica/internal/httpkit"
)

// ReadyFDEnv is the environment variable holding the worker readiness pipe fd.
const ReadyFDEnv = "VERONICA_READY_FD"

// ListenerFDEnv is the environment variable holding the shared listener fd.
const ListenerFDEnv = "VERONICA_LISTENER_FD"

// MarkInheritedFDsCloseOnExec marks the supervisor readiness pipe and listener
// close-on-exec before the worker mounts modules. Child processes spawned by
// the worker (for example stdio module servers) must not inherit them, or the
// supervisor blocks waiting for EOF after the worker exits and module children
// keep the shared listening socket open past worker exit.
func MarkInheritedFDsCloseOnExec() {
	for _, env := range []string{ReadyFDEnv, ListenerFDEnv} {
		if fd, ok := inheritedFD(env); ok {
			syscall.CloseOnExec(fd)
		}
	}
}

func inheritedFD(env string) (int, bool) {
	raw := os.Getenv(env)
	if raw == "" {
		return 0, false
	}
	fd, err := strconv.Atoi(raw)
	if err != nil || fd < 3 {
		return 0, false
	}
	return fd, true
}

// NotifyReady writes the worker readiness line to the inherited ready pipe.
func NotifyReady() error {
	raw := os.Getenv(ReadyFDEnv)
	if raw == "" {
		return nil
	}
	fd, err := strconv.Atoi(raw)
	if err != nil {
		return fmt.Errorf("invalid %s: %w", ReadyFDEnv, err)
	}
	if fd < 3 {
		return fmt.Errorf("invalid %s: fd %d must be >= 3", ReadyFDEnv, fd)
	}
	f := os.NewFile(uintptr(fd), "ready-pipe")
	if f == nil {
		return fmt.Errorf("invalid ready fd %d", fd)
	}
	_, writeErr := f.WriteString("ready\n")
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

// WatchParentLoss watches stdin for EOF when running as a supervised worker.
// The supervisor holds the write end of the worker's stdin pipe for the worker
// lifetime, so EOF means the supervisor died and the worker must drain.
func WatchParentLoss() <-chan struct{} {
	if os.Getenv(ReadyFDEnv) == "" {
		return nil
	}
	stdin := os.Stdin
	lost := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, stdin)
		close(lost)
	}()
	return lost
}

// WorkerListener returns the listening socket the worker serves HTTP on. A
// supervised worker inherits the supervisor-owned shared socket via
// VERONICA_LISTENER_FD; direct runs bind their own SO_REUSEPORT listener.
func WorkerListener(addr string) (net.Listener, error) {
	raw := os.Getenv(ListenerFDEnv)
	if raw == "" {
		return httpkit.ListenReusePort(addr)
	}
	fd, err := strconv.Atoi(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid %s: %w", ListenerFDEnv, err)
	}
	if fd < 3 {
		return nil, fmt.Errorf("invalid %s: fd %d must be >= 3", ListenerFDEnv, fd)
	}
	ln, err := httpkit.ListenerFromFD(fd)
	if err != nil {
		return nil, fmt.Errorf("inherit listener: %w", err)
	}
	return ln, nil
}
