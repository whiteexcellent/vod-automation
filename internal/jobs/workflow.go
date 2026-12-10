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
	Channel          string    `json:"channel"`
	SourceID         string    `json:"source_id"`
	SourceTitle      string    `json:"source_title"`
	Start            time.Time `json:"start"`
	End              time.Time `json:"end"`
	URL              string    `json:"url"`
	Name             string    `json:"name"`
	HLS              bool      `json:"hls"`
	AccountID        string    `json:"account_id,omitempty"`
	TitleTemplate    string    `json:"title_template,omitempty"`
	UploadTitle      string    `json:"upload_title,omitempty"`
	ThumbnailAssetID string    `json:"thumbnail_asset_id,omitempty"`
	MadeForKids      *bool     `json:"made_for_kids,omitempty"`
}
type Workflow struct {
	ID            string       `json:"id"`
	Spec          WorkflowSpec `json:"spec"`
	DownloadJobID string       `json:"download_job_id"`
	UploadJobID   string       `json:"upload_job_id,omitempty"`
	DownloadState State        `json:"download_state"`
	UploadState   State        `json:"upload_state,omitempty"`
	Canceled      bool         `json:"canceled"`
	Error         string       `json:"error,omitempty"`
	CreatedAt     time.Time    `json:"created_at"`
	UpdatedAt     time.Time    `json:"updated_at"`
}

const workflowSelect = `SELECT w.id,w.spec,w.download_job_id,COALESCE(w.upload_job_id,''),d.state,COALESCE(u.state,''),w.canceled,w.error,w.created_ms,w.updated_ms FROM workflows w JOIN jobs d ON d.id=w.download_job_id LEFT JOIN jobs u ON u.id=w.upload_job_id`

func scanWorkflow(row scanner) (Workflow, error) {
	var w Workflow
	var raw string
	var canceled int
	var created, updated int64
	err := row.Scan(&w.ID, &raw, &w.DownloadJobID, &w.UploadJobID, &w.DownloadState, &w.UploadState, &canceled, &w.Error, &created, &updated)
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
	return scanWorkflow(s.db.QueryRowContext(ctx, workflowSelect+" WHERE w.id=?", id))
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
	return items, next, nil
}
func workflowInsertJob(ctx context.Context, tx *sql.Tx, kind, key string, payload []byte) (string, error) {
	id, err := randomID()
	if err != nil {
		return "", err
	}
	raw, err := canonicalObject(payload)
	if err != nil {
		return "", err
	}
	now := time.Now().UnixMilli()
	_, err = tx.ExecContext(ctx, `INSERT INTO jobs(id,kind,idem_key,payload,state,created_ms,updated_ms) VALUES(?,?,?,?,'queued',?,?)`, id, kind, key, raw, now, now)
	return id, err
}

// CreateWorkflow atomically records source identity and exactly one download
// job. Repeating an identical source returns its original job; changing the
// source policy under the same source identity is a conflict.
func (s *Store) CreateWorkflow(ctx context.Context, spec WorkflowSpec) (Workflow, bool, error) {
	if spec.Channel == "" || spec.SourceID == "" || len(spec.SourceID) > 128 || spec.URL == "" || spec.Name == "" || !spec.End.After(spec.Start) {
		return Workflow{}, false, ErrInvalid
	}
	if spec.AccountID != "" && (spec.MadeForKids == nil || spec.UploadTitle == "") {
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
	var existingID, existingSpec string
	err = tx.QueryRowContext(ctx, "SELECT id,spec FROM workflows WHERE channel=? AND source_id=?", spec.Channel, spec.SourceID).Scan(&existingID, &existingSpec)
	if err == nil {
		if existingSpec != string(raw) {
			return Workflow{}, false, ErrConflict
		}
		w, e := scanWorkflow(tx.QueryRowContext(ctx, workflowSelect+" WHERE w.id=?", existingID))
		return w, false, e
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Workflow{}, false, err
	}
	id, err := randomID()
	if err != nil {
		return Workflow{}, false, err
	}
	payload, _ := json.Marshal(map[string]any{"url": spec.URL, "name": spec.Name})
	kind := "media_download"
	if spec.HLS {
		kind = "media_hls_download"
	}
	jobID, err := workflowInsertJob(ctx, tx, kind, "workflow:"+id+":download", payload)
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
	rows, err := tx.QueryContext(ctx, `SELECT w.id,w.spec,w.download_job_id,d.result FROM workflows w JOIN jobs d ON d.id=w.download_job_id WHERE (SELECT value FROM settings WHERE key='paused')='0' AND w.canceled=0 AND w.upload_job_id IS NULL AND w.error='' AND d.state='succeeded' AND d.cancel_requested=0 AND COALESCE(json_extract(w.spec,'$.account_id'),'')<>'' ORDER BY w.created_ms,w.id LIMIT 32`)
	if err != nil {
		return 0, err
	}
	type candidate struct {
		id, raw, download string
		result            sql.NullString
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err = rows.Scan(&c.id, &c.raw, &c.download, &c.result); err != nil {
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
			Asset struct {
				ID string `json:"id"`
			} `json:"asset"`
		}
		reason := ""
		if json.Unmarshal([]byte(c.raw), &spec) != nil || !c.result.Valid || json.Unmarshal([]byte(c.result.String), &result) != nil || result.Asset.ID != c.download || spec.MadeForKids == nil || strings.TrimSpace(spec.UploadTitle) == "" {
			reason = "Download result or upload policy is invalid; inspect workflow."
		}
		if reason == "" {
			var exists int
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM assets WHERE id=? AND bytes>0 AND length(sha256)=64) AND EXISTS(SELECT 1 FROM youtube_accounts WHERE id=?)`, c.download, spec.AccountID).Scan(&exists)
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
		payload, _ := json.Marshal(map[string]any{"account_id": spec.AccountID, "asset_id": c.download, "title": spec.UploadTitle, "thumbnail_asset_id": spec.ThumbnailAssetID, "made_for_kids": *spec.MadeForKids, "privacy": "private"})
		jobID, e := workflowInsertJob(ctx, tx, "youtube_upload", "workflow:"+c.id+":upload", payload)
		if e != nil {
			return 0, e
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
	w, err = scanWorkflow(tx.QueryRowContext(ctx, workflowSelect+" WHERE w.id=?", id))
	if err != nil {
		return w, err
	}
	if err = tx.Commit(); err != nil {
		return w, err
	}
	return w, nil
}
