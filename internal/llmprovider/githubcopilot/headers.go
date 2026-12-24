package githubcopilot

import (
	"encoding/json"
	"net/http"
)

func applyCopilotHeaders(h http.Header, integrationID, requestID, initiator string, vision bool) {
	h.Set("Copilot-Integration-Id", integrationID)
	h.Set("Editor-Version", editorVersion)
	h.Set("Editor-Plugin-Version", editorPluginVersion)
	h.Set("User-Agent", copilotUserAgent)
	h.Set("Openai-Intent", "conversation-panel")
	h.Set("X-GitHub-Api-Version", gitHubAPIVersion)
	h.Set("X-Request-Id", requestID)
	h.Set("X-Initiator", initiator)
	if vision {
		h.Set("Copilot-Vision-Request", "true")
	} else {
		h.Del("Copilot-Vision-Request")
	}
}

func initiatorFromBody(body []byte) string {
	var parsed struct {
		Messages []struct {
			Role string `json:"role"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || len(parsed.Messages) == 0 {
		return "agent"
	}
	if parsed.Messages[len(parsed.Messages)-1].Role == "user" {
		return "user"
	}
	return "agent"
}

func hasVisionContent(body []byte) bool {
	var parsed struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return false
	}
	for _, message := range parsed.Messages {
		if contentHasImage(message.Content) {
			return true
		}
	}
	return false
}

func contentHasImage(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var items []struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return false
	}
	for _, item := range items {
		if item.Type == "image" {
			return true
		}
	}
	return false
}
