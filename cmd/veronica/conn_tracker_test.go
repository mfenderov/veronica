package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestConnTrackerTracksBusyTransitions(t *testing.T) {
	t.Parallel()
	tracker := newConnTracker()
	server, client := net.Pipe()
	t.Cleanup(func() { _ = server.Close(); _ = client.Close() })

	tracker.connState(client, http.StateNew)
	if tracker.busy != 1 {
		t.Fatalf("busy after StateNew = %d, want 1", tracker.busy)
	}
	tracker.connState(client, http.StateActive)
	if tracker.busy != 1 {
		t.Fatalf("busy after StateActive = %d, want 1", tracker.busy)
	}
	tracker.connState(client, http.StateIdle)
	if tracker.busy != 0 {
		t.Fatalf("busy after StateIdle = %d, want 0", tracker.busy)
	}
	tracker.connState(client, http.StateActive)
	if tracker.busy != 1 {
		t.Fatalf("busy after idle->active = %d, want 1", tracker.busy)
	}
	tracker.connState(client, http.StateClosed)
	if tracker.busy != 0 {
		t.Fatalf("busy after StateClosed = %d, want 0", tracker.busy)
	}
	if len(tracker.states) != 0 {
		t.Fatalf("tracked states = %d, want 0 after close", len(tracker.states))
	}
	tracker.connState(client, http.StateClosed)
	if tracker.busy != 0 {
		t.Fatalf("busy after untracked StateClosed = %d, want 0", tracker.busy)
	}
}

func TestConnTrackerWaitIdleWaitsForBusyConnection(t *testing.T) {
	t.Parallel()
	tracker := newConnTracker()
	server, client := net.Pipe()
	t.Cleanup(func() { _ = server.Close(); _ = client.Close() })
	tracker.connState(client, http.StateNew)
	tracker.connState(client, http.StateActive)

	done := make(chan error, 1)
	go func() { done <- tracker.waitIdle(t.Context()) }()

	select {
	case err := <-done:
		t.Fatalf("waitIdle returned %v while connection was active", err)
	case <-time.After(20 * time.Millisecond):
	}
	tracker.connState(client, http.StateIdle)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("waitIdle returned %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waitIdle did not return after connection became idle")
	}
}

func TestConnTrackerWaitIdleHonorsContext(t *testing.T) {
	t.Parallel()
	tracker := newConnTracker()
	server, client := net.Pipe()
	t.Cleanup(func() { _ = server.Close(); _ = client.Close() })
	tracker.connState(client, http.StateNew)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := tracker.waitIdle(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("waitIdle error = %v, want context.Canceled", err)
	}
}
