package llmdomain

import (
	"context"
	"time"
)

// SecretStore stores encrypted provider credentials.
type SecretStore interface {
	PutSecret(ctx context.Context, provider, keyName string, plaintext []byte) error
	GetSecret(ctx context.Context, provider, keyName string) ([]byte, error)
	ListSecrets(ctx context.Context) ([]SecretMetadata, error)
	DeleteSecret(ctx context.Context, provider, keyName string) error
}

// CooldownStore stores timed suppressions for providers and models.
type CooldownStore interface {
	UpsertCooldown(ctx context.Context, cd Cooldown) error
	ActiveCooldown(ctx context.Context, q CooldownQuery, now time.Time) (*Cooldown, error)
	ClearCooldown(ctx context.Context, q CooldownQuery) error
	ListCooldowns(ctx context.Context, now time.Time) ([]Cooldown, error)
}

// ZoneTokenStore stores hashed zone virtual tokens.
type ZoneTokenStore interface {
	CreateZoneToken(ctx context.Context, zone Zone, tokenHash []byte, label string, now time.Time) (ZoneToken, error)
	LookupZoneToken(ctx context.Context, tokenHash []byte) (*ZoneToken, error)
	RevokeZoneToken(ctx context.Context, id string, now time.Time) error
	ListZoneTokens(ctx context.Context) ([]ZoneToken, error)
}

// RuntimeStateStore stores runtime enable/disable overrides for providers and models.
type RuntimeStateStore interface {
	SetRuntimeState(ctx context.Context, scopeType, scopeID string, enabled bool, now time.Time) error
	GetRuntimeState(ctx context.Context, scopeType, scopeID string) (enabled bool, found bool, err error)
	ListRuntimeStates(ctx context.Context, scopeType string) (map[string]bool, error)
}

// ModelCacheStore caches provider model discovery results.
type ModelCacheStore interface {
	ReplaceModelCache(ctx context.Context, provider string, entries []ModelCacheEntry) error
	ListModelCache(ctx context.Context, provider string) ([]ModelCacheEntry, error)
}

// ProviderMetadataStore stores operator-provided display metadata for providers.
type ProviderMetadataStore interface {
	GetProviderMetadata(ctx context.Context, provider string) (ProviderMetadata, bool, error)
	SetProviderMetadata(ctx context.Context, meta ProviderMetadata) error
	ListProviderMetadata(ctx context.Context) ([]ProviderMetadata, error)
}

// RequestLogStore stores and prunes content-free upstream attempt logs.
type RequestLogStore interface {
	InsertRequestLog(ctx context.Context, entry RequestLog) error
	RecentRequestLogs(ctx context.Context, limit int) ([]RequestLog, error)
	PruneRequestLogs(ctx context.Context, olderThan time.Time, maxRows int) (int64, error)
	LogWriteFailures() uint64
}
