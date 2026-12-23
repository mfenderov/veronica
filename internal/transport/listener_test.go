package transport_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/registry"
	"github.com/mfenderov/veronica/internal/transport"
)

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
