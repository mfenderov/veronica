package llmstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/mfenderov/veronica/internal/llmdomain"
	"github.com/mfenderov/veronica/internal/secret"
)

const (
	secretFormatVersion = 1
	secretTableName     = "secrets"
)

// PutSecret encrypts plaintext and upserts the provider/key row.
func (s *Store) PutSecret(ctx context.Context, provider, keyName string, plaintext []byte) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return ErrStoreClosed
	}
	dek := s.dek.Bytes()
	defer clear(dek)
	aad := secret.SecretAAD(secretFormatVersion, secretTableName, provider, keyName)
	blob, err := secret.SealSecret(dek, aad, plaintext)
	if err != nil {
		return fmt.Errorf("llmstore: seal secret %s/%s: %w", provider, keyName, err)
	}
	const query = `INSERT INTO secrets (provider, key_name, format_version, blob, updated_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(provider, key_name) DO UPDATE SET
    format_version = excluded.format_version,
    blob = excluded.blob,
    updated_at = excluded.updated_at`
	if _, err := s.db.ExecContext(ctx, query, provider, keyName, secretFormatVersion, blob, formatTime(s.now())); err != nil {
		return fmt.Errorf("llmstore: put secret %s/%s: %w", provider, keyName, err)
	}
	return nil
}

// GetSecret returns the decrypted plaintext for a stored secret.
func (s *Store) GetSecret(ctx context.Context, provider, keyName string) ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, ErrStoreClosed
	}
	var formatVersion int64
	var blob []byte
	err := s.db.QueryRowContext(ctx,
		`SELECT format_version, blob FROM secrets WHERE provider = ? AND key_name = ?`,
		provider, keyName,
	).Scan(&formatVersion, &blob)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s/%s", llmdomain.ErrSecretNotFound, provider, keyName)
	}
	if err != nil {
		return nil, fmt.Errorf("llmstore: get secret %s/%s: %w", provider, keyName, err)
	}
	if formatVersion != secretFormatVersion {
		return nil, fmt.Errorf("llmstore: secret %s/%s: unsupported format version %d", provider, keyName, formatVersion)
	}
	dek := s.dek.Bytes()
	defer clear(dek)
	aad := secret.SecretAAD(secretFormatVersion, secretTableName, provider, keyName)
	plaintext, err := secret.OpenSecret(dek, aad, blob)
	if err != nil {
		return nil, fmt.Errorf("llmstore: open secret %s/%s: %w", provider, keyName, err)
	}
	return plaintext, nil
}

// ListSecrets returns secret metadata without ciphertext.
func (s *Store) ListSecrets(ctx context.Context) ([]llmdomain.SecretMetadata, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT provider, key_name, updated_at FROM secrets ORDER BY provider, key_name`)
	if err != nil {
		return nil, fmt.Errorf("llmstore: list secrets: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]llmdomain.SecretMetadata, 0)
	for rows.Next() {
		meta, err := scanSecretMetadata(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, meta)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("llmstore: list secrets rows: %w", err)
	}
	return out, nil
}

func scanSecretMetadata(row rowScanner) (llmdomain.SecretMetadata, error) {
	var meta llmdomain.SecretMetadata
	var updated string
	if err := row.Scan(&meta.Provider, &meta.KeyName, &updated); err != nil {
		return llmdomain.SecretMetadata{}, fmt.Errorf("llmstore: scan secret metadata: %w", err)
	}
	updatedAt, err := parseTime(updated)
	if err != nil {
		return llmdomain.SecretMetadata{}, err
	}
	meta.UpdatedAt = updatedAt
	return meta, nil
}

// DeleteSecret removes a stored secret by provider and key name.
func (s *Store) DeleteSecret(ctx context.Context, provider, keyName string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM secrets WHERE provider = ? AND key_name = ?`, provider, keyName); err != nil {
		return fmt.Errorf("llmstore: delete secret %s/%s: %w", provider, keyName, err)
	}
	return nil
}
