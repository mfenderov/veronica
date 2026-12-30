package secret

import (
	"bytes"
	"log/slog"
)

const redacted = "[REDACTED]"

// Value wraps secret bytes and renders as "[REDACTED]" in every string, log,
// and serialization format.
//
//nolint:recvcheck // Clear mutates; format and log methods must stay value-receiver for slog.LogValuer.
type Value struct {
	b []byte
}

// NewValue returns a Value holding a copy of b.
func NewValue(b []byte) Value {
	return Value{b: bytes.Clone(b)}
}

// Bytes returns a copy of the secret bytes.
func (v Value) Bytes() []byte {
	return bytes.Clone(v.b)
}

// Clear zeroes the secret bytes and releases the buffer.
func (v *Value) Clear() {
	clear(v.b)
	v.b = nil
}

// String returns the redaction marker.
func (Value) String() string { return redacted }

// GoString returns the redaction marker.
func (Value) GoString() string { return redacted }

// LogValue returns the redaction marker for slog.
func (Value) LogValue() slog.Value { return slog.StringValue(redacted) }

// MarshalText returns the redaction marker.
func (Value) MarshalText() ([]byte, error) { return []byte(redacted), nil }

// MarshalJSON returns the redaction marker as a JSON string.
func (Value) MarshalJSON() ([]byte, error) { return []byte(`"[REDACTED]"`), nil }
