//go:build linux

package transport

// SO_REUSEPORT from asm-generic/socket.h (Linux does not expose it in the
// frozen syscall package).
const soReusePort = 0x0f
