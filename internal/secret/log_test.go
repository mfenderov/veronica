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

func TestRedactAttrRedactsSecretGroups(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		log  func(*slog.Logger)
	}{
		{
			name: "slog group attribute",
			log: func(logger *slog.Logger) {
				logger.Info("request", slog.Group("token", "value", "group-secret-value"))
			},
		},
		{
			name: "logger with secret group",
			log: func(logger *slog.Logger) {
				logger.WithGroup("authorization").Info("request", "value", "bearer-secret-value")
			},
		},
		{
			name: "nested case-insensitive secret group",
			log: func(logger *slog.Logger) {
				logger.WithGroup("safe").WithGroup("API_KEY").Info("request", "value", "nested-secret-value")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{ReplaceAttr: RedactAttr}))
			tt.log(logger)
			out := buf.String()
			if strings.Contains(out, "-secret-value") {
				t.Fatalf("secret leaked: %s", out)
			}
			if !strings.Contains(out, "[REDACTED]") {
				t.Fatalf("log has no redaction marker: %s", out)
			}
		})
	}
}

func TestRedactAttrPassesThroughSafeGroups(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{ReplaceAttr: RedactAttr}))
	logger.WithGroup("safe").Info("request", "provider", "work-router", "path", "/z/work/v1/messages")
	out := buf.String()
	if strings.Contains(out, "[REDACTED]") {
		t.Fatalf("safe group was redacted: %s", out)
	}
	if !strings.Contains(out, "work-router") || !strings.Contains(out, "/z/work/v1/messages") {
		t.Fatalf("safe attrs were dropped: %s", out)
	}
	attr := RedactAttr([]string{"safe"}, slog.String("provider", "work-router"))
	if attr.Value.String() != "work-router" {
		t.Fatalf("safe attr changed: %#v", attr.Value)
	}
	denied := RedactAttr([]string{"safe", "Refresh_Token"}, slog.String("value", "secret-value"))
	if denied.Value.String() != "[REDACTED]" {
		t.Fatalf("denied group attr = %#v, want [REDACTED]", denied.Value)
	}
}
