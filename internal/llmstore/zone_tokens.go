package llmstore

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

const zoneTokenSelect = `SELECT id, zone, token_hash, label, created_at, revoked_at FROM zone_tokens`

// CreateZoneToken stores a hashed zone token and returns the created record.
func (s *Store) CreateZoneToken(ctx context.Context, zone llmdomain.Zone, tokenHash []byte, label string, now time.Time) (llmdomain.ZoneToken, error) {
	id, err := randomHex(16)
	if err != nil {
		return llmdomain.ZoneToken{}, fmt.Errorf("llmstore: generate zone token id: %w", err)
	}
	createdAt := now.UTC()
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO zone_tokens (id, zone, token_hash, label, created_at, revoked_at) VALUES (?, ?, ?, ?, ?, NULL)`,
		id, string(zone), tokenHash, label, formatTime(createdAt),
	); err != nil {
		return llmdomain.ZoneToken{}, fmt.Errorf("llmstore: create zone token: %w", err)
	}
	return llmdomain.ZoneToken{
		ID:        id,
		Zone:      zone,
		TokenHash: bytes.Clone(tokenHash),
		Label:     label,
		CreatedAt: createdAt,
	}, nil
}

// LookupZoneToken returns the active token matching tokenHash.
func (s *Store) LookupZoneToken(ctx context.Context, tokenHash []byte) (*llmdomain.ZoneToken, error) {
	row := s.db.QueryRowContext(ctx, zoneTokenSelect+` WHERE token_hash = ? AND revoked_at IS NULL`, tokenHash)
	tok, err := scanZoneToken(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("llmstore: lookup zone token: %w", llmdomain.ErrTokenNotFound)
	}
	if err != nil {
		return nil, err
	}
	return &tok, nil
}

// RevokeZoneToken marks a zone token as revoked at now.
func (s *Store) RevokeZoneToken(ctx context.Context, id string, now time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE zone_tokens SET revoked_at = ? WHERE id = ?`, formatTime(now), id)
	if err != nil {
		return fmt.Errorf("llmstore: revoke zone token: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("llmstore: revoke zone token rows: %w", err)
	}
	if affected == 0 {
		return fmt.Errorf("llmstore: revoke zone token: %w", llmdomain.ErrTokenNotFound)
	}
	return nil
}

// ListZoneTokens returns all zone tokens ordered by creation time.
func (s *Store) ListZoneTokens(ctx context.Context) ([]llmdomain.ZoneToken, error) {
	rows, err := s.db.QueryContext(ctx, zoneTokenSelect)
	if err != nil {
		return nil, fmt.Errorf("llmstore: list zone tokens: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]llmdomain.ZoneToken, 0)
	for rows.Next() {
		tok, err := scanZoneToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, tok)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("llmstore: list zone tokens rows: %w", err)
	}
	sort.Slice(out, func(i, j int) bool {
		if cmp := out[i].CreatedAt.Compare(out[j].CreatedAt); cmp != 0 {
			return cmp < 0
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func scanZoneToken(row rowScanner) (llmdomain.ZoneToken, error) {
	var tok llmdomain.ZoneToken
	var zone, created string
	var revoked sql.NullString
	if err := row.Scan(&tok.ID, &zone, &tok.TokenHash, &tok.Label, &created, &revoked); err != nil {
		return llmdomain.ZoneToken{}, fmt.Errorf("llmstore: scan zone token: %w", err)
	}
	tok.Zone = llmdomain.Zone(zone)
	createdAt, err := parseTime(created)
	if err != nil {
		return llmdomain.ZoneToken{}, err
	}
	tok.CreatedAt = createdAt
	if revoked.Valid {
		revokedAt, err := parseTime(revoked.String)
		if err != nil {
			return llmdomain.ZoneToken{}, err
		}
		tok.RevokedAt = &revokedAt
	}
	return tok, nil
}
