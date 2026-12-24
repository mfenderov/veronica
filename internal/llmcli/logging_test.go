package llmcli

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestConfigureLoggingRedactsCredentialAttrs(t *testing.T) {
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })

	var buf bytes.Buffer
	ConfigureLogging(&buf)
	slog.Info("request", "authorization", "Bearer super-secret-token", "token", "raw-token", "provider", "hf")

	out := buf.String()
	if strings.Contains(out, "super-secret-token") || strings.Contains(out, "raw-token") {
		t.Fatalf("secret leaked in log output: %s", out)
	}
	if got := strings.Count(out, "[REDACTED]"); got != 2 {
		t.Fatalf("redaction markers = %d, want 2: %s", got, out)
	}
	if !strings.Contains(out, `"provider":"hf"`) {
		t.Fatalf("non-secret attr missing: %s", out)
	}
}
