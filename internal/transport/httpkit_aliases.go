package transport

import (
	"net"
	"net/http"

	"github.com/mfenderov/veronica/internal/httpkit"
)

// WithBearerAuth delegates to httpkit.WithBearerAuth.
func WithBearerAuth(next http.Handler, token string) http.Handler {
	return httpkit.WithBearerAuth(next, token)
}

// ListenReusePort delegates to httpkit.ListenReusePort.
func ListenReusePort(addr string) (net.Listener, error) {
	return httpkit.ListenReusePort(addr)
}

// ListenerFromFD delegates to httpkit.ListenerFromFD.
func ListenerFromFD(fd int) (net.Listener, error) {
	return httpkit.ListenerFromFD(fd)
}
