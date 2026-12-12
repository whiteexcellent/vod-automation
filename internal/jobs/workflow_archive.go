package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// An operational linkage, committed with the job and its dependency. Keep
// the authorized spec immutable and avoid associating later independent
// manual archive requests with legacy or canceled workflows.
const workflowArchiveJobPrefix = "workflow_archive_job_v1:"

// AdvanceWorkflowArchives creates at most one physical archive child for each
// explicitly opted-in, revision-pinned archive workflow. A standalone
// request for the exact same successful source uses the same durable key.
// The returned count includes newly linked existing jobs and review errors so
// the runner can refresh clients even when no new job was inserted. No filesystem or
// provider operations occur in this transaction.
func (s *Store) AdvanceWorkflowArchives(ctx context.Context, allowArchive bool) (int, error) {
	if !allowArchive {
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
	rows, err := tx.QueryContext(ctx, `SELECT w.id,w.spec,d.id,COALESCE(d.channel_id,'')
	FROM workflows w JOIN jobs d ON d.id=w.download_job_id
	WHERE (SELECT value FROM settings WHERE key='paused')='0'
	AND w.canceled=0 AND w.error='' AND d.state='succeeded' AND d.cancel_requested=0
	AND json_extract(w.spec,'$.archive_copy')=1
	AND NOT EXISTS(SELECT 1 FROM settings WHERE key='`+workflowArchiveJobPrefix+`' || w.id)
	AND NOT EXISTS(SELECT 1 FROM settings WHERE key='`+channelPausePrefix+`' || d.channel_id)
	ORDER BY w.created_ms,w.id LIMIT 32`)
	if err != nil {
		return 0, err
	}
	type candidate struct{ id, spec, source, channel string }
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err = rows.Scan(&c.id, &c.spec, &c.source, &c.channel); err != nil {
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
		jobID, _, e := advanceWorkflowArchive(ctx, tx, c.spec, c.channel, c.source)
		now := time.Now().UnixMilli()
		if e != nil {
			if !errors.Is(e, ErrConflict) && !errors.Is(e, ErrInvalid) && !errors.Is(e, ErrNotFound) {
				return 0, e
			}
			if _, err = tx.ExecContext(ctx, "UPDATE workflows SET error=?,updated_ms=? WHERE id=?", "Archive policy or verified source identity does not match; inspect workflow. No new archive queued.", now, c.id); err != nil {
				return 0, err
			}
			count++
			continue
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,?)", workflowArchiveJobPrefix+c.id, jobID); err != nil {
			return 0, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE workflows SET updated_ms=? WHERE id=?", now, c.id); err != nil {
			return 0, err
		}
		count++
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return count, nil
}

func advanceWorkflowArchive(ctx context.Context, tx *sql.Tx, rawSpec, channelID, sourceID string) (string, bool, error) {
	var spec WorkflowSpec
	if json.Unmarshal([]byte(rawSpec), &spec) != nil {
		return "", false, ErrConflict
	}
	proof, err := workflowArchiveSource(ctx, tx, spec, channelID, sourceID)
	if err != nil {
		return "", false, err
	}
	payload := ChannelArchivePayload{
		ChannelID: channelID, SourceJobID: sourceID, AssetID: proof.Asset.ID,
		SourceSHA256: proof.Asset.SHA256, SourceBytes: proof.Asset.Bytes, Name: proof.Asset.Name,
	}
	if _, err = ChannelArchiveRelativePath(payload); err != nil {
		return "", false, err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", false, err
	}
	key := ChannelArchiveIdempotencyKey(channelID, sourceID)
	canonical, err := canonicalObject(raw)
	if err != nil {
		return "", false, err
	}
	j, err := scanJob(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM jobs WHERE idem_key=?", key))
	if err == nil {
		if j.Kind != ChannelArchiveKind || j.ChannelID != channelID ||
			string(j.Payload) != canonical || !sameDependencies(j.DependsOn, []string{sourceID}) {
			return "", false, ErrConflict
		}
		return j.ID, false, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return "", false, err
	}
	jobID, err := workflowInsertJob(ctx, tx, ChannelArchiveKind, key, channelID, raw)
	if err != nil {
		return "", false, err
	}
	if err = addDependencies(ctx, tx, jobID, []string{sourceID}); err != nil {
		return "", false, err
	}
	return jobID, true, nil
}

func workflowArchiveSource(ctx context.Context, q channelArchiveQueryer, spec WorkflowSpec, channelID, sourceID string) (ChannelArchiveSourceProof, error) {
	if !spec.ArchiveCopy ||
		spec.ProfileRevision < 1 || spec.AccountID != "" || spec.TitleTemplate != "" ||
		spec.UploadTitle != "" || spec.ThumbnailAssetID != "" || spec.MadeForKids != nil ||
		(spec.PostArchive != "" && (spec.PostArchive != PostArchiveEditReview || spec.StreamBroadcasterID == "")) {
		return ChannelArchiveSourceProof{}, ErrConflict
	}
	proof, err := channelArchiveSourceFrom(ctx, q, channelID, sourceID)
	if err != nil {
		return proof, err
	}
	kind := "media_download"
	sourcePayload := map[string]any{"url": spec.URL, "name": spec.Name}
	if spec.HLS {
		kind = "media_hls_download"
	}
	if spec.QualityHeight != 0 {
		sourcePayload["quality_height"] = spec.QualityHeight
	}
	if spec.LocalAssetID != "" {
		kind = "media_verify_import"
		sourcePayload = map[string]any{"asset_id": spec.LocalAssetID}
	}
	raw, err := json.Marshal(sourcePayload)
	if err != nil {
		return proof, err
	}
	expected, err := canonicalObject(raw)
	if err != nil {
		return proof, err
	}
	if proof.Channel.Slug != spec.Channel || proof.Job.Kind != kind ||
		string(proof.Job.Payload) != expected || proof.Asset.Name != spec.Name ||
		(spec.StreamBroadcasterID != "" && proof.Channel.BroadcasterID != spec.StreamBroadcasterID) {
		return proof, ErrConflict
	}
	if spec.PostArchive == PostArchiveEditReview {
		role, e := scanCatalogAsset(q.QueryRowContext(ctx, catalogAssetSelect+" WHERE a.id=?", proof.Asset.ID))
		if e != nil {
			return proof, e
		}
		if role.Role != "source" {
			return proof, ErrConflict
		}
	}
	return proof, nil
}
