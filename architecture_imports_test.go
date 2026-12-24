package main

import (
	"slices"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

var externalImportRules = map[string][]string{
	"modernc.org/sqlite": {"github.com/mfenderov/veronica/internal/llmstore"},
	"modernc.org/libc": {
		"github.com/mfenderov/veronica/internal/envclean",
		"github.com/mfenderov/veronica/internal/llmstore",
	},
	"github.com/mark3labs/mcp-go": {
		"github.com/mfenderov/veronica/internal/transport",
		"github.com/mfenderov/veronica/internal/client",
		"github.com/mfenderov/veronica/internal/llmmeta",
		"github.com/mfenderov/veronica/internal/mcpapp",
		"github.com/mfenderov/veronica/e2e",
		// Temporary until Task 6 moves cmd/veronica tests into internal/mcpapp.
		"github.com/mfenderov/veronica/cmd/veronica",
	},
}

func TestCheckExternalImportsFlagsViolation(t *testing.T) {
	t.Parallel()
	pkgs := []*packages.Package{{
		ID:      "github.com/mfenderov/veronica/internal/config",
		PkgPath: "github.com/mfenderov/veronica/internal/config",
		Imports: map[string]*packages.Package{"modernc.org/sqlite": {}},
	}}
	got := checkExternalImports(pkgs, externalImportRules)
	if len(got) != 1 || !strings.Contains(got[0], "modernc.org/sqlite") {
		t.Fatalf("violations = %v, want one modernc.org/sqlite violation", got)
	}
}

func TestCheckExternalImportsAllowsListedImporter(t *testing.T) {
	t.Parallel()
	pkgs := []*packages.Package{{
		ID:      "github.com/mfenderov/veronica/internal/llmstore",
		PkgPath: "github.com/mfenderov/veronica/internal/llmstore",
		Imports: map[string]*packages.Package{"modernc.org/sqlite": {}, "modernc.org/libc": {}},
	}}
	if got := checkExternalImports(pkgs, externalImportRules); len(got) != 0 {
		t.Fatalf("violations = %v, want none", got)
	}
}

func TestCheckExternalImportsNormalizesTestVariantIDs(t *testing.T) {
	t.Parallel()
	pkgs := []*packages.Package{{
		ID:      "github.com/mfenderov/veronica/internal/llmengine [github.com/mfenderov/veronica/internal/llmengine.test]",
		PkgPath: "github.com/mfenderov/veronica/internal/llmengine_test",
		Imports: map[string]*packages.Package{"github.com/mark3labs/mcp-go": {}},
	}}
	got := checkExternalImports(pkgs, externalImportRules)
	if len(got) != 1 || !strings.Contains(got[0], "mark3labs/mcp-go") {
		t.Fatalf("violations = %v, want one mcp-go violation", got)
	}
}

func TestCheckExternalImportsFlagsSubpackageViolations(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		importer string
		imp      string
	}{
		{"mcp-go subpackage", "github.com/mfenderov/veronica/internal/llmengine", "github.com/mark3labs/mcp-go/mcp"},
		{"sqlite subpackage", "github.com/mfenderov/veronica/internal/config", "modernc.org/sqlite/foo"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pkgs := []*packages.Package{{
				ID:      tt.importer,
				PkgPath: tt.importer,
				Imports: map[string]*packages.Package{tt.imp: {}},
			}}
			got := checkExternalImports(pkgs, externalImportRules)
			if len(got) != 1 || !strings.Contains(got[0], tt.imp) {
				t.Fatalf("violations = %v, want one %s violation", got, tt.imp)
			}
		})
	}
}

func TestCheckExternalImportsAllowsListedImporterSubpackage(t *testing.T) {
	t.Parallel()
	pkgs := []*packages.Package{
		{
			ID:      "github.com/mfenderov/veronica/internal/mcpapp",
			PkgPath: "github.com/mfenderov/veronica/internal/mcpapp",
			Imports: map[string]*packages.Package{"github.com/mark3labs/mcp-go/mcp": {}},
		},
		{
			ID:      "github.com/mfenderov/veronica/internal/llmstore",
			PkgPath: "github.com/mfenderov/veronica/internal/llmstore",
			Imports: map[string]*packages.Package{"modernc.org/sqlite/foo": {}},
		},
	}
	if got := checkExternalImports(pkgs, externalImportRules); len(got) != 0 {
		t.Fatalf("violations = %v, want none", got)
	}
}

func TestExternalImports(t *testing.T) {
	t.Parallel()
	cfg := &packages.Config{
		Mode:  packages.NeedName | packages.NeedImports,
		Tests: true,
		Dir:   ".",
	}
	pkgs, err := packages.Load(cfg, "./...")
	if err != nil {
		t.Fatalf("packages.Load: %v", err)
	}
	if len(pkgs) == 0 {
		t.Fatal("packages.Load returned no packages")
	}
	for _, p := range pkgs {
		for _, e := range p.Errors {
			t.Errorf("package %s: %v", p.ID, e)
		}
	}
	for _, v := range checkExternalImports(pkgs, externalImportRules) {
		t.Error(v)
	}
}

func normalizePackagePath(pkgPath, pkgID string) string {
	if pkgPath != "" {
		return strings.TrimSuffix(pkgPath, "_test")
	}
	base, _, _ := strings.Cut(pkgID, " [")
	return strings.TrimSuffix(base, "_test")
}

func checkExternalImports(pkgs []*packages.Package, allowed map[string][]string) []string {
	var violations []string
	for _, p := range pkgs {
		importer := normalizePackagePath(p.PkgPath, p.ID)
		for imp := range p.Imports {
			root, restricted := restrictedRoot(imp, allowed)
			if !restricted || slices.Contains(allowed[root], importer) {
				continue
			}
			violations = append(violations, importer+" must not import "+imp)
		}
	}
	return violations
}

func restrictedRoot(imp string, allowed map[string][]string) (string, bool) {
	for root := range allowed {
		if imp == root || strings.HasPrefix(imp, root+"/") {
			return root, true
		}
	}
	return "", false
}
