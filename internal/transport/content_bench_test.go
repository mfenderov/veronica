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
		if converted.Text == "" {
			b.Fatal("conversion dropped text")
		}
		back := toMCPContent(converted)
		if _, ok := back.(mcp.TextContent); !ok {
			b.Fatalf("unexpected content type %T", back)
		}
	}
}
