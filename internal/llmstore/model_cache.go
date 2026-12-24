package llmstore

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

// ReplaceModelCache atomically replaces the cached models for a provider.
func (s *Store) ReplaceModelCache(ctx context.Context, provider string, entries []llmdomain.ModelCacheEntry) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("llmstore: replace model cache begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM model_cache WHERE provider = ?`, provider); err != nil {
		return fmt.Errorf("llmstore: clear model cache: %w", err)
	}
	if err := insertModelCacheEntries(ctx, tx, provider, entries); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("llmstore: replace model cache commit: %w", err)
	}
	return nil
}

func insertModelCacheEntries(ctx context.Context, tx *sql.Tx, provider string, entries []llmdomain.ModelCacheEntry) error {
	const query = `INSERT INTO model_cache (provider, model_id, display_name, endpoints_json, context_limit, metadata_json, fetched_at)
VALUES (?, ?, ?, ?, ?, ?, ?)`
	for _, entry := range entries {
		if _, err := tx.ExecContext(ctx, query,
			provider, entry.ModelID, entry.DisplayName, entry.Endpoints,
			entry.ContextLimit, entry.Metadata, formatTime(entry.FetchedAt),
		); err != nil {
			return fmt.Errorf("llmstore: insert model cache %s/%s: %w", provider, entry.ModelID, err)
		}
	}
	return nil
}

// ListModelCache returns cached models for provider ordered by model ID.
func (s *Store) ListModelCache(ctx context.Context, provider string) ([]llmdomain.ModelCacheEntry, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT provider, model_id, display_name, endpoints_json, context_limit, metadata_json, fetched_at
FROM model_cache WHERE provider = ? ORDER BY model_id`,
		provider,
	)
	if err != nil {
		return nil, fmt.Errorf("llmstore: list model cache: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]llmdomain.ModelCacheEntry, 0)
	for rows.Next() {
		entry, err := scanModelCacheEntry(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("llmstore: list model cache rows: %w", err)
	}
	return out, nil
}

func scanModelCacheEntry(row rowScanner) (llmdomain.ModelCacheEntry, error) {
	var entry llmdomain.ModelCacheEntry
	var fetched string
	if err := row.Scan(&entry.Provider, &entry.ModelID, &entry.DisplayName, &entry.Endpoints,
		&entry.ContextLimit, &entry.Metadata, &fetched); err != nil {
		return llmdomain.ModelCacheEntry{}, fmt.Errorf("llmstore: scan model cache: %w", err)
	}
	fetchedAt, err := parseTime(fetched)
	if err != nil {
		return llmdomain.ModelCacheEntry{}, err
	}
	entry.FetchedAt = fetchedAt
	return entry, nil
}
