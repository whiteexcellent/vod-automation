package remote

import (
	"context"
	"database/sql"
)

// Cancel never reassigns a possibly executing job. The next heartbeat fails;
// a leased operation remains needs_review until a human reconciles its effects.
func (s *Coordinator) Cancel(ctx context.Context, id string) (Job, error) {
	if !validToken(id) {
		return Job{}, ErrInvalid
	}
	return transact(ctx, s, func(tx *sql.Tx, now int64) (Job, error) {
		if _, e := expire(ctx, tx, now); e != nil {
			return Job{}, e
		}
		j, e := scanJob(tx.QueryRowContext(ctx, "SELECT "+jobCols+" FROM remote_jobs WHERE id=?", id))
		if e != nil {
			return Job{}, e
		}
		// An expired opt-in job is otherwise explicitly recoverable. Preserve
		// an administrative cancellation even if expiry won the race.
		if _, optedIn := optedInDownload(j); optedIn && j.State == StateNeedsReview && j.Reason == "lease_expired" {
			return scanJob(tx.QueryRowContext(ctx, "UPDATE remote_jobs SET reason='cancel_requested',updated_ms=? WHERE id=? AND state='needs_review' AND reason='lease_expired' RETURNING "+jobCols, now, id))
		}
		if j.State != StateQueued && j.State != StateLeased {
			return j, nil
		}
		return scanJob(tx.QueryRowContext(ctx, "UPDATE remote_jobs SET state='needs_review',reason='cancel_requested',updated_ms=? WHERE id=? AND state IN ('queued','leased') RETURNING "+jobCols, now, id))
	})
}
