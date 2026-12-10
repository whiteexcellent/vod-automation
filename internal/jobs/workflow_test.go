package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func workflowFixture() WorkflowSpec {
	kids := false
	return WorkflowSpec{Channel: "example", SourceID: "vod-123", SourceTitle: "Test VOD", Start: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC), URL: "https://media.example.test/video.mp4", Name: "example.mp4", AccountID: "account1", UploadTitle: "Test", MadeForKids: &kids}
}
func TestWorkflowAtomicRestartAndPrivateOnly(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "workflows.sqlite")
	s, e := Open(ctx, path)
	if e != nil {
		t.Fatal(e)
	}
	spec := workflowFixture()
	if e = s.AddYouTubeAccount(ctx, YouTubeAccount{ID: spec.AccountID, Label: "test", ChannelID: "UCsynthetic"}); e != nil {
		t.Fatal(e)
	}
	w, created, e := s.CreateWorkflow(ctx, spec)
	if e != nil || !created || w.DownloadState != Queued {
		t.Fatalf("create %+v %v %v", w, created, e)
	}
	again, created, e := s.CreateWorkflow(ctx, spec)
	if e != nil || created || again.ID != w.ID || again.DownloadJobID != w.DownloadJobID {
		t.Fatalf("dedup %+v %v %v", again, created, e)
	}
	conflict := spec
	conflict.Name = "other.mp4"
	if _, _, e = s.CreateWorkflow(ctx, conflict); !errors.Is(e, ErrConflict) {
		t.Fatalf("conflict %v", e)
	}
	if n, e := s.AdvanceWorkflows(ctx, true); e != nil || n != 0 {
		t.Fatalf("premature %d %v", n, e)
	}
	j, e := s.Claim(ctx, 30*time.Second)
	if e != nil || j.ID != w.DownloadJobID {
		t.Fatalf("claim %+v %v", j, e)
	}
	a, e := s.AddAsset(ctx, Asset{ID: j.ID, Name: "example.mp4", Filename: j.ID + ".mp4", Bytes: 123, SHA256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"})
	if e != nil {
		t.Fatal(e)
	}
	result, _ := json.Marshal(map[string]any{"asset": a})
	if e = s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, result, ""); e != nil {
		t.Fatal(e)
	}
	if e = s.Close(); e != nil {
		t.Fatal(e)
	}
	s, e = Open(ctx, path)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if n, e := s.AdvanceWorkflows(ctx, false); e != nil || n != 0 {
		t.Fatalf("disabled %d %v", n, e)
	}
	if e = s.SetPaused(ctx, true); e != nil {
		t.Fatal(e)
	}
	if n, e := s.AdvanceWorkflows(ctx, true); e != nil || n != 0 {
		t.Fatalf("paused advance %d %v", n, e)
	}
	if got, e := s.Workflow(ctx, w.ID); e != nil || got.UploadJobID != "" {
		t.Fatalf("paused workflow created upload %+v %v", got, e)
	}
	if e = s.SetPaused(ctx, false); e != nil {
		t.Fatal(e)
	}
	if n, e := s.AdvanceWorkflows(ctx, true); e != nil || n != 1 {
		t.Fatalf("advance %d %v", n, e)
	}
	if n, e := s.AdvanceWorkflows(ctx, true); e != nil || n != 0 {
		t.Fatalf("duplicate upload %d %v", n, e)
	}
	w, e = s.Workflow(ctx, w.ID)
	if e != nil || w.UploadState != Queued || w.UploadJobID == "" {
		t.Fatalf("state %+v %v", w, e)
	}
	upload, e := s.Get(ctx, w.UploadJobID)
	if e != nil {
		t.Fatal(e)
	}
	var payload map[string]any
	if e = json.Unmarshal(upload.Payload, &payload); e != nil || payload["privacy"] != "private" || payload["asset_id"] != w.DownloadJobID || payload["made_for_kids"] != false {
		t.Fatalf("upload %s %v", upload.Payload, e)
	}
	w, e = s.CancelWorkflow(ctx, w.ID)
	if e != nil || !w.Canceled || w.UploadState != Canceled {
		t.Fatalf("cancel %+v %v", w, e)
	}
	if _, e = s.Claim(ctx, 30*time.Second); !errors.Is(e, ErrNotFound) {
		t.Fatalf("canceled upload claimed %v", e)
	}
}
func TestWorkflowMissingAssetAndCanceledResume(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	spec := workflowFixture()
	w, _, e := s.CreateWorkflow(ctx, spec)
	if e != nil {
		t.Fatal(e)
	}
	j, e := s.Claim(ctx, 30*time.Second)
	if e != nil {
		t.Fatal(e)
	}
	if e = s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, json.RawMessage(`{"asset":{"id":"wrong"}}`), ""); e != nil {
		t.Fatal(e)
	}
	if n, e := s.AdvanceWorkflows(ctx, true); e != nil || n != 0 {
		t.Fatalf("bad result advanced %d %v", n, e)
	}
	w, e = s.Workflow(ctx, w.ID)
	if e != nil || w.Error == "" || w.UploadJobID != "" {
		t.Fatalf("missing review %+v %v", w, e)
	}
	spec.SourceID = "vod-456"
	spec.AccountID = ""
	spec.UploadTitle = ""
	spec.MadeForKids = nil
	w, _, e = s.CreateWorkflow(ctx, spec)
	if e != nil {
		t.Fatal(e)
	}
	j, e = s.Claim(ctx, 30*time.Second)
	if e != nil {
		t.Fatal(e)
	}
	if e = s.Finish(ctx, j.ID, j.LeaseToken, WaitingSpace, nil, "disk"); e != nil {
		t.Fatal(e)
	}
	if _, e = s.CancelWorkflow(ctx, w.ID); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Requeue(ctx, j.ID, WaitingSpace); !errors.Is(e, ErrConflict) {
		t.Fatalf("canceled requeue %v", e)
	}
}
