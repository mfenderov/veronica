package llmstore

import (
	"context"
	"errors"
	"fmt"
)

// ErrCheckpointBusy is returned when SQLite reports a busy WAL checkpoint.
var ErrCheckpointBusy = errors.New("llmstore: checkpoint busy")

// CheckpointTruncate checkpoints every WAL frame into the main database and
// truncates the WAL file. It returns ErrCheckpointBusy if another connection
// prevents a complete checkpoint.
func (s *Store) CheckpointTruncate(ctx context.Context) error {
	var busy, logFrames, checkpointed int
	if err := s.db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &checkpointed); err != nil {
		return fmt.Errorf("llmstore: checkpoint truncate: %w", err)
	}
	if busy != 0 {
		return ErrCheckpointBusy
	}
	return nil
}
