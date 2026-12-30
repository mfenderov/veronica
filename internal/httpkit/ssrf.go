package httpkit

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"
)

var (
	errNonPublicAddress    = errors.New("non-public address")
	errNonPublicResolution = errors.New("non-public address for host")
	errNoResolvedAddresses = errors.New("no resolved addresses for host")
)

var nonPublicIPv4Ranges = []*net.IPNet{
	mustParseCIDR("0.0.0.0/8"),
	mustParseCIDR("100.64.0.0/10"),
	mustParseCIDR("240.0.0.0/4"),
}

// IsPublicIP reports whether ip is a public unicast address safe to dial.
func IsPublicIP(ip net.IP) bool {
	if ip == nil || ip.To16() == nil {
		return false
	}
	return !isNonPublicIP(ip) && !inNonPublicIPv4Range(ip)
}

func isNonPublicIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsUnspecified() || ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() || ip.IsMulticast() || ip.Equal(net.IPv4bcast)
}

func inNonPublicIPv4Range(ip net.IP) bool {
	for _, network := range nonPublicIPv4Ranges {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

func mustParseCIDR(cidr string) *net.IPNet {
	_, network, err := net.ParseCIDR(cidr)
	if err != nil {
		panic(err)
	}
	return network
}

// LookupIPFunc resolves a host name to IP addresses.
type LookupIPFunc func(ctx context.Context, host string) ([]net.IPAddr, error)

// DialContextFunc dials a network address.
type DialContextFunc func(ctx context.Context, network, address string) (net.Conn, error)

// PublicDialer resolves a host once, rejects non-public addresses, and dials
// the validated IP literal.
type PublicDialer struct {
	Lookup LookupIPFunc
	Dial   DialContextFunc
}

// NewPublicDialer returns a dialer using the default resolver and dialer.
func NewPublicDialer() *PublicDialer {
	return &PublicDialer{
		Lookup: net.DefaultResolver.LookupIPAddr,
		Dial:   defaultDialer().DialContext,
	}
}

// DialContext validates the host and dials only public IP addresses.
func (d *PublicDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if ip := net.ParseIP(host); ip != nil {
		return d.dialLiteral(ctx, network, host, port, ip)
	}
	return d.dialResolved(ctx, network, host, port)
}

func (d *PublicDialer) dialLiteral(ctx context.Context, network, host, port string, ip net.IP) (net.Conn, error) {
	if !IsPublicIP(ip) {
		return nil, errNonPublicAddress
	}
	return d.dial(ctx, network, net.JoinHostPort(host, port))
}

func (d *PublicDialer) dialResolved(ctx context.Context, network, host, port string) (net.Conn, error) {
	ips, err := d.lookup(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, errNoResolvedAddresses
	}
	for _, resolved := range ips {
		if !IsPublicIP(resolved.IP) {
			return nil, errNonPublicResolution
		}
	}
	var lastErr error
	for _, resolved := range ips {
		conn, err := d.dial(ctx, network, net.JoinHostPort(resolved.IP.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, lastErr
}

func (d *PublicDialer) lookup(ctx context.Context, host string) ([]net.IPAddr, error) {
	if d.Lookup == nil {
		return net.DefaultResolver.LookupIPAddr(ctx, host)
	}
	return d.Lookup(ctx, host)
}

func (d *PublicDialer) dial(ctx context.Context, network, address string) (net.Conn, error) {
	if d.Dial == nil {
		return defaultDialer().DialContext(ctx, network, address)
	}
	return d.Dial(ctx, network, address)
}

func defaultDialer() *net.Dialer {
	return &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}
}

// NewPublicTransport returns an HTTP transport that dials only public IPs.
// Proxy is intentionally nil: environment proxies resolve the destination
// themselves and would bypass PublicDialer's destination IP validation.
func NewPublicTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 nil,
		ForceAttemptHTTP2:     true,
		DisableCompression:    true,
		ResponseHeaderTimeout: 90 * time.Second,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		DialContext:           NewPublicDialer().DialContext,
	}
}
