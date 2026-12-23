package transport

import (
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mfenderov/veronica/internal/domain"
)

func TestToMCPContentUsesNativePassthrough(t *testing.T) {
	t.Parallel()

	original := mcp.ImageContent{Type: "image", Data: "aW1n", MIMEType: "image/png"}
	converted := toToolContent(original)
	if converted.Native == nil {
		t.Fatal("expected toToolContent to retain the native content")
	}
	back := toMCPContent(converted)
	image, ok := back.(mcp.ImageContent)
	if !ok {
		t.Fatalf("expected mcp.ImageContent, got %T", back)
	}
	if image.Data != original.Data || image.MIMEType != original.MIMEType {
		t.Fatalf("native content changed: got %+v want %+v", image, original)
	}
}

func TestToMCPContentPrefersNativeOverRaw(t *testing.T) {
	t.Parallel()

	content := domain.ToolContent{
		Type:   domain.ContentTypeText,
		Text:   "raw text",
		Raw:    []byte(`{"type":"text","text":"raw text"}`),
		Native: mcp.TextContent{Type: "text", Text: "native"},
	}
	back := toMCPContent(content)
	text, ok := back.(mcp.TextContent)
	if !ok {
		t.Fatalf("expected mcp.TextContent, got %T", back)
	}
	if text.Text != "native" {
		t.Fatalf("expected native content to win over Raw, got %q", text.Text)
	}
}

func TestToMCPContentFallsBackWhenNativeWrongType(t *testing.T) {
	t.Parallel()

	content := domain.ToolContent{
		Type:   domain.ContentTypeText,
		Text:   "fallback text",
		Raw:    []byte(`{"type":"text","text":"raw text"}`),
		Native: "not an mcp content",
	}
	back := toMCPContent(content)
	text, ok := back.(mcp.TextContent)
	if !ok {
		t.Fatalf("expected mcp.TextContent, got %T", back)
	}
	if !strings.Contains(text.Text, "raw text") {
		t.Fatalf("expected Raw fallback to win, got %q", text.Text)
	}
}

func TestToMCPContentNonTextWithNilNative(t *testing.T) {
	t.Parallel()

	content := domain.ToolContent{Type: domain.ContentTypeImage, Data: "aW1n", MIMEType: "image/png"}
	back := toMCPContent(content)
	if _, ok := back.(mcp.ImageContent); !ok {
		t.Fatalf("expected rebuilt mcp.ImageContent, got %T", back)
	}
}
