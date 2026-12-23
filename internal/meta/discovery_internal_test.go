package meta

import (
	"slices"
	"testing"
)

func TestTokenize(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		text string
		want []string
	}{
		{
			name: "camelCase",
			text: "searchJiraIssuesUsingJql",
			want: []string{"search", "jira", "issues", "using", "jql"},
		},
		{
			name: "snake and kebab separators",
			text: "search_slack-messages",
			want: []string{"search", "slack", "messages"},
		},
		{
			name: "digits",
			text: "retry2Times_503",
			want: []string{"retry", "2", "times", "503"},
		},
		{
			name: "punctuation only",
			text: "!!!",
			want: []string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := tokenize(tt.text)
			if !slices.Equal(got, tt.want) {
				t.Fatalf("tokenize(%q) = %v, want %v", tt.text, got, tt.want)
			}
		})
	}
}

func TestQueryTerms(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		query string
		want  []string
	}{
		{
			name:  "removes stop words",
			query: "the search for tools",
			want:  []string{"search", "tools"},
		},
		{
			name:  "deduplicates preserving first-seen order",
			query: "tools search tools Search",
			want:  []string{"tools", "search"},
		},
		{
			name:  "punctuation only",
			query: "?!...",
			want:  []string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := queryTerms(tt.query)
			if !slices.Equal(got, tt.want) {
				t.Fatalf("queryTerms(%q) = %v, want %v", tt.query, got, tt.want)
			}
		})
	}
}
