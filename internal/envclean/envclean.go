// Package envclean removes malformed entries (entries without "=") from the
// environment copy that modernc.org/libc reads, preventing libc's getenv from
// calling os.Exit(1) on macOS/Windows/BSD.
package envclean

import (
	"os"
	"strings"

	"modernc.org/libc"
)

// init runs before any caller uses modernc.org/libc and before any goroutine
// starts, so libc's environment copy is taken once here.
func init() {
	libc.SetEnviron(nil, WellFormed(os.Environ()))
}

// WellFormed returns env without entries that do not contain "=".
// Entries whose name is empty after a leading "=" (Windows' "=C:=C:\...")
// contain "=" and are kept.
func WellFormed(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if strings.Contains(kv, "=") {
			out = append(out, kv)
		}
	}
	return out
}
