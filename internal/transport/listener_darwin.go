//go:build darwin

package transport

import "syscall"

const soReusePort = syscall.SO_REUSEPORT
