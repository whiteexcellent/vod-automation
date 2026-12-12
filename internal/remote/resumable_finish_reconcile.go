package remote

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
)

const resumableFinishReconcile = "resumable/reconcile-finish"

// ResumableFinishReconcileRequest proves the exact locally recorded seal and
// fence identity. It never grants a lease or changes a terminal job.
type ResumableFinishReconcileRequest struct {
	PayloadSHA256          string                  `json:"payload_sha256"`
	LeaseFingerprintSHA256 string                  `json:"lease_fingerprint_sha256"`
	Proof                  ResumableArtifactStatus `json:"proof"`
}

func (q ResumableFinishReconcileRequest) valid() bool {
	return artifactSHA.MatchString(q.PayloadSHA256) && artifactSHA.MatchString(q.LeaseFingerprintSHA256) && validResumableStatus(q.Proof) && q.Proof.Sealed
}

func matchesResumableFinished(j Job, q ResumableFinishReconcileRequest) bool {
	p := q.Proof
	digest, err := ResumablePayloadSHA256(j.Payload)
	limit, opted := optedInDownload(j)
	var result ResumableJobResult
	return err == nil && opted && p.Size <= limit && digest == q.PayloadSHA256 &&
		j.ID == p.JobID && j.Scope == p.Scope && j.OwnerID == p.DeviceID && j.State == StateSucceeded && j.Reason == "" &&
		j.PayloadSHA256 == q.PayloadSHA256 &&
		decode(j.Result, &result, "device_id", "local_result", "artifact_location", "local_state", "payload_sha256") == nil &&
		result.DeviceID == p.DeviceID && result.PayloadSHA256 == q.PayloadSHA256 && result.Location == "coordinator_sealed" && result.State == StateSucceeded && result.LocalResult == p
}

func (r *ResumableArtifacts) finishedSnapshot(ctx context.Context, tx *sql.Tx, now int64, bearer string, q ResumableFinishReconcileRequest) (recoverySnapshot, error) {
	var zero recoverySnapshot
	d, err := authenticate(ctx, tx, bearer, now)
	if err != nil {
		return zero, err
	}
	p := q.Proof
	if d.ID != p.DeviceID || d.Scope != p.Scope {
		return zero, ErrConflict
	}
	j, err := scanJob(tx.QueryRowContext(ctx, "SELECT "+jobCols+" FROM remote_jobs WHERE id=? AND scope=? AND owner_id=? AND state='succeeded' AND agent_finished=1 AND fence_hash=?", p.JobID, d.Scope, d.ID, mustDecodeLeaseFingerprint(q.LeaseFingerprintSHA256)))
	if errors.Is(err, ErrNotFound) {
		return zero, ErrConflict
	}
	if err != nil {
		return zero, err
	}
	if !matchesResumableFinished(j, q) || !r.s.kinds[j.Kind] {
		return zero, ErrConflict
	}
	if err = r.s.checkPayloadFence(ctx, tx, j, q.PayloadSHA256, true); err != nil {
		return zero, err
	}
	a, err := scanResumable(tx.QueryRowContext(ctx, "SELECT "+resumableCols+" FROM resumable_artifacts a WHERE a.job_id=? AND a.scope=? AND a.device_id=? AND a.fence_hash=? AND a.sealed=1", p.JobID, d.Scope, d.ID, mustDecodeLeaseFingerprint(q.LeaseFingerprintSHA256)))
	if err != nil {
		return zero, err
	}
	limit, ok := optedInDownload(j)
	if !ok || limit != a.maxBytes || a.ResumableArtifactStatus != p || a.Size > a.maxBytes || a.Size > r.cfg.MaxFileBytes {
		return zero, ErrConflict
	}
	if err = verifyResumableReceipts(ctx, tx, p); err != nil {
		return zero, err
	}
	stage, err := r.stageSize(p)
	if err != nil || stage != p.Size {
		return zero, ErrConflict
	}
	return recoverySnapshot{job: j, artifact: a, fence: a.fence, stage: stage}, nil
}

// The request has already validated the exact lowercase SHA-256 format.
func mustDecodeLeaseFingerprint(value string) []byte {
	b, _ := hex.DecodeString(value)
	return b
}

// ReconcileFinished verifies an already successful result and the full sealed
// stage under the original same-device fence. It does not call Finish, renew
// the lease or re-execute the job. Authentication is rechecked after hashing.
func (r *ResumableArtifacts) ReconcileFinished(ctx context.Context, bearer string, q ResumableFinishReconcileRequest) (Job, error) {
	if !validToken(bearer) {
		return Job{}, ErrUnauthorized
	}
	if r == nil || r.closed.Load() || !q.valid() || q.Proof.Size > r.cfg.MaxFileBytes {
		return Job{}, ErrInvalid
	}
	if !r.acquireVerify() {
		return Job{}, ErrUnavailable
	}
	defer func() { <-r.verifySlots }()
	snap, err := transact(ctx, r.s, func(tx *sql.Tx, now int64) (recoverySnapshot, error) {
		return r.finishedSnapshot(ctx, tx, now, bearer, q)
	})
	if err != nil {
		return Job{}, err
	}
	file, err := r.verifyRecoveryPrefix(ctx, snap)
	if err != nil || file == nil {
		return Job{}, ErrConflict
	}
	return transact(ctx, r.s, func(tx *sql.Tx, now int64) (Job, error) {
		current, err := r.finishedSnapshot(ctx, tx, now, bearer, q)
		if err != nil {
			return Job{}, err
		}
		if !sameRecoverySnapshot(current, snap) {
			return Job{}, ErrConflict
		}
		st, err := r.root.Lstat(resumableStage(q.Proof.JobID))
		if err != nil || !st.Mode().IsRegular() || !os.SameFile(st, file) || st.Size() != file.Size() || !st.ModTime().Equal(file.ModTime()) {
			return Job{}, ErrConflict
		}
		return current.job, nil
	})
}

func (c *Client) ReconcileResumableFinish(ctx context.Context, bearer string, q ResumableFinishReconcileRequest) (Job, error) {
	if !validToken(bearer) {
		return Job{}, ErrUnauthorized
	}
	if !q.valid() {
		return Job{}, ErrInvalid
	}
	clone, close, err := c.resumableVerificationClient()
	if err != nil {
		return Job{}, err
	}
	defer close()
	var out Job
	if _, err = clone.call(ctx, resumableFinishReconcile, bearer, q, &out, false); err != nil {
		return Job{}, err
	}
	if !validJob(out) || !matchesResumableFinished(out, q) {
		return Job{}, ErrConflict
	}
	return out, nil
}
