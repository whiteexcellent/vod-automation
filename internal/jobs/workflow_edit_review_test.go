package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestWorkflowEditReviewCASAndReceiptFences(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	ch, err := s.CreateChannel(ctx, "kick", "example")
	if err != nil {
		t.Fatal(err)
	}
	ch, err = s.BindKickObservation(ctx, ch.ID, "9007199254740993", ch.Slug, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []WorkflowProfile{
		{Mode: "archive", PostArchive: PostArchiveEditReview},
		{Mode: "off", ArchiveCopy: true, PostArchive: PostArchiveEditReview},
		{Mode: "archive", ArchiveCopy: true, PostArchive: "auto_render"},
	} {
		if _, err = s.SetWorkflowProfile(ctx, ch.Slug, p); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted bad profile %+v %v", p, err)
		}
	}
	profile, err := s.SetWorkflowProfile(ctx, ch.Slug, WorkflowProfile{Mode: "archive", ArchiveCopy: true, PostArchive: PostArchiveEditReview})
	if err != nil {
		t.Fatal(err)
	}
	spec := workflowFixture()
	spec.AccountID = ""
	spec.UploadTitle = ""
	spec.MadeForKids = nil
	spec.ProfileRevision = profile.Revision
	spec.ArchiveCopy = true
	spec.PostArchive = PostArchiveEditReview
	spec.StreamBroadcasterID = ch.BroadcasterID
	w, _, err := s.CreateWorkflow(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	workflowArchiveComplete(t, s, w, false)
	if n, e := s.AdvanceWorkflowArchives(ctx, true); e != nil || n != 1 {
		t.Fatalf("advance %d %v", n, e)
	}
	j, err := s.Claim(ctx, time.Minute)
	if err != nil || j.Kind != ChannelArchiveKind {
		t.Fatalf("claim %+v %v", j, err)
	}
	p, err := ParseChannelArchivePayload(j.Payload)
	if err != nil {
		t.Fatal(err)
	}
	path, err := ChannelArchiveRelativePath(p)
	if err != nil {
		t.Fatal(err)
	}
	receipt := ChannelArchiveReceipt{Version: ChannelArchiveReceiptVersion, ChannelID: p.ChannelID, SourceJobID: p.SourceJobID, AssetID: p.AssetID, SHA256: p.SourceSHA256, Bytes: p.SourceBytes, Name: p.Name, Path: path, Status: "complete", CompletedAt: time.Now().UTC()}
	raw, _ := json.Marshal(ChannelArchiveResult{Archive: receipt})
	if err = s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, raw, ""); err != nil {
		t.Fatal(err)
	}
	w, snapshot, err := s.WorkflowEditReviewSnapshot(ctx, w.ID)
	if err != nil || w.EditReview == nil || w.EditReview.State != "awaiting_edit" {
		t.Fatalf("snapshot %+v %v", w, err)
	}
	projectJSON, _ := json.Marshal(map[string]any{"kind": "multitrack-v3", "document": map[string]any{
		"version": 3, "canvas": map[string]int{"width": 64, "height": 64}, "fps": 30, "durationMS": 1000,
		"tracks": []any{map[string]any{"id": "video", "kind": "video", "layers": []any{map[string]any{"id": "clip", "assetId": p.AssetID, "width": 64, "height": 64, "startMS": 0, "durationMS": 1000}}}},
	}})
	project, err := s.CreateProject(ctx, "fixture", projectJSON)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE workflows SET updated_ms=updated_ms+1 WHERE id=?", w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.LinkWorkflowEditReview(ctx, snapshot, project, 1); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale workflow revision accepted: %v", err)
	}
	_, snapshot, err = s.WorkflowEditReviewSnapshot(ctx, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	// A stale DB snapshot cannot link after the project or receipt is replaced.
	changed, err := s.UpdateProject(ctx, project.ID, "changed", projectJSON, project.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.LinkWorkflowEditReview(ctx, snapshot, project, 1); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale project accepted: %v", err)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE jobs SET result='{}' WHERE id=?", j.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.LinkWorkflowEditReview(ctx, snapshot, changed, 1); !errors.Is(err, ErrConflict) {
		t.Fatalf("invalid receipt accepted: %v", err)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE jobs SET result=? WHERE id=?", string(raw), j.ID); err != nil {
		t.Fatal(err)
	}
	// A broken association is visible and cannot bypass WorkflowByJob.
	if _, err = s.db.ExecContext(ctx, "UPDATE settings SET value='broken' WHERE key=?", workflowArchiveJobPrefix+w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.WorkflowByJob(ctx, j.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("broken association bypassed: %v", err)
	}
	broken, err := s.Workflow(ctx, w.ID)
	if err != nil || broken.Error == "" || broken.EditReview.State != "needs_review" {
		t.Fatalf("broken association invisible %+v %v", broken, err)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE settings SET value=? WHERE key=?", j.ID, workflowArchiveJobPrefix+w.ID); err != nil {
		t.Fatal(err)
	}
	_, snapshot, err = s.WorkflowEditReviewSnapshot(ctx, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	// A storage failure after validation must not leave a partial link.
	if _, err = s.db.ExecContext(ctx, "CREATE TRIGGER edit_link_fault BEFORE UPDATE ON workflows BEGIN SELECT RAISE(ABORT,'link fixture'); END"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.LinkWorkflowEditReview(ctx, snapshot, changed, 1); err == nil {
		t.Fatal("fault did not abort")
	}
	if _, err = s.db.ExecContext(ctx, "DROP TRIGGER edit_link_fault"); err != nil {
		t.Fatal(err)
	}
	w, _, err = s.WorkflowEditReviewSnapshot(ctx, w.ID)
	if err != nil || w.EditReview.State != "awaiting_edit" {
		t.Fatalf("partial link %+v %v", w, err)
	}
	result, err := s.LinkWorkflowEditReview(ctx, snapshot, changed, 1)
	if err != nil || result.EditReview.State != "linked" || result.EditReview.Revision != 2 {
		t.Fatalf("link %+v %v", result, err)
	}
	persisted, err := s.Workflow(ctx, w.ID)
	if err != nil || *persisted.EditReview != *result.EditReview {
		t.Fatalf("persisted link %+v %v", persisted, err)
	}
}
