package osutil

import (
	"context"
	"errors"
	"os/exec"
	"runtime"
	"strings"
)

// BrowserCommand returns the platform browser launcher command and its arguments.
func BrowserCommand(goos, targetURL string) (string, []string) {
	if goos == "darwin" {
		return "open", []string{targetURL}
	}
	if goos == "windows" {
		return "rundll32", []string{"url.dll,FileProtocolHandler", targetURL}
	}
	return "xdg-open", []string{targetURL}
}

// OpenBrowser starts the platform browser for targetURL without invoking a shell.
func OpenBrowser(ctx context.Context, targetURL string) error {
	if strings.HasPrefix(targetURL, "-") {
		return errors.New("browser URL must not start with '-'")
	}
	bin, args := BrowserCommand(runtime.GOOS, targetURL)
	return exec.CommandContext(ctx, bin, args...).Start()
}
