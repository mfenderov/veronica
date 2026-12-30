package supervisor

import (
	"context"
	"net"
	"net/http"
	"sync"
)

// ConnTracker counts HTTP connections that are new or actively serving a
// request. WaitIdle lets the worker drain until that count reaches zero before
// shutting down the HTTP server, so a connection accepted just before handoff
// still has its request served instead of being closed by http.Server.Shutdown.
type ConnTracker struct {
	mu     sync.Mutex
	states map[net.Conn]http.ConnState
	busy   int
	idle   chan struct{}
}

// NewConnTracker returns a ConnTracker with no tracked connections.
func NewConnTracker() *ConnTracker {
	t := &ConnTracker{
		states: make(map[net.Conn]http.ConnState),
		idle:   make(chan struct{}),
	}
	close(t.idle)
	return t
}

// ConnState records the HTTP connection state transition.
func (t *ConnTracker) ConnState(conn net.Conn, state http.ConnState) {
	t.mu.Lock()
	defer t.mu.Unlock()
	prev, seen := t.states[conn]
	wasBusy := seen && isBusyConnState(prev)
	isBusy := isBusyConnState(state)
	if state == http.StateClosed || state == http.StateHijacked {
		delete(t.states, conn)
	} else {
		t.states[conn] = state
	}
	if wasBusy == isBusy {
		return
	}
	if isBusy {
		t.busy++
		if t.busy == 1 {
			t.idle = make(chan struct{})
		}
		return
	}
	t.busy--
	if t.busy == 0 {
		close(t.idle)
	}
}

func isBusyConnState(state http.ConnState) bool {
	return state == http.StateNew || state == http.StateActive
}

// WaitIdle blocks until no busy connections remain or ctx is done.
func (t *ConnTracker) WaitIdle(ctx context.Context) error {
	for {
		t.mu.Lock()
		if t.busy == 0 {
			t.mu.Unlock()
			return nil
		}
		idle := t.idle
		t.mu.Unlock()
		select {
		case <-idle:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
