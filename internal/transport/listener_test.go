package transport_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/registry"
	"github.com/mfenderov/veronica/internal/transport"
)

func inheritedListenerFD(t *testing.T, ln net.Listener) int {
	t.Helper()
	tcpLn, ok := ln.(*net.TCPListener)
	if !ok {
		t.Fatalf("listener type = %T, want *net.TCPListener", ln)
	}
	file, err := tcpLn.File()
	if err != nil {
		t.Fatalf("listener File failed: %v", err)
	}
	fd, err := syscall.Dup(int(file.Fd()))
	_ = file.Close()
	if err != nil {
		t.Fatalf("dup listener fd: %v", err)
	}
	return fd
}

func TestListenerFromFDInvalidFD(t *testing.T) {
	t.Parallel()
	for _, fd := range []int{-1, 0, 1, 2} {
		if _, err := transport.ListenerFromFD(fd); err == nil {
			t.Fatalf("ListenerFromFD(%d) expected error", fd)
		}
	}
}

func TestListenerFromFDServes(t *testing.T) {
	t.Parallel()

	original, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	t.Cleanup(func() { _ = original.Close() })
	fd := inheritedListenerFD(t, original)

	ln, err := transport.ListenerFromFD(fd)
	if err != nil {
		t.Fatalf("ListenerFromFD failed: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	upstream := transport.NewUpstreamServer(registry.New())
	serveErr := make(chan error, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	go func() { serveErr <- upstream.ServeListener(ln, handler) }()

	client := &http.Client{
		Timeout:   2 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	t.Cleanup(client.CloseIdleConnections)
	resp, err := client.Get("http://" + ln.Addr().String() + "/")
	if err != nil {
		t.Fatalf("GET via inherited listener failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", resp.StatusCode)
	}

	if err := upstream.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	select {
	case err := <-serveErr:
		if err != nil {
			t.Fatalf("ServeListener returned %v, want nil after Close", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ServeListener did not return after Close")
	}
}

func TestListenerFromFDCloseKeepsSharedSocketServing(t *testing.T) {
	t.Parallel()

	original, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	t.Cleanup(func() { _ = original.Close() })
	fd := inheritedListenerFD(t, original)

	inherited, err := transport.ListenerFromFD(fd)
	if err != nil {
		t.Fatalf("ListenerFromFD failed: %v", err)
	}
	if err := inherited.Close(); err != nil {
		t.Fatalf("close inherited listener: %v", err)
	}

	upstream := transport.NewUpstreamServer(registry.New())
	serveErr := make(chan error, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("shared"))
	})
	go func() { serveErr <- upstream.ServeListener(original, handler) }()

	client := &http.Client{
		Timeout:   2 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	t.Cleanup(client.CloseIdleConnections)
	resp, err := client.Get("http://" + original.Addr().String() + "/")
	if err != nil {
		t.Fatalf("GET after closing inherited duplicate failed: %v", err)
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		t.Fatalf("read body: %v", readErr)
	}
	if string(body) != "shared" {
		t.Fatalf("body = %q, want %q", body, "shared")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := upstream.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}
	select {
	case err := <-serveErr:
		if err != nil {
			t.Fatalf("ServeListener returned %v, want nil after Shutdown", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ServeListener did not return after Shutdown")
	}
}

func TestListenReusePortSameAddress(t *testing.T) {
	t.Parallel()

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("probe listen failed: %v", err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()

	first, err := transport.ListenReusePort(addr)
	if err != nil {
		t.Fatalf("first ListenReusePort failed: %v", err)
	}
	t.Cleanup(func() { _ = first.Close() })

	second, err := transport.ListenReusePort(addr)
	if err != nil {
		t.Fatalf("second ListenReusePort on same address failed: %v", err)
	}
	t.Cleanup(func() { _ = second.Close() })

	if first.Addr().String() != second.Addr().String() {
		t.Fatalf("addresses differ: %s vs %s", first.Addr(), second.Addr())
	}
}

func TestListenReusePortClosingOneLeavesOtherServing(t *testing.T) {
	t.Parallel()

	first, err := transport.ListenReusePort("127.0.0.1:0")
	if err != nil {
		t.Fatalf("first ListenReusePort failed: %v", err)
	}
	t.Cleanup(func() { _ = first.Close() })
	second, err := transport.ListenReusePort(first.Addr().String())
	if err != nil {
		t.Fatalf("second ListenReusePort failed: %v", err)
	}
	t.Cleanup(func() { _ = second.Close() })

	firstSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})}
	secondSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("second"))
	})}
	firstErr := make(chan error, 1)
	secondErr := make(chan error, 1)
	go func() { firstErr <- firstSrv.Serve(first) }()
	go func() { secondErr <- secondSrv.Serve(second) }()

	if err := first.Close(); err != nil {
		t.Fatalf("close first listener: %v", err)
	}
	select {
	case err := <-firstErr:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("first server Serve error = %v, want net.ErrClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first server did not stop after listener close")
	}

	client := &http.Client{
		Timeout:   2 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	t.Cleanup(client.CloseIdleConnections)
	for i := 0; i < 5; i++ {
		resp, err := client.Get("http://" + second.Addr().String() + "/")
		if err != nil {
			t.Fatalf("request %d after closing first listener failed: %v", i, err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("read body %d: %v", i, err)
		}
		if string(body) != "second" {
			t.Fatalf("body %d = %q, want %q", i, body, "second")
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := secondSrv.Shutdown(ctx); err != nil {
		t.Fatalf("second server Shutdown failed: %v", err)
	}
	select {
	case err := <-secondErr:
		if !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("second server Serve error = %v, want http.ErrServerClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second server did not stop after Shutdown")
	}
}

func TestUpstreamServerCloseStopsServing(t *testing.T) {
	t.Parallel()

	upstream := transport.NewUpstreamServer(registry.New())
	ln, err := transport.ListenReusePort("127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenReusePort failed: %v", err)
	}
	serveErr := make(chan error, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	go func() { serveErr <- upstream.ServeListener(ln, handler) }()

	client := &http.Client{
		Timeout:   2 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	t.Cleanup(client.CloseIdleConnections)
	resp, err := client.Get("http://" + ln.Addr().String() + "/")
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", resp.StatusCode)
	}

	if err := upstream.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	select {
	case err := <-serveErr:
		if err != nil {
			t.Fatalf("ServeListener returned %v, want nil after Close", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ServeListener did not return after Close")
	}
	if resp, err := client.Get("http://" + ln.Addr().String() + "/"); err == nil {
		_ = resp.Body.Close()
		t.Fatal("expected request after Close to fail")
	}
}

func TestServeListenerServesAndShutsDown(t *testing.T) {
	t.Parallel()

	upstream := transport.NewUpstreamServer(registry.New())
	ln, err := transport.ListenReusePort("127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenReusePort failed: %v", err)
	}

	var wg sync.WaitGroup
	var serveErr error
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		serveErr = upstream.ServeListener(ln, handler)
	}()

	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://" + ln.Addr().String() + "/")
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", resp.StatusCode)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := upstream.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}
	wg.Wait()
	if serveErr != nil {
		t.Fatalf("ServeListener returned %v, want nil after Shutdown", serveErr)
	}
}
