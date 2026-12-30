package httpkit

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

func TestIsPublicIP(t *testing.T) {
	t.Parallel()
	cases := []struct {
		ip   string
		want bool
	}{
		{"93.184.216.34", true},
		{"2606:2800:220:1:248:1893:25c8:1946", true},
		{"8.8.8.8", true},
		{"2001:4860:4860::8888", true},
		{"127.0.0.1", false},
		{"::1", false},
		{"10.0.0.1", false},
		{"172.16.0.1", false},
		{"192.168.1.1", false},
		{"169.254.169.254", false},
		{"fe80::1", false},
		{"fc00::1", false},
		{"0.0.0.0", false},
		{"::", false},
		{"0.1.2.3", false},
		{"100.64.0.1", false},
		{"224.0.0.1", false},
		{"240.0.0.1", false},
		{"255.255.255.255", false},
		{"ff02::1", false},
		{"::ffff:127.0.0.1", false},
		{"::ffff:10.0.0.1", false},
	}
	for _, tc := range cases {
		if got := IsPublicIP(net.ParseIP(tc.ip)); got != tc.want {
			t.Errorf("IsPublicIP(%s) = %v, want %v", tc.ip, got, tc.want)
		}
	}
	if IsPublicIP(nil) {
		t.Error("IsPublicIP(nil) = true, want false")
	}
}

func TestPublicDialerRejectsNonPublicResolvedIP(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		resolved []string
	}{
		{"loopback", []string{"127.0.0.1"}},
		{"private", []string{"10.1.2.3"}},
		{"link-local metadata", []string{"169.254.169.254"}},
		{"loopback ipv6", []string{"::1"}},
		{"mixed public and private", []string{"93.184.216.34", "10.0.0.1"}},
		{"cgnat", []string{"100.64.0.1"}},
		{"ula ipv6", []string{"fc00::1"}},
	}
	for _, tc := range cases {
		dialCalled := false
		d := &PublicDialer{
			Lookup: func(context.Context, string) ([]net.IPAddr, error) {
				ips := make([]net.IPAddr, 0, len(tc.resolved))
				for _, raw := range tc.resolved {
					ips = append(ips, net.IPAddr{IP: net.ParseIP(raw)})
				}
				return ips, nil
			},
			Dial: func(context.Context, string, string) (net.Conn, error) {
				dialCalled = true
				return nil, errors.New("unexpected dial")
			},
		}
		conn, err := d.DialContext(t.Context(), "tcp", "api.example.com:443")
		if err == nil || err.Error() != "non-public address for host" {
			t.Errorf("%s: DialContext err = %v, want non-public address for host", tc.name, err)
		}
		if conn != nil {
			t.Errorf("%s: DialContext conn = %v, want nil", tc.name, conn)
		}
		if dialCalled {
			t.Errorf("%s: Dial was called for non-public resolution", tc.name)
		}
	}
}

func TestPublicDialerDialsValidatedIPLiteral(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		addr         string
		resolved     string
		wantDialed   string
		wantLookupAt string
	}{
		{
			name:         "ipv4",
			addr:         "api.example.com:443",
			resolved:     "93.184.216.34",
			wantDialed:   "93.184.216.34:443",
			wantLookupAt: "api.example.com",
		},
		{
			name:         "ipv6",
			addr:         "api.example.com:443",
			resolved:     "2606:2800:220:1:248:1893:25c8:1946",
			wantDialed:   "[2606:2800:220:1:248:1893:25c8:1946]:443",
			wantLookupAt: "api.example.com",
		},
		{
			name:         "original port preserved",
			addr:         "api.example.com:8443",
			resolved:     "93.184.216.34",
			wantDialed:   "93.184.216.34:8443",
			wantLookupAt: "api.example.com",
		},
	}
	for _, tc := range cases {
		clientConn, serverConn := net.Pipe()
		t.Cleanup(func() {
			_ = clientConn.Close()
			_ = serverConn.Close()
		})
		var lookupHosts []string
		var dialedNetwork, dialedAddress string
		d := &PublicDialer{
			Lookup: func(_ context.Context, host string) ([]net.IPAddr, error) {
				lookupHosts = append(lookupHosts, host)
				return []net.IPAddr{{IP: net.ParseIP(tc.resolved)}}, nil
			},
			Dial: func(_ context.Context, network, address string) (net.Conn, error) {
				dialedNetwork = network
				dialedAddress = address
				return clientConn, nil
			},
		}
		conn, err := d.DialContext(t.Context(), "tcp", tc.addr)
		if err != nil {
			t.Fatalf("%s: DialContext err = %v, want nil", tc.name, err)
		}
		if conn != clientConn {
			t.Errorf("%s: DialContext conn = %v, want pipe client conn", tc.name, conn)
		}
		if dialedNetwork != "tcp" {
			t.Errorf("%s: dialed network = %q, want tcp", tc.name, dialedNetwork)
		}
		if dialedAddress != tc.wantDialed {
			t.Errorf("%s: dialed address = %q, want %q", tc.name, dialedAddress, tc.wantDialed)
		}
		if len(lookupHosts) != 1 || lookupHosts[0] != tc.wantLookupAt {
			t.Errorf("%s: lookup hosts = %v, want [%s]", tc.name, lookupHosts, tc.wantLookupAt)
		}
	}
}

func TestPublicDialerFallsBackToNextPublicIP(t *testing.T) {
	t.Parallel()
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
	})
	var dialed []string
	d := &PublicDialer{
		Lookup: func(_ context.Context, _ string) ([]net.IPAddr, error) {
			return []net.IPAddr{
				{IP: net.ParseIP("93.184.216.34")},
				{IP: net.ParseIP("93.184.216.35")},
			}, nil
		},
		Dial: func(_ context.Context, _, address string) (net.Conn, error) {
			dialed = append(dialed, address)
			if len(dialed) == 1 {
				return nil, errors.New("first address unavailable")
			}
			return clientConn, nil
		},
	}
	conn, err := d.DialContext(t.Context(), "tcp", "api.example.com:443")
	if err != nil {
		t.Fatalf("DialContext err = %v, want fallback success", err)
	}
	if conn != clientConn {
		t.Fatalf("DialContext conn = %v, want pipe client conn", conn)
	}
	if len(dialed) != 2 || dialed[0] != "93.184.216.34:443" || dialed[1] != "93.184.216.35:443" {
		t.Fatalf("dialed addresses = %v, want both validated addresses in order", dialed)
	}
}

func TestPublicDialerReturnsLastErrorWhenAllAddressesFail(t *testing.T) {
	t.Parallel()
	firstErr := errors.New("first failed")
	lastErr := errors.New("last failed")
	var dialed int
	d := &PublicDialer{
		Lookup: func(_ context.Context, _ string) ([]net.IPAddr, error) {
			return []net.IPAddr{
				{IP: net.ParseIP("93.184.216.34")},
				{IP: net.ParseIP("93.184.216.35")},
			}, nil
		},
		Dial: func(_ context.Context, _, _ string) (net.Conn, error) {
			dialed++
			if dialed == 1 {
				return nil, firstErr
			}
			return nil, lastErr
		},
	}
	if _, err := d.DialContext(t.Context(), "tcp", "api.example.com:443"); !errors.Is(err, lastErr) {
		t.Fatalf("DialContext err = %v, want last error %v", err, lastErr)
	}
	if dialed != 2 {
		t.Fatalf("dial calls = %d, want 2", dialed)
	}
}

func TestPublicDialerRejectsIPLiteralHost(t *testing.T) {
	t.Parallel()
	for _, addr := range []string{"127.0.0.1:443", "10.0.0.1:443", "[::1]:443", "[fe80::1]:443"} {
		lookupCalled := false
		dialCalled := false
		d := &PublicDialer{
			Lookup: func(context.Context, string) ([]net.IPAddr, error) {
				lookupCalled = true
				return nil, errors.New("unexpected lookup")
			},
			Dial: func(context.Context, string, string) (net.Conn, error) {
				dialCalled = true
				return nil, errors.New("unexpected dial")
			},
		}
		conn, err := d.DialContext(t.Context(), "tcp", addr)
		if err == nil || err.Error() != "non-public address" {
			t.Errorf("DialContext(%q) err = %v, want non-public address", addr, err)
		}
		if conn != nil {
			t.Errorf("DialContext(%q) conn = %v, want nil", addr, conn)
		}
		if lookupCalled {
			t.Errorf("DialContext(%q) called Lookup for an IP literal", addr)
		}
		if dialCalled {
			t.Errorf("DialContext(%q) called Dial for a non-public IP literal", addr)
		}
	}
}

func TestPublicDialerDialsPublicIPLiteral(t *testing.T) {
	t.Parallel()
	for _, addr := range []string{"93.184.216.34:443", "[2606:2800:220:1:248:1893:25c8:1946]:443"} {
		clientConn, serverConn := net.Pipe()
		t.Cleanup(func() {
			_ = clientConn.Close()
			_ = serverConn.Close()
		})
		lookupCalled := false
		var dialedAddress string
		d := &PublicDialer{
			Lookup: func(context.Context, string) ([]net.IPAddr, error) {
				lookupCalled = true
				return nil, errors.New("unexpected lookup")
			},
			Dial: func(_ context.Context, _, address string) (net.Conn, error) {
				dialedAddress = address
				return clientConn, nil
			},
		}
		conn, err := d.DialContext(t.Context(), "tcp", addr)
		if err != nil || conn != clientConn {
			t.Fatalf("DialContext(%q) = %v, %v; want pipe conn nil", addr, conn, err)
		}
		if lookupCalled {
			t.Errorf("DialContext(%q) called Lookup for a public IP literal", addr)
		}
		if dialedAddress != addr {
			t.Errorf("DialContext(%q) dialed %q, want %q", addr, dialedAddress, addr)
		}
	}
}

func TestPublicDialerRejectsMalformedAddress(t *testing.T) {
	t.Parallel()
	for _, addr := range []string{"", "api.example.com", "::1"} {
		lookupCalled := false
		d := &PublicDialer{
			Lookup: func(context.Context, string) ([]net.IPAddr, error) {
				lookupCalled = true
				return nil, errors.New("unexpected lookup")
			},
		}
		if _, err := d.DialContext(t.Context(), "tcp", addr); err == nil {
			t.Errorf("DialContext(%q) err = nil, want split error", addr)
		}
		if lookupCalled {
			t.Errorf("DialContext(%q) called Lookup for a malformed address", addr)
		}
	}
}

func TestPublicDialerLookupError(t *testing.T) {
	t.Parallel()
	errLookup := errors.New("lookup failed")
	dialCalled := false
	d := &PublicDialer{
		Lookup: func(context.Context, string) ([]net.IPAddr, error) {
			return nil, errLookup
		},
		Dial: func(context.Context, string, string) (net.Conn, error) {
			dialCalled = true
			return nil, errors.New("unexpected dial")
		},
	}
	conn, err := d.DialContext(t.Context(), "tcp", "api.example.com:443")
	if !errors.Is(err, errLookup) {
		t.Errorf("DialContext err = %v, want %v", err, errLookup)
	}
	if conn != nil {
		t.Errorf("DialContext conn = %v, want nil", conn)
	}
	if dialCalled {
		t.Errorf("Dial was called after a lookup error")
	}
}

func TestPublicDialerEmptyLookupResult(t *testing.T) {
	t.Parallel()
	dialCalled := false
	d := &PublicDialer{
		Lookup: func(context.Context, string) ([]net.IPAddr, error) {
			return nil, nil
		},
		Dial: func(context.Context, string, string) (net.Conn, error) {
			dialCalled = true
			return nil, errors.New("unexpected dial")
		},
	}
	if _, err := d.DialContext(t.Context(), "tcp", "api.example.com:443"); err == nil {
		t.Error("DialContext err = nil, want empty resolution error")
	}
	if dialCalled {
		t.Error("Dial was called for an empty lookup result")
	}
}

func TestNewPublicTransportSettings(t *testing.T) {
	t.Parallel()
	transport := NewPublicTransport()
	if transport.Proxy != nil {
		t.Error("Proxy != nil, want nil (environment proxies bypass destination validation)")
	}
	if !transport.ForceAttemptHTTP2 {
		t.Error("ForceAttemptHTTP2 = false, want true")
	}
	if !transport.DisableCompression {
		t.Error("DisableCompression = false, want true")
	}
	if transport.ResponseHeaderTimeout != 90*time.Second {
		t.Errorf("ResponseHeaderTimeout = %v, want 90s", transport.ResponseHeaderTimeout)
	}
	if transport.MaxIdleConns != 100 {
		t.Errorf("MaxIdleConns = %d, want 100", transport.MaxIdleConns)
	}
	if transport.MaxIdleConnsPerHost != 16 {
		t.Errorf("MaxIdleConnsPerHost = %d, want 16", transport.MaxIdleConnsPerHost)
	}
	if transport.IdleConnTimeout != 90*time.Second {
		t.Errorf("IdleConnTimeout = %v, want 90s", transport.IdleConnTimeout)
	}
	if transport.TLSHandshakeTimeout != 10*time.Second {
		t.Errorf("TLSHandshakeTimeout = %v, want 10s", transport.TLSHandshakeTimeout)
	}
	if transport.DialContext == nil {
		t.Error("DialContext = nil, want public dialer")
	}
}

func TestNewPublicDialerDefaults(t *testing.T) {
	t.Parallel()
	d := NewPublicDialer()
	if d == nil || d.Lookup == nil || d.Dial == nil {
		t.Fatalf("NewPublicDialer() = %+v, want non-nil Lookup and Dial", d)
	}
}
