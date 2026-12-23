package meta_test

import (
	"fmt"
	"testing"

	"github.com/mfenderov/veronica/internal/domain"
	"github.com/mfenderov/veronica/internal/meta"
	"github.com/mfenderov/veronica/internal/registry"
)

func BenchmarkSearchTools(b *testing.B) {
	reg := registry.New()
	modules := []string{"slack", "atlassian", "honeycomb", "parallel", "chrome-devtools", "shopify-dev", "markitdown", "duckduckgo", "context7", "mark42"}
	descriptions := []string{
		"Searches for messages and files in Slack channels",
		"Search Jira issues and Confluence pages by query",
		"Run a query against a Honeycomb dataset and return results",
		"Search the web and return relevant excerpts",
		"Take a browser snapshot and interact with page elements",
		"Search documentation chunks for the storefront platform",
		"Convert a document or URL to markdown",
		"Search DuckDuckGo for web results",
		"Query library documentation for a package",
		"Recall nodes from the knowledge graph",
	}
	for mi, mod := range modules {
		tools := make([]domain.Tool, 0, 16)
		for i := 0; i < 16; i++ {
			tools = append(tools, domain.Tool{
				Name:        fmt.Sprintf("tool_%d_%d", mi, i),
				Description: descriptions[mi] + " with extra details and sample parameter guidance",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"query": map[string]any{"type": "string", "description": "search query"},
						"limit": map[string]any{"type": "integer", "description": "maximum results"},
					},
					"required": []string{"query"},
				},
			})
		}
		registerModule(b, reg, mod, tools...)
	}
	h := meta.NewHandler(reg, nil, nil)
	if _, err := h.SearchTools(b.Context(), "search slack messages", 5); err != nil {
		b.Fatalf("warm SearchTools failed: %v", err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := h.SearchTools(b.Context(), "search slack messages", 5); err != nil {
			b.Fatalf("SearchTools failed: %v", err)
		}
	}
}
