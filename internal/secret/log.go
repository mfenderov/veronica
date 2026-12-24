package secret

import (
	"log/slog"
	"strings"
)

// RedactAttr replaces slog attributes whose keys name credentials with the
// redaction marker. It is intended for slog.HandlerOptions.ReplaceAttr.
func RedactAttr(_ []string, a slog.Attr) slog.Attr {
	if isSecretLogKey(a.Key) {
		return slog.String(a.Key, redacted)
	}
	return a
}

func isSecretLogKey(key string) bool {
	switch strings.ToLower(key) {
	case "authorization", "token", "secret", "password", "api_key", "apikey", "cookie", "set-cookie", "refresh_token":
		return true
	}
	return false
}
