package llmstore

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/mfenderov/veronica/internal/llmdomain"
)

// InsertRequestLog stores one content-free upstream attempt record.
func (s *Store) InsertRequestLog(ctx context.Context, entry llmdomain.RequestLog) error {
	const query = `INSERT INTO request_logs (
    request_id, attempt_index, fallback_from, upstream_request_id, ts, zone, provider, model,
    status_code, failure_class, ttft_ms, duration_ms, input_tokens, cached_input_tokens,
    cache_write_tokens, output_tokens, reasoning_tokens, input_unreported, output_unreported, cost_usd
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	var cost any
	if entry.CostUSD != nil {
		cost = *entry.CostUSD
	}
	_, err := s.db.ExecContext(ctx, query,
		entry.RequestID, entry.AttemptIndex, entry.FallbackFrom, entry.UpstreamRequestID,
		formatTime(entry.Timestamp), string(entry.Zone), entry.Provider, entry.Model,
		entry.StatusCode, string(entry.FailureClass), entry.TTFTMs, entry.DurationMs,
		entry.InputTokens, entry.CachedInputTokens, entry.CacheWriteTokens,
		entry.OutputTokens, entry.ReasoningTokens, boolToInt(entry.InputUnreported),
		boolToInt(entry.OutputUnreported), cost,
	)
	if err != nil {
		s.logWriteFailures.Add(1)
		return fmt.Errorf("llmstore: insert request log: %w", err)
	}
	return nil
}

// RecentRequestLogs returns up to limit of the newest request logs.
func (s *Store) RecentRequestLogs(ctx context.Context, limit int) ([]llmdomain.RequestLog, error) {
	if limit <= 0 {
		return []llmdomain.RequestLog{}, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, request_id, attempt_index, fallback_from, upstream_request_id, ts, zone, provider, model,
    status_code, failure_class, ttft_ms, duration_ms, input_tokens, cached_input_tokens,
    cache_write_tokens, output_tokens, reasoning_tokens, input_unreported, output_unreported, cost_usd
FROM request_logs ORDER BY id DESC LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("llmstore: recent request logs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]llmdomain.RequestLog, 0)
	for rows.Next() {
		entry, err := scanRequestLog(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("llmstore: recent request logs rows: %w", err)
	}
	return out, nil
}

func scanRequestLog(row rowScanner) (llmdomain.RequestLog, error) {
	var entry llmdomain.RequestLog
	var zone, failureClass, ts string
	var inputUnreported, outputUnreported int
	var cost sql.NullFloat64
	if err := row.Scan(
		&entry.ID, &entry.RequestID, &entry.AttemptIndex, &entry.FallbackFrom, &entry.UpstreamRequestID,
		&ts, &zone, &entry.Provider, &entry.Model, &entry.StatusCode, &failureClass,
		&entry.TTFTMs, &entry.DurationMs, &entry.InputTokens, &entry.CachedInputTokens,
		&entry.CacheWriteTokens, &entry.OutputTokens, &entry.ReasoningTokens,
		&inputUnreported, &outputUnreported, &cost,
	); err != nil {
		return llmdomain.RequestLog{}, fmt.Errorf("llmstore: scan request log: %w", err)
	}
	timestamp, err := parseTime(ts)
	if err != nil {
		return llmdomain.RequestLog{}, err
	}
	entry.Timestamp = timestamp
	entry.Zone = llmdomain.Zone(zone)
	entry.FailureClass = llmdomain.FailureClass(failureClass)
	entry.InputUnreported = inputUnreported != 0
	entry.OutputUnreported = outputUnreported != 0
	if cost.Valid {
		value := cost.Float64
		entry.CostUSD = &value
	}
	return entry, nil
}

// PruneRequestLogs deletes request logs older than olderThan and any rows
// beyond the newest maxRows. A non-positive maxRows disables the row cap.
func (s *Store) PruneRequestLogs(ctx context.Context, olderThan time.Time, maxRows int) (int64, error) {
	ids, err := s.pruneIDs(ctx, olderThan, maxRows)
	if err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	return s.deleteRequestLogs(ctx, ids)
}

// PruneRequestLogsByAge deletes request logs beyond the configured max age
// and max row count.
func (s *Store) PruneRequestLogsByAge(ctx context.Context) (int64, error) {
	return s.PruneRequestLogs(ctx, s.now().Add(-s.requestLogMaxAge), s.maxRequestLogRows)
}

func (s *Store) pruneIDs(ctx context.Context, olderThan time.Time, maxRows int) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, ts FROM request_logs ORDER BY id DESC`)
	if err != nil {
		return nil, fmt.Errorf("llmstore: prune request logs query: %w", err)
	}
	defer func() { _ = rows.Close() }()
	ids := make([]int64, 0)
	index := 0
	for rows.Next() {
		var id int64
		var tsText string
		if err := rows.Scan(&id, &tsText); err != nil {
			return nil, fmt.Errorf("llmstore: prune request logs scan: %w", err)
		}
		remove, err := shouldPrune(tsText, index, olderThan, maxRows)
		if err != nil {
			return nil, err
		}
		if remove {
			ids = append(ids, id)
		}
		index++
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("llmstore: prune request logs rows: %w", err)
	}
	return ids, nil
}

func shouldPrune(tsText string, index int, olderThan time.Time, maxRows int) (bool, error) {
	if maxRows > 0 && index >= maxRows {
		return true, nil
	}
	ts, err := parseTime(tsText)
	if err != nil {
		return false, err
	}
	return ts.Before(olderThan), nil
}

func (s *Store) deleteRequestLogs(ctx context.Context, ids []int64) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("llmstore: prune begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	deleted, err := deleteIDs(ctx, tx, ids)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("llmstore: prune commit: %w", err)
	}
	return deleted, nil
}

func deleteIDs(ctx context.Context, tx *sql.Tx, ids []int64) (int64, error) {
	var total int64
	for _, id := range ids {
		n, err := deleteID(ctx, tx, id)
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

func deleteID(ctx context.Context, tx *sql.Tx, id int64) (int64, error) {
	res, err := tx.ExecContext(ctx, `DELETE FROM request_logs WHERE id = ?`, id)
	if err != nil {
		return 0, fmt.Errorf("llmstore: prune delete: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("llmstore: prune rows affected: %w", err)
	}
	return affected, nil
}
