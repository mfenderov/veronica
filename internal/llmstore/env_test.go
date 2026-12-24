package llmstore

import (
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSQLiteSurvivesMalformedEnv(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "x.db")
	ctx := t.Context()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestOpenInChild$", "-test.count=1", "-test.v")
	child.Env = append([]string{"hains/MacSec/libesafenet.dylib"}, os.Environ()...)
	child.Env = append(child.Env, "LLMSTORE_CHILD_DB="+dbPath)
	out, err := child.CombinedOutput()
	if err != nil || strings.Contains(string(out), "TODOTODO") || !strings.Contains(string(out), "opened 1") {
		t.Fatalf("malformed env entry broke SQLite open: %v\n%s", err, out)
	}
}

func TestOpenInChild(t *testing.T) {
	path := os.Getenv("LLMSTORE_CHILD_DB")
	if path == "" {
		t.Skip("run by TestSQLiteSurvivesMalformedEnv")
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var n int
	if err := db.QueryRow("SELECT 1").Scan(&n); err != nil {
		t.Fatal(err)
	}
	t.Log("opened 1")
}
