package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func TestWorkflowProfileQualityExactSnapshotAndRevision(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	ch, err := s.CreateChannel(ctx, "kick", "example")
	if err != nil {
		t.Fatal(err)
	}
	// A pre-quality saved profile has the default zero value after decoding.
	if _, err = s.db.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,?)", "workflow_profile_v1:"+ch.ID, `{"mode":"archive","revision":1}`); err != nil {
		t.Fatal(err)
	}
	old, err := s.WorkflowProfile(ctx, ch.Slug)
	if err != nil || old.Mode != "archive" || old.Revision != 1 || old.QualityHeight != 0 {
		t.Fatalf("legacy profile %+v %v", old, err)
	}
	old.QualityHeight = 720
	p, err := s.SetWorkflowProfile(ctx, ch.Slug, old)
	if err != nil || p.Revision != 2 || p.QualityHeight != 720 {
		t.Fatalf("saved profile %+v %v", p, err)
	}
	if _, err = s.SetWorkflowProfile(ctx, ch.Slug, old); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale quality edit: %v", err)
	}
	for _, invalid := range []WorkflowProfile{{Mode: "archive", Revision: 2, QualityHeight: -1}, {Mode: "archive", Revision: 2, QualityHeight: 16385}, {Mode: "off", Revision: 2, QualityHeight: 720}} {
		if _, err = s.SetWorkflowProfile(ctx, ch.Slug, invalid); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted invalid profile %+v: %v", invalid, err)
		}
	}
	spec := workflowFixture()
	spec.AccountID, spec.UploadTitle, spec.MadeForKids = "", "", nil
	spec.HLS, spec.URL, spec.Name = true, "https://media.example.test/finite.m3u8", "archive.ts"
	spec.ProfileRevision = p.Revision
	for _, height := range []int{0, 1080} {
		spec.QualityHeight = height
		if _, _, err = s.CreateWorkflow(ctx, spec); !errors.Is(err, ErrConflict) {
			t.Fatalf("accepted altered profile height %d: %v", height, err)
		}
	}
	spec.HLS, spec.QualityHeight = false, 0
	if _, _, err = s.CreateWorkflow(ctx, spec); !errors.Is(err, ErrConflict) {
		t.Fatalf("direct mode silently discarded saved preference: %v", err)
	}
	asset, err := s.AddAsset(ctx, Asset{ID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Name: "local.mp4", Filename: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.mp4", Bytes: 123, SHA256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"})
	if err != nil {
		t.Fatal(err)
	}
	local := spec
	local.LocalAssetID, local.URL, local.Name = asset.ID, "", asset.Name
	if _, _, err = s.CreateWorkflow(ctx, local); !errors.Is(err, ErrConflict) {
		t.Fatalf("local mode silently discarded saved preference: %v", err)
	}
	spec.HLS, spec.QualityHeight = true, 720
	w, created, err := s.CreateWorkflow(ctx, spec)
	if err != nil || !created || w.Spec.QualityHeight != 720 || w.Spec.ProfileRevision != 2 {
		t.Fatalf("exact workflow %+v %t %v", w, created, err)
	}
	job, err := s.Get(ctx, w.DownloadJobID)
	var payload struct {
		QualityHeight int `json:"quality_height"`
	}
	if err != nil || job.Kind != "media_hls_download" || json.Unmarshal(job.Payload, &payload) != nil || payload.QualityHeight != 720 {
		t.Fatalf("exact job payload %+v %v", job, err)
	}
	p.QualityHeight = 1080
	if p, err = s.SetWorkflowProfile(ctx, ch.Slug, p); err != nil || p.Revision != 3 {
		t.Fatalf("new profile %+v %v", p, err)
	}
	if replay, created, err := s.CreateWorkflow(ctx, spec); err != nil || created || replay.ID != w.ID || replay.Spec.QualityHeight != 720 {
		t.Fatalf("exact replay changed after profile edit %+v %t %v", replay, created, err)
	}
	spec.SourceID = "new-vod"
	spec.URL = "https://media.example.test/new.m3u8"
	if _, _, err = s.CreateWorkflow(ctx, spec); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale profile accepted for new source: %v", err)
	}
	spec.ProfileRevision, spec.QualityHeight = p.Revision, p.QualityHeight
	if next, created, err := s.CreateWorkflow(ctx, spec); err != nil || !created || next.Spec.QualityHeight != 1080 {
		t.Fatalf("new profile workflow %+v %t %v", next, created, err)
	}
}

func TestWorkflowProfileQualityPrivateAndOff(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	ch, err := s.CreateChannel(ctx, "kick", "example")
	if err != nil {
		t.Fatal(err)
	}
	account := YouTubeAccount{ID: "account1", Label: "test", ChannelID: "UCsynthetic"}
	if err := s.AddYouTubeAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	kids := false
	p, err := s.SetWorkflowProfile(ctx, ch.Slug, WorkflowProfile{Mode: "private_upload", AccountID: account.ID, MadeForKids: &kids, QualityHeight: 16384})
	if err != nil || p.Mode != "private_upload" || p.QualityHeight != 16384 || p.MadeForKids == nil || *p.MadeForKids {
		t.Fatalf("private profile %+v %v", p, err)
	}
	p, err = s.SetWorkflowProfile(ctx, ch.Slug, WorkflowProfile{Mode: "off", Revision: p.Revision})
	if err != nil || p.Revision != 2 || p.QualityHeight != 0 || p.AccountID != "" {
		t.Fatalf("off profile %+v %v", p, err)
	}
}
