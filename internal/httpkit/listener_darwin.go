//go:build darwin

package httpkit

import "syscall"

const soReusePort = syscall.SO_REUSEPORT
