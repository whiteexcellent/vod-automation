package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestP0ImportedWorkflowUsesExistingVerifiedAssetAndOnePrivateUpload(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := jobs.Open(ctx, filepath.Join(root, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	l, err := assets.Open(filepath.Join(root, "media"), s, 0, assets.MiB)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	data := []byte("synthetic fixture video")
	a, err := l.Import(ctx, "import.mp4", int64(len(data)), bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	reg, err := s.CreateChannel(ctx, "kick", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	account := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if err = s.AddYouTubeAccount(ctx, jobs.YouTubeAccount{ID: account, Label: "Fixture", ChannelID: "UCfixture"}); err != nil {
		t.Fatal(err)
	}
	kids := false
	now := time.Now().UTC()
	p := jobs.WorkflowSpec{Channel: reg.Slug, SourceID: "source-1", SourceTitle: "Fixture", Start: now.Add(-2 * time.Hour), End: now.Add(-time.Hour), LocalAssetID: a.ID, Name: a.Name, AccountID: account, UploadTitle: "Fixture", MadeForKids: &kids}
	w, created, err := s.CreateWorkflow(ctx, p)
	if err != nil || !created {
		t.Fatalf("workflow %+v %v", w, err)
	}
	if again, newJob, e := s.CreateWorkflow(ctx, p); e != nil || newJob || again.ID != w.ID {
		t.Fatalf("replay %+v %t %v", again, newJob, e)
	}
	p.SourceID = "alias"
	if _, _, e := s.CreateWorkflow(ctx, p); e != jobs.ErrConflict {
		t.Fatalf("duplicate asset association: %v", e)
	}
	j, err := s.Claim(ctx, time.Minute)
	if err != nil || j.Kind != "media_verify_import" || j.ID != w.DownloadJobID {
		t.Fatalf("claim %+v %v", j, err)
	}
	if n, e := s.AdvanceWorkflows(ctx, true); e != nil || n != 0 {
		t.Fatalf("premature upload %d %v", n, e)
	}
	probe := func(_ context.Context, path string) (media.MediaInfo, error) {
		if filepath.Base(path) != a.Filename {
			t.Fatal("wrong asset")
		}
		return media.MediaInfo{SizeBytes: a.Bytes, DurationSeconds: 12, Streams: []media.Stream{{Type: "video", Width: 1280, Height: 720}}}, nil
	}
	out := verifyLocalVideo(ctx, l, j, func(n int) error { return s.Progress(ctx, j.ID, j.LeaseToken, n) }, probe)
	if out.State != jobs.Succeeded {
		t.Fatalf("verify %+v", out)
	}
	if err = s.Finish(ctx, j.ID, j.LeaseToken, out.State, out.Result, out.Message); err != nil {
		t.Fatal(err)
	}
	if n, e := s.AdvanceWorkflows(ctx, true); e != nil || n != 1 {
		t.Fatalf("advance %d %v", n, e)
	}
	if n, e := s.AdvanceWorkflows(ctx, true); e != nil || n != 0 {
		t.Fatalf("duplicate upload %d %v", n, e)
	}
	u, err := s.Claim(ctx, time.Minute)
	if err != nil || u.Kind != "youtube_upload" || len(u.DependsOn) != 1 || u.DependsOn[0] != j.ID || u.ChannelID != reg.ID {
		t.Fatalf("upload %+v %v", u, err)
	}
	var upload uploadPayload
	if err = json.Unmarshal(u.Payload, &upload); err != nil || upload.AssetID != a.ID || upload.Privacy != "private" {
		t.Fatalf("payload %+v %v", upload, err)
	}
	items, _, err := s.Assets(ctx, "", 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("unexpected duplicate media %+v %v", items, err)
	}
	if err = l.Root.WriteFile(a.Filename, bytes.Repeat([]byte("x"), len(data)), 0600); err != nil {
		t.Fatal(err)
	}
	if out = verifyLocalVideo(ctx, l, j, func(int) error { return nil }, func(context.Context, string) (media.MediaInfo, error) {
		t.Fatal("tampered asset reached probe")
		return media.MediaInfo{}, nil
	}); out.State != jobs.NeedsReview {
		t.Fatalf("changed file %+v", out)
	}
}

func TestP0ImportedWorkflowHTTPRejectsMixedAndWrongType(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := jobs.Open(ctx, filepath.Join(root, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	l, err := assets.Open(filepath.Join(root, "media"), s, 0, assets.MiB)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	a, err := l.Import(ctx, "fixture.mp4", 3, bytes.NewReader([]byte("abc")))
	if err != nil {
		t.Fatal(err)
	}
	img, err := l.Import(ctx, "cover.png", 3, bytes.NewReader([]byte("abc")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.CreateChannel(ctx, "kick", "fixture"); err != nil {
		t.Fatal(err)
	}
	server := &Server{Store: s, Bus: jobs.NewBus(), Capabilities: map[string]Capability{"media_verify_import": {Available: true}}}
	now := time.Now().UTC()
	p := jobs.WorkflowSpec{Channel: "fixture", SourceID: "local", SourceTitle: "Test", Start: now.Add(-2 * time.Hour), End: now.Add(-time.Hour), Name: a.Name, LocalAssetID: a.ID}
	call := func(p jobs.WorkflowSpec, authorized bool, code int) {
		t.Helper()
		b, _ := json.Marshal(workflowInput{WorkflowSpec: p, Authorized: authorized})
		r := httptest.NewRequest("POST", "/api/v1/workflows", bytes.NewReader(b))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.createWorkflow(w, r)
		if w.Code != code {
			t.Fatalf("status %d expected %d %s", w.Code, code, w.Body.String())
		}
	}
	call(p, false, 400)
	mixed := p
	mixed.URL = "https://example.com/test.mp4"
	call(mixed, true, 400)
	bad := p
	bad.LocalAssetID = img.ID
	bad.Name = img.Name
	call(bad, true, 400)
	// A settled derivative is valid catalog media, but cannot be relabeled as
	// an original VOD either through HTTP or directly through the Store CAS.
	for _, producer := range []string{"media_export", "multitrack_preview", "composition_export"} {
		created, _, e := s.Create(ctx, jobs.Request{Kind: producer, Key: "fixture-" + producer, Payload: json.RawMessage(`{}`)})
		if e != nil {
			t.Fatalf("register derivative from %s: %v", producer, e)
		}
		j, e := s.Claim(ctx, time.Minute)
		if e != nil || j.ID != created.ID {
			t.Fatalf("claim fixture %s: %v", producer, e)
		}
		derivative, e := s.AddAssetForJob(ctx, j.ID, j.LeaseToken, jobs.Asset{ID: j.ID, Name: "derived.mp4", Filename: j.ID + ".mp4", Bytes: 3, SHA256: coreFixtureDigest([]byte("abc"))})
		if e != nil {
			t.Fatalf("register derivative from %s: %v", producer, e)
		}
		if e = s.Finish(ctx, j.ID, j.LeaseToken, jobs.Succeeded, nil, "fixture"); e != nil {
			t.Fatal(e)
		}
		denied := p
		denied.SourceID = "derived-" + producer
		denied.LocalAssetID, denied.Name = derivative.ID, derivative.Name
		call(denied, true, 400)
		if _, _, e = s.CreateWorkflow(ctx, denied); !errors.Is(e, jobs.ErrConflict) {
			t.Fatalf("transaction admitted %s as a source: %v", producer, e)
		}
	}
	call(p, true, 201)
	call(p, true, 200)
	if err = os.Remove(filepath.Join(l.Path, a.Filename)); err != nil {
		t.Fatal(err)
	}
	call(p, true, 200) // identity replay, not a new upload or verification
}
