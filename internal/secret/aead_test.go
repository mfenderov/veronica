package secret

import (
	"bytes"
	"testing"
)

func TestWrapUnwrapDEKAndKeyIDMismatch(t *testing.T) {
	t.Parallel()
	kek := bytes.Repeat([]byte{1}, 32)
	dek := bytes.Repeat([]byte{2}, 32)
	wrapped, err := WrapDEK(kek, dek, "kid-1")
	if err != nil {
		t.Fatalf("WrapDEK: %v", err)
	}
	got, err := UnwrapDEK(kek, wrapped)
	if err != nil || !bytes.Equal(got, dek) {
		t.Fatalf("UnwrapDEK = %v, %v; want original dek", got, err)
	}
	bad := wrapped
	bad.KeyID = "kid-2"
	if _, err := UnwrapDEK(kek, bad); err == nil {
		t.Fatal("expected error on key_id mismatch")
	}
}

func TestSealOpenAndAADRowIdentity(t *testing.T) {
	t.Parallel()
	dek := bytes.Repeat([]byte{3}, 32)
	blob, err := SealSecret(dek, SecretAAD(1, "secrets", "work-router", "api_key"), []byte("secret-value"))
	if err != nil {
		t.Fatalf("SealSecret: %v", err)
	}
	got, err := OpenSecret(dek, SecretAAD(1, "secrets", "work-router", "api_key"), blob)
	if err != nil || string(got) != "secret-value" {
		t.Fatalf("OpenSecret = %q, %v", got, err)
	}
	if _, err := OpenSecret(dek, SecretAAD(1, "secrets", "personal-router", "api_key"), blob); err == nil {
		t.Fatal("expected error when opening with another row's AAD")
	}
}

func TestSecretAADChangesWithRowIdentity(t *testing.T) {
	t.Parallel()
	base := SecretAAD(1, "secrets", "work-router", "api_key")
	variants := map[string][]byte{
		"format":   SecretAAD(2, "secrets", "work-router", "api_key"),
		"table":    SecretAAD(1, "other_table", "work-router", "api_key"),
		"provider": SecretAAD(1, "secrets", "personal-router", "api_key"),
		"key":      SecretAAD(1, "secrets", "work-router", "refresh_token"),
	}
	for name, variant := range variants {
		if bytes.Equal(base, variant) {
			t.Errorf("AAD did not change for %s", name)
		}
	}
	if bytes.Equal(SecretAAD(1, "secrets", "ab", "c"), SecretAAD(1, "secrets", "a", "bc")) {
		t.Fatal("provider/key boundary is ambiguous")
	}
	if bytes.Equal(SecretAAD(1, "secrets", "", "abc"), SecretAAD(1, "secrets", "", "ab")) {
		t.Fatal("key names with different lengths collide")
	}
}

func TestSecretAADEncodingIsBigEndianLengthPrefixed(t *testing.T) {
	t.Parallel()
	got := SecretAAD(1, "t", "p", "k")
	want := []byte{
		0, 0, 0, 1,
		0, 0, 0, 1, 't',
		0, 0, 0, 1, 'p',
		0, 0, 0, 1, 'k',
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("SecretAAD = %x, want %x", got, want)
	}
}

func TestWrapDEKShapeAndValidation(t *testing.T) {
	t.Parallel()
	kek := bytes.Repeat([]byte{1}, 32)
	dek := bytes.Repeat([]byte{2}, 32)
	wrapped, err := WrapDEK(kek, dek, "kid-1")
	if err != nil {
		t.Fatalf("WrapDEK: %v", err)
	}
	if wrapped.FormatVersion != 1 || wrapped.KeyID != "kid-1" {
		t.Fatalf("wrapped metadata = %+v, want version 1 key kid-1", wrapped)
	}
	if len(wrapped.Wrapped) != 24+32+16 {
		t.Fatalf("wrapped length = %d, want %d", len(wrapped.Wrapped), 24+32+16)
	}
	again, err := WrapDEK(kek, dek, "kid-1")
	if err != nil {
		t.Fatalf("second WrapDEK: %v", err)
	}
	if bytes.Equal(wrapped.Wrapped, again.Wrapped) {
		t.Fatal("WrapDEK reused nonce")
	}
	if _, err := WrapDEK(kek[:31], dek, "kid-1"); err == nil {
		t.Fatal("expected error for short kek")
	}
	if _, err := WrapDEK(kek, dek[:31], "kid-1"); err == nil {
		t.Fatal("expected error for short dek")
	}
	badVersion := wrapped
	badVersion.FormatVersion = 2
	if _, err := UnwrapDEK(kek, badVersion); err == nil {
		t.Fatal("expected error for unsupported format version")
	}
	short := wrapped
	short.Wrapped = wrapped.Wrapped[:24+15]
	if _, err := UnwrapDEK(kek, short); err == nil {
		t.Fatal("expected error for truncated wrapped dek")
	}
	if _, err := UnwrapDEK(bytes.Repeat([]byte{9}, 32), wrapped); err == nil {
		t.Fatal("expected error for wrong kek")
	}
	if _, err := UnwrapDEK(kek[:31], wrapped); err == nil {
		t.Fatal("expected error for short kek")
	}
	aead, err := newAEAD(kek)
	if err != nil {
		t.Fatal(err)
	}
	badPayload, err := sealPayload(aead, []byte("short"), dekAAD("kid-1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UnwrapDEK(kek, WrappedDEK{FormatVersion: 1, KeyID: "kid-1", Wrapped: badPayload}); err == nil {
		t.Fatal("expected error for non-32-byte wrapped dek")
	}
}

func TestSealOpenValidationAndTamper(t *testing.T) {
	t.Parallel()
	dek := bytes.Repeat([]byte{4}, 32)
	aad := SecretAAD(1, "secrets", "work-router", "api_key")
	blob, err := SealSecret(dek, aad, []byte("secret-value"))
	if err != nil {
		t.Fatalf("SealSecret: %v", err)
	}
	again, err := SealSecret(dek, aad, []byte("secret-value"))
	if err != nil {
		t.Fatalf("second SealSecret: %v", err)
	}
	if bytes.Equal(blob, again) {
		t.Fatal("SealSecret reused nonce")
	}
	for _, n := range []int{0, 1, 23, 24 + 15} {
		if _, err := OpenSecret(dek, aad, blob[:n]); err == nil {
			t.Errorf("OpenSecret accepted %d-byte blob", n)
		}
	}
	tampered := bytes.Clone(blob)
	tampered[len(tampered)-1] ^= 0xff
	if _, err := OpenSecret(dek, aad, tampered); err == nil {
		t.Fatal("OpenSecret accepted tampered blob")
	}
	if _, err := SealSecret(dek[:31], aad, []byte("v")); err == nil {
		t.Fatal("expected error for short dek during seal")
	}
	if _, err := OpenSecret(dek[:31], aad, blob); err == nil {
		t.Fatal("expected error for short dek during open")
	}
	empty, err := SealSecret(dek, aad, nil)
	if err != nil {
		t.Fatalf("SealSecret empty: %v", err)
	}
	got, err := OpenSecret(dek, aad, empty)
	if err != nil || len(got) != 0 {
		t.Fatalf("OpenSecret empty = %q, %v; want empty", got, err)
	}
}

func TestUnwrapDEKReturnsIndependentCopy(t *testing.T) {
	t.Parallel()
	kek := bytes.Repeat([]byte{1}, 32)
	dek := bytes.Repeat([]byte{2}, 32)
	wrapped, err := WrapDEK(kek, dek, "kid-1")
	if err != nil {
		t.Fatalf("WrapDEK: %v", err)
	}
	got, err := UnwrapDEK(kek, wrapped)
	if err != nil {
		t.Fatal(err)
	}
	got[0] = 0xff
	if dek[0] != 2 {
		t.Fatal("UnwrapDEK aliased caller DEK")
	}
}
