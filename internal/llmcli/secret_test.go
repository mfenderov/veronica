package llmcli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mfenderov/veronica/internal/llmstore"
	"github.com/mfenderov/veronica/internal/secret"
)

func testKeyPath(dir string) string {
	return filepath.Join(dir, "kek.bin")
}

func writeTestKeyFile(t *testing.T, dir string) string {
	t.Helper()
	path := testKeyPath(dir)
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	if err := os.WriteFile(path, key, 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}
	return path
}

func executeCLI(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	cmd := NewRootCmd("test")
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func runCLI(t *testing.T, dir, stdin string, args ...string) (string, error) {
	t.Helper()
	keyPath := writeTestKeyFile(t, dir)
	args = append(args, "--keystore", "key-file", "--key-file", keyPath)
	return executeCLI(t, stdin, args...)
}

func readStoredSecret(t *testing.T, dir, provider, keyName string) ([]byte, error) {
	t.Helper()
	ks, err := secret.NewKeyStore(secret.KeyStoreConfig{
		Backend: secret.BackendKeyFile,
		KeyFile: testKeyPath(dir),
	})
	if err != nil {
		t.Fatalf("NewKeyStore: %v", err)
	}
	paths, err := PathsForDir(dir)
	if err != nil {
		t.Fatalf("PathsForDir: %v", err)
	}
	store, err := llmstore.Open(t.Context(), llmstore.Options{
		Path:     paths.DB,
		KeyStore: ks,
	})
	if err != nil {
		t.Fatalf("llmstore.Open: %v", err)
	}
	defer func() { _ = store.Close() }()
	return store.GetSecret(t.Context(), provider, keyName)
}

func TestSecretSetListDeleteCycle(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	out, err := runCLI(t, dir, "tok-secret\n", "secret", "set", "hf-router", "api_key", "--config-dir", dir)
	if err != nil {
		t.Fatalf("secret set: %v (%s)", err, out)
	}
	if strings.Contains(out, "tok-secret") {
		t.Fatalf("secret leaked in output: %s", out)
	}
	if !strings.Contains(out, "stored secret hf-router/api_key") {
		t.Fatalf("set output = %q", out)
	}
	stored, err := readStoredSecret(t, dir, "hf-router", "api_key")
	if err != nil || string(stored) != "tok-secret" {
		t.Fatalf("stored secret = %q, %v; want tok-secret", stored, err)
	}
	out, err = runCLI(t, dir, "", "secret", "list", "--config-dir", dir)
	if err != nil || !strings.Contains(out, "hf-router") || !strings.Contains(out, "api_key") {
		t.Fatalf("secret list = %q, %v", out, err)
	}
	if !strings.Contains(out, "PROVIDER\tKEY_NAME\tUPDATED_AT") {
		t.Fatalf("list header missing: %q", out)
	}
	if strings.Contains(out, "tok-secret") {
		t.Fatalf("secret leaked in list output: %s", out)
	}
	out, err = runCLI(t, dir, "", "secret", "delete", "hf-router", "api_key", "--config-dir", dir)
	if err != nil {
		t.Fatalf("secret delete: %v (%s)", err, out)
	}
	if !strings.Contains(out, "deleted secret hf-router/api_key") {
		t.Fatalf("delete output = %q", out)
	}
	out, err = runCLI(t, dir, "", "secret", "list", "--config-dir", dir)
	if err != nil || !strings.Contains(out, "no secrets") {
		t.Fatalf("list after delete = %q, %v", out, err)
	}
}

func TestSecretSetRejectsArgSecret(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	out, err := runCLI(t, dir, "", "secret", "set", "hf-router", "api_key", "plaintext-arg", "--config-dir", dir)
	if err == nil {
		t.Fatal("expected error when secret is passed as argument")
	}
	if strings.Contains(out, "plaintext-arg") || strings.Contains(err.Error(), "plaintext-arg") {
		t.Fatalf("secret argument leaked: out=%q err=%v", out, err)
	}
}

func TestSecretResetDBRequiresConfirmAndBacksUp(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	paths, err := PathsForDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.DB, []byte("corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.DB+".bak", []byte("old-backup"), 0o640); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := os.WriteFile(paths.DB+suffix, []byte("stale"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, err = runCLI(t, dir, "", "secret", "reset-db", "--config-dir", dir)
	if err == nil {
		t.Fatal("expected error without --confirm-delete")
	}
	if err.Error() != "refusing to reset without --confirm-delete" {
		t.Fatalf("reset-db error = %q", err)
	}
	if data, readErr := os.ReadFile(paths.DB); readErr != nil || string(data) != "corrupt" {
		t.Fatalf("db changed without confirmation: %q, %v", data, readErr)
	}
	if data, readErr := os.ReadFile(paths.DB + ".bak"); readErr != nil || string(data) != "old-backup" {
		t.Fatalf("backup changed without confirmation: %q, %v", data, readErr)
	}
	out, err := runCLI(t, dir, "", "secret", "reset-db", "--config-dir", dir, "--confirm-delete")
	if err != nil {
		t.Fatalf("reset-db: %v (%s)", err, out)
	}
	if !strings.Contains(out, "database reset") || !strings.Contains(out, "re-enter secrets") {
		t.Fatalf("reset output = %q", out)
	}
	info, err := os.Stat(paths.DB + ".bak")
	if err != nil {
		t.Fatalf("backup missing: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("backup mode = %o, want 600", info.Mode().Perm())
	}
	backup, err := os.ReadFile(paths.DB + ".bak")
	if err != nil || string(backup) != "corrupt" {
		t.Fatalf("backup content = %q, %v; want corrupt", backup, err)
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, statErr := os.Stat(paths.DB + suffix); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("sidecar %s still exists: %v", suffix, statErr)
		}
	}
	dbInfo, err := os.Stat(paths.DB)
	if err != nil {
		t.Fatalf("fresh db missing: %v", err)
	}
	if dbInfo.Mode().Perm() != 0o600 {
		t.Fatalf("fresh db mode = %o, want 600", dbInfo.Mode().Perm())
	}
	out, err = runCLI(t, dir, "fresh\n", "secret", "set", "p", "k", "--config-dir", dir)
	if err != nil {
		t.Fatalf("set on fresh DB: %v (%s)", err, out)
	}
	out, err = runCLI(t, dir, "", "secret", "list", "--config-dir", dir)
	if err != nil || !strings.Contains(out, "p\tk\t") {
		t.Fatalf("list after reset = %q, %v", out, err)
	}
}

func TestSecretResetDBOnFreshDirectory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	out, err := runCLI(t, dir, "", "secret", "reset-db", "--config-dir", dir, "--confirm-delete")
	if err != nil {
		t.Fatalf("reset-db on fresh dir: %v (%s)", err, out)
	}
	paths, err := PathsForDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(paths.DB + ".bak"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("backup created for missing db: %v", err)
	}
	if info, err := os.Stat(paths.DB); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("fresh db stat = %v, %v", info, err)
	}
}

func TestSecretListEmpty(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	out, err := runCLI(t, dir, "", "secret", "list", "--config-dir", dir)
	if err != nil {
		t.Fatalf("secret list: %v (%s)", err, out)
	}
	if strings.TrimSpace(out) != "no secrets" {
		t.Fatalf("empty list output = %q", out)
	}
}

func TestSecretSetRejectsEmptyAndTrimsNewlines(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	out, err := runCLI(t, dir, "\r\n", "secret", "set", "p", "empty", "--config-dir", dir)
	if err == nil {
		t.Fatalf("expected empty secret error, got output %q", out)
	}
	out, err = runCLI(t, dir, "  padded value  \r\n", "secret", "set", "p", "k", "--config-dir", dir)
	if err != nil {
		t.Fatalf("set: %v (%s)", err, out)
	}
	if strings.Contains(out, "padded") {
		t.Fatalf("secret leaked in set output: %q", out)
	}
	got, err := readStoredSecret(t, dir, "p", "k")
	if err != nil || string(got) != "  padded value  " {
		t.Fatalf("stored secret = %q, %v; want trimmed newline only", got, err)
	}
}

func TestSecretListRejectsInvalidKeystore(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	paths, err := PathsForDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out, err := executeCLI(t, "", "secret", "list", "--config-dir", dir, "--keystore", "bogus")
	if err == nil {
		t.Fatalf("expected invalid keystore error, got %q", out)
	}
	if !strings.Contains(err.Error(), "unknown keystore backend") {
		t.Fatalf("error = %v", err)
	}
	if _, statErr := os.Stat(paths.DB); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("database created despite invalid keystore: %v", statErr)
	}
}

func TestSecretCommandsErrorOnCorruptDatabase(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	paths, err := PathsForDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	writeTestKeyFile(t, dir)
	if err := os.WriteFile(paths.DB, []byte("corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	keyArgs := []string{"--config-dir", dir, "--keystore", "key-file", "--key-file", testKeyPath(dir)}
	out, err := executeCLI(t, "", append([]string{"secret", "list"}, keyArgs...)...)
	if err == nil {
		t.Fatalf("expected corrupt database error, got %q", out)
	}
	const secretValue = "do-not-leak-token-123"
	out, err = runCLI(t, dir, secretValue+"\n", "secret", "set", "p", "k", "--config-dir", dir)
	if err == nil {
		t.Fatalf("expected corrupt database error on set, got %q", out)
	}
	if strings.Contains(out, secretValue) || strings.Contains(err.Error(), secretValue) {
		t.Fatalf("secret leaked on open error: out=%q err=%v", out, err)
	}
}

func TestPersistentFlagsAcceptedInAnyPosition(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	keyPath := writeTestKeyFile(t, dir)
	out, err := executeCLI(t, "v\n",
		"--config-dir", dir,
		"--keystore", "key-file",
		"--key-file", keyPath,
		"secret", "set", "p", "k",
	)
	if err != nil {
		t.Fatalf("set with leading flags: %v (%s)", err, out)
	}
	out, err = executeCLI(t, "",
		"secret", "list",
		"--config-dir", dir,
		"--keystore", "key-file",
		"--key-file", keyPath,
	)
	if err != nil || !strings.Contains(out, "p\tk\t") {
		t.Fatalf("list with trailing flags = %q, %v", out, err)
	}
}

func TestVersionCommand(t *testing.T) {
	t.Parallel()
	out, err := executeCLI(t, "", "version")
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	if out != "veronica-llm version test\n" {
		t.Fatalf("version output = %q", out)
	}
}

func TestDefaultPathsUseVeronicaConfigDir(t *testing.T) {
	t.Parallel()
	paths, err := PathsForDir("/tmp/example")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(paths.LLMConfig) != "llm.yaml" || filepath.Base(paths.DB) != "llm.db" || filepath.Base(paths.PID) != "veronica-llm.pid" {
		t.Fatalf("unexpected paths: %+v", paths)
	}
	if paths.ConfigDir != "/tmp/example" || paths.LLMConfig != "/tmp/example/llm.yaml" || paths.DB != "/tmp/example/llm.db" || paths.PID != "/tmp/example/veronica-llm.pid" {
		t.Fatalf("unexpected paths: %+v", paths)
	}
	if _, err := PathsForDir(""); err == nil {
		t.Fatal("PathsForDir empty should error")
	}
	if _, err := PathsForDir("   "); err == nil {
		t.Fatal("PathsForDir whitespace should error")
	}
}

func TestDefaultPathsUsesHomeConfigDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	paths, err := DefaultPaths()
	if err != nil {
		t.Fatal(err)
	}
	wantDir := filepath.Join(home, ".config", "veronica")
	want := Paths{
		ConfigDir: wantDir,
		LLMConfig: filepath.Join(wantDir, "llm.yaml"),
		DB:        filepath.Join(wantDir, "llm.db"),
		PID:       filepath.Join(wantDir, "veronica-llm.pid"),
	}
	if paths != want {
		t.Fatalf("DefaultPaths = %+v, want %+v", paths, want)
	}
	resolved, err := resolvePaths(globalOptions{})
	if err != nil || resolved != want {
		t.Fatalf("resolvePaths without config dir = %+v, %v; want %+v", resolved, err, want)
	}
	customDir := filepath.Join(home, "custom")
	resolved, err = resolvePaths(globalOptions{configDir: customDir})
	if err != nil || resolved.ConfigDir != customDir {
		t.Fatalf("resolvePaths with config dir = %+v, %v", resolved, err)
	}
}

func TestDefaultPathsErrorsWithoutHome(t *testing.T) {
	t.Setenv("HOME", "")
	if _, err := DefaultPaths(); err == nil {
		t.Fatal("DefaultPaths without HOME should error")
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) {
	return 0, errors.New("boom")
}

func TestReadSecret(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{name: "plain", in: "value", want: "value"},
		{name: "trailing lf", in: "value\n", want: "value"},
		{name: "trailing crlf", in: "value\r\n", want: "value"},
		{name: "multiple newlines", in: "value\n\r\n", want: "value"},
		{name: "preserves spaces", in: "  value  \n", want: "  value  "},
		{name: "empty", in: "", wantErr: true},
		{name: "only newlines", in: "\r\n", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := readSecret(strings.NewReader(tt.in), false, 0)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("readSecret(%q) = %q, want error", tt.in, got)
				}
				return
			}
			if err != nil || string(got) != tt.want {
				t.Fatalf("readSecret(%q) = %q, %v; want %q", tt.in, got, err, tt.want)
			}
		})
	}
	t.Run("reader error", func(t *testing.T) {
		t.Parallel()
		if _, err := readSecret(errReader{}, false, 0); err == nil {
			t.Fatal("readSecret with failing reader should error")
		}
	})
	t.Run("tty invalid fd error", func(t *testing.T) {
		t.Parallel()
		if _, err := readSecret(strings.NewReader(""), true, -1); err == nil {
			t.Fatal("readSecret with invalid tty fd should error")
		}
	})
}

func TestCopyAtomicErrors(t *testing.T) {
	t.Parallel()
	t.Run("copy error", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if err := copyAtomic(errReader{}, filepath.Join(dir, "llm.db.bak")); err == nil {
			t.Fatal("copyAtomic with failing reader should error")
		}
		assertNoBackupTemps(t, dir)
	})
	t.Run("missing destination directory", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if err := copyAtomic(strings.NewReader("data"), filepath.Join(dir, "missing", "llm.db.bak")); err == nil {
			t.Fatal("copyAtomic with missing destination dir should error")
		}
	})
	t.Run("rename onto directory", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		dst := filepath.Join(dir, "llm.db.bak")
		if err := os.Mkdir(dst, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := copyAtomic(strings.NewReader("data"), dst); err == nil {
			t.Fatal("copyAtomic onto a directory should error")
		}
		assertNoBackupTemps(t, dir)
	})
}

func assertNoBackupTemps(t *testing.T, dir string) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, ".llm-db-backup-*"))
	if err != nil {
		t.Fatalf("glob temp backups: %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("leftover backup temps: %v", matches)
	}
}

func TestTerminalFD(t *testing.T) {
	t.Parallel()
	if _, isTTY := terminalFD(strings.NewReader("x")); isTTY {
		t.Fatal("strings.Reader reported as terminal")
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	defer func() { _ = w.Close() }()
	if _, isTTY := terminalFD(r); isTTY {
		t.Fatal("pipe reported as terminal")
	}
}
