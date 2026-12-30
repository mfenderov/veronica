package httpkit

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const forbiddenOriginBody = `{"type":"error","error":{"type":"permission_error","message":"forbidden request origin"}}`

// IsLoopbackAddr reports whether addr is a host:port with a loopback host.
func IsLoopbackAddr(addr string) (bool, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return false, fmt.Errorf("invalid address %q: %w", addr, err)
	}
	if err := validatePort(port); err != nil {
		return false, fmt.Errorf("invalid address %q: %w", addr, err)
	}
	return isLoopbackHost(host), nil
}

// LoopbackGuard rejects requests whose Host or Origin is not loopback.
func LoopbackGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackHostHeader(r.Host) || !originAllowed(r.Header.Get("Origin")) {
			writeForbiddenOrigin(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func validatePort(port string) error {
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return errors.New("invalid port")
	}
	return nil
}

func isLoopbackHostHeader(value string) bool {
	host, port, err := net.SplitHostPort(value)
	if err != nil {
		return isLoopbackHost(trimIPv6Brackets(value))
	}
	if err := validatePort(port); err != nil {
		return false
	}
	return isLoopbackHost(host)
}

func trimIPv6Brackets(host string) string {
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		return host[1 : len(host)-1]
	}
	return host
}

func isLoopbackHost(host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return strings.EqualFold(host, "localhost")
}

func originAllowed(origin string) bool {
	if origin == "" {
		return true
	}
	if strings.EqualFold(origin, "null") {
		return false
	}
	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return originURLAllowed(parsed)
}

func originURLAllowed(parsed *url.URL) bool {
	if parsed.User != nil {
		return false
	}
	return isHTTPScheme(parsed.Scheme) && isLoopbackHost(parsed.Hostname())
}

func isHTTPScheme(scheme string) bool {
	return strings.EqualFold(scheme, "http") || strings.EqualFold(scheme, "https")
}

func writeForbiddenOrigin(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write([]byte(forbiddenOriginBody))
}
