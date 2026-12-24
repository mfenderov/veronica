// Package llmdomain defines the pure types, failure policy, and repository
// interfaces for the Veronica LLM gateway. It imports no other internal packages.
package llmdomain

import (
	"errors"
	"fmt"
	"regexp"
	"time"
)

// Sentinel errors returned by repository implementations.
var (
	ErrSecretNotFound = errors.New("secret not found")
	ErrTokenNotFound  = errors.New("token not found")
	ErrInvalidZone    = errors.New("invalid zone")
)

var zonePattern = regexp.MustCompile("^[a-z0-9_-]+$")

// Zone is an isolation boundary for providers, credentials, tokens, and cooldowns.
type Zone string

// Validate reports whether z is non-empty and contains only lowercase letters,
// digits, underscores, and hyphens.
func (z Zone) Validate() error {
	if !zonePattern.MatchString(string(z)) {
		return fmt.Errorf("%w: %q", ErrInvalidZone, string(z))
	}
	return nil
}

// SecretMetadata describes a stored secret without exposing its plaintext.
type SecretMetadata struct {
	Provider  string
	KeyName   string
	UpdatedAt time.Time
}

// ZoneToken is a hashed inference bearer credential bound to one zone.
type ZoneToken struct {
	ID        string
	Zone      Zone
	TokenHash []byte
	Label     string
	CreatedAt time.Time
	RevokedAt *time.Time
}

// ModelCacheEntry is one cached model discovery record for a provider.
type ModelCacheEntry struct {
	Provider     string
	ModelID      string
	DisplayName  string
	Endpoints    string
	ContextLimit int
	Metadata     string
	FetchedAt    time.Time
}

// RequestLog is one content-free record of an upstream attempt.
type RequestLog struct {
	ID                int64
	RequestID         string
	AttemptIndex      int
	FallbackFrom      string
	UpstreamRequestID string
	Timestamp         time.Time
	Zone              Zone
	Provider          string
	Model             string
	StatusCode        int
	FailureClass      FailureClass
	TTFTMs            int64
	DurationMs        int64
	InputTokens       int64
	CachedInputTokens int64
	CacheWriteTokens  int64
	OutputTokens      int64
	ReasoningTokens   int64
	InputUnreported   bool
	OutputUnreported  bool
	CostUSD           *float64
}
