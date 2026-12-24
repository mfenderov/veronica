package httpkit

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestIsLoopbackAddr(t *testing.T) {
	t.Parallel()
	cases := []struct {
		addr string
		want bool
	}{
		{"127.0.0.1:9092", true},
		{"127.0.0.2:9092", true},
		{"localhost:9092", true},
		{"LOCALHOST:9092", true},
		{"[::1]:9092", true},
		{"[::ffff:127.0.0.1]:9092", true},
		{"0.0.0.0:9092", false},
		{":9092", false},
		{"example.com:9092", false},
	}
	for _, tc := range cases {
		got, err := IsLoopbackAddr(tc.addr)
		if err != nil || got != tc.want {
			t.Errorf("IsLoopbackAddr(%q) = %v, %v; want %v nil", tc.addr, got, err, tc.want)
		}
	}
	for _, addr := range []string{"not-an-addr", "localhost", "127.0.0.1", "[::1]", "::1:9092", "localhost:notaport", "localhost:99999"} {
		if got, err := IsLoopbackAddr(addr); err == nil || got {
			t.Errorf("IsLoopbackAddr(%q) = %v, %v; want false error", addr, got, err)
		}
	}
}

func TestLoopbackGuard(t *testing.T) {
	t.Parallel()
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	cases := []struct {
		name   string
		host   string
		origin string
		want   int
	}{
		{"loopback host no origin", "127.0.0.1:9092", "", http.StatusNoContent},
		{"loopback host without port", "127.0.0.1", "", http.StatusNoContent},
		{"localhost host", "localhost:9092", "", http.StatusNoContent},
		{"localhost host without port", "localhost", "", http.StatusNoContent},
		{"uppercase localhost host", "LOCALHOST:9092", "", http.StatusNoContent},
		{"ipv6 host", "[::1]:9092", "", http.StatusNoContent},
		{"ipv6 host without port", "[::1]", "", http.StatusNoContent},
		{"loopback origin", "127.0.0.1:9092", "http://localhost:3000", http.StatusNoContent},
		{"https loopback origin", "127.0.0.1:9092", "https://127.0.0.1:9443", http.StatusNoContent},
		{"ipv6 loopback origin", "127.0.0.1:9092", "http://[::1]:3000", http.StatusNoContent},
		{"uppercase scheme loopback origin", "127.0.0.1:9092", "HTTP://localhost:3000", http.StatusNoContent},
		{"evil host", "evil.com", "", http.StatusForbidden},
		{"sub localhost", "evil.localhost:9092", "", http.StatusForbidden},
		{"trailing dot localhost", "localhost.:9092", "", http.StatusForbidden},
		{"empty host", "", "", http.StatusForbidden},
		{"null origin", "127.0.0.1:9092", "null", http.StatusForbidden},
		{"uppercase null origin", "127.0.0.1:9092", "NULL", http.StatusForbidden},
		{"evil origin", "127.0.0.1:9092", "http://evil.com", http.StatusForbidden},
		{"subdomain localhost origin", "127.0.0.1:9092", "http://foo.localhost", http.StatusForbidden},
		{"localhost lookalike origin", "127.0.0.1:9092", "http://localhost.evil.com", http.StatusForbidden},
		{"userinfo origin", "127.0.0.1:9092", "https://user@localhost", http.StatusForbidden},
		{"userinfo with localhost host origin", "127.0.0.1:9092", "http://evil.com@localhost", http.StatusForbidden},
		{"non-http scheme origin", "127.0.0.1:9092", "ftp://localhost", http.StatusForbidden},
		{"schemeless origin", "127.0.0.1:9092", "//localhost", http.StatusForbidden},
		{"missing host origin", "127.0.0.1:9092", "http://", http.StatusForbidden},
		{"malformed origin", "127.0.0.1:9092", "http://[::1", http.StatusForbidden},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:9092/v1/messages", http.NoBody)
		req.Host = tc.host
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		rec := httptest.NewRecorder()
		LoopbackGuard(ok).ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s: status = %d, want %d", tc.name, rec.Code, tc.want)
		}
	}
}

func TestLoopbackGuardForbiddenResponse(t *testing.T) {
	t.Parallel()
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:9092/v1/messages", http.NoBody)
	req.Host = "evil.com"
	rec := httptest.NewRecorder()
	LoopbackGuard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})).ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusForbidden)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
	want := `{"type":"error","error":{"type":"permission_error","message":"forbidden request origin"}}`
	if got := rec.Body.String(); got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}
