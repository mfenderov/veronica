package llmstore

import (
	"context"
	"fmt"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

// UpsertCooldown inserts or updates a cooldown row.
func (s *Store) UpsertCooldown(ctx context.Context, cd llmdomain.Cooldown) error {
	const query = `INSERT INTO cooldowns (zone, provider, token_digest, model_id, kind, reason, until_ts, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(zone, provider, token_digest, model_id) DO UPDATE SET
    kind = excluded.kind,
    reason = excluded.reason,
    until_ts = excluded.until_ts,
    updated_at = excluded.updated_at`
	if _, err := s.db.ExecContext(ctx, query,
		string(cd.Zone), cd.Provider, cd.TokenDigest, cd.ModelID,
		string(cd.Kind), cd.Reason, formatTime(cd.Until), formatTime(cd.UpdatedAt),
	); err != nil {
		return fmt.Errorf("llmstore: upsert cooldown: %w", err)
	}
	return nil
}

// ActiveCooldown returns the active cooldown for q, preferring an exact model
// row and falling back to the provider-wide row when q.ModelID is set. An empty
// ModelID queries only the provider-wide row. Expired rows are ignored.
func (s *Store) ActiveCooldown(ctx context.Context, q llmdomain.CooldownQuery, now time.Time) (*llmdomain.Cooldown, error) {
	const query = `SELECT zone, provider, token_digest, model_id, kind, reason, until_ts, updated_at
FROM cooldowns
WHERE zone = ? AND provider = ? AND token_digest = ? AND (model_id = ? OR model_id = '')
ORDER BY CASE WHEN model_id = ? THEN 0 ELSE 1 END, model_id
LIMIT 2`
	rows, err := s.db.QueryContext(ctx, query, string(q.Zone), q.Provider, q.TokenDigest, q.ModelID, q.ModelID)
	if err != nil {
		return nil, fmt.Errorf("llmstore: query active cooldown: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		cd, err := scanCooldown(rows)
		if err != nil {
			return nil, err
		}
		if cd.Until.After(now) {
			return &cd, nil
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("llmstore: active cooldown rows: %w", err)
	}
	return nil, nil
}

// ClearCooldown deletes cooldown rows matching q. An empty q.ModelID clears
// every scope for the zone/provider/credential; a non-empty q.ModelID clears
// only that model row and leaves provider-wide holds intact.
func (s *Store) ClearCooldown(ctx context.Context, q llmdomain.CooldownQuery) error {
	var err error
	if q.ModelID == "" {
		_, err = s.db.ExecContext(ctx,
			`DELETE FROM cooldowns WHERE zone = ? AND provider = ? AND token_digest = ?`,
			string(q.Zone), q.Provider, q.TokenDigest,
		)
	} else {
		_, err = s.db.ExecContext(ctx,
			`DELETE FROM cooldowns WHERE zone = ? AND provider = ? AND token_digest = ? AND model_id = ?`,
			string(q.Zone), q.Provider, q.TokenDigest, q.ModelID,
		)
	}
	if err != nil {
		return fmt.Errorf("llmstore: clear cooldown: %w", err)
	}
	return nil
}

// ListCooldowns returns active cooldowns ordered by scope.
func (s *Store) ListCooldowns(ctx context.Context, now time.Time) ([]llmdomain.Cooldown, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT zone, provider, token_digest, model_id, kind, reason, until_ts, updated_at
FROM cooldowns ORDER BY zone, provider, token_digest, model_id`,
	)
	if err != nil {
		return nil, fmt.Errorf("llmstore: list cooldowns: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]llmdomain.Cooldown, 0)
	for rows.Next() {
		cd, err := scanCooldown(rows)
		if err != nil {
			return nil, err
		}
		if cd.Until.After(now) {
			out = append(out, cd)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("llmstore: list cooldowns rows: %w", err)
	}
	return out, nil
}

func scanCooldown(row rowScanner) (llmdomain.Cooldown, error) {
	var cd llmdomain.Cooldown
	var zone, kind, until, updated string
	if err := row.Scan(&zone, &cd.Provider, &cd.TokenDigest, &cd.ModelID, &kind, &cd.Reason, &until, &updated); err != nil {
		return llmdomain.Cooldown{}, fmt.Errorf("llmstore: scan cooldown: %w", err)
	}
	untilAt, err := parseTime(until)
	if err != nil {
		return llmdomain.Cooldown{}, err
	}
	updatedAt, err := parseTime(updated)
	if err != nil {
		return llmdomain.Cooldown{}, err
	}
	cd.Zone = llmdomain.Zone(zone)
	cd.Kind = llmdomain.CooldownKind(kind)
	cd.Until = untilAt
	cd.UpdatedAt = updatedAt
	return cd, nil
}
