package llmdomain

import "time"

// FailureClass classifies an upstream failure so the engine applies one policy table.
type FailureClass string

// Canonical failure classes produced by provider adapters.
const (
	FailureTransient        FailureClass = "transient"
	FailureRateLimit        FailureClass = "rate_limit"
	FailureModelUnsupported FailureClass = "model_unsupported"
	FailureAuthExpired      FailureClass = "auth_expired"
	FailureAuthInvalid      FailureClass = "auth_invalid"
	FailureRestricted       FailureClass = "restricted"
	FailureCallerFault      FailureClass = "caller_fault"
	FailureStreamTruncated  FailureClass = "stream_truncated"
	FailureIdleTimeout      FailureClass = "idle_timeout"
	FailureClientCanceled   FailureClass = "client_canceled"
)

// CooldownKind identifies why a cooldown row exists.
type CooldownKind string

// Cooldown kinds stored in the cooldowns table.
const (
	CooldownKindRateLimit        CooldownKind = "rate_limit"
	CooldownKindModelUnsupported CooldownKind = "model_unsupported"
	CooldownKindLapsed           CooldownKind = "lapsed"
	CooldownKindRestrictedHold   CooldownKind = "restricted_hold"
)

// Cooldown is a timed suppression for a provider credential, optionally scoped to one model.
type Cooldown struct {
	Zone        Zone         `json:"zone"`
	Provider    string       `json:"provider"`
	TokenDigest string       `json:"token_digest"`
	ModelID     string       `json:"model_id"`
	Kind        CooldownKind `json:"kind"`
	Reason      string       `json:"reason"`
	Until       time.Time    `json:"until"`
	UpdatedAt   time.Time    `json:"updated_at"`
}

// CooldownQuery identifies a cooldown row. An empty ModelID matches the
// provider/credential-wide scope.
type CooldownQuery struct {
	Zone        Zone
	Provider    string
	TokenDigest string
	ModelID     string
}

// Policy is the single source of truth for how the engine handles a FailureClass.
type Policy struct {
	RetrySame           bool
	SameZoneFallback    bool
	Cooldown            CooldownKind
	ModelScopedCooldown bool
}

// PolicyFor returns the retry, fallback, and cooldown policy for class.
func PolicyFor(class FailureClass) Policy {
	switch class {
	case FailureTransient:
		return Policy{RetrySame: true, SameZoneFallback: true}
	case FailureRateLimit:
		return Policy{SameZoneFallback: true, Cooldown: CooldownKindRateLimit}
	case FailureModelUnsupported:
		return Policy{SameZoneFallback: true, Cooldown: CooldownKindModelUnsupported, ModelScopedCooldown: true}
	case FailureAuthExpired:
		return Policy{RetrySame: true}
	case FailureAuthInvalid:
		return Policy{Cooldown: CooldownKindLapsed}
	case FailureRestricted:
		return Policy{Cooldown: CooldownKindRestrictedHold}
	default:
		return Policy{}
	}
}
