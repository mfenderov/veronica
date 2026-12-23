package domain_test

import (
	"encoding/json"
	"testing"

	"github.com/mfenderov/veronica/internal/domain"
)

func TestToolContentNativeIsNotSerialized(t *testing.T) {
	t.Parallel()

	content := domain.ToolContent{
		Type:   domain.ContentTypeText,
		Text:   "hello",
		Native: map[string]any{"opaque": "transport-only"},
	}
	raw, err := json.Marshal(content)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}
	if _, exists := fields["Native"]; exists {
		t.Fatalf("Native leaked into JSON: %s", raw)
	}
	if _, exists := fields["native"]; exists {
		t.Fatalf("native leaked into JSON: %s", raw)
	}
	if fields["type"] != "text" || fields["text"] != "hello" {
		t.Fatalf("unexpected serialized fields: %s", raw)
	}
}
