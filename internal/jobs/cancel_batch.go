package jobs

import (
	"context"
	"errors"
	"time"
)

const MaxCancelBatch = 50

type QueuedSelection struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	Attempts  int       `json:"attempts"`
	UpdatedAt time.Time `json:"updated_at"`
}

// CancelQueued consumes the exact queue observations as one transaction.
// Never turn a stale selection into a stop request for a running process.
func (s *Store) CancelQueued(ctx context.Context, dataID string, selection []QueuedSelection) ([]Job, error) {
	if len(dataID) != 32 || len(selection) < 1 || len(selection) > MaxCancelBatch {
		return nil, ErrInvalid
	}
	seen := make(map[string]bool, len(selection))
	for _, v := range selection {
		if len(v.ID) != 32 || v.Kind == "" || v.Attempts < 0 || v.UpdatedAt.IsZero() || v.UpdatedAt.Nanosecond()%1_000_000 != 0 || seen[v.ID] {
			return nil, ErrInvalid
		}
		seen[v.ID] = true
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	out := make([]Job, 0, len(selection))
	for _, v := range selection {
		j, err := scanJob(tx.QueryRowContext(ctx, `UPDATE jobs SET
     state=`+cancelStateSQL+`,error=`+cancelErrorSQL+`,cancel_requested=1,updated_ms=MAX(updated_ms,?)
     WHERE id=? AND kind=? AND attempts=? AND updated_ms=? AND state='queued' AND cancel_requested=0
     AND EXISTS(SELECT 1 FROM settings WHERE key='data_id_v1' AND value=?)
     RETURNING `+columns, now, v.ID, v.Kind, v.Attempts, v.UpdatedAt.UnixMilli(), dataID))
		if errors.Is(err, ErrNotFound) {
			return nil, ErrConflict
		}
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	// If both parent and child were selected, both should be canceled. Propagate
	// failure to remaining dependents only after consuming all selected rows.
	for _, v := range selection {
		if v.Kind == ChatImportKind {
			if err = clearChat(ctx, tx, v.ID); err != nil {
				return nil, err
			}
		}
		if err = failDependentJobs(ctx, tx, v.ID); err != nil {
			return nil, err
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}
