package transport

import (
	"fmt"
	"net"
	"os"
)

// ListenerFromFD creates a listener from an inherited socket file descriptor.
// It duplicates the descriptor with net.FileListener and closes the wrapper
// around fd, so the caller owns only the returned listener. Closing the
// returned listener closes this process's duplicate, not the shared socket
// held by other processes.
func ListenerFromFD(fd int) (net.Listener, error) {
	if fd < 3 {
		return nil, fmt.Errorf("invalid listener fd %d: must be >= 3", fd)
	}
	f := os.NewFile(uintptr(fd), "veronica-listener")
	if f == nil {
		return nil, fmt.Errorf("invalid listener fd %d", fd)
	}
	ln, err := net.FileListener(f)
	closeErr := f.Close()
	if err != nil {
		return nil, fmt.Errorf("listener from fd %d: %w", fd, err)
	}
	if closeErr != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("close listener fd %d: %w", fd, closeErr)
	}
	return ln, nil
}
