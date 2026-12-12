package jobs

import (
	"context"
)

// PendingCount returns the exact number of durable jobs waiting for dispatch
// or disk space. It is a read-only observation and never changes queue state.
func (s *Store) PendingCount(ctx context.Context) (uint64, error) {
	if s == nil || s.db == nil || ctx == nil {
		return 0, ErrInvalid
	}
	var count int64
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM jobs WHERE state IN ('queued','waiting_space')").Scan(&count); err != nil {
		return 0, err
	}
	if count < 0 {
		return 0, ErrInvalid
	}
	return uint64(count), nil
}
