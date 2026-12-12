package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// WorkflowSpec records an explicitly authorized completed VOD source. It is
// deliberately independent of provider discovery and never contains OAuth data.
type WorkflowSpec struct {
	Channel             string    `json:"channel"`
	SourceID            string    `json:"source_id"`
	SourceTitle         string    `json:"source_title"`
	Start               time.Time `json:"start"`
	End                 time.Time `json:"end"`
	URL                 string    `json:"url"`
	LocalAssetID        string    `json:"local_asset_id,omitempty"`
	Name                string    `json:"name"`
	HLS                 bool      `json:"hls"`
	QualityHeight       int       `json:"quality_height,omitempty"`
	ArchiveCopy         bool      `json:"archive_copy,omitempty"`
	PostArchive         string    `json:"post_archive,omitempty"`
	AccountID           string    `json:"account_id,omitempty"`
	TitleTemplate       string    `json:"title_template,omitempty"`
	UploadTitle         string    `json:"upload_title,omitempty"`
	ThumbnailAssetID    string    `json:"thumbnail_asset_id,omitempty"`
	MadeForKids         *bool     `json:"made_for_kids,omitempty"`
	ProfileRevision     int64     `json:"profile_revision,omitempty"`
	StreamBroadcasterID string    `json:"stream_broadcaster_id,omitempty"`
}
type Workflow struct {
	ID            string              `json:"id"`
	ChannelID     string              `json:"channel_id,omitempty"`
	Spec          WorkflowSpec        `json:"spec"`
	DownloadJobID string              `json:"download_job_id"`
	UploadJobID   string              `json:"upload_job_id,omitempty"`
	ArchiveJobID  string              `json:"archive_job_id,omitempty"`
	DownloadState State               `json:"download_state"`
	UploadState   State               `json:"upload_state,omitempty"`
	ArchiveState  State               `json:"archive_state,omitempty"`
	EditReview    *WorkflowEditReview `json:"edit_review,omitempty"`
	Canceled      bool                `json:"canceled"`
	Error         string              `json:"error,omitempty"`
	CreatedAt     time.Time           `json:"created_at"`
	UpdatedAt     time.Time           `json:"updated_at"`
}

const workflowSelect = `SELECT w.id,COALESCE(d.channel_id,''),w.spec,w.download_job_id,COALESCE(w.upload_job_id,''),d.state,COALESCE(u.state,''),COALESCE(a.id,''),COALESCE(a.state,''),w.canceled,CASE WHEN wa.key IS NOT NULL AND a.id IS NULL THEN 'Archive association invalid; inspect workflow.' ELSE w.error END,w.created_ms,w.updated_ms FROM workflows w JOIN jobs d ON d.id=w.download_job_id LEFT JOIN jobs u ON u.id=w.upload_job_id LEFT JOIN settings wa ON wa.key='` + workflowArchiveJobPrefix + `' || w.id LEFT JOIN jobs a ON a.id=wa.value AND a.kind='channel_archive' AND a.channel_id=d.channel_id AND a.idem_key='channel-archive:v1:' || d.channel_id || ':' || d.id AND json_extract(w.spec,'$.archive_copy')=1`

func scanWorkflow(row scanner) (Workflow, error) {
	var w Workflow
	var raw string
	var canceled int
	var created, updated int64
	err := row.Scan(&w.ID, &w.ChannelID, &raw, &w.DownloadJobID, &w.UploadJobID, &w.DownloadState, &w.UploadState, &w.ArchiveJobID, &w.ArchiveState, &canceled, &w.Error, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return w, ErrNotFound
	}
	if err != nil {
		return w, err
	}
	if err = json.Unmarshal([]byte(raw), &w.Spec); err != nil {
		return w, err
	}
	w.Canceled = canceled != 0
	w.CreatedAt = time.UnixMilli(created).UTC()
	w.UpdatedAt = time.UnixMilli(updated).UTC()
	return w, nil
}
func (s *Store) Workflow(ctx context.Context, id string) (Workflow, error) {
	w, err := scanWorkflow(s.db.QueryRowContext(ctx, workflowSelect+" WHERE w.id=?", id))
	if err != nil {
		return w, err
	}
	return s.withWorkflowEditReview(ctx, w)
}
func (s *Store) WorkflowByJob(ctx context.Context, id string) (Workflow, error) {
	w, err := scanWorkflow(s.db.QueryRowContext(ctx, workflowSelect+" WHERE w.download_job_id=? OR w.upload_job_id=? OR a.id=?", id, id, id))
	if !errors.Is(err, ErrNotFound) {
		return w, err
	}
	// A corrupt durable association must not silently bypass the workflow
	// guard and turn the linked archive into an unrelated standalone job.
	var broken bool
	e := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workflows w
		JOIN jobs d ON d.id=w.download_job_id
		JOIN settings wa ON wa.key='`+workflowArchiveJobPrefix+`' || w.id
		LEFT JOIN jobs a ON a.id=? AND a.idem_key='channel-archive:v1:' || d.channel_id || ':' || d.id
		WHERE wa.value=? OR a.id IS NOT NULL)`, id, id).Scan(&broken)
	if e != nil {
		return w, e
	}
	if broken {
		return w, ErrConflict
	}
	return w, err
}
func (s *Store) Workflows(ctx context.Context, cursor string, limit int) ([]Workflow, string, error) {
	if limit < 1 || limit > 100 {
		return nil, "", ErrInvalid
	}
	rows, err := s.db.QueryContext(ctx, workflowSelect+" WHERE w.id>? ORDER BY w.id LIMIT ?", cursor, limit+1)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	items := make([]Workflow, 0, limit)
	for rows.Next() {
		w, e := scanWorkflow(rows)
		if e != nil {
			return nil, "", e
		}
		items = append(items, w)
	}
	if err = rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(items) > limit {
		items = items[:limit]
		next = items[len(items)-1].ID
	}
	// SQLite has one connection: release the page cursor before reading proofs.
	if err = rows.Close(); err != nil {
		return nil, "", err
	}
	for i := range items {
		items[i], err = s.withWorkflowEditReview(ctx, items[i])
		if err != nil {
			return nil, "", err
		}
	}
	return items, next, nil
}
func workflowInsertJob(ctx context.Context, tx *sql.Tx, kind, key, channelID string, payload []byte) (string, error) {
	id, err := randomID()
	if err != nil {
		return "", err
	}
	raw, err := canonicalObject(payload)
	if err != nil {
		return "", err
	}
	now := time.Now().UnixMilli()
	_, err = tx.ExecContext(ctx, `INSERT INTO jobs(id,kind,idem_key,payload,state,created_ms,updated_ms,channel_id) VALUES(?,?,?,?,'queued',?,?,?)`, id, kind, key, raw, now, now, nullableChannelID(channelID))
	return id, err
}

// CreateWorkflow atomically records source identity and exactly one download
// job. Repeating an identical source returns its original job; changing the
// source policy under the same source identity is a conflict.
func (s *Store) CreateWorkflow(ctx context.Context, spec WorkflowSpec) (Workflow, bool, error) {
	return s.createWorkflow(ctx, spec, nil)
}

// CreateWorkflowFromCandidate uses the same durable workflow transaction.
// Core must validate current signed evidence and explicit source authorization.
func (s *Store) CreateWorkflowFromCandidate(ctx context.Context, spec WorkflowSpec, ref WorkflowCandidateRef) (Workflow, bool, error) {
	return s.createWorkflow(ctx, spec, &ref)
}

func (s *Store) createWorkflow(ctx context.Context, spec WorkflowSpec, ref *WorkflowCandidateRef) (Workflow, bool, error) {
	if spec.Channel == "" || spec.SourceID == "" || len(spec.SourceID) > 128 || spec.Name == "" || !spec.End.After(spec.Start) || (spec.URL == "") == (spec.LocalAssetID == "") {
		return Workflow{}, false, ErrInvalid
	}
	if spec.LocalAssetID != "" && (!validChannelID(spec.LocalAssetID) || spec.HLS || spec.QualityHeight != 0) {
		return Workflow{}, false, ErrInvalid
	}
	if spec.QualityHeight < 0 || spec.QualityHeight > 16384 || (!spec.HLS && spec.QualityHeight != 0) {
		return Workflow{}, false, ErrInvalid
	}
	if spec.AccountID != "" && (spec.MadeForKids == nil || spec.UploadTitle == "") {
		return Workflow{}, false, ErrInvalid
	}
	if spec.ArchiveCopy && (spec.ProfileRevision < 1 || spec.AccountID != "" || spec.UploadTitle != "" || spec.TitleTemplate != "" || spec.ThumbnailAssetID != "" || spec.MadeForKids != nil) {
		return Workflow{}, false, ErrInvalid
	}
	if spec.PostArchive != "" && (spec.PostArchive != PostArchiveEditReview || !spec.ArchiveCopy || spec.StreamBroadcasterID == "") {
		return Workflow{}, false, ErrInvalid
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return Workflow{}, false, err
	}
	if len(raw) > 16<<10 {
		return Workflow{}, false, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Workflow{}, false, err
	}
	defer tx.Rollback()
	if err = fenceStoreWrite(ctx, tx); err != nil {
		return Workflow{}, false, err
	}
	candidate, err := candidateForWorkflow(ctx, tx, spec, ref)
	if err != nil {
		return Workflow{}, false, err
	}
	var existingID, existingSpec string
	err = tx.QueryRowContext(ctx, "SELECT id,spec FROM workflows WHERE channel=? AND source_id=?", spec.Channel, spec.SourceID).Scan(&existingID, &existingSpec)
	if err == nil {
		if existingSpec != string(raw) {
			return Workflow{}, false, ErrConflict
		}
		w, e := scanWorkflow(tx.QueryRowContext(ctx, workflowSelect+" WHERE w.id=?", existingID))
		if e == nil {
			w, _, e = workflowEditReviewFrom(ctx, tx, w)
		}
		if e == nil && candidate != nil {
			e = attachWorkflowCandidate(ctx, tx, candidate, w)
			if e == nil {
				e = tx.Commit()
			}
		}
		return w, false, e
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Workflow{}, false, err
	}
	if candidate != nil && candidate.State == WorkflowCandidateAttached {
		return Workflow{}, false, ErrDuplicateTransfer
	}
	var channelID string
	// Core authorizes a registered channel before creation. Resolve its stable
	// local ID in the same transaction; legacy Store callers without a
	// registration remain explicitly unscoped rather than inventing an owner.
	err = tx.QueryRowContext(ctx, "SELECT id FROM channels WHERE platform='kick' AND slug=?", spec.Channel).Scan(&channelID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Workflow{}, false, err
	}
	if spec.StreamBroadcasterID != "" {
		if channelID == "" {
			return Workflow{}, false, ErrConflict
		}
		ch, e := scanChannel(tx.QueryRowContext(ctx, channelSelect+" WHERE c.id=?", channelID))
		if e != nil {
			return Workflow{}, false, e
		}
		if ch.BroadcasterID != spec.StreamBroadcasterID {
			return Workflow{}, false, ErrConflict
		}
		// Bound the signed interval to one workflow independent of source ID,
		// URL aliases or changed titles.
		prior, e := signedWorkflowForInterval(ctx, tx, spec.Channel, spec.StreamBroadcasterID, spec.Start, spec.End)
		if e != nil {
			return Workflow{}, false, e
		}
		if prior != "" {
			return Workflow{}, false, ErrDuplicateTransfer
		}
	}
	if spec.ProfileRevision != 0 {
		_, profile, e := workflowProfile(ctx, tx, spec.Channel)
		if e != nil {
			return Workflow{}, false, e
		}
		if profile.Mode == "off" || profile.Revision != spec.ProfileRevision || profile.AccountID != spec.AccountID || profile.QualityHeight != spec.QualityHeight || profile.ArchiveCopy != spec.ArchiveCopy || profile.PostArchive != spec.PostArchive ||
			profile.TitleTemplate != spec.TitleTemplate || profile.ThumbnailAssetID != spec.ThumbnailAssetID ||
			(profile.MadeForKids == nil) != (spec.MadeForKids == nil) || (profile.MadeForKids != nil && *profile.MadeForKids != *spec.MadeForKids) {
			return Workflow{}, false, ErrConflict
		}
	}
	if spec.LocalAssetID != "" {
		asset, e := scanCatalogAsset(tx.QueryRowContext(ctx, catalogAssetSelect+" WHERE a.id=?", spec.LocalAssetID))
		if e != nil {
			return Workflow{}, false, e
		}
		if asset.Role != "source" || asset.Name != spec.Name || asset.Bytes < 1 || len(asset.SHA256) != 64 {
			return Workflow{}, false, ErrConflict
		}
		var duplicate bool
		if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workflows WHERE channel=? AND json_extract(spec,'$.local_asset_id')=?)`, spec.Channel, spec.LocalAssetID).Scan(&duplicate); e != nil {
			return Workflow{}, false, e
		}
		if duplicate {
			return Workflow{}, false, ErrConflict
		}
		if spec.AccountID != "" {
			check, _ := json.Marshal(transferIdentity{AccountID: spec.AccountID, AssetID: spec.LocalAssetID})
			if e = checkTransferIdentity(ctx, tx, "youtube_upload", string(check), "", true); e != nil {
				return Workflow{}, false, e
			}
		}
	}
	id, err := randomID()
	if err != nil {
		return Workflow{}, false, err
	}
	downloadPayload := map[string]any{"url": spec.URL, "name": spec.Name}
	if spec.QualityHeight != 0 {
		downloadPayload["quality_height"] = spec.QualityHeight
	}
	payload, _ := json.Marshal(downloadPayload)
	kind := "media_download"
	if spec.HLS {
		kind = "media_hls_download"
	}
	if spec.LocalAssetID != "" {
		kind = "media_verify_import"
		payload, _ = json.Marshal(map[string]any{"asset_id": spec.LocalAssetID})
	}
	if err = checkTransferIdentity(ctx, tx, kind, string(payload), "", false); err != nil {
		return Workflow{}, false, err
	}
	jobID, err := workflowInsertJob(ctx, tx, kind, "workflow:"+id+":download", channelID, payload)
	if err != nil {
		return Workflow{}, false, err
	}
	now := time.Now().UnixMilli()
	_, err = tx.ExecContext(ctx, "INSERT INTO workflows(id,channel,source_id,spec,download_job_id,created_ms,updated_ms) VALUES(?,?,?,?,?,?,?)", id, spec.Channel, spec.SourceID, string(raw), jobID, now, now)
	if err != nil {
		return Workflow{}, false, err
	}
	w, err := scanWorkflow(tx.QueryRowContext(ctx, workflowSelect+" WHERE w.id=?", id))
	if err != nil {
		return Workflow{}, false, err
	}
	w, _, err = workflowEditReviewFrom(ctx, tx, w)
	if err != nil {
		return Workflow{}, false, err
	}
	if err = attachWorkflowCandidate(ctx, tx, candidate, w); err != nil {
		return Workflow{}, false, err
	}
	if err = tx.Commit(); err != nil {
		return Workflow{}, false, err
	}
	return w, true, nil
}

// AdvanceWorkflows atomically publishes the private upload only after the
// download succeeded and the same job ID is a registered media asset. There
// is no external side effect in this transaction. Restart is safe.
func (s *Store) AdvanceWorkflows(ctx context.Context, allowUpload bool) (int, error) {
	if !allowUpload {
		return 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if err = fenceStoreWrite(ctx, tx); err != nil {
		return 0, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT w.id,w.spec,w.download_job_id,d.result,COALESCE(d.channel_id,'') FROM workflows w JOIN jobs d ON d.id=w.download_job_id WHERE (SELECT value FROM settings WHERE key='paused')='0' AND w.canceled=0 AND w.upload_job_id IS NULL AND w.error='' AND d.state='succeeded' AND d.cancel_requested=0 AND COALESCE(json_extract(w.spec,'$.account_id'),'')<>'' AND COALESCE(json_extract(w.spec,'$.post_archive'),'')='' AND NOT EXISTS(SELECT 1 FROM settings WHERE key='`+channelPausePrefix+`' || d.channel_id) ORDER BY w.created_ms,w.id LIMIT 32`)
	if err != nil {
		return 0, err
	}
	type candidate struct {
		id, raw, download string
		result            sql.NullString
		channelID         string
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err = rows.Scan(&c.id, &c.raw, &c.download, &c.result, &c.channelID); err != nil {
			rows.Close()
			return 0, err
		}
		candidates = append(candidates, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	count := 0
	for _, c := range candidates {
		var spec WorkflowSpec
		var result struct {
			Asset Asset `json:"asset"`
		}
		reason := ""
		if json.Unmarshal([]byte(c.raw), &spec) != nil || !c.result.Valid || json.Unmarshal([]byte(c.result.String), &result) != nil || spec.MadeForKids == nil || strings.TrimSpace(spec.UploadTitle) == "" {
			reason = "Download result or upload policy is invalid; inspect workflow."
		}
		assetID := c.download
		if spec.LocalAssetID != "" {
			assetID = spec.LocalAssetID
		}
		if result.Asset.ID != assetID {
			reason = "Verified asset identity does not match the source; inspect workflow."
		}
		if reason == "" {
			var exists int
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM assets WHERE id=? AND bytes>0 AND length(sha256)=64 AND bytes=? AND sha256=? AND name=?) AND EXISTS(SELECT 1 FROM youtube_accounts WHERE id=?)`, assetID, result.Asset.Bytes, result.Asset.SHA256, result.Asset.Name, spec.AccountID).Scan(&exists)
			if err != nil {
				return 0, err
			}
			if exists != 1 {
				reason = "Verified media or account record is missing; inspect workflow."
			}
		}
		now := time.Now().UnixMilli()
		if reason != "" {
			if _, err = tx.ExecContext(ctx, "UPDATE workflows SET error=?,updated_ms=? WHERE id=?", reason, now, c.id); err != nil {
				return 0, err
			}
			continue
		}
		payload, _ := json.Marshal(map[string]any{"account_id": spec.AccountID, "asset_id": assetID, "title": spec.UploadTitle, "thumbnail_asset_id": spec.ThumbnailAssetID, "made_for_kids": *spec.MadeForKids, "privacy": "private"})
		if e := checkTransferIdentity(ctx, tx, "youtube_upload", string(payload), "", false); e != nil {
			if !errors.Is(e, ErrDuplicateTransfer) {
				return 0, e
			}
			if _, err = tx.ExecContext(ctx, "UPDATE workflows SET error=?,updated_ms=? WHERE id=?", "Matching upload already exists; inspect its original job. No duplicate queued.", now, c.id); err != nil {
				return 0, err
			}
			continue
		}
		jobID, e := workflowInsertJob(ctx, tx, "youtube_upload", "workflow:"+c.id+":upload", c.channelID, payload)
		if e != nil {
			return 0, e
		}
		if e = checkTransferIdentity(ctx, tx, "youtube_upload", string(payload), jobID, false); e != nil {
			return 0, e
		}
		if err = addDependencies(ctx, tx, jobID, []string{c.download}); err != nil {
			return 0, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE workflows SET upload_job_id=?,updated_ms=? WHERE id=?", jobID, now, c.id); err != nil {
			return 0, err
		}
		count++
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return count, nil
}

// Cancel prevents the next stage from being created and cancels any queued
// child. A running child keeps its lease and is asked to stop; external upload
// outcomes still require reconciliation. Previously completed effects remain.
func (s *Store) CancelWorkflow(ctx context.Context, id string) (Workflow, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Workflow{}, err
	}
	defer tx.Rollback()
	if err = fenceStoreWrite(ctx, tx); err != nil {
		return Workflow{}, err
	}
	w, err := scanWorkflow(tx.QueryRowContext(ctx, workflowSelect+" WHERE w.id=?", id))
	if err != nil {
		return w, err
	}
	now := time.Now().UnixMilli()
	if _, err = tx.ExecContext(ctx, "UPDATE workflows SET canceled=1,updated_ms=? WHERE id=?", now, id); err != nil {
		return w, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE jobs SET state=`+cancelStateSQL+`,error=`+cancelErrorSQL+`,cancel_requested=1,updated_ms=? WHERE id IN (?,?) AND state IN ('queued','running','waiting_space')`, now, w.DownloadJobID, w.UploadJobID); err != nil {
		return w, err
	}
	// A retained partial or uncertain archive must not be resumed after workflow cancellation.
	if w.ArchiveJobID != "" {
		if _, err = tx.ExecContext(ctx, `UPDATE jobs SET state=CASE WHEN state='needs_review' THEN state ELSE `+cancelStateSQL+` END,cancel_requested=1,updated_ms=? WHERE id=? AND state IN ('queued','running','waiting_space','needs_review')`, now, w.ArchiveJobID); err != nil {
			return w, err
		}
	}
	for _, jobID := range []string{w.DownloadJobID, w.UploadJobID, w.ArchiveJobID} {
		if jobID != "" {
			if err = failDependentJobs(ctx, tx, jobID); err != nil {
				return w, err
			}
		}
	}
	w, err = scanWorkflow(tx.QueryRowContext(ctx, workflowSelect+" WHERE w.id=?", id))
	if err != nil {
		return w, err
	}
	w, _, err = workflowEditReviewFrom(ctx, tx, w)
	if err != nil {
		return w, err
	}
	if err = tx.Commit(); err != nil {
		return w, err
	}
	return w, nil
}
