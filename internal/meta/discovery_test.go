package meta_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"

	"github.com/mfenderov/veronica/internal/domain"
	"github.com/mfenderov/veronica/internal/meta"
	"github.com/mfenderov/veronica/internal/registry"
)

type discoveryClient struct {
	tools   []domain.Tool
	called  []domain.ToolCall
	err     error
	isError bool
}

func (c *discoveryClient) Start(context.Context) error { return nil }
func (c *discoveryClient) Stop(context.Context) error  { return nil }
func (c *discoveryClient) ListTools(context.Context) ([]domain.Tool, error) {
	return c.tools, nil
}
func (c *discoveryClient) CallTool(_ context.Context, call domain.ToolCall) (domain.ToolResult, error) {
	c.called = append(c.called, call)
	if c.err != nil {
		return domain.ToolResult{}, c.err
	}
	return domain.ToolResult{
		Content: []domain.ToolContent{{Type: "text", Text: "called " + call.ToolName}},
		IsError: c.isError,
	}, nil
}
func (c *discoveryClient) Status() domain.ModuleStatus { return domain.StatusActive }

func registerModule(t testing.TB, reg *registry.Registry, name string, tools ...domain.Tool) *discoveryClient {
	t.Helper()
	client := &discoveryClient{tools: tools}
	mod := domain.NewModule(domain.ModuleConfig{
		Name:      name,
		Transport: domain.TransportStdio,
		Command:   "/bin/" + name,
	})
	if err := reg.Register(mod, client); err != nil {
		t.Fatalf("Register %s failed: %v", name, err)
	}
	return client
}

func searchFixture(t *testing.T) *meta.Handler {
	t.Helper()
	reg := registry.New()
	registerModule(t, reg, "slack",
		domain.Tool{Name: "search_public", Description: "Searches for messages and files in public Slack channels"},
		domain.Tool{Name: "search_channels", Description: "Search Slack channels by name"},
	)
	registerModule(t, reg, "parallel",
		domain.Tool{Name: "web_search", Description: "Search the web and return relevant excerpts"},
	)
	registerModule(t, reg, "honeycomb",
		domain.Tool{
			Name:        "run_query",
			Description: "Run a query against a dataset",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"slo_id": map[string]any{"type": "string", "description": "Honeycomb SLO identifier"},
				},
				"required": []string{"slo_id"},
			},
		},
	)
	return meta.NewHandler(reg, nil, nil)
}

func TestSearchTools_RequiresQuery(t *testing.T) {
	t.Parallel()
	h := searchFixture(t)
	for _, q := range []string{"", "   "} {
		if _, err := h.SearchTools(t.Context(), q, 5); err == nil {
			t.Fatalf("expected error for query %q", q)
		}
	}
}

func TestSearchTools_RanksMatchingTools(t *testing.T) {
	t.Parallel()
	h := searchFixture(t)

	res, err := h.SearchTools(t.Context(), "search slack messages", 5)
	if err != nil {
		t.Fatalf("SearchTools failed: %v", err)
	}
	if len(res.Tools) == 0 || res.Tools[0].Name != "slack_search_public" {
		t.Fatalf("expected slack_search_public first, got %+v", res.Tools)
	}
	if res.Total < 2 {
		t.Fatalf("expected at least 2 matches, got total=%d", res.Total)
	}
	if res.Query != "search slack messages" {
		t.Fatalf("unexpected query echo %q", res.Query)
	}
}

func TestSearchTools_SearchesArgumentSchema(t *testing.T) {
	t.Parallel()
	h := searchFixture(t)

	res, err := h.SearchTools(t.Context(), "honeycomb slo identifier", 5)
	if err != nil {
		t.Fatalf("SearchTools failed: %v", err)
	}
	if len(res.Tools) == 0 || res.Tools[0].Name != "honeycomb_run_query" {
		t.Fatalf("expected honeycomb_run_query first, got %+v", res.Tools)
	}
	if res.Tools[0].InputSchema == nil {
		t.Fatal("expected inputSchema to be preserved in search results")
	}
}

func TestSearchTools_PrefixMatchesWordForms(t *testing.T) {
	t.Parallel()
	h := searchFixture(t)

	res, err := h.SearchTools(t.Context(), "message", 5)
	if err != nil {
		t.Fatalf("SearchTools failed: %v", err)
	}
	if len(res.Tools) == 0 || res.Tools[0].Name != "slack_search_public" {
		t.Fatalf("expected prefix match slack_search_public first, got %+v", res.Tools)
	}
}

func TestSearchTools_ExactNameFirst(t *testing.T) {
	t.Parallel()
	h := searchFixture(t)

	for _, query := range []string{"parallel_web_search", "PARALLEL_WEB_SEARCH"} {
		res, err := h.SearchTools(t.Context(), query, 5)
		if err != nil {
			t.Fatalf("SearchTools failed: %v", err)
		}
		if len(res.Tools) == 0 || res.Tools[0].Name != "parallel_web_search" {
			t.Fatalf("expected exact-name match first for %q, got %+v", query, res.Tools)
		}
	}
}

func TestSearchTools_DefaultAndMaxLimit(t *testing.T) {
	t.Parallel()
	reg := registry.New()
	tools := make([]domain.Tool, 0, 25)
	for i := 0; i < 25; i++ {
		tools = append(tools, domain.Tool{Name: fmt.Sprintf("search_item_%d", i), Description: "searchable tool"})
	}
	registerModule(t, reg, "bulk", tools...)
	h := meta.NewHandler(reg, nil, nil)

	res, err := h.SearchTools(t.Context(), "search", 0)
	if err != nil {
		t.Fatalf("SearchTools failed: %v", err)
	}
	if len(res.Tools) != meta.DefaultSearchLimit || res.Total != 25 {
		t.Fatalf("expected default limit %d with total 25, got len=%d total=%d", meta.DefaultSearchLimit, len(res.Tools), res.Total)
	}

	res, err = h.SearchTools(t.Context(), "search", 99)
	if err != nil {
		t.Fatalf("SearchTools failed: %v", err)
	}
	if len(res.Tools) != meta.MaxSearchLimit || res.Total != 25 {
		t.Fatalf("expected max limit %d with total 25, got len=%d total=%d", meta.MaxSearchLimit, len(res.Tools), res.Total)
	}

	res, err = h.SearchTools(t.Context(), "search", 2)
	if err != nil {
		t.Fatalf("SearchTools failed: %v", err)
	}
	if len(res.Tools) != 2 || res.Total != 25 {
		t.Fatalf("expected limit 2 with total 25, got len=%d total=%d", len(res.Tools), res.Total)
	}

	res, err = h.SearchTools(t.Context(), "search", -3)
	if err != nil {
		t.Fatalf("SearchTools failed: %v", err)
	}
	if len(res.Tools) != meta.DefaultSearchLimit || res.Total != 25 {
		t.Fatalf("expected negative limit to fall back to default %d with total 25, got len=%d total=%d",
			meta.DefaultSearchLimit, len(res.Tools), res.Total)
	}
}

func TestSearchTools_EmptyCatalogAndNoMatches(t *testing.T) {
	t.Parallel()

	empty := meta.NewHandler(registry.New(), nil, nil)
	res, err := empty.SearchTools(t.Context(), "anything", 5)
	if err != nil {
		t.Fatalf("empty catalog SearchTools failed: %v", err)
	}
	if res.Total != 0 || res.Tools == nil || len(res.Tools) != 0 {
		t.Fatalf("expected empty non-nil tools and total 0, got %+v", res)
	}

	h := searchFixture(t)
	res, err = h.SearchTools(t.Context(), "zzzznonexistent", 5)
	if err != nil {
		t.Fatalf("SearchTools failed: %v", err)
	}
	if res.Total != 0 || len(res.Tools) != 0 {
		t.Fatalf("expected no matches, got %+v", res)
	}

	res, err = h.SearchTools(t.Context(), "the of and", 5)
	if err != nil {
		t.Fatalf("stopword SearchTools failed: %v", err)
	}
	if res.Total != 0 || len(res.Tools) != 0 {
		t.Fatalf("expected stopword-only query to match nothing, got %+v", res)
	}

	res, err = h.SearchTools(t.Context(), "!!!", 5)
	if err != nil {
		t.Fatalf("punctuation-only SearchTools failed: %v", err)
	}
	if res.Total != 0 || res.Tools == nil || len(res.Tools) != 0 {
		t.Fatalf("expected empty non-nil tools and total 0 for punctuation-only query, got %+v", res)
	}
}

func TestSearchTools_CacheInvalidatedOnCatalogChange(t *testing.T) {
	t.Parallel()
	reg := registry.New()
	registerModule(t, reg, "alpha", domain.Tool{Name: "widget", Description: "alpha widget"})
	h := meta.NewHandler(reg, nil, nil)

	res, err := h.SearchTools(t.Context(), "alpha_widget", 5)
	if err != nil {
		t.Fatalf("SearchTools failed: %v", err)
	}
	if res.Total != 1 || res.Tools[0].Name != "alpha_widget" {
		t.Fatalf("expected alpha_widget, got %+v", res)
	}

	registerModule(t, reg, "beta", domain.Tool{Name: "gadget", Description: "beta gadget"})
	res, err = h.SearchTools(t.Context(), "beta_gadget", 5)
	if err != nil {
		t.Fatalf("SearchTools failed: %v", err)
	}
	if res.Total != 1 || res.Tools[0].Name != "beta_gadget" {
		t.Fatalf("expected beta_gadget after catalog change, got %+v", res)
	}

	if err := reg.Deactivate("beta"); err != nil {
		t.Fatalf("Deactivate failed: %v", err)
	}
	res, err = h.SearchTools(t.Context(), "beta_gadget", 5)
	if err != nil {
		t.Fatalf("SearchTools failed: %v", err)
	}
	if res.Total != 0 || len(res.Tools) != 0 {
		t.Fatalf("expected beta_gadget removed after deactivate, got %+v", res)
	}
}

func TestSearchTools_ConcurrentWithCatalogChanges(t *testing.T) {
	t.Parallel()
	reg := registry.New()
	registerModule(t, reg, "alpha", domain.Tool{Name: "widget", Description: "alpha widget"})
	h := meta.NewHandler(reg, nil, nil)
	if _, err := h.SearchTools(t.Context(), "widget", 5); err != nil {
		t.Fatalf("SearchTools failed: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if _, err := h.SearchTools(t.Context(), "widget", 5); err != nil {
					t.Errorf("concurrent SearchTools failed: %v", err)
				}
			}
		}()
	}
	for i := 0; i < 5; i++ {
		registerModule(t, reg, fmt.Sprintf("mod%d", i), domain.Tool{Name: "widget", Description: "widget tool"})
	}
	wg.Wait()
}

func TestInvokeTool_ForwardsAndReturnsResult(t *testing.T) {
	t.Parallel()
	reg := registry.New()
	client := registerModule(t, reg, "slack",
		domain.Tool{Name: "search_public", Description: "search"},
	)
	h := meta.NewHandler(reg, nil, nil)
	args := map[string]any{"query": "deploy"}

	res, err := h.InvokeTool(t.Context(), "slack_search_public", args)
	if err != nil {
		t.Fatalf("InvokeTool failed: %v", err)
	}
	if len(res.Content) != 1 || res.Content[0].Text != "called search_public" {
		t.Fatalf("unexpected result %+v", res)
	}
	if len(client.called) != 1 {
		t.Fatalf("expected 1 downstream call, got %d", len(client.called))
	}
	if client.called[0].ToolName != "search_public" {
		t.Fatalf("expected downstream name search_public, got %q", client.called[0].ToolName)
	}
	if !reflect.DeepEqual(client.called[0].Arguments, args) {
		t.Fatalf("arguments not forwarded unchanged: got %+v want %+v", client.called[0].Arguments, args)
	}
}

func TestInvokeTool_Errors(t *testing.T) {
	t.Parallel()
	reg := registry.New()
	registerModule(t, reg, "broken", domain.Tool{Name: "run", Description: "run"})
	h := meta.NewHandler(reg, nil, nil)

	if _, err := h.InvokeTool(t.Context(), "  ", nil); err == nil {
		t.Fatal("expected error for empty tool name")
	}

	_, err := h.InvokeTool(t.Context(), "missing_tool", nil)
	if !errors.Is(err, domain.ErrToolNotFound) {
		t.Fatalf("expected ErrToolNotFound, got %v", err)
	}
}

func TestInvokeTool_PassesThroughDownstreamIsError(t *testing.T) {
	t.Parallel()
	reg := registry.New()
	client := registerModule(t, reg, "broken", domain.Tool{Name: "run", Description: "run"})
	client.isError = true
	h := meta.NewHandler(reg, nil, nil)

	res, err := h.InvokeTool(t.Context(), "broken_run", nil)
	if err != nil {
		t.Fatalf("InvokeTool failed: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected downstream IsError result to pass through, got %+v", res)
	}
}

func TestInvokeTool_PropagatesDownstreamError(t *testing.T) {
	t.Parallel()
	reg := registry.New()
	client := registerModule(t, reg, "broken", domain.Tool{Name: "run", Description: "run"})
	boom := errors.New("boom")
	client.err = boom
	h := meta.NewHandler(reg, nil, nil)

	if _, err := h.InvokeTool(t.Context(), "broken_run", nil); !errors.Is(err, boom) {
		t.Fatalf("expected downstream error %v, got %v", boom, err)
	}
}
