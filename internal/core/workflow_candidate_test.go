package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/download"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
	"github.com/whiteexcellent/vod-automation/internal/youtube"
)

func candidateHTTP(t *testing.T, s *Server, ctx context.Context, spec jobs.WorkflowSpec, authorized bool, ref *jobs.WorkflowCandidateRef, want int) jobs.Workflow {
	t.Helper()
	in := workflowInput{WorkflowSpec: spec, Authorized: authorized}
	if ref != nil {
		in.CandidateID, _ = json.Marshal(ref.ID)
		in.CandidateRevision, _ = json.Marshal(ref.Revision)
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/api/v1/workflows", bytes.NewReader(raw)).WithContext(ctx)
	r.Header.Set("Content-Type", "application/json")
	if ref != nil {
		dataID, e := s.Store.DataID(ctx)
		if e != nil {
			t.Fatal(e)
		}
		r.Header.Set("X-VOD-Data-ID", dataID)
		r.Header.Set("X-VOD-Instance-ID", s.InstanceID)
	}
	rec := httptest.NewRecorder()
	s.createWorkflow(rec, r)
	if rec.Code != want {
		t.Fatalf("create status %d want %d: %s", rec.Code, want, rec.Body.String())
	}
	var result jobs.Workflow
	if want < 300 && json.Unmarshal(rec.Body.Bytes(), &result) != nil {
		t.Fatal("invalid workflow response")
	}
	return result
}

type candidateStreamResponse struct {
	Items []struct {
		chat.Stream
		Candidate *jobs.WorkflowCandidate `json:"workflow_candidate"`
	} `json:"items"`
}

func candidateStreamListing(t *testing.T, s *Server, ctx context.Context, slug string) candidateStreamResponse {
	t.Helper()
	rec := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/api/v1/streams?channel="+slug+"&limit=50", nil).WithContext(ctx)
	s.streams(rec, r)
	var result candidateStreamResponse
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &result) != nil {
		t.Fatalf("stream listing %d %s", rec.Code, rec.Body.String())
	}
	return result
}

func TestWorkflowCandidateSignedEndAndExplicitAttach(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	root := t.TempDir()
	store, err := jobs.Open(ctx, filepath.Join(root, "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if store != nil {
			_ = store.Close()
		}
	}()
	archive, err := chat.Open(ctx, filepath.Join(root, "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	reg, err := store.CreateChannel(ctx, "kick", "candidatefixture")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Store: store, Chat: archive, Bus: jobs.NewBus(), InstanceID: "candidate-fixture", Capabilities: map[string]Capability{"media_download": {Available: true}}}
	// A polling-only interval never authorizes a candidate. Use a separate
	// registration so the signed fixture retains its one-row assertions.
	pollReg, err := store.CreateChannel(ctx, "kick", "pollcandidate")
	if err != nil {
		t.Fatal(err)
	}
	pollReg, err = store.BindKickObservation(ctx, pollReg.ID, "44", pollReg.Slug, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	older := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Millisecond)
	poll := chat.Stream{Channel: pollReg.Slug, BroadcasterID: pollReg.BroadcasterID, Title: "Inferred", StartedAt: older, LastObserved: older.Add(time.Minute), ObservationStarted: older.Add(time.Minute)}
	if err = archive.ObserveStream(ctx, poll, true, ""); err != nil {
		t.Fatal(err)
	}
	poll.LastObserved, poll.ObservationStarted = older.Add(time.Hour), older.Add(time.Hour)
	if err = archive.ObserveStream(ctx, poll, false, ""); err != nil {
		t.Fatal(err)
	}
	if rows := candidateStreamListing(t, s, ctx, pollReg.Slug).Items; len(rows) != 1 || rows[0].Candidate != nil {
		t.Fatalf("poll invented candidate %+v", rows)
	}
	observed := p0E2ESignedEnd(t, ctx, s, reg.Slug)
	rows := candidateStreamListing(t, s, ctx, reg.Slug).Items
	if len(rows) != 1 || rows[0].Candidate == nil {
		t.Fatalf("wrong candidate listing %+v", rows)
	}
	c := *rows[0].Candidate
	if c.State != jobs.WorkflowCandidateWaiting || c.Revision != 1 || c.WorkflowID != "" || c.ChannelID != reg.ID || c.BroadcasterID != observed.BroadcasterID || !c.Start.Equal(observed.StartedAt) || !c.End.Equal(*observed.EndedAt) || rows[0].VODStatus != "unverified" {
		t.Fatalf("waiting evidence %+v", c)
	}
	if rows, _, e := store.Workflows(ctx, "", 10); e != nil || len(rows) != 0 {
		t.Fatalf("event created workflow %+v %v", rows, e)
	}
	if _, e := store.Claim(ctx, time.Minute); !errors.Is(e, jobs.ErrNotFound) {
		t.Fatalf("event queued work %v", e)
	}
	if err = store.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = jobs.Open(ctx, filepath.Join(root, "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	s.Store = store
	if got := candidateStreamListing(t, s, ctx, reg.Slug).Items[0].Candidate; got == nil || *got != c {
		t.Fatalf("candidate not durable %+v", got)
	}
	spec := jobs.WorkflowSpec{Channel: reg.Slug, SourceID: "operator-source", SourceTitle: "Synthetic", Start: c.Start, End: c.End, StreamBroadcasterID: c.BroadcasterID, URL: "https://media.example.test/candidate.mp4", Name: "candidate.mp4"}
	ref := jobs.WorkflowCandidateRef{ID: c.ID, Revision: c.Revision}
	// Exact candidate mutations require the same scope the UI captured from
	// health/listing; a missing or stale instance is not authorization.
	in := workflowInput{WorkflowSpec: spec, Authorized: true}
	in.CandidateID, _ = json.Marshal(ref.ID)
	in.CandidateRevision, _ = json.Marshal(ref.Revision)
	body, _ := json.Marshal(in)
	dataID, err := store.DataID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, scope := range [][2]string{{"", s.InstanceID}, {dataID, ""}, {dataID, "stale-instance"}, {strings.Repeat("f", 32), s.InstanceID}} {
		req := httptest.NewRequest("POST", "/api/v1/workflows", bytes.NewReader(body)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		if scope[0] != "" {
			req.Header.Set("X-VOD-Data-ID", scope[0])
		}
		if scope[1] != "" {
			req.Header.Set("X-VOD-Instance-ID", scope[1])
		}
		rec := httptest.NewRecorder()
		s.createWorkflow(rec, req)
		if rec.Code != 409 {
			t.Fatalf("stale candidate request scope accepted: %d", rec.Code)
		}
	}
	candidateHTTP(t, s, ctx, spec, false, &ref, 400)
	stale := ref
	stale.Revision = 2
	candidateHTTP(t, s, ctx, spec, true, &stale, 409)
	other := spec
	other.End = other.End.Add(time.Nanosecond)
	candidateHTTP(t, s, ctx, other, true, &ref, 409)
	other = spec
	other.StreamBroadcasterID = "9007199254740994"
	candidateHTTP(t, s, ctx, other, true, &ref, 409)
	other = spec
	other.Channel = pollReg.Slug
	candidateHTTP(t, s, ctx, other, true, &ref, 409)
	other = spec
	other.URL = ""
	candidateHTTP(t, s, ctx, other, true, &ref, 400)
	// A half-specified or null CAS is malformed, never a legacy request.
	encodedID, _ := json.Marshal(ref.ID)
	for _, in := range []workflowInput{
		{WorkflowSpec: spec, Authorized: true, CandidateID: encodedID},
		{WorkflowSpec: spec, Authorized: true, CandidateID: json.RawMessage("null"), CandidateRevision: json.RawMessage("null")},
		{WorkflowSpec: spec, Authorized: true, CandidateID: encodedID, CandidateRevision: json.RawMessage("1.5")},
	} {
		raw, _ := json.Marshal(in)
		req := httptest.NewRequest("POST", "/api/v1/workflows", bytes.NewReader(raw)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.createWorkflow(rec, req)
		if rec.Code != 400 {
			t.Fatalf("malformed candidate accepted: %d", rec.Code)
		}
	}
	w := candidateHTTP(t, s, ctx, spec, true, &ref, 201)
	if got := candidateStreamListing(t, s, ctx, reg.Slug).Items[0].Candidate; got == nil || got.State != jobs.WorkflowCandidateAttached || got.Revision != 2 || got.WorkflowID != w.ID {
		t.Fatalf("attachment receipt %+v", got)
	}
	if _, e := store.Claim(ctx, time.Minute); !errors.Is(e, jobs.ErrNotFound) {
		t.Fatalf("paused attach dispatched %v", e)
	}
	s.Capabilities["media_download"] = Capability{Available: false}
	if replay := candidateHTTP(t, s, ctx, spec, true, &ref, 200); replay.ID != w.ID {
		t.Fatal("exact attach replay changed workflow")
	}
	if replay := candidateHTTP(t, s, ctx, spec, true, nil, 200); replay.ID != w.ID {
		t.Fatal("legacy replay changed workflow")
	}
	other = spec
	other.SourceID, other.URL = "alias", "https://media.example.test/alias.mp4"
	candidateHTTP(t, s, ctx, other, true, &ref, 409)
	// A later signed conflict cannot erase the receipt or allow an effect.
	conflictCandidateEvidence(t, ctx, archive, reg.Slug, c, "candidate-conflicting-end")
	if got := candidateStreamListing(t, s, ctx, reg.Slug).Items[0].Candidate; got == nil || got.State != jobs.WorkflowCandidateReview || got.WorkflowID != w.ID {
		t.Fatalf("conflict not exposed as review %+v", got)
	}
	if err = store.SetPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
	j, err := store.Claim(ctx, time.Minute)
	if err != nil || j.ID != w.DownloadJobID {
		t.Fatalf("claim %+v %v", j, err)
	}
	if e := VerifyWorkflowJob(ctx, store, archive, j); !errors.Is(e, jobs.ErrConflict) {
		t.Fatalf("resume preflight accepted conflict %v", e)
	}
	out := GuardWorkflowStream(store, archive, func(context.Context, jobs.Job, func(int) error) jobs.Outcome {
		t.Fatal("conflicting association reached effect")
		return jobs.Outcome{}
	})(ctx, j, func(int) error { return nil })
	if out.State != jobs.NeedsReview {
		t.Fatalf("guard %+v", out)
	}
}

func conflictCandidateEvidence(t *testing.T, ctx context.Context, archive *chat.Store, slug string, c jobs.WorkflowCandidate, id string) {
	t.Helper()
	end := c.End.Add(time.Second)
	conflict := chat.Stream{Channel: slug, BroadcasterID: c.BroadcasterID, Title: "Synthetic", StartedAt: c.Start, EndedAt: &end, EndSource: "signed_webhook", LastObserved: time.Now().UTC()}
	if err := archive.ObserveStream(ctx, conflict, false, id); !errors.Is(err, chat.ErrConflict) {
		t.Fatalf("conflict fixture %v", err)
	}
}

func TestWorkflowCandidateResumeAssociationFence(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	root := t.TempDir()
	dbPath := filepath.Join(root, "jobs.sqlite")
	store, err := jobs.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	archive, err := chat.Open(ctx, filepath.Join(root, "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	lib, err := assets.Open(filepath.Join(root, "assets"), store, 0, 4*assets.MiB)
	if err != nil {
		t.Fatal(err)
	}
	defer lib.Close()
	reg, err := store.CreateChannel(ctx, "kick", "candidate-resume")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Store: store, Library: lib, Chat: archive, Bus: jobs.NewBus(), InstanceID: "candidate-resume", Capabilities: map[string]Capability{"media_download": {Available: true}}}
	observed := p0E2ESignedEnd(t, ctx, s, reg.Slug)
	c, err := store.WorkflowCandidateByInterval(ctx, reg.ID, observed.BroadcasterID, observed.StartedAt, *observed.EndedAt)
	if err != nil {
		t.Fatal(err)
	}
	spec := jobs.WorkflowSpec{Channel: reg.Slug, SourceID: "resume-source", SourceTitle: "Synthetic", Start: c.Start, End: c.End, StreamBroadcasterID: c.BroadcasterID, URL: "https://media.example.test/resume.mp4", Name: "resume.mp4"}
	w := candidateHTTP(t, s, ctx, spec, true, &jobs.WorkflowCandidateRef{ID: c.ID, Revision: c.Revision}, 201)
	j, err := store.Claim(ctx, time.Minute)
	if err != nil || j.ID != w.DownloadJobID {
		t.Fatalf("claim %+v %v", j, err)
	}
	f := &coreDownloadFixture{store: store, library: lib, job: j}
	if err = json.Unmarshal(j.Payload, &f.payload); err != nil {
		t.Fatal(err)
	}
	f.finish(t, jobs.NeedsReview, nil)
	f.writeReceipt(t, download.CheckpointReady, false)
	db, err := sql.Open("sqlite", filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	key := "workflow_candidate_v1:" + c.ID
	attached, err := store.WorkflowCandidateByInterval(ctx, reg.ID, c.BroadcasterID, c.Start, c.End)
	if err != nil {
		t.Fatal(err)
	}
	write := func(v jobs.WorkflowCandidate) {
		t.Helper()
		raw, e := json.Marshal(v)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = db.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", key, string(raw)); e != nil {
			t.Fatal(e)
		}
	}
	resume := func(want int) {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/v1/jobs/"+j.ID+"/resume", nil).WithContext(ctx)
		req.SetPathValue("id", j.ID)
		rec := httptest.NewRecorder()
		s.resumeJob(rec, req)
		if rec.Code != want {
			t.Fatalf("resume status %d want %d: %s", rec.Code, want, rec.Body.String())
		}
	}
	wrong := attached
	wrong.WorkflowID = strings.Repeat("a", 32)
	stale := attached
	stale.Revision++
	for _, bad := range []jobs.WorkflowCandidate{c, wrong, stale} {
		write(bad)
		resume(409)
	}
	if _, err = db.ExecContext(ctx, "DELETE FROM settings WHERE key=?", key); err != nil {
		t.Fatal(err)
	}
	resume(409)
	if got, e := store.Get(ctx, j.ID); e != nil || got.State != jobs.NeedsReview || got.Attempts != f.job.Attempts {
		t.Fatalf("denied resume mutated job %+v %v", got, e)
	}
	requireNoAsset(t, f)
	write(attached)
	resume(200)
	j, err = store.Claim(ctx, time.Minute)
	if err != nil || j.ID != w.DownloadJobID || !j.DownloadResumeRequired {
		t.Fatalf("same-job claim %+v %v", j, err)
	}
	// The initial claim and candidate are valid. Drift at the progress
	// callback must stop publication of the ready receipt without any GET.
	probes := 0
	out := GuardWorkflowStream(store, archive, func(cctx context.Context, job jobs.Job, progress func(int) error) jobs.Outcome {
		return (MediaJobs{Library: lib}).runDownload(cctx, job, progress, func(context.Context, string) (media.MediaInfo, error) {
			probes++
			return media.MediaInfo{}, errors.New("unexpected probe")
		})
	})(ctx, j, func(n int) error {
		write(wrong)
		return store.Progress(ctx, j.ID, j.LeaseToken, n)
	})
	if out.State != jobs.NeedsReview || !out.RequireCheckpoint || out.Retry != nil || probes != 0 {
		t.Fatalf("late association guard %+v probes=%d", out, probes)
	}
	requireNoAsset(t, f)
	if _, err = os.Stat(f.req(t).Destination); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("guard allowed publication: %v", err)
	}
	// Simulate an earlier successful local publication with no registered
	// asset. A later review must recheck after the potentially slow probe.
	f.job = j
	f.finish(t, jobs.NeedsReview, nil)
	write(attached)
	f.writeReceipt(t, download.CheckpointPublished, false)
	s.ReconcileDownload = NewDownloadReconciler(lib, func(ctx context.Context, path string) (media.MediaInfo, error) {
		write(wrong)
		return fixtureProbe(ctx, path)
	})
	resume(409)
	requireNoAsset(t, f)
	if proof, e := download.InspectCheckpoint(ctx, f.req(t), false); e != nil || proof.State != download.CheckpointPublished {
		t.Fatalf("denied reconciliation lost publication evidence: %+v %v", proof, e)
	}
	write(attached)
	s.ReconcileDownload = NewDownloadReconciler(lib, fixtureProbe)
	resume(200)
	if got, e := store.Get(ctx, j.ID); e != nil || got.State != jobs.Succeeded {
		t.Fatalf("exact review did not reconcile: %+v %v", got, e)
	}
}

func TestWorkflowCandidateStaleSignedEvidenceBlocksAttach(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	root := t.TempDir()
	store, err := jobs.Open(ctx, filepath.Join(root, "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	archive, err := chat.Open(ctx, filepath.Join(root, "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	reg, err := store.CreateChannel(ctx, "kick", "stale-candidate")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Store: store, Chat: archive, Bus: jobs.NewBus(), InstanceID: "candidate-stale", Capabilities: map[string]Capability{"media_download": {Available: true}}}
	observed := p0E2ESignedEnd(t, ctx, s, reg.Slug)
	c, err := store.WorkflowCandidateByInterval(ctx, reg.ID, observed.BroadcasterID, observed.StartedAt, *observed.EndedAt)
	if err != nil {
		t.Fatal(err)
	}
	conflictCandidateEvidence(t, ctx, archive, reg.Slug, c, "stale-candidate-conflict")
	if got := candidateStreamListing(t, s, ctx, reg.Slug).Items[0].Candidate; got == nil || got.State != jobs.WorkflowCandidateReview || got.WorkflowID != "" {
		t.Fatalf("review state %+v", got)
	}
	spec := jobs.WorkflowSpec{Channel: reg.Slug, SourceID: "stale-source", SourceTitle: "Synthetic", Start: c.Start, End: c.End, StreamBroadcasterID: c.BroadcasterID, URL: "https://media.example.test/stale.mp4", Name: "stale.mp4"}
	ref := jobs.WorkflowCandidateRef{ID: c.ID, Revision: 1}
	candidateHTTP(t, s, ctx, spec, true, &ref, 409)
	candidateHTTP(t, s, ctx, spec, true, nil, 409)
	if items, _, e := store.Workflows(ctx, "", 10); e != nil || len(items) != 0 {
		t.Fatalf("stale evidence created workflow %+v %v", items, e)
	}
	if _, e := store.Claim(ctx, time.Minute); !errors.Is(e, jobs.ErrNotFound) {
		t.Fatalf("stale evidence queued work %v", e)
	}
}

func TestWorkflowCandidateLateSignedConflictBlocksUploadChunk(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	m := newYouTubeTestManager(t)
	a := effectMockAccount(t, m)
	archive, err := chat.Open(ctx, filepath.Join(t.TempDir(), "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	reg, err := m.store.CreateChannel(ctx, "kick", "latecandidate")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Store: m.store, Chat: archive, Bus: jobs.NewBus(), YouTube: m, Library: m.library, InstanceID: "candidate-late", Capabilities: map[string]Capability{"media_verify_import": {Available: true}, "youtube_upload": {Available: true}}}
	observed := p0E2ESignedEnd(t, ctx, s, reg.Slug)
	c, err := m.store.WorkflowCandidateByInterval(ctx, reg.ID, observed.BroadcasterID, observed.StartedAt, *observed.EndedAt)
	if err != nil {
		t.Fatal(err)
	}
	posts, puts := 0, 0
	const session = "https://www.googleapis.com/upload/youtube/v3/videos?upload_id=late-candidate"
	m.httpClient = &http.Client{Transport: studioMockTransport(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			defer r.Body.Close()
		}
		if r.URL.Host != "www.googleapis.com" || r.Header.Get("Authorization") != "Bearer fixture-access" {
			t.Fatal("unexpected provider mock request")
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/channels":
			return effectResponse(r, fmt.Sprintf(`{"items":[{"id":%q}]}`, a.ChannelID), 200), nil
		case r.Method == http.MethodPost && r.URL.Path == "/upload/youtube/v3/videos":
			posts++
			conflictCandidateEvidence(t, ctx, archive, reg.Slug, c, "late-candidate-conflict")
			res := effectResponse(r, "", 200)
			res.Header.Set("Location", session)
			return res, nil
		case r.Method == http.MethodPut:
			puts++
			t.Fatal("media PUT reached provider after signed evidence conflict")
		default:
			t.Fatalf("unexpected provider request %s %s", r.Method, r.URL.Path)
		}
		return nil, errors.New("unexpected mock call")
	})}
	if _, err = m.Verify(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	data := []byte("synthetic imported source for late effect test")
	asset, err := m.library.Import(ctx, "late.mp4", int64(len(data)), bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	kids := false
	spec := jobs.WorkflowSpec{Channel: reg.Slug, SourceID: "late-source", SourceTitle: "Synthetic", Start: c.Start, End: c.End, StreamBroadcasterID: c.BroadcasterID, LocalAssetID: asset.ID, Name: asset.Name, AccountID: a.ID, MadeForKids: &kids}
	ref := jobs.WorkflowCandidateRef{ID: c.ID, Revision: 1}
	w := candidateHTTP(t, s, ctx, spec, true, &ref, 201)
	j, err := m.store.Claim(ctx, time.Minute)
	if err != nil || j.ID != w.DownloadJobID {
		t.Fatalf("claim %+v %v", j, err)
	}
	out := verifyLocalVideo(ctx, m.library, j, func(n int) error { return m.store.Progress(ctx, j.ID, j.LeaseToken, n) }, func(context.Context, string) (media.MediaInfo, error) {
		return media.MediaInfo{SizeBytes: asset.Bytes, DurationSeconds: 1, Streams: []media.Stream{{Type: "video", Width: 1280, Height: 720}}}, nil
	})
	if out.State != jobs.Succeeded {
		t.Fatalf("verify %+v", out)
	}
	if err = m.store.Finish(ctx, j.ID, j.LeaseToken, out.State, out.Result, out.Message); err != nil {
		t.Fatal(err)
	}
	if n, e := m.store.AdvanceWorkflows(ctx, true); e != nil || n != 1 {
		t.Fatalf("advance %d %v", n, e)
	}
	u, err := m.store.Claim(ctx, time.Minute)
	if err != nil || u.Kind != "youtube_upload" {
		t.Fatalf("claim upload %+v %v", u, err)
	}
	out = GuardWorkflowStream(m.store, archive, m.Handlers()["youtube_upload"])(ctx, u, func(n int) error { return m.store.Progress(ctx, u.ID, u.LeaseToken, n) })
	if out.State != jobs.NeedsReview || posts != 1 || puts != 0 {
		t.Fatalf("late guard %+v posts=%d puts=%d", out, posts, puts)
	}
	cp, err := m.checkpoint(a.ID, u.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := cp.Load(ctx, u.ID)
	if err != nil || saved.SessionURL != session || saved.SourceSHA256 != asset.SHA256 || saved.Video.ID != "" || saved.Offset != 0 {
		t.Fatalf("known session not retained: %v", err)
	}
	if err = m.store.Finish(ctx, u.ID, u.LeaseToken, out.State, out.Result, out.Message); err != nil {
		t.Fatal(err)
	}
	if n, e := m.store.AdvanceWorkflows(ctx, true); e != nil || n != 0 {
		t.Fatalf("duplicate upload %d %v", n, e)
	}
}

func TestWorkflowCandidateCorePrivacyDriftAtFinalThumbnailRead(t *testing.T) {
	ctx := context.Background()
	f := newThumbnailRecoveryFixture(t)
	j := f.claim(t, f.review(t, f.result(recoveryVideoID, f.account.ChannelID, "thumbnail", false), false, false))
	reads, writes := 0, 0
	f.m.httpClient = &http.Client{Transport: studioMockTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "www.googleapis.com" || r.Header.Get("Authorization") != "Bearer fixture-access" {
			t.Fatal("unexpected mock endpoint")
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/channels":
			return effectResponse(r, fmt.Sprintf(`{"items":[{"id":%q}]}`, f.account.ChannelID), 200), nil
		case r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/videos":
			reads++
			privacy := "private"
			if reads == 2 {
				privacy = "public"
			}
			return effectResponse(r, fmt.Sprintf(`{"items":[{"id":%q,"snippet":{"channelId":%q},"status":{"privacyStatus":%q}}]}`, recoveryVideoID, f.account.ChannelID, privacy), 200), nil
		case r.Method == http.MethodPost && r.URL.Path == "/upload/youtube/v3/thumbnails/set":
			writes++
			t.Fatal("thumbnail mutation reached provider after privacy drift")
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		return nil, errors.New("unexpected mock request")
	})}
	out := f.m.upload(ctx, j, func(n int) error { return f.m.store.Progress(ctx, j.ID, j.LeaseToken, n) })
	if out.State != jobs.NeedsReview || reads != 2 || writes != 0 || !strings.Contains(string(out.Result), recoveryVideoID) || !strings.Contains(string(out.Result), `"review_stage":"thumbnail"`) {
		t.Fatalf("privacy drift %+v reads=%d writes=%d", out, reads, writes)
	}
	final := f.finish(t, j, out)
	if final.State != jobs.NeedsReview {
		t.Fatal("privacy drift lost review state")
	}
	cp, err := f.m.checkpoint(f.account.ID, j.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := cp.Load(ctx, j.ID)
	if err != nil || saved.Video.ID != recoveryVideoID || saved.SessionURL != "" || saved.Video.Status.Privacy != youtube.Private {
		t.Fatalf("known upload identity lost %v", err)
	}
}
