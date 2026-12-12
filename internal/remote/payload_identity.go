package remote

import (
	"context"
	"database/sql"
	"errors"
)

var errPayloadPinMissing = errors.New("remote payload identity pin is missing")

// pinRemotePayload records the exact compact payload before a newly created or
// explicitly authorized queued job can be claimed. Existing pins are immutable.
func pinRemotePayload(ctx context.Context, tx *sql.Tx, j Job) error {
	if !validToken(j.ID) || !identifier.MatchString(j.Scope) || !artifactSHA.MatchString(j.PayloadSHA256) {
		return ErrConflict
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO remote_payload_identity(job_id,scope,payload_sha256)
		VALUES(?,?,?) ON CONFLICT(job_id) DO NOTHING`, j.ID, j.Scope, j.PayloadSHA256); err != nil {
		return err
	}
	var scope, digest string
	if err := tx.QueryRowContext(ctx, "SELECT scope,payload_sha256 FROM remote_payload_identity WHERE job_id=?", j.ID).Scan(&scope, &digest); err != nil {
		return err
	}
	if scope != j.Scope || digest != j.PayloadSHA256 {
		return ErrConflict
	}
	return nil
}

func pinQueuedRemotePayload(ctx context.Context, tx *sql.Tx, j Job) error {
	err := checkPinnedRemotePayload(ctx, tx, j, j.PayloadSHA256)
	if err == nil {
		return nil
	}
	if !errors.Is(err, errPayloadPinMissing) {
		return err
	}
	var migrationMS int64
	if err = tx.QueryRowContext(ctx, "SELECT CAST(value AS INTEGER) FROM remote_payload_identity_meta WHERE key='payload_identity_migration_ms'").Scan(&migrationMS); err != nil {
		return err
	}
	// Only jobs created before the additive migration and still queued may be
	// pinned now. A new or previously claimed job with a missing pin is stale.
	if j.State != StateQueued || j.CreatedMS >= migrationMS {
		return ErrConflict
	}
	return pinRemotePayload(ctx, tx, j)
}

func checkPinnedRemotePayload(ctx context.Context, tx *sql.Tx, j Job, expected string) error {
	if !artifactSHA.MatchString(expected) || j.PayloadSHA256 != expected {
		return ErrConflict
	}
	var scope, digest string
	err := tx.QueryRowContext(ctx, "SELECT scope,payload_sha256 FROM remote_payload_identity WHERE job_id=?", j.ID).Scan(&scope, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		return errPayloadPinMissing
	}
	if err != nil {
		return err
	}
	if scope != j.Scope || digest != expected {
		return ErrConflict
	}
	return nil
}

// checkPayloadFence compares the caller's claimed payload revision with both
// the current job and its enqueue-time pin. A missing pin is tolerated only
// for legacy metadata-only jobs that have never been authorized for transfer.
func (s *Coordinator) checkPayloadFence(ctx context.Context, tx *sql.Tx, j Job, expected string, requirePinned bool) error {
	if !artifactSHA.MatchString(expected) || j.PayloadSHA256 != expected {
		return ErrConflict
	}
	err := checkPinnedRemotePayload(ctx, tx, j, expected)
	if err == nil {
		return nil
	}
	if !errors.Is(err, errPayloadPinMissing) {
		return err
	}
	_, opted := optedInDownload(j)
	if requirePinned || opted {
		return ErrConflict
	}
	var migrationMS int64
	if err = tx.QueryRowContext(ctx, "SELECT CAST(value AS INTEGER) FROM remote_payload_identity_meta WHERE key='payload_identity_migration_ms'").Scan(&migrationMS); err != nil {
		return err
	}
	if j.State != StateQueued || j.CreatedMS >= migrationMS {
		return ErrConflict
	}
	// The small-artifact and resumable permit tables are optional. A legacy
	// permit without a pin remains inspectable but cannot mutate or publish.
	if s.artifacts != nil {
		var exists int
		if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM remote_artifacts WHERE job_id=? AND scope=?)", j.ID, j.Scope).Scan(&exists); err != nil {
			return err
		}
		if exists != 0 {
			return ErrConflict
		}
	}
	if s.resumableReady.Load() {
		var exists int
		if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM resumable_artifacts WHERE job_id=? AND scope=?)", j.ID, j.Scope).Scan(&exists); err != nil {
			return err
		}
		if exists != 0 {
			return ErrConflict
		}
	}
	return nil
}
