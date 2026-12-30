package llmstore

import (
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
	"github.com/mfenderov/veronica/internal/secret"
)

func TestRequestLogInsertRecentPruneAndFailureCounter(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	entry := llmdomain.RequestLog{
		RequestID: "req-1", AttemptIndex: 0, Timestamp: now, Zone: "work",
		Provider: "hf", Model: "hf/smart", StatusCode: 200, InputTokens: 10,
	}
	if err := st.InsertRequestLog(t.Context(), entry); err != nil {
		t.Fatal(err)
	}
	rows, err := st.RecentRequestLogs(t.Context(), 10)
	if err != nil || len(rows) != 1 || rows[0].RequestID != "req-1" || rows[0].CostUSD != nil {
		t.Fatalf("RecentRequestLogs = %+v, %v", rows, err)
	}
	if _, err := st.PruneRequestLogs(t.Context(), now.Add(time.Hour), 10); err != nil {
		t.Fatal(err)
	}
	rows, _ = st.RecentRequestLogs(t.Context(), 10)
	if len(rows) != 0 {
		t.Fatalf("expected pruned rows, got %d", len(rows))
	}
	_ = st.Close()
	if err := st.InsertRequestLog(t.Context(), entry); err == nil {
		t.Fatal("expected error inserting into closed store")
	}
	if st.LogWriteFailures() == 0 {
		t.Fatal("expected LogWriteFailures > 0 after failed insert")
	}
}

func TestRequestLogFullFieldsRoundTripAndOrder(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	now := time.Date(2026, 12, 24, 12, 0, 0, 123456789, time.UTC)
	zero := 0.0
	paid := 1.25
	entries := []llmdomain.RequestLog{
		{
			RequestID: "req-old", AttemptIndex: 1, FallbackFrom: "hf/a", UpstreamRequestID: "up-1",
			Timestamp: now, Zone: "work", Provider: "hf", Model: "hf/smart", StatusCode: http.StatusTooManyRequests,
			FailureClass: llmdomain.FailureRateLimit, TTFTMs: 120, DurationMs: 340,
			InputTokens: 10, CachedInputTokens: 2, CacheWriteTokens: 1, OutputTokens: 5,
			ReasoningTokens: 3, InputUnreported: true, OutputUnreported: true, CostUSD: &zero,
		},
		{
			RequestID: "req-priced", AttemptIndex: 0, Timestamp: now.Add(time.Second),
			Zone: "personal", Provider: "oc", Model: "oc/fast", StatusCode: 200, CostUSD: &paid,
		},
		{
			RequestID: "req-free", AttemptIndex: 2, Timestamp: now.Add(2 * time.Second),
			Zone: "work", Provider: "hf", Model: "hf/fast", StatusCode: 500,
			FailureClass: llmdomain.FailureTransient,
		},
	}
	for _, entry := range entries {
		if err := st.InsertRequestLog(t.Context(), entry); err != nil {
			t.Fatalf("InsertRequestLog %s: %v", entry.RequestID, err)
		}
	}
	got, err := st.RecentRequestLogs(t.Context(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(entries) {
		t.Fatalf("RecentRequestLogs len = %d, want %d", len(got), len(entries))
	}
	if got[0].RequestID != "req-free" || got[1].RequestID != "req-priced" || got[2].RequestID != "req-old" {
		t.Fatalf("order = %s, %s, %s; want newest first", got[0].RequestID, got[1].RequestID, got[2].RequestID)
	}
	old := got[2]
	if old.ID == 0 || old.AttemptIndex != 1 || old.FallbackFrom != "hf/a" || old.UpstreamRequestID != "up-1" {
		t.Errorf("identity fields not round-tripped: %+v", old)
	}
	if !old.Timestamp.Equal(now) || old.Zone != "work" || old.Provider != "hf" || old.Model != "hf/smart" {
		t.Errorf("timestamp/scope fields not round-tripped: %+v", old)
	}
	if old.StatusCode != http.StatusTooManyRequests || old.FailureClass != llmdomain.FailureRateLimit {
		t.Errorf("status fields not round-tripped: %+v", old)
	}
	if old.TTFTMs != 120 || old.DurationMs != 340 || old.InputTokens != 10 || old.CachedInputTokens != 2 ||
		old.CacheWriteTokens != 1 || old.OutputTokens != 5 || old.ReasoningTokens != 3 {
		t.Errorf("numeric fields not round-tripped: %+v", old)
	}
	if !old.InputUnreported || !old.OutputUnreported {
		t.Errorf("unreported flags not round-tripped: %+v", old)
	}
	if old.CostUSD == nil || *old.CostUSD != 0 {
		t.Errorf("CostUSD = %v, want 0.0 pointer", old.CostUSD)
	}
	if paidEntry := got[1]; paidEntry.CostUSD == nil || *paidEntry.CostUSD != paid {
		t.Errorf("paid CostUSD = %v, want %v", paidEntry.CostUSD, paid)
	}
	if got[0].CostUSD != nil || got[0].InputUnreported || got[0].OutputUnreported {
		t.Errorf("free entry pointers/flags = %+v, want nil/false", got[0])
	}
}

func TestRecentRequestLogsRejectsNonPositiveLimit(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	entry := llmdomain.RequestLog{RequestID: "req", Timestamp: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)}
	if err := st.InsertRequestLog(t.Context(), entry); err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int{0, -1} {
		rows, err := st.RecentRequestLogs(t.Context(), limit)
		if err != nil || len(rows) != 0 {
			t.Fatalf("RecentRequestLogs(%d) = %+v, %v; want empty, nil", limit, rows, err)
		}
	}
}

func TestRecentRequestLogsFailsOnCorruptTimestamp(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	if err := st.InsertRequestLog(ctx, llmdomain.RequestLog{RequestID: "req", Timestamp: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, "UPDATE request_logs SET ts = 'bad-time'"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecentRequestLogs(ctx, 10); err == nil {
		t.Fatal("RecentRequestLogs with corrupt timestamp = nil error, want error")
	}
}

func TestPruneRequestLogsSubsecondAgeComparison(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	ctx := t.Context()
	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	if err := st.InsertRequestLog(ctx, llmdomain.RequestLog{RequestID: "old", Timestamp: base}); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertRequestLog(ctx, llmdomain.RequestLog{RequestID: "new", Timestamp: base.Add(2 * time.Second)}); err != nil {
		t.Fatal(err)
	}
	deleted, err := st.PruneRequestLogs(ctx, base.Add(500*time.Millisecond), 0)
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 1 {
		t.Fatalf("PruneRequestLogs deleted = %d, want 1", deleted)
	}
	rows, err := st.RecentRequestLogs(ctx, 10)
	if err != nil || len(rows) != 1 || rows[0].RequestID != "new" {
		t.Fatalf("remaining rows = %+v, %v", rows, err)
	}
}

func TestPruneRequestLogsKeepsNewestMaxRows(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	ctx := t.Context()
	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	for _, id := range []string{"r1", "r2", "r3"} {
		if err := st.InsertRequestLog(ctx, llmdomain.RequestLog{RequestID: id, Timestamp: base}); err != nil {
			t.Fatal(err)
		}
	}
	deleted, err := st.PruneRequestLogs(ctx, base.Add(-time.Hour), 2)
	if err != nil || deleted != 1 {
		t.Fatalf("PruneRequestLogs(maxRows=2) = %d, %v; want 1, nil", deleted, err)
	}
	rows, err := st.RecentRequestLogs(ctx, 10)
	if err != nil || len(rows) != 2 || rows[0].RequestID != "r3" || rows[1].RequestID != "r2" {
		t.Fatalf("remaining rows = %+v, %v; want r3, r2", rows, err)
	}
	deleted, err = st.PruneRequestLogs(ctx, base.Add(-time.Hour), 2)
	if err != nil || deleted != 0 {
		t.Fatalf("second PruneRequestLogs = %d, %v; want 0, nil", deleted, err)
	}
	for _, maxRows := range []int{0, -1} {
		if deleted, err := st.PruneRequestLogs(ctx, base.Add(-time.Hour), maxRows); err != nil || deleted != 0 {
			t.Fatalf("PruneRequestLogs(maxRows=%d) = %d, %v; want 0, nil", maxRows, deleted, err)
		}
	}
	deleted, err = st.PruneRequestLogs(ctx, base.Add(time.Hour), 0)
	if err != nil || deleted != 2 {
		t.Fatalf("PruneRequestLogs(by age) = %d, %v; want 2, nil", deleted, err)
	}
}

func TestPruneRequestLogsByAgeUsesOptions(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "llm.db")
	ks, err := secret.NewKeyStore(secret.KeyStoreConfig{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	st, err := Open(t.Context(), Options{Path: path, KeyStore: ks, Now: func() time.Time { return now }, MaxRequestLogRows: 10, RequestLogMaxAge: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	old := llmdomain.RequestLog{RequestID: "old", Timestamp: now.Add(-3 * time.Hour), Zone: "work", Provider: "p", Model: "m"}
	recent := llmdomain.RequestLog{RequestID: "new", Timestamp: now.Add(-time.Hour), Zone: "work", Provider: "p", Model: "m"}
	if err := st.InsertRequestLog(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertRequestLog(t.Context(), recent); err != nil {
		t.Fatal(err)
	}
	deleted, err := st.PruneRequestLogsByAge(t.Context())
	if err != nil || deleted != 1 {
		t.Fatalf("PruneRequestLogsByAge = %d, %v; want 1 nil", deleted, err)
	}
	rows, _ := st.RecentRequestLogs(t.Context(), 10)
	if len(rows) != 1 || rows[0].RequestID != "new" {
		t.Fatalf("remaining rows = %+v", rows)
	}
}

func TestPruneRequestLogsFailsOnCorruptTimestamp(t *testing.T) {
	t.Parallel()
	st, _ := newTestStore(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	if err := st.InsertRequestLog(ctx, llmdomain.RequestLog{RequestID: "req", Timestamp: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, "UPDATE request_logs SET ts = 'bad-time'"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PruneRequestLogs(ctx, now, 10); err == nil {
		t.Fatal("PruneRequestLogs with corrupt timestamp = nil error, want error")
	}
}
