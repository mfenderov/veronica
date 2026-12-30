package opencodego

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

const maxSessionBytes = 128

func resolveSession(header http.Header, body []byte, zone llmdomain.Zone, providerID string) string {
	session := headerSession(header)
	if session == "" {
		session = claudeSession(body)
	}
	if session == "" {
		session = derivedSession(body, zone, providerID)
	}
	return namespaceSession(zone, session)
}

func headerSession(header http.Header) string {
	if header == nil {
		return ""
	}
	return sanitizeSessionValue(header.Get("x-opencode-session"))
}

func sanitizeSessionValue(raw string) string {
	return strings.TrimSpace(stripControlChars(raw))
}

func stripControlChars(raw string) string {
	var builder strings.Builder
	builder.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x20 || raw[i] == 0x7f {
			continue
		}
		builder.WriteByte(raw[i])
	}
	return builder.String()
}

func containsControl(raw []byte) bool {
	for _, b := range raw {
		if b < 0x20 || b == 0x7f {
			return true
		}
	}
	return false
}

func claudeSession(body []byte) string {
	var parsed struct {
		Metadata struct {
			UserID    json.RawMessage `json:"user_id"`
			SessionID string          `json:"session_id"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return ""
	}
	if session := userIDSession(parsed.Metadata.UserID); session != "" {
		return session
	}
	return sanitizeSessionValue(parsed.Metadata.SessionID)
}

func userIDSession(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var userID string
	if err := json.Unmarshal(raw, &userID); err != nil {
		return ""
	}
	var nested struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal([]byte(userID), &nested); err != nil {
		return ""
	}
	return sanitizeSessionValue(nested.SessionID)
}

func derivedSession(body []byte, zone llmdomain.Zone, providerID string) string {
	input := string(zone) + "\x00" + providerID + "\x00" + firstUserMessageText(body) + "\x00" + systemRaw(body)
	sum := sha256.Sum256([]byte(input))
	id := sum[:16]
	id[6] = (id[6] & 0x0f) | 0x50
	id[8] = (id[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[0:4], id[4:6], id[6:8], id[8:10], id[10:16])
}

func firstUserMessageText(body []byte) string {
	var parsed struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return ""
	}
	for _, message := range parsed.Messages {
		if message.Role == "user" {
			return contentText(message.Content)
		}
	}
	return ""
}

func contentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return ""
	}
	texts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if block.Type == "text" && block.Text != "" {
			texts = append(texts, block.Text)
		}
	}
	return strings.Join(texts, "\n")
}

func systemRaw(body []byte) string {
	var parsed struct {
		System json.RawMessage `json:"system"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return ""
	}
	return string(parsed.System)
}

func namespaceSession(zone llmdomain.Zone, session string) string {
	namespaced := escapeSessionPart(string(zone)) + ":" + escapeSessionPart(session)
	if len(namespaced) > maxSessionBytes {
		sum := sha256.Sum256([]byte(namespaced))
		return hex.EncodeToString(sum[:])
	}
	return namespaced
}

func escapeSessionPart(raw string) string {
	raw = strings.ReplaceAll(raw, `\`, `\\`)
	return strings.ReplaceAll(raw, ":", `\:`)
}
