package llmstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

type migration struct {
	Version int
	SQL     string
}

const migrationV1 = `
CREATE TABLE IF NOT EXISTS schema_migrations (
    version INTEGER PRIMARY KEY,
    applied_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS crypto_meta (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    format_version INTEGER NOT NULL,
    key_id TEXT NOT NULL,
    wrapped_dek BLOB NOT NULL,
    created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS secrets (
    provider TEXT NOT NULL,
    key_name TEXT NOT NULL,
    format_version INTEGER NOT NULL,
    blob BLOB NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (provider, key_name)
);
CREATE TABLE IF NOT EXISTS zone_tokens (
    id TEXT PRIMARY KEY,
    zone TEXT NOT NULL,
    token_hash BLOB NOT NULL UNIQUE,
    label TEXT NOT NULL,
    created_at TEXT NOT NULL,
    revoked_at TEXT
);
CREATE TABLE IF NOT EXISTS cooldowns (
    zone TEXT NOT NULL,
    provider TEXT NOT NULL,
    token_digest TEXT NOT NULL,
    model_id TEXT NOT NULL,
    kind TEXT NOT NULL,
    reason TEXT NOT NULL,
    until_ts TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (zone, provider, token_digest, model_id)
);
CREATE TABLE IF NOT EXISTS runtime_state (
    scope_type TEXT NOT NULL,
    scope_id TEXT NOT NULL,
    enabled INTEGER NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (scope_type, scope_id)
);
CREATE TABLE IF NOT EXISTS model_cache (
    provider TEXT NOT NULL,
    model_id TEXT NOT NULL,
    display_name TEXT NOT NULL,
    endpoints_json TEXT NOT NULL,
    context_limit INTEGER NOT NULL,
    metadata_json TEXT NOT NULL,
    fetched_at TEXT NOT NULL,
    PRIMARY KEY (provider, model_id)
);
CREATE TABLE IF NOT EXISTS request_logs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    request_id TEXT NOT NULL,
    attempt_index INTEGER NOT NULL,
    fallback_from TEXT NOT NULL,
    upstream_request_id TEXT NOT NULL,
    ts TEXT NOT NULL,
    zone TEXT NOT NULL,
    provider TEXT NOT NULL,
    model TEXT NOT NULL,
    status_code INTEGER NOT NULL,
    failure_class TEXT NOT NULL,
    ttft_ms INTEGER NOT NULL,
    duration_ms INTEGER NOT NULL,
    input_tokens INTEGER NOT NULL,
    cached_input_tokens INTEGER NOT NULL,
    cache_write_tokens INTEGER NOT NULL,
    output_tokens INTEGER NOT NULL,
    reasoning_tokens INTEGER NOT NULL,
    input_unreported INTEGER NOT NULL,
    output_unreported INTEGER NOT NULL,
    cost_usd REAL
);
CREATE INDEX IF NOT EXISTS idx_request_logs_ts ON request_logs(ts);
`

func allMigrations() []migration {
	migrations := []migration{{Version: 1, SQL: migrationV1}}
	return append(migrations, v2Migrations()...)
}

func migrate(ctx context.Context, db *sql.DB, path string, existedNonEmpty bool, now func() time.Time) error {
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		return fmt.Errorf("llmstore: ensure schema_migrations: %w", err)
	}
	applied, err := maxAppliedVersion(ctx, db)
	if err != nil {
		return err
	}
	return applyPending(ctx, db, path, existedNonEmpty, applied, now)
}

func maxAppliedVersion(ctx context.Context, db *sql.DB) (int, error) {
	var version int
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&version); err != nil {
		return 0, fmt.Errorf("llmstore: read schema version: %w", err)
	}
	return version, nil
}

func applyPending(ctx context.Context, db *sql.DB, path string, existedNonEmpty bool, applied int, now func() time.Time) error {
	for _, m := range allMigrations() {
		if m.Version <= applied {
			continue
		}
		if existedNonEmpty {
			if err := writeBackup(ctx, db, backupPath(path, m.Version)); err != nil {
				return err
			}
		}
		if err := applyMigration(ctx, db, m, now); err != nil {
			return err
		}
	}
	return nil
}

func backupPath(path string, version int) string {
	return path + ".pre-v" + strconv.Itoa(version) + ".bak"
}

func applyMigration(ctx context.Context, db *sql.DB, m migration, now func() time.Time) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("llmstore: migration %d acquire connection: %w", m.Version, err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("llmstore: migration %d begin: %w", m.Version, err)
	}
	if err := applyInTransaction(ctx, conn, m, now); err != nil {
		rollback(ctx, conn)
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		rollback(ctx, conn)
		return fmt.Errorf("llmstore: migration %d commit: %w", m.Version, err)
	}
	return nil
}

func applyInTransaction(ctx context.Context, conn *sql.Conn, m migration, now func() time.Time) error {
	applied, err := migrationApplied(ctx, conn, m.Version)
	if err != nil {
		return err
	}
	if applied {
		return nil
	}
	return runMigration(ctx, conn, m, now)
}

func migrationApplied(ctx context.Context, conn *sql.Conn, version int) (bool, error) {
	var count int
	if err := conn.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, version,
	).Scan(&count); err != nil {
		return false, fmt.Errorf("llmstore: check migration %d: %w", version, err)
	}
	return count > 0, nil
}

func runMigration(ctx context.Context, conn *sql.Conn, m migration, now func() time.Time) error {
	if _, err := conn.ExecContext(ctx, m.SQL); err != nil {
		return fmt.Errorf("llmstore: apply migration %d: %w", m.Version, err)
	}
	if _, err := conn.ExecContext(ctx,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
		m.Version, formatTime(now()),
	); err != nil {
		return fmt.Errorf("llmstore: record migration %d: %w", m.Version, err)
	}
	return nil
}

func rollback(ctx context.Context, conn *sql.Conn) {
	_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
}

func writeBackup(ctx context.Context, db *sql.DB, dst string) error {
	if backupFileExists(dst) {
		return nil
	}
	tmpPath, err := newBackupTempPath(dst)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmpPath) }()
	if err := vacuumInto(ctx, db, tmpPath); err != nil {
		return err
	}
	if err := finalizeBackupFile(tmpPath); err != nil {
		return err
	}
	return installBackup(tmpPath, dst)
}

func backupFileExists(dst string) bool {
	info, err := os.Stat(dst)
	return err == nil && info.Mode().IsRegular()
}

func installBackup(tmpPath, dst string) error {
	if err := os.Link(tmpPath, dst); err != nil {
		if errors.Is(err, fs.ErrExist) && backupFileExists(dst) {
			return nil
		}
		return fmt.Errorf("llmstore: install backup: %w", err)
	}
	return nil
}

func newBackupTempPath(dst string) (string, error) {
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".llm-backup-*")
	if err != nil {
		return "", fmt.Errorf("llmstore: create backup temp: %w", err)
	}
	tmpPath := tmp.Name()
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("llmstore: close backup temp: %w", err)
	}
	if err := os.Remove(tmpPath); err != nil {
		return "", fmt.Errorf("llmstore: remove backup placeholder: %w", err)
	}
	return tmpPath, nil
}

func vacuumInto(ctx context.Context, db *sql.DB, tmpPath string) error {
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", tmpPath); err != nil {
		return fmt.Errorf("llmstore: vacuum backup: %w", err)
	}
	return nil
}

func finalizeBackupFile(tmpPath string) error {
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return fmt.Errorf("llmstore: chmod backup temp: %w", err)
	}
	f, err := os.OpenFile(tmpPath, os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("llmstore: open backup temp: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("llmstore: sync backup temp: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("llmstore: close backup temp: %w", err)
	}
	return nil
}
