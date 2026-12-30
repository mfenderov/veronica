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
	ID                int64        `json:"id"`
	RequestID         string       `json:"request_id"`
	AttemptIndex      int          `json:"attempt_index"`
	FallbackFrom      string       `json:"fallback_from"`
	UpstreamRequestID string       `json:"upstream_request_id"`
	Timestamp         time.Time    `json:"ts"`
	Zone              Zone         `json:"zone"`
	Provider          string       `json:"provider"`
	Model             string       `json:"model"`
	StatusCode        int          `json:"status_code"`
	FailureClass      FailureClass `json:"failure_class"`
	TTFTMs            int64        `json:"ttft_ms"`
	DurationMs        int64        `json:"duration_ms"`
	InputTokens       int64        `json:"input_tokens"`
	CachedInputTokens int64        `json:"cached_input_tokens"`
	CacheWriteTokens  int64        `json:"cache_write_tokens"`
	OutputTokens      int64        `json:"output_tokens"`
	ReasoningTokens   int64        `json:"reasoning_tokens"`
	InputUnreported   bool         `json:"input_unreported"`
	OutputUnreported  bool         `json:"output_unreported"`
	CostUSD           *float64     `json:"cost_usd"`
}
