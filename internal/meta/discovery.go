package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"

	"github.com/mfenderov/veronica/internal/domain"
)

const (
	// DefaultSearchLimit is the number of ranked tools returned when limit is not positive.
	DefaultSearchLimit = 5
	// MaxSearchLimit caps the number of ranked tools returned by SearchTools.
	MaxSearchLimit = 20

	bm25K1 = 1.2
	bm25B  = 0.75
)

// ToolSearchResult is the JSON payload returned by veronica_search_tools.
type ToolSearchResult struct {
	Query string        `json:"query"`
	Total int           `json:"total"`
	Tools []domain.Tool `json:"tools"`
}

// SearchTools ranks catalog tools against a free-text query using BM25.
func (h *Handler) SearchTools(_ context.Context, query string, limit int) (ToolSearchResult, error) {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return ToolSearchResult{}, errors.New("query is required")
	}
	limit = normalizeSearchLimit(limit)
	ranked := h.searchSnapshot().rank(trimmed, queryTerms(trimmed))
	count := min(limit, len(ranked))
	tools := make([]domain.Tool, 0, count)
	for _, match := range ranked[:count] {
		tools = append(tools, match.tool)
	}
	return ToolSearchResult{Query: trimmed, Total: len(ranked), Tools: tools}, nil
}

// InvokeTool forwards a call to a catalog tool and returns its result unchanged.
func (h *Handler) InvokeTool(ctx context.Context, name string, arguments any) (domain.ToolResult, error) {
	if strings.TrimSpace(name) == "" {
		return domain.ToolResult{}, errors.New("tool name is required")
	}
	return h.registry.CallTool(ctx, domain.ToolCall{ToolName: name, Arguments: arguments})
}

// normalizeSearchLimit applies the default and maximum search result limits.
func normalizeSearchLimit(limit int) int {
	if limit <= 0 {
		return DefaultSearchLimit
	}
	if limit > MaxSearchLimit {
		return MaxSearchLimit
	}
	return limit
}

// clearSearchIndex drops the cached tool index when the catalog changes.
func (h *Handler) clearSearchIndex() {
	h.searchMu.Lock()
	h.searchIndex = nil
	h.searchMu.Unlock()
}

// searchSnapshot returns the cached index, building it from the live catalog on first use.
// A search that races a catalog change may briefly reuse the pre-change snapshot;
// the registry's change listener clears the cache for later calls.
func (h *Handler) searchSnapshot() *toolIndex {
	h.searchMu.RLock()
	index := h.searchIndex
	h.searchMu.RUnlock()
	if index != nil {
		return index
	}

	h.searchMu.Lock()
	defer h.searchMu.Unlock()
	if h.searchIndex == nil {
		h.searchIndex = buildToolIndex(h.registry.ListTools())
	}
	return h.searchIndex
}

type toolIndex struct {
	docs      []toolDoc
	avgLength float64
}

type toolDoc struct {
	tool   domain.Tool
	tokens []weightedToken
	length float64
}

type weightedToken struct {
	text   string
	weight float64
}

type rankedTool struct {
	tool  domain.Tool
	score float64
}

var tokenPattern = regexp.MustCompile(`[A-Z]+[a-z]*|[a-z]+|\d+`)

var stopWords = map[string]struct{}{
	"a": {}, "an": {}, "the": {}, "to": {}, "for": {}, "of": {}, "in": {},
	"on": {}, "at": {}, "by": {}, "with": {}, "and": {}, "or": {}, "is": {},
	"are": {}, "be": {}, "how": {}, "can": {}, "do": {}, "i": {}, "it": {},
	"my": {}, "me": {}, "from": {}, "that": {}, "this": {},
}

// tokenize splits text on punctuation and camelCase boundaries and lowercases each token.
func tokenize(text string) []string {
	tokens := tokenPattern.FindAllString(text, -1)
	for i, token := range tokens {
		tokens[i] = strings.ToLower(token)
	}
	return tokens
}

// queryTerms returns the unique non-stopword tokens of a query in order.
func queryTerms(query string) []string {
	var terms []string
	seen := make(map[string]struct{})
	for _, token := range tokenize(query) {
		if _, stop := stopWords[token]; stop {
			continue
		}
		if _, duplicate := seen[token]; duplicate {
			continue
		}
		seen[token] = struct{}{}
		terms = append(terms, token)
	}
	return terms
}

type schemaProperty struct {
	Description string `json:"description"`
	Enum        []any  `json:"enum"`
}

type schemaShape struct {
	Properties map[string]schemaProperty `json:"properties"`
	Required   []string                  `json:"required"`
}

// schemaText flattens an input schema into searchable property and requirement text.
func schemaText(schema any) string {
	raw, err := json.Marshal(schema)
	if err != nil {
		return ""
	}
	var shape schemaShape
	if err := json.Unmarshal(raw, &shape); err != nil {
		return ""
	}
	return strings.Join(schemaParts(shape), " ")
}

func schemaParts(shape schemaShape) []string {
	parts := make([]string, 0, len(shape.Properties)+len(shape.Required))
	for _, name := range sortedPropertyNames(shape.Properties) {
		parts = append(parts, name)
		parts = append(parts, propertyParts(shape.Properties[name])...)
	}
	return append(parts, shape.Required...)
}

func sortedPropertyNames(properties map[string]schemaProperty) []string {
	names := make([]string, 0, len(properties))
	for name := range properties {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func propertyParts(prop schemaProperty) []string {
	parts := make([]string, 0, len(prop.Enum)+1)
	if prop.Description != "" {
		parts = append(parts, prop.Description)
	}
	for _, value := range prop.Enum {
		parts = append(parts, fmt.Sprint(value))
	}
	return parts
}

// buildToolIndex indexes every catalog tool and computes the average document length.
func buildToolIndex(tools []domain.Tool) *toolIndex {
	docs := make([]toolDoc, 0, len(tools))
	var totalLength float64
	for _, tool := range tools {
		doc := buildToolDoc(tool)
		docs = append(docs, doc)
		totalLength += doc.length
	}
	index := &toolIndex{docs: docs}
	if len(docs) > 0 {
		index.avgLength = totalLength / float64(len(docs))
	}
	return index
}

func buildToolDoc(tool domain.Tool) toolDoc {
	doc := toolDoc{tool: tool}
	addWeightedTokens(&doc, tool.Name, 3)
	addWeightedTokens(&doc, tool.OriginModule, 2)
	addWeightedTokens(&doc, tool.Description, 1)
	addWeightedTokens(&doc, schemaText(tool.InputSchema), 1)
	return doc
}

func addWeightedTokens(doc *toolDoc, text string, weight float64) {
	for _, token := range tokenize(text) {
		doc.tokens = append(doc.tokens, weightedToken{text: token, weight: weight})
		doc.length += weight
	}
}

// tokenWeight scores how closely a query token and document token match.
func tokenWeight(query, doc string) float64 {
	if query == doc {
		return 1
	}
	shorter, longer := doc, query
	if len(shorter) > len(longer) {
		shorter, longer = longer, shorter
	}
	if len(shorter) >= 4 && strings.HasPrefix(longer, shorter) {
		return 0.6
	}
	return 0
}

func (d toolDoc) termFrequency(term string) float64 {
	var tf float64
	for _, token := range d.tokens {
		tf += token.weight * tokenWeight(term, token.text)
	}
	return tf
}

func (idx *toolIndex) documentFrequency(terms []string) []int {
	df := make([]int, len(terms))
	for i, term := range terms {
		for _, doc := range idx.docs {
			if doc.termFrequency(term) > 0 {
				df[i]++
			}
		}
	}
	return df
}

func (idx *toolIndex) bm25(tf float64, df int, n, docLen float64) float64 {
	if tf == 0 || df == 0 || idx.avgLength == 0 {
		return 0
	}
	idf := math.Log(1 + (n-float64(df)+0.5)/(float64(df)+0.5))
	norm := bm25K1 * (1 - bm25B + bm25B*docLen/idx.avgLength)
	return idf * (tf * (bm25K1 + 1)) / (tf + norm)
}

func (idx *toolIndex) scoreDoc(doc toolDoc, query string, terms []string, df []int) float64 {
	var score float64
	for i, term := range terms {
		score += idx.bm25(doc.termFrequency(term), df[i], float64(len(idx.docs)), doc.length)
	}
	if strings.EqualFold(query, doc.tool.Name) {
		score += 1e6
	}
	return score
}

func (idx *toolIndex) rank(query string, terms []string) []rankedTool {
	if len(terms) == 0 || len(idx.docs) == 0 {
		return nil
	}
	df := idx.documentFrequency(terms)
	ranked := make([]rankedTool, 0, len(idx.docs))
	for _, doc := range idx.docs {
		score := idx.scoreDoc(doc, query, terms, df)
		if score > 0 {
			ranked = append(ranked, rankedTool{tool: doc.tool, score: score})
		}
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		return ranksBefore(ranked[i], ranked[j])
	})
	return ranked
}

func ranksBefore(a, b rankedTool) bool {
	if a.score != b.score {
		return a.score > b.score
	}
	return a.tool.Name < b.tool.Name
}
