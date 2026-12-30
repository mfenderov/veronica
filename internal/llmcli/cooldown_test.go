package llmcli

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
	"github.com/mfenderov/veronica/internal/llmstore"
)

func testCooldownRow(zone llmdomain.Zone, provider, digest, model string, kind llmdomain.CooldownKind) llmdomain.Cooldown {
	now := time.Now().UTC()
	return llmdomain.Cooldown{
		Zone:        zone,
		Provider:    provider,
		TokenDigest: digest,
		ModelID:     model,
		Kind:        kind,
		Reason:      string(kind),
		Until:       now.Add(time.Hour),
		UpdatedAt:   now,
	}
}

func defaultCooldownRows() []llmdomain.Cooldown {
	return []llmdomain.Cooldown{
		testCooldownRow("work", "p1", "d1", "", llmdomain.CooldownKindRateLimit),
		testCooldownRow("work", "p1", "d1", "m1", llmdomain.CooldownKindModelUnsupported),
		testCooldownRow("work", "p2", "d2", "", llmdomain.CooldownKindRateLimit),
		testCooldownRow("personal", "p1", "d1", "", llmdomain.CooldownKindRateLimit),
	}
}

func seedCooldownRows(t *testing.T, dir string, rows ...llmdomain.Cooldown) {
	t.Helper()
	inspectStore(t, dir, func(store *llmstore.Store) {
		for _, row := range rows {
			if err := store.UpsertCooldown(t.Context(), row); err != nil {
				t.Fatalf("UpsertCooldown(%+v): %v", row, err)
			}
		}
	})
}

func activeCooldownKey(row llmdomain.Cooldown) string {
	model := row.ModelID
	if model == "" {
		model = "*"
	}
	return fmt.Sprintf("%s/%s/%s/%s/%s", row.Zone, row.Provider, row.TokenDigest, model, row.Kind)
}

func assertActiveCooldowns(t *testing.T, dir string, want ...string) {
	t.Helper()
	var rows []llmdomain.Cooldown
	inspectStore(t, dir, func(store *llmstore.Store) {
		got, err := store.ListCooldowns(t.Context(), time.Now())
		if err != nil {
			t.Fatalf("ListCooldowns: %v", err)
		}
		rows = got
	})
	got := make([]string, 0, len(rows))
	for _, row := range rows {
		got = append(got, activeCooldownKey(row))
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("active cooldowns = %v, want %v", got, want)
	}
}

func expectedCooldownLine(row llmdomain.Cooldown) string {
	model := row.ModelID
	if model == "" {
		model = "*"
	}
	return fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
		row.Zone, row.Provider, model, row.Kind, row.Reason,
		row.Until.UTC().Format(time.RFC3339), row.TokenDigest)
}

func TestCooldownListAndClear(t *testing.T) {
	t.Parallel()
	t.Run("lists rows and clears provider scope", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		rows := defaultCooldownRows()
		seedCooldownRows(t, dir, rows...)

		out, stderr, err := runSplitCLI(t, dir, "cooldown", "list", "--config-dir", dir)
		if err != nil {
			t.Fatalf("cooldown list: %v (%q)", err, out)
		}
		if stderr != "" {
			t.Fatalf("cooldown list stderr = %q, want empty", stderr)
		}
		const header = "ZONE\tPROVIDER\tMODEL\tKIND\tREASON\tUNTIL\tTOKEN_DIGEST\n"
		if !strings.HasPrefix(out, header) {
			t.Fatalf("cooldown list output = %q, want header %q", out, header)
		}
		if lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n"); len(lines) != len(rows)+1 {
			t.Fatalf("cooldown list lines = %d, want %d: %q", len(lines), len(rows)+1, out)
		}
		for _, row := range rows {
			line := expectedCooldownLine(row)
			if !strings.Contains(out, line) {
				t.Fatalf("cooldown list output = %q, missing line %q", out, line)
			}
		}
		if !strings.Contains(out, "work\tp1\t*\trate_limit\trate_limit\t") {
			t.Fatalf("cooldown list output = %q, want provider-wide row with * model", out)
		}
		if !strings.Contains(out, "work\tp1\tm1\tmodel_unsupported\tmodel_unsupported\t") {
			t.Fatalf("cooldown list output = %q, want model-scoped row", out)
		}

		out, _, err = runSplitCLI(t, dir, "cooldown", "clear", "work/p1", "--config-dir", dir)
		if err != nil {
			t.Fatalf("cooldown clear work/p1: %v (%q)", err, out)
		}
		if out != "cleared 2 cooldown(s)\n" {
			t.Fatalf("cooldown clear work/p1 output = %q, want cleared 2 cooldown(s)", out)
		}
		assertActiveCooldowns(t, dir,
			"work/p2/d2/*/rate_limit",
			"personal/p1/d1/*/rate_limit",
		)

		out, _, err = runSplitCLI(t, dir, "cooldown", "clear", "work/p1", "--config-dir", dir)
		if err != nil {
			t.Fatalf("second cooldown clear work/p1: %v (%q)", err, out)
		}
		if out != "cleared 0 cooldown(s)\n" {
			t.Fatalf("second cooldown clear output = %q, want cleared 0 cooldown(s)", out)
		}

		out, _, err = runSplitCLI(t, dir, "cooldown", "clear", "work/p2", "--token-digest", "d2", "--config-dir", dir)
		if err != nil {
			t.Fatalf("cooldown clear work/p2: %v (%q)", err, out)
		}
		if out != "cleared 1 cooldown(s)\n" {
			t.Fatalf("cooldown clear work/p2 output = %q, want cleared 1 cooldown(s)", out)
		}
		assertActiveCooldowns(t, dir, "personal/p1/d1/*/rate_limit")

		out, _, err = runSplitCLI(t, dir, "cooldown", "clear", "personal/p1", "--config-dir", dir)
		if err != nil {
			t.Fatalf("cooldown clear personal/p1: %v (%q)", err, out)
		}
		if out != "cleared 1 cooldown(s)\n" {
			t.Fatalf("cooldown clear personal/p1 output = %q, want cleared 1 cooldown(s)", out)
		}
		assertActiveCooldowns(t, dir)

		out, _, err = runSplitCLI(t, dir, "cooldown", "list", "--config-dir", dir)
		if err != nil || out != "no active cooldowns\n" {
			t.Fatalf("empty cooldown list = %q, %v; want no active cooldowns", out, err)
		}
	})

	t.Run("clears only matching token digest", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		seedCooldownRows(t, dir,
			testCooldownRow("work", "p2", "d2", "", llmdomain.CooldownKindRateLimit),
			testCooldownRow("work", "p2", "d3", "", llmdomain.CooldownKindRateLimit),
		)
		out, _, err := runSplitCLI(t, dir, "cooldown", "clear", "work/p2", "--token-digest", "d2", "--config-dir", dir)
		if err != nil {
			t.Fatalf("cooldown clear with digest: %v (%q)", err, out)
		}
		if out != "cleared 1 cooldown(s)\n" {
			t.Fatalf("cooldown clear output = %q, want cleared 1 cooldown(s)", out)
		}
		assertActiveCooldowns(t, dir, "work/p2/d3/*/rate_limit")
	})

	t.Run("clears only model-scoped row", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		seedCooldownRows(t, dir, defaultCooldownRows()...)
		out, _, err := runSplitCLI(t, dir, "cooldown", "clear", "work/p1/m1", "--config-dir", dir)
		if err != nil {
			t.Fatalf("cooldown clear work/p1/m1: %v (%q)", err, out)
		}
		if out != "cleared 1 cooldown(s)\n" {
			t.Fatalf("cooldown clear output = %q, want cleared 1 cooldown(s)", out)
		}
		assertActiveCooldowns(t, dir,
			"work/p1/d1/*/rate_limit",
			"work/p2/d2/*/rate_limit",
			"personal/p1/d1/*/rate_limit",
		)
		listOut, _, err := runSplitCLI(t, dir, "cooldown", "list", "--config-dir", dir)
		if err != nil {
			t.Fatalf("cooldown list: %v (%q)", err, listOut)
		}
		if !strings.Contains(listOut, "work\tp1\t*\trate_limit") {
			t.Fatalf("cooldown list output = %q, want provider-wide row preserved", listOut)
		}
		if strings.Contains(listOut, "model_unsupported") {
			t.Fatalf("cooldown list output = %q, want model row removed", listOut)
		}
	})

	t.Run("model scope supports slashes", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		seedCooldownRows(t, dir, testCooldownRow("work", "p1", "d1", "org/model", llmdomain.CooldownKindModelUnsupported))
		out, _, err := runSplitCLI(t, dir, "cooldown", "clear", "work/p1/org", "--config-dir", dir)
		if err != nil {
			t.Fatalf("cooldown clear work/p1/org: %v (%q)", err, out)
		}
		if out != "cleared 0 cooldown(s)\n" {
			t.Fatalf("cooldown clear work/p1/org output = %q, want cleared 0 cooldown(s)", out)
		}
		assertActiveCooldowns(t, dir, "work/p1/d1/org/model/model_unsupported")

		out, _, err = runSplitCLI(t, dir, "cooldown", "clear", "work/p1/org/model", "--config-dir", dir)
		if err != nil {
			t.Fatalf("cooldown clear work/p1/org/model: %v (%q)", err, out)
		}
		if out != "cleared 1 cooldown(s)\n" {
			t.Fatalf("cooldown clear work/p1/org/model output = %q, want cleared 1 cooldown(s)", out)
		}
		assertActiveCooldowns(t, dir)
	})

	t.Run("rejects malformed scopes", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name               string
			scope              string
			wantErrInvalidZone bool
		}{
			{name: "missing provider", scope: "work"},
			{name: "missing zone", scope: "/p1"},
			{name: "empty provider", scope: "work/"},
			{name: "empty model", scope: "work/p1/"},
			{name: "empty provider with model", scope: "work//m1"},
			{name: "empty scope", scope: ""},
			{name: "invalid zone uppercase", scope: "Work/p1", wantErrInvalidZone: true},
			{name: "invalid zone space", scope: "Bad Zone/p1", wantErrInvalidZone: true},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				out, _, err := runSplitCLI(t, dir, "cooldown", "clear", tt.scope, "--config-dir", dir)
				if err == nil {
					t.Fatalf("cooldown clear scope %q succeeded: %q", tt.scope, out)
				}
				if !strings.Contains(err.Error(), "invalid cooldown scope") {
					t.Fatalf("error = %v, want invalid cooldown scope", err)
				}
				if tt.wantErrInvalidZone && !errors.Is(err, llmdomain.ErrInvalidZone) {
					t.Fatalf("error = %v, want ErrInvalidZone", err)
				}
				if out != "" {
					t.Fatalf("cooldown clear scope %q output = %q, want empty", tt.scope, out)
				}
				paths, pathErr := PathsForDir(dir)
				if pathErr != nil {
					t.Fatal(pathErr)
				}
				assertNoDatabase(t, paths.DB)
			})
		}
	})
}

func TestCooldownCommandsErrorOnCorruptDatabase(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	paths, err := PathsForDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, paths.DB, "corrupt", 0o600)
	for _, args := range [][]string{
		{"cooldown", "list", "--config-dir", dir},
		{"cooldown", "clear", "work/p1", "--config-dir", dir},
	} {
		out, _, err := runSplitCLI(t, dir, args...)
		if err == nil {
			t.Fatalf("%v on corrupt database succeeded: %q", args, out)
		}
		if out != "" {
			t.Fatalf("%v output = %q, want empty", args, out)
		}
	}
}

func TestClearMatchingCooldownsStoreError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store, err := openStore(t.Context(), runtimeTestOpts(t, dir))
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	scope, err := parseCooldownScope("work/p1")
	if err != nil {
		t.Fatalf("parseCooldownScope: %v", err)
	}
	rows := []llmdomain.Cooldown{testCooldownRow("work", "p1", "d1", "", llmdomain.CooldownKindRateLimit)}
	cleared, err := clearMatchingCooldowns(t.Context(), store, rows, scope, "")
	if err == nil {
		t.Fatalf("clearMatchingCooldowns on closed store = %d, nil; want error", cleared)
	}
	if cleared != 0 {
		t.Fatalf("clearMatchingCooldowns count = %d, want 0", cleared)
	}
}
