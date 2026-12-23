package transport

import (
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
)

func BenchmarkContentConversion(b *testing.B) {
	content := mcp.TextContent{Type: "text", Text: strings.Repeat("x", 64*1024)}
	b.ReportAllocs()
	for b.Loop() {
		converted := toToolContent(content)
		if len(converted.Text) != len(content.Text) {
			b.Fatalf("conversion changed text length: got %d want %d", len(converted.Text), len(content.Text))
		}
		back := toMCPContent(converted)
		if _, ok := back.(mcp.TextContent); !ok {
			b.Fatalf("unexpected content type %T", back)
		}
	}
}
