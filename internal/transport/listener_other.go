//go:build !linux && !darwin

package transport

import "net"

// ListenReusePort falls back to a plain listener on platforms without
// SO_REUSEPORT.
func ListenReusePort(addr string) (net.Listener, error) {
	return net.Listen("tcp", addr)
}
