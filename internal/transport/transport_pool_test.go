package transport

import (
	"errors"
	"net/http"
	"testing"
	"time"
)

type nonHTTPTransport struct{}

func (nonHTTPTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("not an http transport")
}

func TestNewDownstreamTransportFromClonesDefault(t *testing.T) {
	t.Parallel()

	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Fatal("http.DefaultTransport is not *http.Transport")
	}
	transport := newDownstreamTransportFrom(base)
	if transport == base {
		t.Fatal("expected a cloned transport, not the shared default pointer")
	}
	if transport.MaxIdleConnsPerHost < 64 {
		t.Fatalf("MaxIdleConnsPerHost = %d, want >= 64", transport.MaxIdleConnsPerHost)
	}
	if transport.MaxIdleConns < 200 {
		t.Fatalf("MaxIdleConns = %d, want >= 200", transport.MaxIdleConns)
	}
	if !transport.ForceAttemptHTTP2 {
		t.Fatal("expected ForceAttemptHTTP2 to stay enabled")
	}
}

func TestNewDownstreamTransportFromFallback(t *testing.T) {
	t.Parallel()

	transport := newDownstreamTransportFrom(nonHTTPTransport{})
	if transport.Proxy == nil {
		t.Fatal("expected ProxyFromEnvironment in fallback transport")
	}
	if transport.MaxIdleConns != 200 || transport.MaxIdleConnsPerHost != 64 {
		t.Fatalf("unexpected fallback limits: %d/%d", transport.MaxIdleConns, transport.MaxIdleConnsPerHost)
	}
	if !transport.ForceAttemptHTTP2 {
		t.Fatal("expected ForceAttemptHTTP2 in fallback transport")
	}
	if transport.DialContext == nil {
		t.Fatal("expected fallback transport to configure DialContext")
	}
	if transport.IdleConnTimeout != 90*time.Second {
		t.Fatalf("IdleConnTimeout = %v, want 90s", transport.IdleConnTimeout)
	}
	if transport.TLSHandshakeTimeout != 10*time.Second {
		t.Fatalf("TLSHandshakeTimeout = %v, want 10s", transport.TLSHandshakeTimeout)
	}
	if transport.ExpectContinueTimeout != 1*time.Second {
		t.Fatalf("ExpectContinueTimeout = %v, want 1s", transport.ExpectContinueTimeout)
	}
}
