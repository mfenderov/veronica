package llmstore

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
	"github.com/mfenderov/veronica/internal/secret"
)

func newTestStoreWithKeyStore(t *testing.T) (*Store, string, secret.KeyStore) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "llm.db")
	ks, err := secret.NewKeyStore(secret.KeyStoreConfig{})
	if err != nil {
		t.Fatalf("NewKeyStore: %v", err)
	}
	st, err := Open(t.Context(), Options{Path: path, KeyStore: ks})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, path, ks
}

func newTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	st, path, _ := newTestStoreWithKeyStore(t)
	return st, path
}

func TestOpenCreates0600FilesAndSidecars(t *testing.T) {
	t.Parallel()
	st, path := newTestStore(t)
	if err := st.PutSecret(t.Context(), "prov", "key", []byte("v")); err != nil {
		t.Fatalf("PutSecret: %v", err)
	}
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Stat(p)
		if err != nil {
			if os.IsNotExist(err) && (p == path+"-wal" || p == path+"-shm") {
				continue
			}
			t.Fatalf("Stat %s: %v", p, err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s mode = %o, want 600", p, info.Mode().Perm())
		}
	}
}

func TestOpenAppliesSQLitePragmas(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	ctx := t.Context()
	if got := st.db.Stats().MaxOpenConnections; got != 1 {
		t.Errorf("MaxOpenConnections = %d, want 1", got)
	}
	var journalMode string
	if err := st.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil || journalMode != "wal" {
		t.Errorf("journal_mode = %q, %v; want wal", journalMode, err)
	}
	checks := []struct {
		pragma string
		want   int
	}{
		{"PRAGMA busy_timeout", 5000},
		{"PRAGMA foreign_keys", 1},
		{"PRAGMA secure_delete", 1},
		{"PRAGMA temp_store", 2},
	}
	for _, check := range checks {
		var got int
		if err := st.db.QueryRowContext(ctx, check.pragma).Scan(&got); err != nil || got != check.want {
			t.Errorf("%s = %d, %v; want %d", check.pragma, got, err, check.want)
		}
	}
}

func TestDSNPragmasOnFreshConnection(t *testing.T) {
	t.Parallel()
	st, path := newTestStore(t)
	_ = st
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, tc := range []struct {
		pragma string
		want   string
	}{
		{"PRAGMA busy_timeout", "5000"},
		{"PRAGMA foreign_keys", "1"},
		{"PRAGMA secure_delete", "1"},
		{"PRAGMA temp_store", "2"},
		{"PRAGMA journal_mode", "wal"},
	} {
		var got string
		if err := db.QueryRow(tc.pragma).Scan(&got); err != nil {
			t.Fatalf("%s: %v", tc.pragma, err)
		}
		if !strings.EqualFold(got, tc.want) {
			t.Errorf("%s = %q, want %q", tc.pragma, got, tc.want)
		}
	}
}

func TestReopenSidecarsStay0600(t *testing.T) {
	t.Parallel()
	st, path, ks := newTestStoreWithKeyStore(t)
	if err := st.PutSecret(t.Context(), "p", "k", []byte("v")); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(t.Context(), Options{Path: path, KeyStore: ks})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	if err := reopened.PutSecret(t.Context(), "p", "k2", []byte("v2")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Stat(p)
		if err != nil {
			if os.IsNotExist(err) && (p == path+"-wal" || p == path+"-shm") {
				continue
			}
			t.Fatalf("Stat %s: %v", p, err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s mode = %o, want 600", p, info.Mode().Perm())
		}
	}
}

func TestApplyMigrationRollsBackOnFailure(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	ctx := t.Context()
	bad := migration{
		Version: 99,
		SQL:     "CREATE TABLE should_rollback (id INTEGER); INSERT INTO missing_table VALUES (1);",
	}
	now := func() time.Time { return time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC) }
	if err := applyMigration(ctx, st.db, bad, now); err == nil {
		t.Fatal("applyMigration with failing SQL = nil error, want error")
	}
	var count int
	if err := st.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE name = 'should_rollback'").Scan(&count); err != nil || count != 0 {
		t.Fatalf("rolled-back table count = %d, %v; want 0", count, err)
	}
	if err := st.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations WHERE version = 99").Scan(&count); err != nil || count != 0 {
		t.Fatalf("rolled-back migration rows = %d, %v; want 0", count, err)
	}
}

func TestAllMigrationsOrderedWithV2(t *testing.T) {
	t.Parallel()
	migrations := allMigrations()
	if len(migrations) != 2 || migrations[0].Version != 1 || migrations[1].Version != 2 {
		t.Fatalf("allMigrations versions = %+v, want [1 2]", migrations)
	}
}

func TestOpenBacksUpBeforePendingMigration(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "llm.db")
	ks, err := secret.NewKeyStore(secret.KeyStoreConfig{})
	if err != nil {
		t.Fatalf("NewKeyStore: %v", err)
	}
	st, err := Open(t.Context(), Options{Path: path, KeyStore: ks})
	if err != nil {
		t.Fatal(err)
	}
	// Removing every recorded version forces migrations 1 and 2 to run again;
	// Open must snapshot the existing database before each pending migration.
	if _, err := st.db.ExecContext(t.Context(), "DELETE FROM schema_migrations"); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	st2, err := Open(t.Context(), Options{Path: path, KeyStore: ks})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()
	backups := []struct {
		path  string
		count int
	}{
		{path: path + ".pre-v1.bak", count: 0},
		{path: path + ".pre-v2.bak", count: 1},
	}
	for _, backup := range backups {
		assertBackupSnapshot(t, backup.path, backup.count)
	}
}

func TestMigrationBackupDoesNotOverwriteExistingBackup(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "llm.db")
	ks, err := secret.NewKeyStore(secret.KeyStoreConfig{})
	if err != nil {
		t.Fatalf("NewKeyStore: %v", err)
	}
	st, err := Open(ctx, Options{Path: path, KeyStore: ks})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := st.db.ExecContext(ctx, "DELETE FROM schema_migrations WHERE version = 2"); err != nil {
		t.Fatalf("delete v2 schema row: %v", err)
	}
	_ = st.Close()

	backupPath := path + ".pre-v2.bak"
	const sentinel = "existing pre-v2 backup sentinel"
	if err := os.WriteFile(backupPath, []byte(sentinel), 0o600); err != nil {
		t.Fatalf("write existing backup: %v", err)
	}

	reopened, err := Open(ctx, Options{Path: path, KeyStore: ks})
	if err != nil {
		t.Fatalf("reopen with pending v2: %v", err)
	}
	var applied int
	if err := reopened.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations WHERE version = 2").Scan(&applied); err != nil || applied != 1 {
		t.Fatalf("v2 migration applied count = %d, %v; want 1", applied, err)
	}
	got, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatalf("read existing backup: %v", err)
	}
	if string(got) != sentinel {
		t.Fatalf("existing backup overwritten: got %q, want %q", got, sentinel)
	}
	assertNoBackupTemps(t, filepath.Dir(path))
	if err := reopened.Close(); err != nil {
		t.Fatalf("close reopened: %v", err)
	}

	if err := os.Remove(backupPath); err != nil {
		t.Fatalf("remove backup: %v", err)
	}
	st2, err := Open(ctx, Options{Path: path, KeyStore: ks})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := st2.db.ExecContext(ctx, "DELETE FROM schema_migrations WHERE version = 2"); err != nil {
		t.Fatalf("delete v2 schema row: %v", err)
	}
	_ = st2.Close()

	created, err := Open(ctx, Options{Path: path, KeyStore: ks})
	if err != nil {
		t.Fatalf("reopen to create missing backup: %v", err)
	}
	defer func() { _ = created.Close() }()
	assertBackupSnapshot(t, backupPath, 1)
	assertNoBackupTemps(t, filepath.Dir(path))
}

func TestMigrationBackupIsWALConsistent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "llm.db")
	ks, err := secret.NewKeyStore(secret.KeyStoreConfig{})
	if err != nil {
		t.Fatalf("NewKeyStore: %v", err)
	}
	storeA, err := Open(ctx, Options{Path: path, KeyStore: ks})
	if err != nil {
		t.Fatalf("Open A: %v", err)
	}
	defer func() { _ = storeA.Close() }()
	if err := storeA.PutSecret(ctx, "hf", "api_key", []byte("wal-secret")); err != nil {
		t.Fatalf("PutSecret: %v", err)
	}
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	if err := storeA.InsertRequestLog(ctx, llmdomain.RequestLog{RequestID: "req-wal", Timestamp: now}); err != nil {
		t.Fatalf("InsertRequestLog: %v", err)
	}
	if _, err := storeA.db.ExecContext(ctx, "DELETE FROM schema_migrations WHERE version = 2"); err != nil {
		t.Fatalf("delete v2 schema row: %v", err)
	}
	if size := fileSizeOrZero(t, path+"-wal"); size == 0 {
		t.Fatal("WAL size before migration = 0, want > 0")
	}

	storeB, err := Open(ctx, Options{Path: path, KeyStore: ks})
	if err != nil {
		t.Fatalf("Open B: %v", err)
	}
	defer func() { _ = storeB.Close() }()

	backup := path + ".pre-v2.bak"
	info, err := os.Stat(backup)
	if err != nil {
		t.Fatalf("backup missing: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("backup mode = %o, want 600", info.Mode().Perm())
	}
	if info.Size() == 0 {
		t.Fatal("backup file is empty")
	}

	backupDB := openBackupReadOnly(t, backup)
	var secretRows, logRows, maxVersion int
	if err := backupDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM secrets WHERE provider = 'hf' AND key_name = 'api_key'").Scan(&secretRows); err != nil {
		t.Fatalf("query backup secrets: %v", err)
	}
	if secretRows != 1 {
		t.Errorf("backup secret rows = %d, want 1", secretRows)
	}
	if err := backupDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM request_logs WHERE request_id = 'req-wal'").Scan(&logRows); err != nil {
		t.Fatalf("query backup request_logs: %v", err)
	}
	if logRows != 1 {
		t.Errorf("backup request_log rows = %d, want 1", logRows)
	}
	if err := backupDB.QueryRowContext(ctx, "SELECT MAX(version) FROM schema_migrations").Scan(&maxVersion); err != nil {
		t.Fatalf("query backup schema version: %v", err)
	}
	if maxVersion != 1 {
		t.Errorf("backup MAX(version) = %d, want 1", maxVersion)
	}
}

func TestApplyMigrationSkipsAlreadyAppliedVersion(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	ctx := t.Context()
	now := func() time.Time { return time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC) }
	alreadyApplied := migration{Version: 2, SQL: "CREATE TABLE should_not_exist (id INTEGER);"}
	if err := applyMigration(ctx, st.db, alreadyApplied, now); err != nil {
		t.Fatalf("applyMigration on recorded version = %v, want nil", err)
	}
	var tableCount, versionCount int
	if err := st.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE name = 'should_not_exist'").Scan(&tableCount); err != nil || tableCount != 0 {
		t.Errorf("skipped migration table count = %d, %v; want 0", tableCount, err)
	}
	if err := st.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations WHERE version = 2").Scan(&versionCount); err != nil || versionCount != 1 {
		t.Errorf("version 2 row count = %d, %v; want 1", versionCount, err)
	}
	if _, err := st.db.ExecContext(ctx, "INSERT INTO schema_migrations (version, applied_at) VALUES (50, ?)", formatTime(now())); err != nil {
		t.Fatal(err)
	}
	preRecorded := migration{Version: 50, SQL: "INSERT INTO missing_table VALUES (1);"}
	if err := applyMigration(ctx, st.db, preRecorded, now); err != nil {
		t.Fatalf("applyMigration on pre-recorded version = %v, want nil", err)
	}
	if err := st.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations WHERE version = 50").Scan(&versionCount); err != nil || versionCount != 1 {
		t.Errorf("version 50 row count = %d, %v; want 1", versionCount, err)
	}
}

type gatedKeyStore struct {
	mu            sync.Mutex
	data          map[string][]byte
	missing       int
	secondGet     chan struct{}
	secondOne     sync.Once
	setCalls      int
	entryLockPath string
}

func (s *gatedKeyStore) EntryLockPath() (string, error) { return s.entryLockPath, nil }

func newGatedKeyStore() *gatedKeyStore {
	return &gatedKeyStore{data: make(map[string][]byte), secondGet: make(chan struct{})}
}

func (s *gatedKeyStore) Get(ctx context.Context, name string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if value, ok := s.data[name]; ok {
		s.mu.Unlock()
		return bytes.Clone(value), nil
	}
	s.missing++
	waiter := s.missing <= 2
	if s.missing >= 2 {
		s.secondOne.Do(func() { close(s.secondGet) })
	}
	s.mu.Unlock()
	if waiter {
		select {
		case <-s.secondGet:
		case <-time.After(100 * time.Millisecond):
		}
	}
	return nil, secret.ErrKeyNotFound
}

func (s *gatedKeyStore) Set(_ context.Context, name string, value []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setCalls++
	s.data[name] = bytes.Clone(value)
	return nil
}

func (s *gatedKeyStore) Delete(_ context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data, name)
	return nil
}

func (s *gatedKeyStore) sets() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.setCalls
}

func TestOpenConcurrentFirstInitSerializesKEK(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "llm.db")
	ks := newGatedKeyStore()
	stores := make([]*Store, 2)
	errs := make([]error, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range stores {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			stores[i], errs[i] = Open(t.Context(), Options{Path: path, KeyStore: ks})
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("Open[%d] error = %v, want nil", i, err)
		}
	}
	t.Cleanup(func() {
		for _, st := range stores {
			if st != nil {
				_ = st.Close()
			}
		}
	})
	if got := ks.sets(); got != 1 {
		t.Fatalf("KEK Set calls = %d, want 1", got)
	}
	if err := stores[0].PutSecret(t.Context(), "hf", "api_key", []byte("tok")); err != nil {
		t.Fatalf("PutSecret: %v", err)
	}
	got, err := stores[1].GetSecret(t.Context(), "hf", "api_key")
	if err != nil || string(got) != "tok" {
		t.Fatalf("GetSecret via second store = %q, %v; want tok", got, err)
	}
	clear(got)
	for _, st := range stores {
		if err := st.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}
	reopened, err := Open(t.Context(), Options{Path: path, KeyStore: ks})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	got, err = reopened.GetSecret(t.Context(), "hf", "api_key")
	if err != nil || string(got) != "tok" {
		t.Fatalf("GetSecret after reopen = %q, %v; want tok", got, err)
	}
	clear(got)
	if got := ks.sets(); got != 1 {
		t.Fatalf("KEK Set calls after reopen = %d, want 1", got)
	}
}

func TestOpenConcurrentFirstInitSerializesSharedKeystoreEntry(t *testing.T) {
	t.Parallel()
	ks := newGatedKeyStore()
	ks.entryLockPath = filepath.Join(t.TempDir(), "shared-keystore.lock")
	paths := []string{
		filepath.Join(t.TempDir(), "llm.db"),
		filepath.Join(t.TempDir(), "llm.db"),
	}
	stores := make([]*Store, len(paths))
	errs := make([]error, len(paths))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, path := range paths {
		wg.Add(1)
		go func(i int, path string) {
			defer wg.Done()
			<-start
			stores[i], errs[i] = Open(t.Context(), Options{Path: path, KeyStore: ks})
		}(i, path)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("Open[%d] error = %v, want nil", i, err)
		}
	}
	if got := ks.sets(); got != 1 {
		t.Fatalf("KEK Set calls = %d, want 1", got)
	}
	for i, st := range stores {
		if err := st.PutSecret(t.Context(), "hf", "api_key", []byte("tok")); err != nil {
			t.Fatalf("store[%d] PutSecret: %v", i, err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("store[%d] Close: %v", i, err)
		}
		reopened, err := Open(t.Context(), Options{Path: paths[i], KeyStore: ks})
		if err != nil {
			t.Fatalf("store[%d] reopen: %v", i, err)
		}
		got, err := reopened.GetSecret(t.Context(), "hf", "api_key")
		if err != nil || string(got) != "tok" {
			t.Fatalf("store[%d] GetSecret after reopen = %q, %v; want tok", i, got, err)
		}
		clear(got)
		if err := reopened.Close(); err != nil {
			t.Fatalf("store[%d] close reopened: %v", i, err)
		}
	}
	if got := ks.sets(); got != 1 {
		t.Fatalf("KEK Set calls after reopen = %d, want 1", got)
	}
}

func TestReopenPreservesSecretsAndCryptoMeta(t *testing.T) {
	t.Parallel()
	st, path, ks := newTestStoreWithKeyStore(t)
	if err := st.PutSecret(t.Context(), "hf", "api_key", []byte("tok")); err != nil {
		t.Fatalf("PutSecret: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	kek, err := ks.Get(t.Context(), "kek")
	if err != nil || len(kek) != 32 {
		t.Fatalf("KEK = %d bytes, %v; want 32 bytes", len(kek), err)
	}
	reopened, err := Open(t.Context(), Options{Path: path, KeyStore: ks})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	got, err := reopened.GetSecret(t.Context(), "hf", "api_key")
	if err != nil || string(got) != "tok" {
		t.Fatalf("GetSecret after reopen = %q, %v", got, err)
	}
}

func TestOpenRejectsInvalidOptions(t *testing.T) {
	t.Parallel()
	ks, err := secret.NewKeyStore(secret.KeyStoreConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(t.Context(), Options{KeyStore: ks}); err == nil {
		t.Error("Open with empty path = nil error, want error")
	}
	if _, err := Open(t.Context(), Options{Path: filepath.Join(t.TempDir(), "llm.db")}); err == nil {
		t.Error("Open with nil KeyStore = nil error, want error")
	}
}

func TestOpenCreatesStateDir0700AndNoFreshBackup(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "state")
	path := filepath.Join(dir, "llm.db")
	ks, err := secret.NewKeyStore(secret.KeyStoreConfig{})
	if err != nil {
		t.Fatal(err)
	}
	st, err := Open(t.Context(), Options{Path: path, KeyStore: ks})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("Stat dir: %v", err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Errorf("state dir mode = %o, want 700", info.Mode().Perm())
	}
	for _, backup := range []string{path + ".pre-v1.bak", path + ".pre-v2.bak"} {
		if _, err := os.Stat(backup); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("fresh DB backup %s stat error = %v, want not-exist", backup, err)
		}
	}
}

func TestOpenUsesDefaultsAndCustomClock(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	ks, err := secret.NewKeyStore(secret.KeyStoreConfig{})
	if err != nil {
		t.Fatal(err)
	}
	st, err := Open(ctx, Options{Path: filepath.Join(t.TempDir(), "defaults.db"), KeyStore: ks})
	if err != nil {
		t.Fatalf("Open defaults: %v", err)
	}
	defer st.Close()
	if st.now == nil || st.maxRequestLogRows != 50000 || st.requestLogMaxAge != 30*24*time.Hour {
		t.Fatalf("defaults = now %v, maxRows %d, maxAge %s", st.now != nil, st.maxRequestLogRows, st.requestLogMaxAge)
	}

	fixed := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	ks2, err := secret.NewKeyStore(secret.KeyStoreConfig{})
	if err != nil {
		t.Fatal(err)
	}
	clockStore, err := Open(ctx, Options{
		Path:              filepath.Join(t.TempDir(), "clock.db"),
		KeyStore:          ks2,
		Now:               func() time.Time { return fixed },
		MaxRequestLogRows: 123,
		RequestLogMaxAge:  2 * time.Hour,
	})
	if err != nil {
		t.Fatalf("Open custom: %v", err)
	}
	defer clockStore.Close()
	if clockStore.maxRequestLogRows != 123 || clockStore.requestLogMaxAge != 2*time.Hour {
		t.Fatalf("custom options not applied: %d %s", clockStore.maxRequestLogRows, clockStore.requestLogMaxAge)
	}
	if err := clockStore.PutSecret(ctx, "p", "k", []byte("v")); err != nil {
		t.Fatalf("PutSecret: %v", err)
	}
	meta, err := clockStore.ListSecrets(ctx)
	if err != nil || len(meta) != 1 || !meta[0].UpdatedAt.Equal(fixed) {
		t.Fatalf("metadata = %+v, %v; want UpdatedAt %s", meta, err, fixed)
	}
}

func TestOpenFailsClosedOnMissingKEKForExistingMeta(t *testing.T) {
	t.Parallel()
	st, path, _ := newTestStoreWithKeyStore(t)
	if err := st.PutSecret(t.Context(), "hf", "api_key", []byte("tok")); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	freshKS, err := secret.NewKeyStore(secret.KeyStoreConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(t.Context(), Options{Path: path, KeyStore: freshKS}); err == nil {
		t.Fatal("Open with missing KEK succeeded, want error")
	}
	if _, err := freshKS.Get(t.Context(), "kek"); !errors.Is(err, secret.ErrKeyNotFound) {
		t.Fatalf("failed Open created/overwrote KEK: %v", err)
	}
}

func TestOpenFailsClosedOnKEKMismatch(t *testing.T) {
	t.Parallel()
	st, path, ks := newTestStoreWithKeyStore(t)
	if err := st.PutSecret(t.Context(), "hf", "api_key", []byte("tok")); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	if err := ks.Set(t.Context(), "kek", make([]byte, 32)); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(t.Context(), Options{Path: path, KeyStore: ks}); err == nil {
		t.Fatal("Open with mismatched KEK succeeded, want error")
	}
}

func TestOpenFailsClosedOnCorruptCryptoMeta(t *testing.T) {
	t.Parallel()
	st, path, ks := newTestStoreWithKeyStore(t)
	if _, err := st.db.ExecContext(t.Context(), "UPDATE crypto_meta SET wrapped_dek = ? WHERE id = 1", []byte("garbage")); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	if _, err := Open(t.Context(), Options{Path: path, KeyStore: ks}); err == nil {
		t.Fatal("Open with corrupt wrapped DEK succeeded, want error")
	}
}

func TestOpenRejectsWrongSizeKEKFromStore(t *testing.T) {
	t.Parallel()
	ks, err := secret.NewKeyStore(secret.KeyStoreConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if err := ks.Set(t.Context(), "kek", []byte("short")); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(t.Context(), Options{Path: filepath.Join(t.TempDir(), "llm.db"), KeyStore: ks}); err == nil {
		t.Fatal("Open with short KEK succeeded, want error")
	}
}

type failingKeyStore struct {
	getErr error
	setErr error
}

func (s failingKeyStore) Get(context.Context, string) ([]byte, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	return nil, secret.ErrKeyNotFound
}

func (s failingKeyStore) Set(context.Context, string, []byte) error { return s.setErr }

func (failingKeyStore) Delete(context.Context, string) error { return nil }

func TestOpenKeyStoreErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		ks   secret.KeyStore
		want error
	}{
		{"get error", failingKeyStore{getErr: secret.ErrKeyStoreUnavailable}, secret.ErrKeyStoreUnavailable},
		{"set error", failingKeyStore{setErr: secret.ErrKeyStoreUnavailable}, secret.ErrKeyStoreUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Open(t.Context(), Options{Path: filepath.Join(t.TempDir(), "llm.db"), KeyStore: tt.ks})
			if !errors.Is(err, tt.want) {
				t.Fatalf("Open error = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestOpenRejectsDatabasePathDirectory(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "llm.db")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	ks, err := secret.NewKeyStore(secret.KeyStoreConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(t.Context(), Options{Path: path, KeyStore: ks}); err == nil {
		t.Fatal("Open with directory path succeeded, want error")
	}
}

func TestCloseClearsDEK(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	if got := len(st.dek.Bytes()); got != 32 {
		t.Fatalf("DEK length = %d, want 32", got)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := st.dek.Bytes(); len(got) != 0 {
		t.Fatalf("DEK after Close = %d bytes, want cleared", len(got))
	}
	if err := st.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestWriteBackupErrors(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, path := newTestStore(t)
	dir := filepath.Dir(path)
	missingDir := filepath.Join(t.TempDir(), "missing-dir")
	if err := writeBackup(ctx, st.db, filepath.Join(missingDir, "out.bak")); err == nil {
		t.Error("writeBackup with missing destination dir = nil error, want error")
	}
	if _, err := os.Stat(missingDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing destination dir stat error = %v, want not-exist", err)
	}
	targetDir := filepath.Join(dir, "out.bak")
	if err := os.Mkdir(targetDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeBackup(ctx, st.db, targetDir); err == nil {
		t.Error("writeBackup with directory target = nil error, want error")
	}
	assertNoBackupTemps(t, dir)
	closedDB, err := sql.Open("sqlite", dsn(filepath.Join(t.TempDir(), "closed.db")))
	if err != nil {
		t.Fatal(err)
	}
	if err := closedDB.Close(); err != nil {
		t.Fatal(err)
	}
	closedDir := t.TempDir()
	if err := writeBackup(ctx, closedDB, filepath.Join(closedDir, "out.bak")); err == nil {
		t.Error("writeBackup with closed db = nil error, want error")
	}
	assertNoBackupTemps(t, closedDir)
}

func openBackupReadOnly(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatalf("open backup %s: %v", path, err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func assertBackupSnapshot(t *testing.T, path string, wantVersions int) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("backup missing: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("backup %s mode = %o, want 600", path, info.Mode().Perm())
	}
	if info.Size() == 0 {
		t.Fatalf("backup %s is empty", path)
	}
	db := openBackupReadOnly(t, path)
	var integrity string
	if err := db.QueryRowContext(t.Context(), "PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		t.Errorf("backup %s integrity = %q, %v; want ok", path, integrity, err)
	}
	var count int
	if err := db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM schema_migrations").Scan(&count); err != nil {
		t.Errorf("backup %s schema_migrations count: %v", path, err)
	} else if count != wantVersions {
		t.Errorf("backup %s schema_migrations count = %d, want %d", path, count, wantVersions)
	}
}

func assertNoBackupTemps(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir %s: %v", dir, err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".llm-backup-") {
			t.Errorf("leftover backup temp %s in %s", entry.Name(), dir)
		}
	}
}

func TestStoreOperationsFailAfterClose(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := st.PutSecret(ctx, "p", "k", []byte("x")); err == nil {
		t.Error("PutSecret after Close = nil, want error")
	}
	if _, err := st.GetSecret(ctx, "p", "k"); err == nil {
		t.Error("GetSecret after Close = nil, want error")
	}
	if _, err := st.ListSecrets(ctx); err == nil {
		t.Error("ListSecrets after Close = nil, want error")
	}
	if err := st.DeleteSecret(ctx, "p", "k"); err == nil {
		t.Error("DeleteSecret after Close = nil, want error")
	}
	query := llmdomain.CooldownQuery{Zone: "work", Provider: "hf", TokenDigest: "d"}
	if err := st.UpsertCooldown(ctx, llmdomain.Cooldown{Zone: "work", Provider: "hf", TokenDigest: "d", Until: now}); err == nil {
		t.Error("UpsertCooldown after Close = nil, want error")
	}
	if _, err := st.ActiveCooldown(ctx, query, now); err == nil {
		t.Error("ActiveCooldown after Close = nil, want error")
	}
	if err := st.ClearCooldown(ctx, query); err == nil {
		t.Error("ClearCooldown after Close = nil, want error")
	}
	if _, err := st.ListCooldowns(ctx, now); err == nil {
		t.Error("ListCooldowns after Close = nil, want error")
	}
	if _, err := st.CreateZoneToken(ctx, "work", []byte{1}, "l", now); err == nil {
		t.Error("CreateZoneToken after Close = nil, want error")
	}
	if _, err := st.LookupZoneToken(ctx, []byte{1}); err == nil {
		t.Error("LookupZoneToken after Close = nil, want error")
	}
	if err := st.RevokeZoneToken(ctx, "id", now); err == nil {
		t.Error("RevokeZoneToken after Close = nil, want error")
	}
	if _, err := st.ListZoneTokens(ctx); err == nil {
		t.Error("ListZoneTokens after Close = nil, want error")
	}
	if err := st.SetRuntimeState(ctx, "provider", "hf", true, now); err == nil {
		t.Error("SetRuntimeState after Close = nil, want error")
	}
	if _, _, err := st.GetRuntimeState(ctx, "provider", "hf"); err == nil {
		t.Error("GetRuntimeState after Close = nil, want error")
	}
	if _, err := st.ListRuntimeStates(ctx, "provider"); err == nil {
		t.Error("ListRuntimeStates after Close = nil, want error")
	}
	if err := st.ReplaceModelCache(ctx, "hf", nil); err == nil {
		t.Error("ReplaceModelCache after Close = nil, want error")
	}
	if _, err := st.ListModelCache(ctx, "hf"); err == nil {
		t.Error("ListModelCache after Close = nil, want error")
	}
	if err := st.InsertRequestLog(ctx, llmdomain.RequestLog{RequestID: "r", Timestamp: now}); err == nil {
		t.Error("InsertRequestLog after Close = nil, want error")
	}
	if _, err := st.RecentRequestLogs(ctx, 10); err == nil {
		t.Error("RecentRequestLogs after Close = nil, want error")
	}
	if _, err := st.PruneRequestLogs(ctx, now, 10); err == nil {
		t.Error("PruneRequestLogs after Close = nil, want error")
	}
	if st.LogWriteFailures() != 1 {
		t.Errorf("LogWriteFailures = %d, want 1", st.LogWriteFailures())
	}
}
