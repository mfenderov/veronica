package llmstore

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

func TestSecretRoundTripMetadataAndDelete(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	if err := st.PutSecret(t.Context(), "hf-router", "api_key", []byte("tok-1")); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetSecret(t.Context(), "hf-router", "api_key")
	if err != nil || string(got) != "tok-1" {
		t.Fatalf("GetSecret = %q, %v", got, err)
	}
	meta, err := st.ListSecrets(t.Context())
	if err != nil || len(meta) != 1 || meta[0].Provider != "hf-router" {
		t.Fatalf("ListSecrets = %+v, %v", meta, err)
	}
	if err := st.DeleteSecret(t.Context(), "hf-router", "api_key"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetSecret(t.Context(), "hf-router", "api_key"); !errors.Is(err, llmdomain.ErrSecretNotFound) {
		t.Fatalf("GetSecret after delete = %v, want ErrSecretNotFound", err)
	}
}

func TestSecretRowSwapFails(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	if err := st.PutSecret(t.Context(), "a", "k1", []byte("one")); err != nil {
		t.Fatal(err)
	}
	if err := st.PutSecret(t.Context(), "b", "k2", []byte("two")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(t.Context(), "UPDATE secrets SET blob = (SELECT blob FROM secrets WHERE provider='a' AND key_name='k1') WHERE provider='b' AND key_name='k2'"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetSecret(t.Context(), "b", "k2"); err == nil {
		t.Fatal("expected decrypt error after swapping blob between rows")
	}
}

func TestSecretOverwriteStoresCiphertextAndMetadata(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	ctx := t.Context()
	if err := st.PutSecret(ctx, "hf", "api_key", []byte("first-secret")); err != nil {
		t.Fatal(err)
	}
	if err := st.PutSecret(ctx, "hf", "api_key", []byte("second-secret")); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetSecret(ctx, "hf", "api_key")
	if err != nil || string(got) != "second-secret" {
		t.Fatalf("GetSecret = %q, %v", got, err)
	}
	meta, err := st.ListSecrets(ctx)
	if err != nil || len(meta) != 1 || !meta[0].UpdatedAt.After(time.Time{}) {
		t.Fatalf("ListSecrets = %+v, %v", meta, err)
	}
	var blob []byte
	if err := st.db.QueryRowContext(ctx, "SELECT blob FROM secrets WHERE provider = ? AND key_name = ?", "hf", "api_key").Scan(&blob); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(blob, []byte("second-secret")) {
		t.Fatal("stored secret blob contains plaintext")
	}
	if len(blob) <= len("second-secret") {
		t.Fatalf("stored blob length %d too small for nonce and tag", len(blob))
	}
}

func TestGetSecretRejectsUnsupportedFormatVersion(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	ctx := t.Context()
	if err := st.PutSecret(ctx, "hf", "api_key", []byte("tok")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, "UPDATE secrets SET format_version = 2 WHERE provider = 'hf' AND key_name = 'api_key'"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetSecret(ctx, "hf", "api_key"); err == nil || errors.Is(err, llmdomain.ErrSecretNotFound) {
		t.Fatalf("GetSecret unsupported version error = %v, want non-not-found error", err)
	}
}

func TestListSecretsFailsOnCorruptTimestamp(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	ctx := t.Context()
	if err := st.PutSecret(ctx, "hf", "api_key", []byte("tok")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, "UPDATE secrets SET updated_at = 'not-a-time'"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ListSecrets(ctx); err == nil {
		t.Fatal("ListSecrets with corrupt timestamp = nil error, want error")
	}
}
