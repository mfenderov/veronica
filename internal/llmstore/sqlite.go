// Package llmstore implements the SQLite-backed repositories for the Veronica
// LLM gateway. It is the only package that imports modernc.org/sqlite.
package llmstore

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/mfenderov/veronica/internal/envclean"
	"github.com/mfenderov/veronica/internal/llmdomain"
	"github.com/mfenderov/veronica/internal/secret"
	_ "modernc.org/sqlite"
)

const (
	kekName           = "kek"
	kekSize           = 32
	dekSize           = 32
	keyIDBytes        = 8
	defaultMaxLogRows = 50000
	defaultMaxLogAge  = 30 * 24 * time.Hour
	dsnPragmas        = "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=secure_delete(ON)&_pragma=temp_store(MEMORY)"
)

// ErrStoreClosed is returned when an operation requires a closed store.
var ErrStoreClosed = errors.New("llmstore: store closed")

var (
	_ llmdomain.SecretStore           = (*Store)(nil)
	_ llmdomain.CooldownStore         = (*Store)(nil)
	_ llmdomain.ZoneTokenStore        = (*Store)(nil)
	_ llmdomain.RuntimeStateStore     = (*Store)(nil)
	_ llmdomain.ModelCacheStore       = (*Store)(nil)
	_ llmdomain.RequestLogStore       = (*Store)(nil)
	_ llmdomain.ProviderMetadataStore = (*Store)(nil)
)

// Options configures Open.
type Options struct {
	Path              string
	KeyStore          secret.KeyStore
	Now               func() time.Time
	MaxRequestLogRows int
	RequestLogMaxAge  time.Duration
}

// Store owns the SQLite connection and the in-memory data encryption key.
type Store struct {
	db                *sql.DB
	dek               secret.Value
	now               func() time.Time
	maxRequestLogRows int
	requestLogMaxAge  time.Duration
	logWriteFailures  atomic.Uint64
	mu                sync.RWMutex
	closed            bool
}

type rowScanner interface {
	Scan(dest ...any) error
}

// Open opens or creates the encrypted SQLite store at opts.Path.
func Open(ctx context.Context, opts Options) (*Store, error) {
	if err := validateOptions(opts); err != nil {
		return nil, err
	}
	opts = withDefaults(opts)
	existedNonEmpty, err := prepareDB(opts.Path)
	if err != nil {
		return nil, err
	}
	db, err := openDB(ctx, opts.Path, existedNonEmpty, opts.Now)
	if err != nil {
		return nil, err
	}
	dek, err := resolveDEK(ctx, db, opts.Path, opts.KeyStore, opts.Now)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := chmodSidecars(opts.Path); err != nil {
		clear(dek)
		_ = db.Close()
		return nil, err
	}
	st := &Store{
		db:                db,
		dek:               secret.NewValue(dek),
		now:               opts.Now,
		maxRequestLogRows: opts.MaxRequestLogRows,
		requestLogMaxAge:  opts.RequestLogMaxAge,
	}
	clear(dek)
	return st, nil
}

// Close closes the database connection and clears the in-memory DEK.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	err := s.db.Close()
	s.dek.Clear()
	if err != nil {
		return fmt.Errorf("llmstore: close database: %w", err)
	}
	return nil
}

// LogWriteFailures reports how many request log inserts have failed.
func (s *Store) LogWriteFailures() uint64 {
	return s.logWriteFailures.Load()
}

func validateOptions(opts Options) error {
	if opts.Path == "" {
		return errors.New("llmstore: path is required")
	}
	if opts.KeyStore == nil {
		return errors.New("llmstore: keystore is required")
	}
	return nil
}

func withDefaults(opts Options) Options {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.MaxRequestLogRows <= 0 {
		opts.MaxRequestLogRows = defaultMaxLogRows
	}
	if opts.RequestLogMaxAge <= 0 {
		opts.RequestLogMaxAge = defaultMaxLogAge
	}
	return opts
}

func prepareDB(path string) (bool, error) {
	existedNonEmpty, err := statNonEmpty(path)
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, fmt.Errorf("llmstore: create state directory: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false, fmt.Errorf("llmstore: create database file: %w", err)
	}
	if err := f.Close(); err != nil {
		return false, fmt.Errorf("llmstore: close database file: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return false, fmt.Errorf("llmstore: chmod database file: %w", err)
	}
	return existedNonEmpty, nil
}

func statNonEmpty(path string) (bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("llmstore: stat database: %w", err)
	}
	return info.Size() > 0, nil
}

func openDB(ctx context.Context, path string, existedNonEmpty bool, now func() time.Time) (*sql.DB, error) {
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		return nil, fmt.Errorf("llmstore: open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	if err := initDB(ctx, db, path, existedNonEmpty, now); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func dsn(path string) string {
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path), OmitHost: true}
	u.RawQuery = dsnPragmas
	return u.String()
}

func initDB(ctx context.Context, db *sql.DB, path string, existedNonEmpty bool, now func() time.Time) error {
	if err := chmodSidecars(path); err != nil {
		return err
	}
	if err := migrate(ctx, db, path, existedNonEmpty, now); err != nil {
		return err
	}
	return chmodSidecars(path)
}

func chmodSidecars(path string) error {
	for _, p := range []string{path, path + "-wal", path + "-shm", path + "-journal"} {
		if err := chmodIfExists(p, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func chmodIfExists(path string, mode os.FileMode) error {
	err := os.Chmod(path, mode)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("llmstore: chmod %s: %w", path, err)
	}
	return nil
}

func resolveDEK(ctx context.Context, db *sql.DB, dbPath string, ks secret.KeyStore, now func() time.Time) ([]byte, error) {
	formatVersion, keyID, wrapped, found, err := readCryptoMeta(ctx, db)
	if err != nil {
		return nil, err
	}
	if found {
		return unwrapDEK(ctx, ks, formatVersion, keyID, wrapped)
	}
	return createCryptoMetaLocked(ctx, db, dbPath, ks, now)
}

func unwrapDEK(ctx context.Context, ks secret.KeyStore, formatVersion uint32, keyID string, wrapped []byte) ([]byte, error) {
	kek, err := ks.Get(ctx, kekName)
	if err != nil {
		return nil, fmt.Errorf("llmstore: load kek: %w", err)
	}
	defer clear(kek)
	dek, err := secret.UnwrapDEK(kek, secret.WrappedDEK{
		FormatVersion: formatVersion,
		KeyID:         keyID,
		Wrapped:       wrapped,
	})
	if err != nil {
		return nil, fmt.Errorf("llmstore: unwrap dek: %w", err)
	}
	return dek, nil
}

func createCryptoMetaLocked(ctx context.Context, db *sql.DB, dbPath string, ks secret.KeyStore, now func() time.Time) ([]byte, error) {
	lock, err := acquireInitLock(ctx, dbPath, ks)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.release() }()
	formatVersion, keyID, wrapped, found, err := readCryptoMeta(ctx, db)
	if err != nil {
		return nil, err
	}
	if found {
		return unwrapDEK(ctx, ks, formatVersion, keyID, wrapped)
	}
	return createCryptoMeta(ctx, db, ks, now)
}

func readCryptoMeta(ctx context.Context, db *sql.DB) (uint32, string, []byte, bool, error) {
	var version int64
	var keyID string
	var wrapped []byte
	err := db.QueryRowContext(ctx, `SELECT format_version, key_id, wrapped_dek FROM crypto_meta WHERE id = 1`).Scan(&version, &keyID, &wrapped)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil, false, nil
	}
	if err != nil {
		return 0, "", nil, false, fmt.Errorf("llmstore: read crypto meta: %w", err)
	}
	if version < 0 || version > 0xffffffff {
		return 0, "", nil, false, fmt.Errorf("llmstore: crypto meta format version %d out of range", version)
	}
	return uint32(version), keyID, wrapped, true, nil
}

func createCryptoMeta(ctx context.Context, db *sql.DB, ks secret.KeyStore, now func() time.Time) ([]byte, error) {
	dek, err := randomBytes(dekSize)
	if err != nil {
		return nil, fmt.Errorf("llmstore: generate dek: %w", err)
	}
	keyID, err := randomHex(keyIDBytes)
	if err != nil {
		clear(dek)
		return nil, fmt.Errorf("llmstore: generate key id: %w", err)
	}
	kek, err := loadOrCreateKEK(ctx, ks)
	if err != nil {
		clear(dek)
		return nil, err
	}
	defer clear(kek)
	wrapped, err := secret.WrapDEK(kek, dek, keyID)
	if err != nil {
		clear(dek)
		return nil, fmt.Errorf("llmstore: wrap dek: %w", err)
	}
	_, err = db.ExecContext(ctx,
		`INSERT INTO crypto_meta (id, format_version, key_id, wrapped_dek, created_at) VALUES (1, ?, ?, ?, ?)`,
		int64(wrapped.FormatVersion), wrapped.KeyID, wrapped.Wrapped, formatTime(now()))
	if err != nil {
		clear(dek)
		return nil, fmt.Errorf("llmstore: insert crypto meta: %w", err)
	}
	return dek, nil
}

func loadOrCreateKEK(ctx context.Context, ks secret.KeyStore) ([]byte, error) {
	kek, err := ks.Get(ctx, kekName)
	if err == nil {
		return kek, nil
	}
	if !errors.Is(err, secret.ErrKeyNotFound) {
		return nil, fmt.Errorf("llmstore: load kek: %w", err)
	}
	kek, err = randomBytes(kekSize)
	if err != nil {
		return nil, fmt.Errorf("llmstore: generate kek: %w", err)
	}
	if err := ks.Set(ctx, kekName, kek); err != nil {
		clear(kek)
		return nil, fmt.Errorf("llmstore: store kek: %w", err)
	}
	return kek, nil
}

func randomBytes(n int) ([]byte, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return nil, fmt.Errorf("llmstore: read random bytes: %w", err)
	}
	return b, nil
}

func randomHex(n int) (string, error) {
	b, err := randomBytes(n)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func formatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTime(value string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("llmstore: parse timestamp %q: %w", value, err)
	}
	return t.UTC(), nil
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
