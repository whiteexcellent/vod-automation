package remote

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// EnqueueAuthorized atomically creates the queued download and its v2
// permit. An agent cannot claim a job in the gap between enqueue and permit.
// A permanent idempotency key cannot upgrade an existing metadata-only job.
func (r *ResumableArtifacts) EnqueueAuthorized(ctx context.Context, scope, kind, key string, payload json.RawMessage, maxBytes int64) (Job, error) {
	if r == nil || r.closed.Load() || !identifier.MatchString(scope) || !r.s.kinds[kind] ||
		(kind != "media_download" && kind != "media_hls_download") || !idempotencyKey.MatchString(key) ||
		maxBytes <= 0 || maxBytes > r.cfg.MaxFileBytes {
		return Job{}, ErrInvalid
	}
	if r.s.transferAdmissionDenied(ctx) {
		return Job{}, ErrConflict
	}
	payload, err := canonicalObject(payload)
	if err != nil {
		return Job{}, err
	}
	var marker struct {
		Resumable bool  `json:"resumable"`
		MaxBytes  int64 `json:"resumable_max_bytes"`
	}
	if json.Unmarshal(payload, &marker) != nil || !marker.Resumable || marker.MaxBytes != maxBytes {
		return Job{}, ErrInvalid
	}
	id, err := randomToken()
	if err != nil {
		return Job{}, err
	}
	return transact(ctx, r.s, func(tx *sql.Tx, now int64) (Job, error) {
		if _, e := expire(ctx, tx, now); e != nil {
			return Job{}, e
		}
		j, e := scanJob(tx.QueryRowContext(ctx, "SELECT "+jobCols+" FROM remote_jobs WHERE scope=? AND idem_key=?", scope, key))
		if e == nil {
			if j.Kind != kind || !bytes.Equal(j.Payload, payload) {
				return Job{}, ErrConflict
			}
			if j.State == StateQueued {
					if e = pinQueuedRemotePayload(ctx, tx, j); e != nil {
					return Job{}, e
				}
			} else if e = r.s.checkPayloadFence(ctx, tx, j, j.PayloadSHA256, true); e != nil {
				return Job{}, e
			}
			var permitted int
			e = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM resumable_artifacts WHERE job_id=? AND scope=? AND max_bytes=?)", j.ID, j.Scope, maxBytes).Scan(&permitted)
			if e != nil {
				return Job{}, e
			}
			if permitted != 1 {
				return Job{}, ErrConflict
			}
			return j, nil
		}
		if !errors.Is(e, ErrNotFound) {
			return Job{}, e
		}
		var count int
		if e = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM resumable_artifacts").Scan(&count); e != nil {
			return Job{}, e
		}
		if count >= maxResumableRecords {
			return Job{}, ErrConflict
		}
		j, e = scanJob(tx.QueryRowContext(ctx, "INSERT INTO remote_jobs(id,scope,kind,idem_key,payload,state,created_ms,updated_ms) VALUES(?,?,?,?,?,'queued',?,?) RETURNING "+jobCols, id, scope, kind, key, []byte(payload), now, now))
		if e != nil {
			return Job{}, e
		}
		_, e = tx.ExecContext(ctx, "INSERT INTO resumable_artifacts(job_id,scope,max_bytes) VALUES(?,?,?)", j.ID, j.Scope, maxBytes)
		if e != nil {
			return Job{}, e
		}
		if e = pinRemotePayload(ctx, tx, j); e != nil {
			return Job{}, e
		}
		return j, nil
	})
}

func (r *ResumableArtifacts) MaxFileBytes() int64 { return r.cfg.MaxFileBytes }

// ResumableJobResult binds a successful opt-in completion to the sealed
// receiver manifest. The result is proof of transfer, not catalog publication.
type ResumableJobResult struct {
	DeviceID      string                  `json:"device_id"`
	LocalResult   ResumableArtifactStatus `json:"local_result"`
	Location      string                  `json:"artifact_location"`
	State         string                  `json:"local_state"`
	PayloadSHA256 string                  `json:"payload_sha256"`
}

func verifyResumableJobResult(ctx context.Context, tx *sql.Tx, d Device, req FinishRequest, result json.RawMessage) error {
	var out ResumableJobResult
	if decode(result, &out, "device_id", "local_result", "artifact_location", "local_state", "payload_sha256") != nil ||
		out.DeviceID != d.ID || out.PayloadSHA256 != req.PayloadSHA256 || out.Location != "coordinator_sealed" || out.State != StateSucceeded {
		return ErrConflict
	}
	a, err := scanResumable(tx.QueryRowContext(ctx, "SELECT "+resumableCols+" FROM resumable_artifacts a WHERE a.job_id=? AND a.scope=? AND a.device_id=? AND a.fence_hash=? AND a.sealed=1", req.JobID, d.Scope, d.ID, hashToken(req.Fence)))
	if err != nil {
		return err
	}
	if !validResumableStatus(a.ResumableArtifactStatus) || a.Size > a.maxBytes || out.LocalResult != a.ResumableArtifactStatus {
		return ErrConflict
	}
	j, err := scanJob(tx.QueryRowContext(ctx, "SELECT "+jobCols+" FROM remote_jobs WHERE id=? AND scope=? AND owner_id=? AND fence_hash=?", req.JobID, d.Scope, d.ID, hashToken(req.Fence)))
	if err != nil {
		return err
	}
	if err = checkPinnedRemotePayload(ctx, tx, j, req.PayloadSHA256); err != nil {
		return err
	}
	limit, ok := optedInDownload(j)
	if !ok || limit != a.maxBytes {
		return ErrConflict
	}
	return verifyResumableReceipts(ctx, tx, a.ResumableArtifactStatus)
}

// PublishedStatus returns only a sealed manifest linked to the exact
// successful terminal job. It does not assert present file integrity.
func (r *ResumableArtifacts) PublishedStatus(ctx context.Context, scope, jobID string) (ResumableArtifactStatus, error) {
	if r == nil || r.closed.Load() || !identifier.MatchString(scope) || !validToken(jobID) {
		return ResumableArtifactStatus{}, ErrInvalid
	}
	return r.published(ctx, scope, jobID, false)
}
