package llmstore

import (
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

func TestProviderMetadataStoreRoundTrip(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	ctx := t.Context()
	if _, found, err := st.GetProviderMetadata(ctx, "missing"); err != nil || found {
		t.Fatalf("GetProviderMetadata(missing) = (found=%v, err=%v), want (false, nil)", found, err)
	}

	created := time.Date(2026, 12, 24, 10, 0, 0, 123, time.UTC)
	meta := llmdomain.ProviderMetadata{
		Provider:    "openai",
		DisplayName: "OpenAI",
		Notes:       "primary",
		UpdatedAt:   created,
	}
	if err := st.SetProviderMetadata(ctx, meta); err != nil {
		t.Fatalf("SetProviderMetadata: %v", err)
	}
	got, found, err := st.GetProviderMetadata(ctx, "openai")
	if err != nil || !found {
		t.Fatalf("GetProviderMetadata = (found=%v, err=%v), want (true, nil)", found, err)
	}
	assertProviderMetadata(t, got, meta)

	updated := created.Add(time.Hour)
	meta.DisplayName = "OpenAI Updated"
	meta.Notes = "updated notes"
	meta.UpdatedAt = updated
	if err := st.SetProviderMetadata(ctx, meta); err != nil {
		t.Fatalf("SetProviderMetadata update: %v", err)
	}
	got, found, err = st.GetProviderMetadata(ctx, "openai")
	if err != nil || !found {
		t.Fatalf("GetProviderMetadata after update = (found=%v, err=%v), want (true, nil)", found, err)
	}
	assertProviderMetadata(t, got, meta)

	other := llmdomain.ProviderMetadata{Provider: "anthropic", DisplayName: "Anthropic", UpdatedAt: created}
	if err := st.SetProviderMetadata(ctx, other); err != nil {
		t.Fatalf("SetProviderMetadata other: %v", err)
	}
	list, err := st.ListProviderMetadata(ctx)
	if err != nil {
		t.Fatalf("ListProviderMetadata: %v", err)
	}
	if len(list) != 2 || list[0].Provider != "anthropic" || list[1].Provider != "openai" {
		t.Fatalf("ListProviderMetadata = %+v, want [anthropic openai]", list)
	}
	assertProviderMetadata(t, list[0], other)
	assertProviderMetadata(t, list[1], meta)

	emptyStore, _ := newTestStore(t)
	empty, err := emptyStore.ListProviderMetadata(ctx)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("ListProviderMetadata empty = %#v, %v; want non-nil empty slice", empty, err)
	}
}

func TestProviderMetadataCorruptTimestampFailsClosed(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	if err := st.SetProviderMetadata(ctx, llmdomain.ProviderMetadata{Provider: "hf", UpdatedAt: now}); err != nil {
		t.Fatalf("SetProviderMetadata: %v", err)
	}
	if _, err := st.db.ExecContext(ctx, "UPDATE provider_metadata SET updated_at = 'not-a-timestamp' WHERE provider = 'hf'"); err != nil {
		t.Fatalf("inject corrupt timestamp: %v", err)
	}
	if _, _, err := st.GetProviderMetadata(ctx, "hf"); err == nil {
		t.Error("GetProviderMetadata with corrupt timestamp = nil error, want error")
	}
	if _, err := st.ListProviderMetadata(ctx); err == nil {
		t.Error("ListProviderMetadata with corrupt timestamp = nil error, want error")
	}
}

func TestProviderMetadataOperationsFailAfterClose(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := st.SetProviderMetadata(ctx, llmdomain.ProviderMetadata{Provider: "hf", UpdatedAt: now}); err == nil {
		t.Error("SetProviderMetadata after Close = nil, want error")
	}
	if _, _, err := st.GetProviderMetadata(ctx, "hf"); err == nil {
		t.Error("GetProviderMetadata after Close = nil, want error")
	}
	if _, err := st.ListProviderMetadata(ctx); err == nil {
		t.Error("ListProviderMetadata after Close = nil, want error")
	}
}

func assertProviderMetadata(t *testing.T, got, want llmdomain.ProviderMetadata) {
	t.Helper()
	if got.Provider != want.Provider || got.DisplayName != want.DisplayName || got.Notes != want.Notes || !got.UpdatedAt.Equal(want.UpdatedAt) {
		t.Errorf("provider metadata = %+v, want %+v", got, want)
	}
}
