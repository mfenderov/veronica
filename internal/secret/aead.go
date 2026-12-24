package secret

import (
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"fmt"

	"golang.org/x/crypto/chacha20poly1305"
)

const (
	dekFormatVersion uint32 = 1
	// KeySize is the required length in bytes for KEKs and DEKs.
	KeySize      = 32
	dekAADPrefix = "veronica-llm:dek:v1:"
)

// WrappedDEK is a data-encryption key encrypted by the master KEK.
type WrappedDEK struct {
	FormatVersion uint32
	KeyID         string
	Wrapped       []byte
}

// WrapDEK encrypts the 32-byte DEK with the KEK using XChaCha20-Poly1305,
// binding the ciphertext to the format version and keyID.
func WrapDEK(kek, dek []byte, keyID string) (WrappedDEK, error) {
	aead, err := newAEAD(kek)
	if err != nil {
		return WrappedDEK{}, fmt.Errorf("secret: wrap dek: %w", err)
	}
	if len(dek) != KeySize {
		return WrappedDEK{}, fmt.Errorf("secret: wrap dek: dek must be %d bytes, got %d", KeySize, len(dek))
	}
	wrapped, err := sealPayload(aead, dek, dekAAD(keyID))
	if err != nil {
		return WrappedDEK{}, fmt.Errorf("secret: wrap dek: %w", err)
	}
	return WrappedDEK{FormatVersion: dekFormatVersion, KeyID: keyID, Wrapped: wrapped}, nil
}

// UnwrapDEK decrypts a wrapped DEK with the KEK. It fails closed on an
// unsupported format version, a keyID mismatch, or a bad ciphertext.
func UnwrapDEK(kek []byte, wrapped WrappedDEK) ([]byte, error) {
	if wrapped.FormatVersion != dekFormatVersion {
		return nil, fmt.Errorf("secret: unwrap dek: unsupported format version %d", wrapped.FormatVersion)
	}
	aead, err := newAEAD(kek)
	if err != nil {
		return nil, fmt.Errorf("secret: unwrap dek: %w", err)
	}
	dek, err := openPayload(aead, wrapped.Wrapped, dekAAD(wrapped.KeyID))
	if err != nil {
		return nil, fmt.Errorf("secret: unwrap dek: %w", err)
	}
	if len(dek) != KeySize {
		return nil, fmt.Errorf("secret: unwrap dek: got %d-byte dek, want %d", len(dek), KeySize)
	}
	return dek, nil
}

// SealSecret encrypts plaintext with the DEK and a fresh XChaCha20-Poly1305
// nonce. The returned blob is nonce || ciphertext || tag.
func SealSecret(dek, aad, plaintext []byte) ([]byte, error) {
	aead, err := newAEAD(dek)
	if err != nil {
		return nil, fmt.Errorf("secret: seal: %w", err)
	}
	blob, err := sealPayload(aead, plaintext, aad)
	if err != nil {
		return nil, fmt.Errorf("secret: seal: %w", err)
	}
	return blob, nil
}

// OpenSecret decrypts a blob produced by SealSecret with the same DEK and AAD.
func OpenSecret(dek, aad, blob []byte) ([]byte, error) {
	aead, err := newAEAD(dek)
	if err != nil {
		return nil, fmt.Errorf("secret: open: %w", err)
	}
	plaintext, err := openPayload(aead, blob, aad)
	if err != nil {
		return nil, fmt.Errorf("secret: open: %w", err)
	}
	return plaintext, nil
}

// SecretAAD builds length-prefixed big-endian AAD binding a secret row to its
// format version, table, provider, and key name.
//
//nolint:revive // SecretAAD is the required public API name.
func SecretAAD(formatVersion uint32, table, provider, keyName string) []byte {
	out := binary.BigEndian.AppendUint32(nil, formatVersion)
	out = appendLengthPrefixed(out, table)
	out = appendLengthPrefixed(out, provider)
	out = appendLengthPrefixed(out, keyName)
	return out
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, fmt.Errorf("invalid key: %w", err)
	}
	return aead, nil
}

func sealPayload(aead cipher.AEAD, plaintext, aad []byte) ([]byte, error) {
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("generate nonce: %w", err)
	}
	return aead.Seal(nonce, nonce, plaintext, aad), nil
}

func openPayload(aead cipher.AEAD, blob, aad []byte) ([]byte, error) {
	nonceSize := aead.NonceSize()
	if len(blob) < nonceSize+aead.Overhead() {
		return nil, fmt.Errorf("blob is %d bytes, want at least %d", len(blob), nonceSize+aead.Overhead())
	}
	plaintext, err := aead.Open(nil, blob[:nonceSize], blob[nonceSize:], aad)
	if err != nil {
		return nil, fmt.Errorf("decrypt: %w", err)
	}
	return plaintext, nil
}

func dekAAD(keyID string) []byte {
	return []byte(dekAADPrefix + keyID)
}

func appendLengthPrefixed(dst []byte, value string) []byte {
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(value)))
	return append(dst, value...)
}
