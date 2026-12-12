package jobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"

	"github.com/whiteexcellent/vod-automation/internal/composition"
)

const PostArchiveEditReview = "edit_review"
const workflowEditReviewPrefix = "workflow_edit_review_v1:"

// Revision 1 is the verified-receipt review stage; revision 2 is the
// immutable recorded link. The link is historical, even if the project is
// edited later. It never authorizes rendering or uploading.
type WorkflowEditReview struct {
	State           string `json:"state"`
	Revision        int64  `json:"revision"`
	SourceAssetID   string `json:"source_asset_id,omitempty"`
	ProjectID       string `json:"project_id,omitempty"`
	ProjectRevision int64  `json:"project_revision,omitempty"`
	ProjectSHA256   string `json:"project_sha256,omitempty"`
}

type WorkflowEditReviewProof struct {
	Workflow Workflow
	Source   ChannelArchiveSourceProof
	Archive  Job
	Payload  ChannelArchivePayload
	Receipt  ChannelArchiveReceipt
}

func workflowEditReviewFrom(ctx context.Context, q channelArchiveQueryer, w Workflow) (Workflow, WorkflowEditReviewProof, error) {
	proof := WorkflowEditReviewProof{}
	if w.Spec.PostArchive == "" {
		return w, proof, nil
	}
	w.EditReview = &WorkflowEditReview{State: "needs_review"}
	if w.Spec.PostArchive != PostArchiveEditReview || !w.Spec.ArchiveCopy || w.Spec.ProfileRevision < 1 || w.Spec.StreamBroadcasterID == "" || w.Spec.AccountID != "" || w.UploadJobID != "" {
		return w, proof, nil
	}
	var raw string
	err := q.QueryRowContext(ctx, "SELECT value FROM settings WHERE key=?", workflowEditReviewPrefix+w.ID).Scan(&raw)
	if err == nil {
		var linked WorkflowEditReview
		if decodeChannelArchiveObject([]byte(raw), &linked) == nil &&
			linked.State == "linked" && linked.Revision == 2 &&
			channelArchiveHex(linked.SourceAssetID, 16) && channelArchiveHex(linked.ProjectID, 16) &&
			linked.ProjectRevision > 0 && channelArchiveHex(linked.ProjectSHA256, 32) &&
			linked.SourceAssetID == workflowReviewAssetID(w) {
			w.EditReview = &linked
		}
		return w, proof, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return w, proof, err
	}
	if w.Canceled {
		w.EditReview.State = "canceled"
		return w, proof, nil
	}
	if w.Error != "" {
		return w, proof, nil
	}
	var paused bool
	err = q.QueryRowContext(ctx, `SELECT (SELECT value FROM settings WHERE key='paused')<>'0' OR EXISTS(SELECT 1 FROM settings WHERE key=?)`, channelPausePrefix+w.ChannelID).Scan(&paused)
	if err != nil {
		return w, proof, err
	}
	if paused {
		w.EditReview.State = "paused"
		return w, proof, nil
	}
	for _, state := range []State{w.DownloadState, w.ArchiveState} {
		if state == Failed || state == Canceled || state == NeedsReview {
			return w, proof, nil
		}
	}
	if w.DownloadState != Succeeded || w.ArchiveState != Succeeded {
		w.EditReview.State = "waiting_archive"
		return w, proof, nil
	}
	source, err := workflowArchiveSource(ctx, q, w.Spec, w.ChannelID, w.DownloadJobID)
	if err != nil {
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) || errors.Is(err, ErrInvalid) {
			return w, proof, nil
		}
		return w, proof, err
	}
	archive, err := scanJob(q.QueryRowContext(ctx, "SELECT "+columns+" FROM jobs WHERE id=?", w.ArchiveJobID))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return w, proof, nil
		}
		return w, proof, err
	}
	payload, err := ParseChannelArchivePayload(archive.Payload)
	if err != nil || !channelArchivePayloadMatches(payload, source) ||
		archive.Kind != ChannelArchiveKind || archive.ChannelID != w.ChannelID ||
		archive.State != Succeeded || archive.CancelRequested || archive.LeaseToken != "" ||
		archive.Attempts < 1 || archive.Progress != 100 || archive.DependencyStatus != DependenciesReady ||
		!sameDependencies(archive.DependsOn, []string{source.Job.ID}) {
		return w, proof, nil
	}
	receipt, err := ReadChannelArchiveReceipt(archive.Result, payload)
	if err != nil {
		return w, proof, nil
	}
	w.EditReview = &WorkflowEditReview{State: "awaiting_edit", Revision: 1, SourceAssetID: source.Asset.ID}
	proof = WorkflowEditReviewProof{Workflow: w, Source: source, Archive: archive, Payload: payload, Receipt: receipt}
	return w, proof, nil
}

func workflowReviewAssetID(w Workflow) string {
	if w.Spec.LocalAssetID != "" {
		return w.Spec.LocalAssetID
	}
	return w.DownloadJobID
}

func (s *Store) withWorkflowEditReview(ctx context.Context, w Workflow) (Workflow, error) {
	if w.Spec.PostArchive == "" {
		return w, nil
	}
	current, _, err := s.WorkflowEditReviewSnapshot(ctx, w.ID)
	return current, err
}

// Read a consistent DB snapshot; the Core verifies the actual signed interval
// and file bytes outside the transaction before attempting the link.
func (s *Store) WorkflowEditReviewSnapshot(ctx context.Context, id string) (Workflow, WorkflowEditReviewProof, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Workflow{}, WorkflowEditReviewProof{}, err
	}
	defer tx.Rollback()
	w, err := scanWorkflow(tx.QueryRowContext(ctx, workflowSelect+" WHERE w.id=?", id))
	if err != nil {
		return w, WorkflowEditReviewProof{}, err
	}
	return workflowEditReviewFrom(ctx, tx, w)
}

func validateWorkflowReviewProject(p Project, proof WorkflowEditReviewProof) error {
	var wrapper struct {
		Kind     string          `json:"kind"`
		Document json.RawMessage `json:"document"`
	}
	if !gcUniqueJSON(p.Document) || json.Unmarshal(p.Document, &wrapper) != nil || wrapper.Kind != "multitrack-v3" {
		return ErrConflict
	}
	d, err := composition.DecodeMultitrack(bytes.NewReader(wrapper.Document))
	if err != nil || d.Version != composition.MultitrackLongVersion {
		return ErrConflict
	}
	var source channelArchiveSourceResult
	if decodeChannelArchiveObject(proof.Source.Job.Result, &source) != nil {
		return ErrConflict
	}
	var media channelArchiveMediaEvidence
	if json.Unmarshal(source.Source, &media) != nil {
		return ErrConflict
	}
	found := false
	for _, t := range d.Tracks {
		for _, l := range t.Layers {
			if l.AssetID != proof.Source.Asset.ID {
				continue
			}
			if t.Kind == "video" {
				found = true
			}
			if (t.Kind != "video" && t.Kind != "audio") ||
				float64(l.SourceStartMS+l.DurationMS) > math.Floor(media.DurationSeconds*1000) {
				return ErrConflict
			}
		}
	}
	if !found {
		return ErrConflict
	}
	return nil
}

func sameWorkflowEditReviewSnapshot(a, b Workflow) bool {
	aSpec, aErr := json.Marshal(a.Spec)
	bSpec, bErr := json.Marshal(b.Spec)
	if aErr != nil || bErr != nil || !bytes.Equal(aSpec, bSpec) ||
		a.ID != b.ID || a.ChannelID != b.ChannelID || a.DownloadJobID != b.DownloadJobID ||
		a.UploadJobID != b.UploadJobID || a.ArchiveJobID != b.ArchiveJobID ||
		a.DownloadState != b.DownloadState || a.UploadState != b.UploadState || a.ArchiveState != b.ArchiveState ||
		a.Canceled != b.Canceled || a.Error != b.Error || !a.CreatedAt.Equal(b.CreatedAt) || !a.UpdatedAt.Equal(b.UpdatedAt) {
		return false
	}
	if a.EditReview == nil || b.EditReview == nil {
		return a.EditReview == nil && b.EditReview == nil
	}
	return *a.EditReview == *b.EditReview
}

// LinkWorkflowEditReview performs the CAS in the jobs DB. Core must have
// already verified physical media and signed stream evidence for the supplied
// snapshot. No job is inserted; no project or media is changed.
func (s *Store) LinkWorkflowEditReview(ctx context.Context, snapshot WorkflowEditReviewProof, project Project, revision int64) (Workflow, error) {
	if revision != 1 || snapshot.Workflow.ID == "" || !channelArchiveHex(project.ID, 16) || project.Revision < 1 {
		return Workflow{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Workflow{}, err
	}
	defer tx.Rollback()
	if err = fenceStoreWrite(ctx, tx); err != nil {
		return Workflow{}, err
	}
	w, err := scanWorkflow(tx.QueryRowContext(ctx, workflowSelect+" WHERE w.id=?", snapshot.Workflow.ID))
	if err != nil {
		return w, err
	}
	w, current, err := workflowEditReviewFrom(ctx, tx, w)
	if err != nil {
		return w, err
	}
	if w.EditReview != nil && w.EditReview.State == "linked" {
		if w.EditReview.ProjectID == project.ID && w.EditReview.ProjectRevision == project.Revision {
			return w, nil
		}
		return w, ErrConflict
	}
	if w.EditReview == nil || w.EditReview.State != "awaiting_edit" || w.EditReview.Revision != revision ||
		!sameWorkflowEditReviewSnapshot(snapshot.Workflow, w) || snapshot.Source.Asset != current.Source.Asset ||
		!channelArchiveSnapshotEqual(snapshot.Source.Job, current.Source.Job) ||
		!channelArchiveSnapshotEqual(snapshot.Archive, current.Archive) ||
		!sameChannelArchiveReceipt(snapshot.Receipt, current.Receipt) {
		return w, ErrConflict
	}
	p, err := scanProject(tx.QueryRowContext(ctx, "SELECT "+projectCols+" FROM projects WHERE id=?", project.ID))
	if err != nil {
		return w, err
	}
	if p.Revision != project.Revision || !bytes.Equal(p.Document, project.Document) {
		return w, ErrConflict
	}
	if err = validateWorkflowReviewProject(p, current); err != nil {
		return w, err
	}
	digest := sha256.Sum256(p.Document)
	linked := WorkflowEditReview{State: "linked", Revision: 2, SourceAssetID: current.Source.Asset.ID,
		ProjectID: p.ID, ProjectRevision: p.Revision, ProjectSHA256: hex.EncodeToString(digest[:])}
	raw, err := json.Marshal(linked)
	if err != nil {
		return w, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,?)", workflowEditReviewPrefix+w.ID, string(raw)); err != nil {
		return w, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE workflows SET updated_ms=MAX(updated_ms+1,CAST(unixepoch('subsec')*1000 AS INTEGER)) WHERE id=?", w.ID); err != nil {
		return w, err
	}
	w, err = scanWorkflow(tx.QueryRowContext(ctx, workflowSelect+" WHERE w.id=?", w.ID))
	if err != nil {
		return w, err
	}
	if err = tx.Commit(); err != nil {
		return w, err
	}
	w.EditReview = &linked
	return w, nil
}
