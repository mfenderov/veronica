package secret

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestRedactAttrDenylist(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{ReplaceAttr: RedactAttr}))
	logger.Info("request", "authorization", "Bearer abc", "API_KEY", "sk-123", "path", "/z/work/v1/messages")
	out := buf.String()
	if strings.Contains(out, "Bearer abc") || strings.Contains(out, "sk-123") {
		t.Fatalf("secret leaked: %s", out)
	}
	if !strings.Contains(out, "/z/work/v1/messages") {
		t.Fatalf("non-secret attr was dropped: %s", out)
	}
}

func TestRedactAttrCoversEveryDeniedKey(t *testing.T) {
	t.Parallel()
	denied := []string{
		"authorization",
		"token",
		"secret",
		"password",
		"api_key",
		"apikey",
		"cookie",
		"set-cookie",
		"refresh_token",
		"AUTHORIZATION",
		"API_KEY",
		"Set-Cookie",
	}
	for _, key := range denied {
		attr := RedactAttr(nil, slog.String(key, "raw-secret-value"))
		value, ok := attr.Value.Any().(string)
		if !ok || value != "[REDACTED]" {
			t.Errorf("RedactAttr(%q) = %#v, want [REDACTED]", key, attr.Value.Any())
		}
	}
	if attr := RedactAttr(nil, slog.String("provider", "work-router")); attr.Value.String() != "work-router" {
		t.Errorf("non-secret attr changed: %#v", attr.Value)
	}
}

func TestRedactAttrDoesNotTouchValueTypes(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{ReplaceAttr: RedactAttr}))
	logger.Info("provider", slog.Any("credential", NewValue([]byte("sk-value-secret"))))
	if strings.Contains(buf.String(), "sk-value-secret") || !strings.Contains(buf.String(), "[REDACTED]") {
		t.Fatalf("log = %s, want redacted Value", buf.String())
	}
}
