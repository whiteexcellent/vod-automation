package remote

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"
)

// ResumableRecoveryRequest is an explicit same-device recovery request for
// an expired opt-in download. The caller must verify a durable completed
// local source receipt (or the exact previously sealed proof) before making
// this request. A bearer authenticates that assertion; it is not a remote
// proof that an arbitrary local path contains the claimed bytes.
type ResumableRecoveryRequest struct {
	JobID               string `json:"job_id"`
	Scope               string `json:"scope"`
	DeviceID            string `json:"device_id"`
	PayloadSHA256       string `json:"payload_sha256"`
	SHA256              string `json:"sha256"`
	Size                int64  `json:"size"`
	LocalSourceVerified bool   `json:"local_source_verified"`
}

type ResumableRecoveryResponse struct {
	Lease    Lease                   `json:"lease"`
	Artifact ResumableArtifactStatus `json:"artifact"`
}

// ResumablePayloadSHA256 binds the exact compact JSON payload, retaining
// field order and values rather than normalizing them semantically.
func ResumablePayloadSHA256(payload json.RawMessage) (string, error) {
	raw, err := canonicalObject(payload)
	if err != nil {
		return "", err
	}
	return resumableDigest(raw), nil
}

func (q ResumableRecoveryRequest) valid() bool {
	return validToken(q.JobID) && identifier.MatchString(q.Scope) &&
		validToken(q.DeviceID) && artifactSHA.MatchString(q.PayloadSHA256) &&
		artifactSHA.MatchString(q.SHA256) && q.Size > 0 &&
		q.Size <= MaxResumableFileBytes && q.LocalSourceVerified
}

func optedInDownload(j Job) (int64, bool) {
	var marker struct {
		Resumable bool  `json:"resumable"`
		MaxBytes  int64 `json:"resumable_max_bytes"`
	}
	ok := (j.Kind == "media_download" || j.Kind == "media_hls_download") &&
		json.Unmarshal(j.Payload, &marker) == nil && marker.Resumable &&
		marker.MaxBytes > 0 && marker.MaxBytes <= MaxResumableFileBytes
	return marker.MaxBytes, ok
}

type recoverySnapshot struct {
	job      Job
	artifact resumableRecord
	fence    []byte
	stage    int64
}

func (r *ResumableArtifacts) recoverySnapshot(ctx context.Context, tx *sql.Tx, now int64, bearer string, q ResumableRecoveryRequest) (recoverySnapshot, error) {
	var out recoverySnapshot
	d, err := authenticate(ctx, tx, bearer, now)
	if err != nil {
		return out, err
	}
	if _, err = expire(ctx, tx, now); err != nil {
		return out, err
	}
	if d.ID != q.DeviceID || d.Scope != q.Scope {
		return out, ErrConflict
	}
	j, err := scanJob(tx.QueryRowContext(ctx, "SELECT "+jobCols+" FROM remote_jobs WHERE id=? AND scope=? AND owner_id=? AND state='needs_review' AND reason='lease_expired' AND agent_finished=0 AND result IS NULL AND lease_until_ms<=?", q.JobID, d.Scope, d.ID, now))
	if errors.Is(err, ErrNotFound) {
		return out, ErrConflict
	}
	if err != nil {
		return out, err
	}
	limit, ok := optedInDownload(j)
	payloadSHA, err := ResumablePayloadSHA256(j.Payload)
	if err != nil || !ok || !r.s.kinds[j.Kind] || payloadSHA != q.PayloadSHA256 || q.Size > min(limit, r.cfg.MaxFileBytes) {
		return out, ErrConflict
	}
	if err = r.s.checkPayloadFence(ctx, tx, j, q.PayloadSHA256, true); err != nil {
		return out, err
	}
	var busy bool
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM remote_jobs WHERE owner_id=? AND state='leased')", d.ID).Scan(&busy); err != nil {
		return out, err
	}
	if busy {
		return out, ErrConflict
	}
	var oldFence []byte
	if err = tx.QueryRowContext(ctx, "SELECT fence_hash FROM remote_jobs WHERE id=?", j.ID).Scan(&oldFence); err != nil {
		return out, err
	}
	if len(oldFence) != sha256.Size {
		return out, ErrConflict
	}
	a, err := scanResumable(tx.QueryRowContext(ctx, "SELECT "+resumableCols+" FROM resumable_artifacts a WHERE a.job_id=? AND a.scope=?", j.ID, j.Scope))
	if err != nil {
		return out, err
	}
	if a.maxBytes != limit {
		return out, ErrConflict
	}
	var stage int64
	if a.Size == 0 {
		// A never-begun transfer can only acquire a new fence on the
		// completed-source assertion. No prior bytes may be invented.
		if a.DeviceID != "" || len(a.fence) != 0 || a.SHA256 != "" || a.Received != 0 || a.PrefixProof != "" || a.Sealed {
			return out, ErrConflict
		}
		var receipts bool
		if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM resumable_artifact_receipts WHERE job_id=?)", j.ID).Scan(&receipts); err != nil {
			return out, err
		}
		if receipts {
			return out, ErrConflict
		}
		if _, err = r.root.Lstat(resumableStage(j.ID)); !errors.Is(err, os.ErrNotExist) {
			return out, ErrConflict
		}
	} else {
		if !validResumableStatus(a.ResumableArtifactStatus) || a.DeviceID != d.ID ||
			!bytes.Equal(a.fence, oldFence) || a.Size != q.Size || a.SHA256 != q.SHA256 {
			return out, ErrConflict
		}
		stage, err = r.stageSize(a.ResumableArtifactStatus)
		if err != nil {
			return out, err
		}
		if err = verifyResumableReceipts(ctx, tx, a.ResumableArtifactStatus); err != nil {
			return out, err
		}
	}
	return recoverySnapshot{job: j, artifact: a, fence: oldFence, stage: stage}, nil
}

// verifyRecoveryPrefix rehashes each acknowledged chunk from the actual
// stage, not merely the ledger. An uncertain extra tail remains untouched;
// normal Append compares every existing tail byte before acknowledging it.
// Complete files also require their whole-file SHA, including sealed files.
func (r *ResumableArtifacts) verifyRecoveryPrefix(ctx context.Context, snap recoverySnapshot) (os.FileInfo, error) {
	a := snap.artifact.ResumableArtifactStatus
	if snap.stage == 0 {
		return nil, ctx.Err()
	}
	f, err := openRegular(r.root, resumableStage(a.JobID))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() != snap.stage {
		return nil, ErrConflict
	}
	h := sha256.New()
	prefix := emptyPrefixProof
	buf := make([]byte, ResumableChunkBytes)
	for off := int64(0); off < a.Received; {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		n := resumableLength(a.Size, off)
		part := buf[:int(n)]
		if _, err = f.ReadAt(part, off); err != nil {
			return nil, ErrConflict
		}
		_, _ = h.Write(part)
		prefix = nextPrefixProof(prefix, off, n, resumableDigest(part))
		off += n
	}
	if prefix != a.PrefixProof || (a.Received == a.Size && hex.EncodeToString(h.Sum(nil)) != a.SHA256) {
		return nil, ErrConflict
	}
	end, err := f.Stat()
	if err != nil || end.Size() != st.Size() || !end.ModTime().Equal(st.ModTime()) {
		return nil, ErrConflict
	}
	return end, ctx.Err()
}

func sameRecoverySnapshot(a, b recoverySnapshot) bool {
	return a.job.ID == b.job.ID && a.job.UpdatedMS == b.job.UpdatedMS &&
		a.job.LeaseUntilMS == b.job.LeaseUntilMS && bytes.Equal(a.fence, b.fence) &&
		a.artifact.ResumableArtifactStatus == b.artifact.ResumableArtifactStatus &&
		a.artifact.maxBytes == b.artifact.maxBytes && bytes.Equal(a.artifact.fence, b.artifact.fence) &&
		a.stage == b.stage
}

// Recover never claims queued work or re-executes an external effect. Only
// an expired lease with the exact same device and immutable opt-in source
// may be renewed. A lost recovery response waits for the new lease to expire.
func (r *ResumableArtifacts) Recover(ctx context.Context, bearer string, q ResumableRecoveryRequest) (ResumableRecoveryResponse, error) {
	var zero ResumableRecoveryResponse
	if !validToken(bearer) {
		return zero, ErrUnauthorized
	}
	if r == nil || r.closed.Load() || !q.valid() || q.Size > r.cfg.MaxFileBytes {
		return zero, ErrInvalid
	}
	if r.s.transferAdmissionDenied(ctx) {
		return zero, ErrConflict
	}
	if !r.acquireVerify() {
		return zero, ErrUnavailable
	}
	defer func() { <-r.verifySlots }()
	snap, err := transact(ctx, r.s, func(tx *sql.Tx, now int64) (recoverySnapshot, error) {
		return r.recoverySnapshot(ctx, tx, now, bearer, q)
	})
	if err != nil {
		return zero, err
	}
	verifiedFile, err := r.verifyRecoveryPrefix(ctx, snap)
	if err != nil {
		return zero, err
	}
	fence, err := randomToken()
	if err != nil {
		return zero, err
	}
	return transact(ctx, r.s, func(tx *sql.Tx, now int64) (ResumableRecoveryResponse, error) {
		current, err := r.recoverySnapshot(ctx, tx, now, bearer, q)
		if err != nil {
			return zero, err
		}
		if !sameRecoverySnapshot(current, snap) {
			return zero, ErrConflict
		}
		a := current.artifact.ResumableArtifactStatus
		if verifiedFile != nil {
			st, e := r.root.Lstat(resumableStage(q.JobID))
			if e != nil || !st.Mode().IsRegular() || !os.SameFile(verifiedFile, st) ||
				st.Size() != verifiedFile.Size() || !st.ModTime().Equal(verifiedFile.ModTime()) {
				return zero, ErrConflict
			}
		}
		if a.Size == 0 {
			var reserved, remaining int64
			if err = tx.QueryRowContext(ctx, "SELECT COALESCE(SUM(size),0),COALESCE(SUM(size-received),0) FROM resumable_artifacts").Scan(&reserved, &remaining); err != nil {
				return zero, err
			}
			if reserved < 0 || remaining < 0 || remaining > reserved || reserved > r.cfg.MaxTotalBytes-q.Size {
				return zero, ErrConflict
			}
			if err = r.checkStageSpace(ctx, remaining+q.Size); err != nil {
				return zero, err
			}
			a = ResumableArtifactStatus{JobID: q.JobID, Scope: q.Scope, DeviceID: q.DeviceID, Size: q.Size, SHA256: q.SHA256, PrefixProof: emptyPrefixProof}
		}
		// Both updates must commit or roll back together. Avoid returning a
		// logical conflict after any mutation (transact commits those).
		j, err := scanJob(tx.QueryRowContext(ctx, "UPDATE remote_jobs SET state='leased',reason='',fence_hash=?,lease_until_ms=?,updated_ms=? WHERE id=? AND state='needs_review' AND reason='lease_expired' AND owner_id=? AND scope=? AND fence_hash=? RETURNING "+jobCols,
			hashToken(fence), now+r.s.ttl.Milliseconds(), now, q.JobID, q.DeviceID, q.Scope, current.fence))
		if err != nil {
			return zero, err
		}
		result, err := tx.ExecContext(ctx, "UPDATE resumable_artifacts SET device_id=?,fence_hash=?,size=?,sha256=?,prefix_proof=? WHERE job_id=? AND scope=?",
			q.DeviceID, hashToken(fence), a.Size, a.SHA256, a.PrefixProof, q.JobID, q.Scope)
		if err != nil {
			return zero, err
		}
		if n, e := result.RowsAffected(); e != nil || n != 1 {
			return zero, fmt.Errorf("recovery artifact update did not affect one row")
		}
		if err = ctx.Err(); err != nil {
			return zero, err
		}
		return ResumableRecoveryResponse{Lease: Lease{Job: j, Fence: fence}, Artifact: a}, nil
	})
}

const resumableRecover = "resumable/recover"

// RecoverResumableArtifact is a one-shot request, never automatically
// retried. An ambiguous response must not start a new source download.
func (c *Client) RecoverResumableArtifact(ctx context.Context, bearer string, q ResumableRecoveryRequest) (ResumableRecoveryResponse, error) {
	var zero ResumableRecoveryResponse
	if !validToken(bearer) {
		return zero, ErrUnauthorized
	}
	if !q.valid() {
		return zero, ErrInvalid
	}
	clone, close, err := c.resumableVerificationClient()
	if err != nil {
		return zero, err
	}
	defer close()
	var out ResumableRecoveryResponse
	started := time.Now()
	if _, err = clone.call(ctx, resumableRecover, bearer, q, &out, false); err != nil {
		return zero, err
	}
	j, a := out.Lease.Job, out.Artifact
	payloadSHA, err := ResumablePayloadSHA256(j.Payload)
	if err != nil || payloadSHA != q.PayloadSHA256 || j.PayloadSHA256 != q.PayloadSHA256 || !validJob(j) ||
		j.ID != q.JobID || j.Scope != q.Scope || j.OwnerID != q.DeviceID || j.Reason != "" ||
		!validToken(out.Lease.Fence) || j.LeaseDuration() < 5*time.Second || time.Since(started) >= j.LeaseDuration() ||
		!validResumableStatus(a) || a.JobID != q.JobID || a.Scope != q.Scope || a.DeviceID != q.DeviceID ||
		a.Size != q.Size || a.SHA256 != q.SHA256 {
		return zero, ErrConflict
	}
	return out, nil
}
