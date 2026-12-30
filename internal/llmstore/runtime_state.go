package llmstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// SetRuntimeState upserts a runtime provider or model toggle override.
func (s *Store) SetRuntimeState(ctx context.Context, scopeType, scopeID string, enabled bool, now time.Time) error {
	const query = `INSERT INTO runtime_state (scope_type, scope_id, enabled, updated_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(scope_type, scope_id) DO UPDATE SET
    enabled = excluded.enabled,
    updated_at = excluded.updated_at`
	if _, err := s.db.ExecContext(ctx, query, scopeType, scopeID, boolToInt(enabled), formatTime(now)); err != nil {
		return fmt.Errorf("llmstore: set runtime state: %w", err)
	}
	return nil
}

// GetRuntimeState returns the override for one scope and whether it exists.
func (s *Store) GetRuntimeState(ctx context.Context, scopeType, scopeID string) (bool, bool, error) {
	var enabled int
	err := s.db.QueryRowContext(ctx,
		`SELECT enabled FROM runtime_state WHERE scope_type = ? AND scope_id = ?`,
		scopeType, scopeID,
	).Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("llmstore: get runtime state: %w", err)
	}
	return enabled != 0, true, nil
}

// ListRuntimeStates returns all overrides for a scope type keyed by scope ID.
func (s *Store) ListRuntimeStates(ctx context.Context, scopeType string) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT scope_id, enabled FROM runtime_state WHERE scope_type = ? ORDER BY scope_id`,
		scopeType,
	)
	if err != nil {
		return nil, fmt.Errorf("llmstore: list runtime states: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]bool)
	for rows.Next() {
		var scopeID string
		var enabled int
		if err := rows.Scan(&scopeID, &enabled); err != nil {
			return nil, fmt.Errorf("llmstore: list runtime states scan: %w", err)
		}
		out[scopeID] = enabled != 0
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("llmstore: list runtime states rows: %w", err)
	}
	return out, nil
}
