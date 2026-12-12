package jobs

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"hash/fnv"
	"time"
)

// RetryDirective is an explicit handler assertion that a transient error
// occurred without publishing a file, registering an asset, or mutating a
// provider. After is the provider's minimum delay, if known. A generic error,
// unknown external outcome, cancellation, or crash is never enough to retry.
type RetryDirective struct {
	After time.Duration
	// RequireCheckpoint means the transient failure retained a verified
	// partial transfer. Future attempts must refuse a missing or changed
	// checkpoint rather than starting the transfer from scratch.
	RequireCheckpoint bool
}

const maxAutomaticAttempts = 3

// An operator may explicitly authorize five more attempts after the automatic
// budget. The attempt counter is never reset, including after disk waits.
const maxDownloadAttempts = maxAutomaticAttempts + 5
const maxRetryDelay = 7 * 24 * time.Hour

var errRetryEffectEvidence = errors.New("durable effect evidence prevents automatic retry")
var errRetryCheckpointReview = errors.New("checkpoint requires manual recovery after retry budget or delay limit")

const checkpointRetryReviewMessage = "Partial download retained; automatic retry limit reached. Verify checkpoint and explicitly resume."

const downloadResumePrefix = "download_resume_v1:"

// Any marker, including malformed legacy data, requires fail-closed recovery.
const downloadResumeRequiredSQL = `(kind IN ('media_download','media_hls_download') AND EXISTS(SELECT 1 FROM settings WHERE key='` + downloadResumePrefix + `' || jobs.id))`

func isDownloadKind(kind string) bool {
	return kind == "media_download" || kind == "media_hls_download"
}

func requireDownloadCheckpoint(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO settings(key,value) VALUES(?,'checkpoint') ON CONFLICT(key) DO NOTHING`, downloadResumePrefix+id)
	return err
}

func registeredDownload(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	var registered bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM assets WHERE id=?)", id).Scan(&registered)
	return registered, err
}

// DownloadResumeEvidence is supplied by trusted Core code only, after a
// read-only, local inspection of the exact job's source, checkpoint and final
// destination. It is not a user-provided API parameter. The transfer handler
// must revalidate the evidence under its own file lock before writing bytes.
type DownloadResumeEvidence string

const (
	DownloadResumeCheckpoint DownloadResumeEvidence = "verified_checkpoint"
	DownloadResumeFresh      DownloadResumeEvidence = "verified_empty"
)

// ResumeDownload authorizes one explicit continuation of the same immutable
// job. A crashed or explicitly review-only job can only resume a verified
// checkpoint. A space-limited job may also start if Core verified that no
// final file or partial artifacts exist, unless it already required a
// checkpoint. Completed files must use ReconcileDownloadedAsset instead.
func (s *Store) ResumeDownload(ctx context.Context, snapshot Job, evidence DownloadResumeEvidence) (Job, error) {
	if evidence != DownloadResumeCheckpoint && evidence != DownloadResumeFresh {
		return Job{}, ErrInvalid
	}
	if !isDownloadKind(snapshot.Kind) || (snapshot.State != NeedsReview && snapshot.State != WaitingSpace) ||
		snapshot.CancelRequested || snapshot.LeaseToken != "" || len(snapshot.Result) != 0 ||
		snapshot.Attempts < 1 || snapshot.Attempts >= maxDownloadAttempts ||
		(evidence == DownloadResumeFresh && (snapshot.State != WaitingSpace || snapshot.DownloadResumeRequired)) {
		return Job{}, ErrConflict
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, err
	}
	defer tx.Rollback()
	if err := fenceStoreWrite(ctx, tx); err != nil {
		return Job{}, err
	}
	j, err := scanJob(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM jobs WHERE id=?", snapshot.ID))
	if err != nil {
		return Job{}, err
	}
	// Verification happened outside the write transaction; reject any new
	// attempt or intervening lifecycle change rather than reusing old proof.
	if j.Kind != snapshot.Kind || j.State != snapshot.State || j.Attempts != snapshot.Attempts ||
		!j.UpdatedAt.Equal(snapshot.UpdatedAt) || !j.CreatedAt.Equal(snapshot.CreatedAt) ||
		!bytes.Equal(j.Payload, snapshot.Payload) || j.ChannelID != snapshot.ChannelID ||
		j.CancelRequested || j.LeaseToken != "" || len(j.Result) != 0 ||
		j.DependencyStatus != DependenciesReady || j.DownloadResumeRequired != snapshot.DownloadResumeRequired {
		return Job{}, ErrConflict
	}
	registered, err := registeredDownload(ctx, tx, j.ID)
	if err != nil {
		return Job{}, err
	}
	if registered {
		return Job{}, ErrConflict
	}
	if evidence == DownloadResumeCheckpoint {
		if err := requireDownloadCheckpoint(ctx, tx, j.ID); err != nil {
			return Job{}, err
		}
	}
	// Do not alter operator scheduling, the provider's Retry-After deadline,
	// or attempts. Global/channel pause still controls the subsequent claim.
	resumed, err := scanJob(tx.QueryRowContext(ctx, `UPDATE jobs SET state='queued',progress=0,error='',
		updated_ms=MAX(updated_ms+1,CAST(unixepoch('subsec')*1000 AS INTEGER))
		WHERE id=? AND state=? AND attempts=? AND cancel_requested=0 AND lease_token='' AND lease_until_ms=0
		AND result IS NULL AND NOT `+dependencyUnreadySQL+`
		AND NOT EXISTS(SELECT 1 FROM workflows WHERE canceled=1 AND (download_job_id=jobs.id OR upload_job_id=jobs.id))
		RETURNING `+columns, j.ID, j.State, j.Attempts))
	if errors.Is(err, ErrNotFound) {
		return Job{}, ErrConflict
	}
	if err != nil {
		return Job{}, err
	}
	if err := tx.Commit(); err != nil {
		return Job{}, err
	}
	return resumed, nil
}

func automaticRetryKind(kind string) bool {
	switch kind {
	case "media_probe", "media_download", "media_hls_download":
		return true
	default:
		// Provider mutations, rendering, and unknown handlers require their
		// own reconciliation paths; a directive alone cannot authorize them.
		return false
	}
}

func retryDelay(job Job, directive RetryDirective) (time.Duration, bool) {
	if !automaticRetryKind(job.Kind) || job.Attempts < 1 || job.Attempts >= maxAutomaticAttempts ||
		len(job.Result) != 0 || directive.After < 0 || directive.After > maxRetryDelay ||
		(directive.RequireCheckpoint && !isDownloadKind(job.Kind)) {
		return 0, false
	}
	base := (5 * time.Second) << (job.Attempts - 1)
	// A stable per-job jitter avoids synchronized retries without requiring
	// additional stored random state. It never shortens a provider delay.
	h := fnv.New64a()
	_, _ = h.Write([]byte(job.ID))
	_, _ = h.Write([]byte{byte(job.Attempts)})
	jitter := time.Duration(h.Sum64() % uint64(base/2+1))
	return max(base+jitter, directive.After), true
}

// scheduleRetry releases the lease and persists the next eligible attempt in
// one transaction. It rechecks cancellation, kind, attempts and durable result
// under the same SQLite write lock used to fence normal completion.
func (s *Store) scheduleRetry(ctx context.Context, id, token string, directive RetryDirective, message string) (bool, error) {
	return s.scheduleRetryExpected(ctx, id, token, "", directive, message)
}

// scheduleRetryChecked is the production runner path. The retry decision and
// lease release are authorized only for the exact payload claimed by Runner.
func (s *Store) scheduleRetryChecked(ctx context.Context, snapshot Job, directive RetryDirective, message string) (bool, error) {
	if snapshot.ID == "" || snapshot.LeaseToken == "" || len(snapshot.PayloadSHA256) != 64 {
		return false, ErrConflict
	}
	return s.scheduleRetryExpected(ctx, snapshot.ID, snapshot.LeaseToken, snapshot.PayloadSHA256, directive, message)
}

func (s *Store) scheduleRetryExpected(ctx context.Context, id, token, expectedPayloadSHA256 string, directive RetryDirective, message string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	j, err := lockRunning(ctx, tx, id, token)
	if err != nil {
		return false, err
	}
	if expectedPayloadSHA256 != "" && j.PayloadSHA256 != expectedPayloadSHA256 {
		return false, ErrConflict
	}
	if j.CancelRequested {
		return false, ErrCancelRequested
	}
	if len(j.Result) != 0 {
		return false, errRetryEffectEvidence
	}
	if isDownloadKind(j.Kind) {
		registered, err := registeredDownload(ctx, tx, j.ID)
		if err != nil {
			return false, err
		}
		if registered {
			return false, errRetryEffectEvidence
		}
	}
	requiresCheckpoint := isDownloadKind(j.Kind) && (directive.RequireCheckpoint || j.DownloadResumeRequired)
	delay, allowed := retryDelay(j, directive)
	if !allowed {
		if requiresCheckpoint {
			// Preserve the requirement and a known minimum provider delay even
			// when automatic retry is exhausted. An explicit later continuation
			// cannot bypass either. Release the lease and record review in the
			// same transaction; a crash cannot leave a half-authorized retry.
			if err := requireDownloadCheckpoint(ctx, tx, j.ID); err != nil {
				return false, err
			}
			ms := int64(0)
			if directive.After > 0 {
				ms = ceilRetryMilliseconds(directive.After)
			}
			res, err := tx.ExecContext(ctx, `UPDATE jobs SET state='needs_review',error=?,
				retry_not_before_ms=CASE WHEN ?>0 THEN MAX(retry_not_before_ms,CAST(unixepoch('subsec')*1000 AS INTEGER)+?+1) ELSE retry_not_before_ms END,
				lease_token='',lease_until_ms=0,updated_ms=CAST(unixepoch('subsec')*1000 AS INTEGER)
				WHERE id=? AND state='running' AND cancel_requested=0 AND lease_token=?
				AND lease_until_ms>CAST(unixepoch('subsec')*1000 AS INTEGER)`, checkpointRetryReviewMessage, ms, ms, j.ID, token)
			if err != nil {
				return false, err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return false, err
			}
			if n != 1 {
				return false, ErrLeaseLost
			}
			if err := tx.Commit(); err != nil {
				return false, err
			}
			return false, errRetryCheckpointReview
		}
		return false, nil
	}
	if requiresCheckpoint {
		if err := requireDownloadCheckpoint(ctx, tx, j.ID); err != nil {
			return false, err
		}
	}
	if len(message) > 2048 {
		message = message[:2048]
	}
	if message == "" {
		message = "Transient failure; automatic retry scheduled."
	}
	// Round the interval up and use the database clock. The extra millisecond
	// covers the fractional part discarded by CAST, so Retry-After never fires
	// early even on a sub-millisecond boundary.
	ms := ceilRetryMilliseconds(delay)
	res, err := tx.ExecContext(ctx, `UPDATE jobs SET state='queued',progress=0,error=?,
		retry_not_before_ms=MAX(retry_not_before_ms,CAST(unixepoch('subsec')*1000 AS INTEGER)+?+1),
		lease_token='',lease_until_ms=0,updated_ms=CAST(unixepoch('subsec')*1000 AS INTEGER)
		WHERE id=? AND state='running' AND cancel_requested=0 AND lease_token=?
		AND lease_until_ms>CAST(unixepoch('subsec')*1000 AS INTEGER)`, message, ms, id, token)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n != 1 {
		return false, ErrLeaseLost
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func ceilRetryMilliseconds(delay time.Duration) int64 {
	// Avoid overflowing time.Duration on a provider's very large delay.
	ms := int64(delay / time.Millisecond)
	if delay%time.Millisecond != 0 {
		ms++
	}
	return ms
}
