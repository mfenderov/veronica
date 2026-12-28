package llmstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

// SetProviderMetadata upserts operator-provided display metadata for a provider.
func (s *Store) SetProviderMetadata(ctx context.Context, meta llmdomain.ProviderMetadata) error {
	const query = `INSERT INTO provider_metadata (provider, display_name, notes, updated_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(provider) DO UPDATE SET
    display_name = excluded.display_name,
    notes = excluded.notes,
    updated_at = excluded.updated_at`
	if _, err := s.db.ExecContext(ctx, query,
		meta.Provider, meta.DisplayName, meta.Notes, formatTime(meta.UpdatedAt),
	); err != nil {
		return fmt.Errorf("llmstore: set provider metadata: %w", err)
	}
	return nil
}

// GetProviderMetadata returns metadata for one provider and whether it exists.
func (s *Store) GetProviderMetadata(ctx context.Context, provider string) (llmdomain.ProviderMetadata, bool, error) {
	meta, err := scanProviderMetadata(s.db.QueryRowContext(ctx,
		`SELECT provider, display_name, notes, updated_at FROM provider_metadata WHERE provider = ?`,
		provider,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return llmdomain.ProviderMetadata{}, false, nil
	}
	if err != nil {
		return llmdomain.ProviderMetadata{}, false, err
	}
	return meta, true, nil
}

// ListProviderMetadata returns metadata for every provider ordered by provider.
func (s *Store) ListProviderMetadata(ctx context.Context) ([]llmdomain.ProviderMetadata, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT provider, display_name, notes, updated_at FROM provider_metadata ORDER BY provider`,
	)
	if err != nil {
		return nil, fmt.Errorf("llmstore: list provider metadata: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]llmdomain.ProviderMetadata, 0)
	for rows.Next() {
		meta, err := scanProviderMetadata(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, meta)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("llmstore: list provider metadata rows: %w", err)
	}
	return out, nil
}

func scanProviderMetadata(row rowScanner) (llmdomain.ProviderMetadata, error) {
	var meta llmdomain.ProviderMetadata
	var updated string
	if err := row.Scan(&meta.Provider, &meta.DisplayName, &meta.Notes, &updated); err != nil {
		return llmdomain.ProviderMetadata{}, fmt.Errorf("llmstore: scan provider metadata: %w", err)
	}
	updatedAt, err := parseTime(updated)
	if err != nil {
		return llmdomain.ProviderMetadata{}, err
	}
	meta.UpdatedAt = updatedAt
	return meta, nil
}
