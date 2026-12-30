package secret

import (
	"log/slog"
	"strings"
)

// RedactAttr replaces slog attributes whose keys name credentials, or that
// live under a group whose name names credentials, with the redaction marker.
// It is intended for slog.HandlerOptions.ReplaceAttr.
func RedactAttr(groups []string, a slog.Attr) slog.Attr {
	if isSecretLogKey(a.Key) || hasSecretLogGroup(groups) {
		return slog.String(a.Key, redacted)
	}
	return a
}

func hasSecretLogGroup(groups []string) bool {
	for _, group := range groups {
		if isSecretLogKey(group) {
			return true
		}
	}
	return false
}

func isSecretLogKey(key string) bool {
	switch strings.ToLower(key) {
	case "authorization", "token", "secret", "password", "api_key", "apikey", "cookie", "set-cookie", "refresh_token":
		return true
	}
	return false
}
