package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/composition"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

// Child process is deliberately stopped after a durable section receipt, not
// at a mock callback that returns gracefully. No provider or real user data.
func TestFullRenderCrashChild(t *testing.T) {
	dir := os.Getenv("VOD_FULL_RENDER_CRASH_FIXTURE")
	if dir == "" {
		t.Skip("isolated helper")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	s, err := jobs.Open(ctx, filepath.Join(dir, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	l, err := assets.Open(filepath.Join(dir, "media"), s, 0, 128*assets.MiB)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	j, err := s.Claim(ctx, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		tick := time.NewTicker(500 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				_, _ = s.Heartbeat(ctx, j.ID, j.LeaseToken, 3*time.Second)
			}
		}
	}()
	m := MultitrackJobs{Library: l}
	out := m.RenderFull(ctx, j, func(percent int) error {
		if os.Getenv("VOD_FULL_RENDER_CRASH_PHASE") == "first" && percent < 96 {
			return nil
		}
		if os.Getenv("VOD_FULL_RENDER_CRASH_PHASE") == "final" && percent < 96 {
			return nil
		}
		if e := os.WriteFile(filepath.Join(dir, "section.ready"), []byte(j.ID), 0600); e != nil {
			return e
		}
		<-ctx.Done()
		return ctx.Err()
	})
	t.Fatalf("child expected external termination, outcome %s: %s", out.State, out.Message)
}

// Interrupt an actual FFmpeg encoder before its first section receipt.
// The old scratch remains untrusted and must not be adopted or deleted.
func TestFullRenderFirstSectionEncoderCrash(t *testing.T) {
	if os.Getenv("VOD_COMPOSITION_FFMPEG_TEST") != "1" {
		t.Skip("set VOD_COMPOSITION_FFMPEG_TEST=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	dir := t.TempDir()
	s, e := jobs.Open(ctx, filepath.Join(dir, "studio.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	l, e := assets.Open(filepath.Join(dir, "media"), s, 0, 128*assets.MiB)
	if e != nil {
		t.Fatal(e)
	}
	defer l.Close()
	src := filepath.Join(dir, "source.mp4")
	if b, e := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=s=320x180:r=60", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-t", "60", "-c:v", "libx264", "-preset", "ultrafast", "-threads", "1", "-pix_fmt", "yuv420p", "-c:a", "aac", src).CombinedOutput(); e != nil {
		t.Fatalf("fixture %v %s", e, b)
	}
	f, e := os.Open(src)
	if e != nil {
		t.Fatal(e)
	}
	st, e := f.Stat()
	if e != nil {
		f.Close()
		t.Fatal(e)
	}
	a, e := l.Import(ctx, "source.mp4", st.Size(), f)
	f.Close()
	if e != nil {
		t.Fatal(e)
	}
	d := composition.MultitrackDocument{Version: 3, Canvas: composition.Canvas{Width: 320, Height: 180}, FPS: 60, DurationMS: 60000, Tracks: []composition.MultitrackTrack{{ID: "v", Kind: "video", Layers: []composition.MultitrackLayer{{ID: "l", AssetID: a.ID, DurationMS: 60000, Width: 320, Height: 180}}}}}
	raw, _ := json.Marshal(d)
	wrapped, _ := json.Marshal(multitrackProject{Kind: multitrackLongProjectKind, Document: raw})
	p, e := s.CreateProject(ctx, "first encoder recovery", wrapped)
	if e != nil {
		t.Fatal(e)
	}
	payload, _ := json.Marshal(fullRenderPayload{Document: raw, Name: p.Name, ProjectID: p.ID, ProjectRevision: p.Revision, Sources: []fullRenderSourcePin{{AssetID: a.ID, SHA256: a.SHA256, Bytes: a.Bytes}}})
	key, e := fullRenderJobKey(payload)
	if e != nil {
		t.Fatal(e)
	}
	j, _, e := s.Create(ctx, jobs.Request{Kind: FullRenderKind, Key: key, Payload: payload})
	if e != nil {
		t.Fatal(e)
	}
	bin, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	child := exec.CommandContext(ctx, bin, "-test.run=^TestFullRenderCrashChild$", "-test.v")
	child.Env = append(os.Environ(), "VOD_FULL_RENDER_CRASH_FIXTURE="+dir, "VOD_FULL_RENDER_CRASH_PHASE=first")
	log, e := os.Create(filepath.Join(dir, "first-child.log"))
	if e != nil {
		t.Fatal(e)
	}
	defer log.Close()
	child.Stdout = log
	child.Stderr = log
	if e = child.Start(); e != nil {
		t.Fatal(e)
	}
	done := make(chan error, 1)
	go func() { done <- child.Wait() }()
	defer child.Process.Kill()
	work := filepath.Join(l.Path, j.ID+fullRenderWorkSuffix)
	var scratch string
	for {
		files, _ := filepath.Glob(filepath.Join(work, ".vod-multitrack-*", "output.mp4"))
		for _, candidate := range files {
			if st, e := os.Stat(candidate); e == nil && st.Size() > 0 {
				scratch = candidate
				break
			}
		}
		if scratch != "" {
			break
		}
		select {
		case e := <-done:
			b, _ := os.ReadFile(log.Name())
			t.Fatalf("child ended before encoder fault: %v %s", e, b)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(15 * time.Millisecond):
		}
	}
	if e = child.Process.Kill(); e != nil {
		t.Fatal(e)
	}
	<-done
	cp, e := s.GetRenderCheckpoint(ctx, j.ID)
	if e != nil || len(cp.Sections) != 0 || cp.Final != nil {
		t.Fatalf("unexpected first proof %+v %v", cp, e)
	}
	if _, e = os.Stat(filepath.Join(work, fullRenderFirstIntent)); e != nil {
		t.Fatal(e)
	}
	for {
		n, e := s.RecoverExpired(ctx)
		if e != nil {
			t.Fatal(e)
		}
		if n == 1 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
	snapshot, e := s.Get(ctx, j.ID)
	if e != nil || snapshot.State != jobs.NeedsReview {
		t.Fatalf("review %+v %v", snapshot, e)
	}
	// Retained scratch is never trusted; even a fake old output is not reused.
	partial, e := os.Stat(scratch)
	if e != nil {
		t.Fatal(e)
	}
	m := MultitrackJobs{Library: l}
	if _, e = m.ResumeFullRender(ctx, snapshot); e != nil {
		t.Fatal(e)
	}
	claim, e := s.Claim(ctx, time.Minute)
	if e != nil {
		t.Fatal(e)
	}
	started := time.Now()
	out := m.RenderFull(ctx, claim, func(int) error { return nil })
	if out.State != jobs.Succeeded {
		t.Fatalf("restart %s %s", out.State, out.Message)
	}
	if e = s.Finish(ctx, j.ID, claim.LeaseToken, out.State, out.Result, out.Message); e != nil {
		t.Fatal(e)
	}
	committed, e := s.Get(ctx, j.ID)
	if e != nil || committed.State != jobs.Succeeded {
		t.Fatalf("commit %+v %v", committed, e)
	}
	var result struct {
		Full fullRenderResultInfo `json:"full_render"`
	}
	if json.Unmarshal(committed.Result, &result) != nil || result.Full.ReusedSections != 0 || result.Full.SectionCount != 1 {
		t.Fatalf("unverified section was reused %+v", result)
	}
	after, e := os.Stat(scratch)
	if e != nil || after.Size() != partial.Size() {
		t.Fatalf("uncertain partial changed: %v", e)
	}
	if e = l.VerifyIntegrity(ctx, a.ID); e != nil {
		t.Fatal(e)
	}
	if e = l.VerifyIntegrity(ctx, j.ID); e != nil {
		t.Fatal(e)
	}
	if e = m.CleanupFullRender(ctx, j.ID); e != nil {
		t.Fatal(e)
	}
	if _, e = os.Stat(scratch); e != nil {
		t.Fatalf("uncertain scratch removed: %v", e)
	}
	t.Logf("killed actual first encoder; retained %d B uncertain scratch; regenerated under new lease, 0 reused; recovery+render %s; source unchanged", partial.Size(), time.Since(started))
}

func TestFullRenderCrashResume(t *testing.T) {
	if os.Getenv("VOD_COMPOSITION_FFMPEG_TEST") != "1" {
		t.Skip("set VOD_COMPOSITION_FFMPEG_TEST=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	dir := t.TempDir()
	db := filepath.Join(dir, "studio.sqlite")
	s, err := jobs.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	l, err := assets.Open(filepath.Join(dir, "media"), s, 0, 128*assets.MiB)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	p := filepath.Join(dir, "source.mp4")
	if out, e := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=s=64x64:r=30", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-t", "61", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-threads", "1", "-c:a", "aac", p).CombinedOutput(); e != nil {
		t.Fatalf("fixture: %v %s", e, out)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		t.Fatal(err)
	}
	a, err := l.Import(ctx, "source.mp4", st.Size(), f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	d := composition.MultitrackDocument{Version: 3, Canvas: composition.Canvas{Width: 64, Height: 64}, FPS: 30, DurationMS: 61000, Tracks: []composition.MultitrackTrack{{ID: "v", Kind: "video", Layers: []composition.MultitrackLayer{{ID: "l", AssetID: a.ID, DurationMS: 61000, Width: 64, Height: 64}}}}}
	raw, _ := json.Marshal(d)
	wrapped, _ := json.Marshal(multitrackProject{Kind: multitrackLongProjectKind, Document: raw})
	project, err := s.CreateProject(ctx, "whole fixture", wrapped)
	if err != nil {
		t.Fatal(err)
	}
	m := MultitrackJobs{Library: l}
	payload := fullRenderPayload{Document: raw, Name: project.Name, ProjectID: project.ID, ProjectRevision: project.Revision, Sources: []fullRenderSourcePin{{AssetID: a.ID, Bytes: a.Bytes, SHA256: a.SHA256}}}
	server := (&Server{Store: s, Library: l, Bus: jobs.NewBus(), Mode: "pc", AllowedHosts: map[string]bool{"127.0.0.1:8765": true}, Capabilities: map[string]Capability{FullRenderKind: {Available: true}}, ValidateJob: m.ValidateFullRender, FullRender: &m}).Handler()
	dataID, _ := s.DataID(ctx)
	request := func(method, url string, body any, code int) []byte {
		t.Helper()
		b, _ := json.Marshal(body)
		r := httptest.NewRequest(method, "http://127.0.0.1:8765"+url, bytes.NewReader(b))
		r.RemoteAddr = "127.0.0.1:1234"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-VOD-Data-ID", dataID)
		w := httptest.NewRecorder()
		server.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("%s %s: %d %s", method, url, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	var j, j2 jobs.Job
	if err = json.Unmarshal(request("POST", "/api/v1/jobs", map[string]any{"kind": FullRenderKind, "idempotency_key": "first", "payload": payload}, 201), &j); err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(request("POST", "/api/v1/jobs", map[string]any{"kind": FullRenderKind, "idempotency_key": "other-tab", "payload": payload}, 200), &j2); err != nil || j2.ID != j.ID {
		t.Fatalf("duplicate: %v", err)
	}
	bad := payload
	bad.ProjectRevision++
	request("POST", "/api/v1/jobs", map[string]any{"kind": FullRenderKind, "idempotency_key": "changed", "payload": bad}, 409)
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(ctx, bin, "-test.run=^TestFullRenderCrashChild$", "-test.v")
	child.Env = append(os.Environ(), "VOD_FULL_RENDER_CRASH_FIXTURE="+dir)
	log, err := os.Create(filepath.Join(dir, "child.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	child.Stdout = log
	child.Stderr = log
	if err = child.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- child.Wait() }()
	defer func() { _ = child.Process.Kill() }()
	for {
		if _, e := os.Stat(filepath.Join(dir, "section.ready")); e == nil {
			break
		}
		select {
		case e := <-done:
			b, _ := os.ReadFile(log.Name())
			t.Fatalf("child stopped early: %v %s", e, b)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
	cp, err := s.GetRenderCheckpoint(ctx, j.ID)
	if err != nil || len(cp.Sections) != 1 || cp.Final != nil {
		t.Fatalf("first durable receipt: %+v %v", cp, err)
	}
	if err = child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-done
	for {
		n, e := s.RecoverExpired(ctx)
		if e != nil {
			t.Fatal(e)
		}
		if n == 1 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
	old, err := s.Get(ctx, j.ID)
	if err != nil || old.State != jobs.NeedsReview {
		t.Fatalf("expired owner: %+v %v", old, err)
	}
	if _, err = s.Requeue(ctx, j.ID, jobs.NeedsReview); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("generic resume bypass: %v", err)
	}
	request("GET", "/api/v1/jobs/"+j.ID+"/render-checkpoint", nil, 200)
	// Same-size tampering is not accepted as a reusable receipt.
	sectionPath := filepath.Join(l.Path, j.ID+fullRenderWorkSuffix, cp.Sections[0].Filename)
	sectionBytes, err := os.ReadFile(sectionPath)
	if err != nil {
		t.Fatal(err)
	}
	modified := append([]byte(nil), sectionBytes...)
	modified[len(modified)/2] ^= 1
	if err = os.WriteFile(sectionPath, modified, 0600); err != nil {
		t.Fatal(err)
	}
	request("POST", "/api/v1/jobs/"+j.ID+"/resume", nil, 409)
	if err = os.WriteFile(sectionPath, sectionBytes, 0600); err != nil {
		t.Fatal(err)
	}
	request("POST", "/api/v1/jobs/"+j.ID+"/resume", nil, 200)
	claim, err := s.Claim(ctx, 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	out := m.RenderFull(ctx, claim, func(int) error { return nil })
	if out.State != jobs.Succeeded {
		t.Fatalf("resume: %s %s", out.State, out.Message)
	}
	if err = s.Finish(ctx, j.ID, claim.LeaseToken, out.State, out.Result, out.Message); err != nil {
		t.Fatal(err)
	}
	var result struct {
		Asset   jobs.Asset
		Quality composition.Report
		Full    fullRenderResultInfo `json:"full_render"`
	}
	if err = json.Unmarshal(out.Result, &result); err != nil {
		t.Fatal(err)
	}
	if result.Full.ReusedSections != 1 || result.Full.SectionCount != 2 || result.Asset.ID != j.ID {
		t.Fatalf("unexpected result: %+v", result)
	}
	finalCP, err := s.GetRenderCheckpoint(ctx, j.ID)
	if err != nil || finalCP.Final == nil || len(finalCP.Sections) != 2 || finalCP.Sections[0] != cp.Sections[0] {
		t.Fatalf("receipt mismatch: %+v %v", finalCP, err)
	}
	if err = l.VerifyIntegrity(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if err = l.VerifyIntegrity(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if err = m.CleanupFullRender(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	for _, r := range finalCP.Sections {
		if _, err = l.Root.Stat(j.ID + fullRenderWorkSuffix + "/" + r.Filename); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("cleanup %v", err)
		}
	}
	t.Logf("actual killed child; resumed %d/%d sections; final %d bytes; recovery+render %s; original source hash unchanged", result.Full.ReusedSections, result.Full.SectionCount, result.Asset.Bytes, time.Since(start))
	// Exercise the distinct final-proof recovery path: interrupt after the
	// verified final file and receipt but before publication/registration.
	d.DurationMS = 1000
	d.Tracks[0].Layers[0].DurationMS = 1000
	raw, _ = json.Marshal(d)
	wrapped, _ = json.Marshal(multitrackProject{Kind: multitrackLongProjectKind, Document: raw})
	project, err = s.CreateProject(ctx, "final proof fixture", wrapped)
	if err != nil {
		t.Fatal(err)
	}
	payload.Document = raw
	payload.ProjectID = project.ID
	payload.ProjectRevision = project.Revision
	payload.Name = project.Name
	if err = json.Unmarshal(request("POST", "/api/v1/jobs", map[string]any{"kind": FullRenderKind, "idempotency_key": "final-proof", "payload": payload}, 201), &j); err != nil {
		t.Fatal(err)
	}
	claim, err = s.Claim(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	out = m.RenderFull(ctx, claim, func(percent int) error {
		if percent >= 96 {
			return errors.New("injected interruption before publication")
		}
		return nil
	})
	if out.State != jobs.NeedsReview {
		t.Fatalf("proof boundary: %s %s", out.State, out.Message)
	}
	if err = s.Finish(ctx, j.ID, claim.LeaseToken, out.State, out.Result, out.Message); err != nil {
		t.Fatal(err)
	}
	finalCP, err = s.GetRenderCheckpoint(ctx, j.ID)
	if err != nil || finalCP.Final == nil {
		t.Fatalf("missing final proof: %v", err)
	}
	if _, err = s.Asset(ctx, j.ID); !errors.Is(err, jobs.ErrNotFound) {
		t.Fatalf("premature registration: %v", err)
	}
	if _, err = l.Root.Stat(j.ID + ".mp4"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("premature publication: %v", err)
	}
	var reconciled jobs.Job
	if err = json.Unmarshal(request("POST", "/api/v1/jobs/"+j.ID+"/resume", nil, 200), &reconciled); err != nil || reconciled.State != jobs.Succeeded {
		t.Fatalf("final reconcile: %+v %v", reconciled, err)
	}
	if err = l.VerifyIntegrity(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if err = m.CleanupFullRender(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	t.Logf("final proof interrupted before publication; exact verified final reconciled without re-encoding, SHA-256 %s", finalCP.Final.SHA256)
}
