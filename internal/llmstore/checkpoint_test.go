package llmstore

import (
	"errors"
	"os"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

func TestCheckpointTruncateClearsWAL(t *testing.T) {
	t.Parallel()
	st, path := newTestStore(t)
	ctx := t.Context()
	if err := st.PutSecret(ctx, "hf", "api_key", []byte("secret-value")); err != nil {
		t.Fatalf("PutSecret: %v", err)
	}
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	for _, id := range []string{"req-1", "req-2", "req-3"} {
		if err := st.InsertRequestLog(ctx, llmdomain.RequestLog{RequestID: id, Timestamp: now}); err != nil {
			t.Fatalf("InsertRequestLog: %v", err)
		}
	}
	if size := fileSizeOrZero(t, path+"-wal"); size == 0 {
		t.Fatal("WAL size before checkpoint = 0, want > 0")
	}
	if err := st.CheckpointTruncate(ctx); err != nil {
		t.Fatalf("CheckpointTruncate: %v", err)
	}
	if size := fileSizeOrZero(t, path+"-wal"); size != 0 {
		t.Errorf("WAL size after checkpoint = %d, want 0", size)
	}
	if err := st.CheckpointTruncate(ctx); err != nil {
		t.Errorf("second CheckpointTruncate: %v", err)
	}
}

func TestCheckpointTruncateClosedStoreFails(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := st.CheckpointTruncate(t.Context()); err == nil {
		t.Error("CheckpointTruncate after Close = nil, want error")
	}
}

func fileSizeOrZero(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatalf("Stat %s: %v", path, err)
	}
	return info.Size()
}
