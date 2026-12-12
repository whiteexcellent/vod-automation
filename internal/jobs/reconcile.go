package jobs

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

// ChannelExists performs an exact indexed lookup. Workflow authorization must
// not depend on the first page of the UI's bounded channel listing.
func (s *Store) ChannelExists(ctx context.Context, platform, slug string) (bool, error) {
	var exists int
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM channels WHERE platform=? AND slug=?)", platform, slug).Scan(&exists)
	return exists == 1, err
}

// WorkflowBySource is the idempotency lookup used before mutable provider and
// capability checks. It lets an exact retry return its original workflow even
// if the provider is temporarily disconnected or a capability is unavailable.
func (s *Store) WorkflowBySource(ctx context.Context, channel, sourceID string) (Workflow, error) {
	if channel == "" || sourceID == "" {
		return Workflow{}, ErrInvalid
	}
	return scanWorkflow(s.db.QueryRowContext(ctx, workflowSelect+" WHERE w.channel=? AND w.source_id=?", channel, sourceID))
}

// ReconcileDownloadedAsset is intentionally narrower than Requeue. It may
// mark only a needs_review direct/HLS download successful, and only when the
// caller has independently verified the local file and the report exactly
// matches the immutable asset record. It never repeats a network request.
func (s *Store) ReconcileDownloadedAsset(ctx context.Context, id string, result json.RawMessage) (Job, error) {
	return s.reconcileDownloadedAsset(ctx, id, result, nil)
}

// ReconcileDownloadedAssetChecked commits a verified file only for the exact
// review snapshot inspected by Core. The payload digest is compared under the
// same writer lock as the state transition.
func (s *Store) ReconcileDownloadedAssetChecked(ctx context.Context, snapshot Job, result json.RawMessage) (Job, error) {
	if snapshot.ID == "" || snapshot.PayloadSHA256 == "" || snapshot.State != NeedsReview ||
		snapshot.CancelRequested || snapshot.LeaseToken != "" || !isDownloadKind(snapshot.Kind) {
		return Job{}, ErrConflict
	}
	return s.reconcileDownloadedAsset(ctx, snapshot.ID, result, &snapshot)
}

func sameDownloadReviewSnapshot(current, snapshot Job) bool {
	return current.ID == snapshot.ID && current.Kind == snapshot.Kind && current.State == snapshot.State &&
		current.Attempts == snapshot.Attempts && current.Progress == snapshot.Progress && current.Error == snapshot.Error &&
		current.CreatedAt.Equal(snapshot.CreatedAt) && current.UpdatedAt.Equal(snapshot.UpdatedAt) &&
		current.PayloadSHA256 == snapshot.PayloadSHA256 && bytes.Equal(current.Payload, snapshot.Payload) &&
		bytes.Equal(current.Result, snapshot.Result) && !current.CancelRequested && !snapshot.CancelRequested &&
		current.LeaseToken == "" && snapshot.LeaseToken == "" &&
		current.DownloadResumeRequired == snapshot.DownloadResumeRequired && current.ChannelID == snapshot.ChannelID &&
		sameDependencies(current.DependsOn, snapshot.DependsOn) && current.DependencyStatus == DependenciesReady &&
		current.DependencyStatus == snapshot.DependencyStatus && current.Priority == snapshot.Priority &&
		sameEffectTime(current.NotBefore, snapshot.NotBefore) && sameEffectTime(current.RetryNotBefore, snapshot.RetryNotBefore)
}

func (s *Store) reconcileDownloadedAsset(ctx context.Context, id string, result json.RawMessage, snapshot *Job) (Job, error) {
	if len(id) != 32 || !json.Valid(result) {
		return Job{}, ErrInvalid
	}
	if _, err := hex.DecodeString(id); err != nil {
		return Job{}, ErrInvalid
	}
	var report struct {
		Asset struct {
			ID     string `json:"id"`
			Bytes  int64  `json:"bytes"`
			SHA256 string `json:"sha256"`
		} `json:"asset"`
	}
	if json.Unmarshal(result, &report) != nil || report.Asset.ID != id || report.Asset.Bytes < 1 || len(report.Asset.SHA256) != 64 {
		return Job{}, ErrInvalid
	}
	if _, err := hex.DecodeString(report.Asset.SHA256); err != nil {
		return Job{}, ErrInvalid
	}
	raw, err := canonicalObject(result)
	if err != nil {
		return Job{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, err
	}
	defer tx.Rollback()
	if err = fenceStoreWrite(ctx, tx); err != nil {
		return Job{}, err
	}
	if snapshot != nil {
		current, e := scanJob(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM jobs WHERE id=?", id))
		if e != nil {
			return Job{}, e
		}
		if !sameDownloadReviewSnapshot(current, *snapshot) {
			return Job{}, ErrConflict
		}
	}
	var bytes int64
	var digest string
	err = tx.QueryRowContext(ctx, "SELECT bytes,sha256 FROM assets WHERE id=?", id).Scan(&bytes, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, ErrConflict
	}
	if err != nil {
		return Job{}, err
	}
	if bytes != report.Asset.Bytes || digest != report.Asset.SHA256 {
		return Job{}, ErrConflict
	}
	query := `UPDATE jobs SET state='succeeded',progress=100,result=?,error='',lease_token='',lease_until_ms=0,updated_ms=MAX(updated_ms+1,?)
		WHERE id=? AND kind IN ('media_download','media_hls_download') AND state='needs_review' AND cancel_requested=0
		AND NOT EXISTS(SELECT 1 FROM workflows WHERE canceled=1 AND download_job_id=jobs.id)`
	args := []any{string(raw), time.Now().UnixMilli(), id}
	if snapshot != nil {
		query += " AND updated_ms=? AND payload=? AND attempts=? AND lease_token=''"
		args = append(args, snapshot.UpdatedAt.UnixMilli(), string(snapshot.Payload), snapshot.Attempts)
	}
	j, err := scanJob(tx.QueryRowContext(ctx, query+" RETURNING "+columns, args...))
	if errors.Is(err, ErrNotFound) {
		return Job{}, ErrConflict
	}
	if err != nil {
		return Job{}, err
	}
	if err = tx.Commit(); err != nil {
		return Job{}, err
	}
	return j, nil
}
