package llmcli

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
	"github.com/mfenderov/veronica/internal/llmstore"
)

var zoneTokenPattern = regexp.MustCompile(`^vt_[A-Za-z0-9_-]{43}$`)

func runSplitCLI(t *testing.T, dir string, args ...string) (string, string, error) {
	t.Helper()
	keyPath := writeTestKeyFile(t, dir)
	args = append(args, "--keystore", "key-file", "--key-file", keyPath)
	cmd := NewRootCmd("test")
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

func inspectStore(t *testing.T, dir string, fn func(*llmstore.Store)) {
	t.Helper()
	store, err := openStore(t.Context(), runtimeTestOpts(t, dir))
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	defer func() { _ = store.Close() }()
	fn(store)
}

func parseCreatedToken(t *testing.T, stdout string) (string, string) {
	t.Helper()
	var id, raw string
	for _, line := range strings.Split(strings.TrimRight(stdout, "\n"), "\n") {
		if value, ok := strings.CutPrefix(line, "created zone token "); ok {
			id = value
		}
		if value, ok := strings.CutPrefix(line, "token: "); ok {
			raw = value
		}
	}
	if id == "" || raw == "" {
		t.Fatalf("token create output = %q, want created id and token lines", stdout)
	}
	return id, raw
}

func TestTokenCreateListRevoke(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	out, _, err := runSplitCLI(t, dir, "token", "list", "--config-dir", dir)
	if err != nil {
		t.Fatalf("empty token list: %v (%q)", err, out)
	}
	if out != "no zone tokens\n" {
		t.Fatalf("empty token list output = %q, want no zone tokens", out)
	}

	writeLLMConfig(t, dir, minimalLLMConfig("127.0.0.1:0", "https://example.com"))
	stdout, stderr, err := runSplitCLI(t, dir, "token", "create", "work", "--label", "laptop", "--config-dir", dir)
	if err != nil {
		t.Fatalf("token create: %v (stdout=%q stderr=%q)", err, stdout, stderr)
	}
	if stderr != "" {
		t.Fatalf("token create stderr = %q, want empty", stderr)
	}
	id, raw := parseCreatedToken(t, stdout)
	if !zoneTokenPattern.MatchString(raw) {
		t.Fatalf("raw token = %q, want vt_ + 32 random bytes base64url", raw)
	}
	if strings.Count(stdout, raw) != 1 {
		t.Fatalf("token create output shows raw token %d times, want once: %q", strings.Count(stdout, raw), stdout)
	}
	for _, want := range []string{
		"created zone token " + id + "\n",
		"zone: work\n",
		"label: laptop\n",
		"token: " + raw + "\n",
		"not shown again",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("token create output = %q, missing %q", stdout, want)
		}
	}

	hash := sha256.Sum256([]byte(raw))
	var created llmdomain.ZoneToken
	inspectStore(t, dir, func(store *llmstore.Store) {
		tok, err := store.LookupZoneToken(t.Context(), hash[:])
		if err != nil {
			t.Fatalf("LookupZoneToken: %v", err)
		}
		if tok.ID != id || tok.Zone != "work" || tok.Label != "laptop" || tok.RevokedAt != nil {
			t.Fatalf("stored zone token = %+v, want id=%s zone=work label=laptop active", *tok, id)
		}
		if bytes.Equal(tok.TokenHash, []byte(raw)) {
			t.Fatal("stored token hash contains raw token")
		}
		if !bytes.Equal(tok.TokenHash, hash[:]) {
			t.Fatalf("stored token hash = %x, want sha256(raw)", tok.TokenHash)
		}
		created = *tok
	})

	listOut, stderr, err := runSplitCLI(t, dir, "token", "list", "--config-dir", dir)
	if err != nil {
		t.Fatalf("token list: %v (%q)", err, listOut)
	}
	if stderr != "" {
		t.Fatalf("token list stderr = %q, want empty", stderr)
	}
	wantList := "ID\tZONE\tLABEL\tCREATED_AT\tREVOKED_AT\n" +
		id + "\twork\tlaptop\t" + created.CreatedAt.UTC().Format(time.RFC3339) + "\tno\n"
	if listOut != wantList {
		t.Fatalf("token list output = %q, want %q", listOut, wantList)
	}
	if strings.Contains(listOut, raw) {
		t.Fatalf("token list leaked raw token: %q", listOut)
	}

	if err := os.Remove(filepath.Join(dir, "llm.yaml")); err != nil {
		t.Fatalf("remove llm.yaml: %v", err)
	}
	listOut, _, err = runSplitCLI(t, dir, "token", "list", "--config-dir", dir)
	if err != nil || listOut != wantList {
		t.Fatalf("token list without llm.yaml = %q, %v; want %q", listOut, err, wantList)
	}

	revokeOut, stderr, err := runSplitCLI(t, dir, "token", "revoke", id, "--config-dir", dir)
	if err != nil {
		t.Fatalf("token revoke: %v (%q)", err, revokeOut)
	}
	if stderr != "" {
		t.Fatalf("token revoke stderr = %q, want empty", stderr)
	}
	if revokeOut != "revoked zone token "+id+"\n" {
		t.Fatalf("token revoke output = %q, want revoked zone token %s", revokeOut, id)
	}

	inspectStore(t, dir, func(store *llmstore.Store) {
		if _, err := store.LookupZoneToken(t.Context(), hash[:]); !errors.Is(err, llmdomain.ErrTokenNotFound) {
			t.Fatalf("LookupZoneToken after revoke = %v, want ErrTokenNotFound", err)
		}
		tokens, err := store.ListZoneTokens(t.Context())
		if err != nil {
			t.Fatalf("ListZoneTokens: %v", err)
		}
		if len(tokens) != 1 || tokens[0].ID != id || tokens[0].RevokedAt == nil {
			t.Fatalf("tokens after revoke = %+v, want one revoked token", tokens)
		}
		created.RevokedAt = tokens[0].RevokedAt
	})

	revokedOut, _, err := runSplitCLI(t, dir, "token", "list", "--config-dir", dir)
	if err != nil {
		t.Fatalf("token list after revoke: %v (%q)", err, revokedOut)
	}
	wantRevoked := "ID\tZONE\tLABEL\tCREATED_AT\tREVOKED_AT\n" +
		id + "\twork\tlaptop\t" + created.CreatedAt.UTC().Format(time.RFC3339) + "\t" +
		created.RevokedAt.UTC().Format(time.RFC3339) + "\n"
	if revokedOut != wantRevoked {
		t.Fatalf("token list after revoke = %q, want %q", revokedOut, wantRevoked)
	}
	if strings.Contains(revokedOut, raw) {
		t.Fatalf("token list after revoke leaked raw token: %q", revokedOut)
	}

	missingOut, _, err := runSplitCLI(t, dir, "token", "revoke", "missing-id", "--config-dir", dir)
	if err == nil {
		t.Fatalf("revoke unknown id succeeded: %q", missingOut)
	}
	if !errors.Is(err, llmdomain.ErrTokenNotFound) || !strings.Contains(err.Error(), "token not found") {
		t.Fatalf("revoke unknown id error = %v, want wrapped ErrTokenNotFound", err)
	}
	if missingOut != "" {
		t.Fatalf("revoke unknown id stdout = %q, want empty", missingOut)
	}
}

func TestTokenCreateRejectsUnknownOrInvalidZone(t *testing.T) {
	t.Parallel()
	t.Run("unknown configured zone", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeLLMConfig(t, dir, minimalLLMConfig("127.0.0.1:0", "https://example.com"))
		out, _, err := runSplitCLI(t, dir, "token", "create", "personal", "--config-dir", dir)
		if err == nil {
			t.Fatalf("token create with unconfigured zone succeeded: %q", out)
		}
		if !strings.Contains(err.Error(), `zone "personal" is not configured`) {
			t.Fatalf("error = %v, want not configured", err)
		}
		paths, pathErr := PathsForDir(dir)
		if pathErr != nil {
			t.Fatal(pathErr)
		}
		assertNoDatabase(t, paths.DB)
	})
	t.Run("invalid zone name", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeLLMConfig(t, dir, minimalLLMConfig("127.0.0.1:0", "https://example.com"))
		out, _, err := runSplitCLI(t, dir, "token", "create", "Bad Zone", "--config-dir", dir)
		if err == nil {
			t.Fatalf("token create with invalid zone succeeded: %q", out)
		}
		if !errors.Is(err, llmdomain.ErrInvalidZone) || !strings.Contains(err.Error(), "invalid zone") {
			t.Fatalf("error = %v, want invalid zone", err)
		}
		paths, pathErr := PathsForDir(dir)
		if pathErr != nil {
			t.Fatal(pathErr)
		}
		assertNoDatabase(t, paths.DB)
	})
	t.Run("missing llm.yaml", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		out, _, err := runSplitCLI(t, dir, "token", "create", "work", "--config-dir", dir)
		if err == nil {
			t.Fatalf("token create without llm.yaml succeeded: %q", out)
		}
		if !strings.Contains(err.Error(), "llm.yaml") {
			t.Fatalf("error = %v, want llm.yaml path", err)
		}
		paths, pathErr := PathsForDir(dir)
		if pathErr != nil {
			t.Fatal(pathErr)
		}
		assertNoDatabase(t, paths.DB)
	})
	t.Run("corrupt llm.yaml", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeLLMConfig(t, dir, "zones: [\n")
		out, _, err := runSplitCLI(t, dir, "token", "create", "work", "--config-dir", dir)
		if err == nil {
			t.Fatalf("token create with corrupt llm.yaml succeeded: %q", out)
		}
		if !strings.Contains(err.Error(), "llm.yaml") {
			t.Fatalf("error = %v, want llm.yaml path", err)
		}
		paths, pathErr := PathsForDir(dir)
		if pathErr != nil {
			t.Fatal(pathErr)
		}
		assertNoDatabase(t, paths.DB)
	})
}

func TestTokenCommandsErrorOnCorruptDatabase(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeLLMConfig(t, dir, minimalLLMConfig("127.0.0.1:0", "https://example.com"))
	paths, err := PathsForDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, paths.DB, "corrupt", 0o600)
	for _, args := range [][]string{
		{"token", "list", "--config-dir", dir},
		{"token", "create", "work", "--config-dir", dir},
		{"token", "revoke", "some-id", "--config-dir", dir},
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
