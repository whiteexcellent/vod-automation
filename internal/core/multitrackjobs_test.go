package core

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/chatrender"
	"github.com/whiteexcellent/vod-automation/internal/composition"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func TestP1MultitrackProjectPreviewExport(t *testing.T) {
	if os.Getenv("VOD_COMPOSITION_FFMPEG_TEST") != "1" {
		t.Skip("set VOD_COMPOSITION_FFMPEG_TEST=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	dir := t.TempDir()
	db := filepath.Join(dir, "jobs.sqlite")
	store, e := jobs.Open(ctx, db)
	if e != nil {
		t.Fatal(e)
	}
	defer store.Close()
	lib, e := assets.Open(filepath.Join(dir, "media"), store, 0, 64*assets.MiB)
	if e != nil {
		t.Fatal(e)
	}
	defer lib.Close()
	archive, e := chat.Open(ctx, filepath.Join(dir, "chat.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer archive.Close()
	makeAsset := func(color string) jobs.Asset {
		t.Helper()
		path := filepath.Join(dir, color+".mp4")
		if b, e := exec.CommandContext(ctx, "ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "color=c="+color+":s=320x180:r=30", "-t", "2", "-c:v", "libx264", "-threads", "1", "-pix_fmt", "yuv420p", path).CombinedOutput(); e != nil {
			t.Fatalf("fixture: %v %s", e, b)
		}
		f, e := os.Open(path)
		if e != nil {
			t.Fatal(e)
		}
		defer f.Close()
		st, e := f.Stat()
		if e != nil {
			t.Fatal(e)
		}
		a, e := lib.Import(ctx, color+".mp4", st.Size(), f)
		if e != nil {
			t.Fatal(e)
		}
		return a
	}
	blue, red := makeAsset("blue"), makeAsset("red")
	d := composition.MultitrackDocument{Version: 2, Canvas: composition.Canvas{Width: 320, Height: 180}, FPS: 30, DurationMS: 2000, Tracks: []composition.MultitrackTrack{
		{ID: "base", Kind: "video", Layers: []composition.MultitrackLayer{{ID: "a", AssetID: blue.ID, Width: 320, Height: 180, DurationMS: 2000}}},
		{ID: "top", Kind: "video", Layers: []composition.MultitrackLayer{{ID: "b", AssetID: red.ID, Width: 320, Height: 180, StartMS: 500, DurationMS: 1000, FadeInMS: 300, FadeOutMS: 300}}},
	}}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, e = archive.Append(ctx, chat.Message{Channel: "fixture", ID: "m1", Username: "Viewer", Content: "Timeline chat", Timestamp: start.Add(100 * time.Millisecond), Source: "imported"}); e != nil {
		t.Fatal(e)
	}
	ch := ChatLayerRequest{Channel: "fixture", Mapping: chatrender.TimelineMapping{ArchiveStart: start, ArchiveEnd: start.Add(time.Second), TimelineStartMS: 500, TimelineDurationMS: 2000}, Template: chatrender.DefaultTemplate(320, 180), Filter: chat.Filter{Username: "Viewer"}}
	raw, e := json.Marshal(d)
	if e != nil {
		t.Fatal(e)
	}
	doc, e := json.Marshal(multitrackProject{Kind: multitrackProjectKind, Document: raw, Chat: &ch})
	if e != nil {
		t.Fatal(e)
	}
	m := MultitrackJobs{Library: lib, Chat: archive, ChatAvailable: true}
	s := &Server{Store: store, Library: lib, Chat: archive, Bus: jobs.NewBus(), Mode: "pc", AllowedHosts: map[string]bool{"127.0.0.1:8765": true}, Capabilities: map[string]Capability{"multitrack_preview": {Available: true}, "multitrack_export": {Available: true}}, ValidateJob: m.Validate}
	h := s.Handler()
	data, e := store.DataID(ctx)
	if e != nil {
		t.Fatal(e)
	}
	request := func(method, path string, body any, status int) []byte {
		t.Helper()
		b, e := json.Marshal(body)
		if e != nil {
			t.Fatal(e)
		}
		r := httptest.NewRequest(method, "http://127.0.0.1:8765"+path, bytes.NewReader(b))
		r.RemoteAddr = "127.0.0.1:1234"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-VOD-Data-ID", data)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	var project jobs.Project
	if e = json.Unmarshal(request("POST", "/api/v1/projects", map[string]any{"name": "Timeline fixture", "document": json.RawMessage(doc)}, 201), &project); e != nil {
		t.Fatal(e)
	}
	request("PUT", "/api/v1/projects/"+project.ID, map[string]any{"name": "Timeline fixture", "document": json.RawMessage(doc), "revision": project.Revision + 1}, 409)
	p := multitrackPayload{Document: raw, Name: "timeline-test", Chat: &ch}
	type result struct {
		Asset    jobs.Asset
		Quality  composition.Report
		Chat     chatrender.Stats
		Digest   string `json:"chat_sha256"`
		Coverage bool   `json:"coverage_complete"`
	}
	render := func(kind, key string) result {
		t.Helper()
		body := map[string]any{"kind": kind, "idempotency_key": key, "payload": p}
		var created jobs.Job
		if e := json.Unmarshal(request("POST", "/api/v1/jobs", body, 201), &created); e != nil {
			t.Fatal(e)
		}
		request("POST", "/api/v1/jobs", body, 200)
		j, e := store.Claim(ctx, time.Minute)
		if e != nil || j.ID != created.ID {
			t.Fatalf("claim %v %+v", e, j)
		}
		out := m.Render(ctx, j, func(int) error { return nil })
		if out.State != jobs.Succeeded {
			t.Fatalf("%s: %s %s", kind, out.State, out.Message)
		}
		if e = store.Finish(ctx, j.ID, j.LeaseToken, out.State, out.Result, out.Message); e != nil {
			t.Fatal(e)
		}
		var r result
		if e = json.Unmarshal(out.Result, &r); e != nil {
			t.Fatal(e)
		}
		if r.Asset.ID != j.ID || r.Chat.Rendered != 1 || len(r.Digest) != 64 || r.Coverage || !r.Quality.Reencoded {
			t.Fatalf("result %+v", r)
		}
		if e = lib.VerifyIntegrity(ctx, r.Asset.ID); e != nil {
			t.Fatal(e)
		}
		return r
	}
	preview, export := render("multitrack_preview", "preview"), render("multitrack_export", "export")
	var catalog struct{ Items []jobs.CatalogAsset }
	if e = json.Unmarshal(request("GET", "/api/v1/assets", nil, 200), &catalog); e != nil {
		t.Fatal(e)
	}
	roles := map[string]string{}
	for _, a := range catalog.Items {
		roles[a.ID] = a.Role
	}
	if roles[blue.ID] != "source" || roles[red.ID] != "source" || roles[preview.Asset.ID] != "preview" || roles[export.Asset.ID] != "render" {
		t.Fatalf("wrong catalog roles %v", roles)
	}
	frames := func(a jobs.Asset) []byte {
		t.Helper()
		path, e := lib.LocalPath(ctx, a.ID)
		if e != nil {
			t.Fatal(e)
		}
		b, e := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-i", path, "-map", "0:v", "-f", "framemd5", "-").CombinedOutput()
		if e != nil {
			t.Fatalf("frames: %v %s", e, b)
		}
		return b
	}
	if !bytes.Equal(frames(preview.Asset), frames(export.Asset)) || preview.Digest != export.Digest {
		t.Fatal("preview and export pixels/ASS differ")
	}
	for _, a := range []jobs.Asset{blue, red} {
		if e = lib.VerifyIntegrity(ctx, a.ID); e != nil {
			t.Fatal(e)
		}
	}
	t.Logf("preview=%d bytes export=%d bytes, identical decoded frames and chat SHA-256; original digests verified", preview.Asset.Bytes, export.Asset.Bytes)
	// Changed source bytes must not publish a new result or rewrite the project.
	path, e := lib.LocalPath(ctx, red.ID)
	if e != nil {
		t.Fatal(e)
	}
	f, e := os.OpenFile(path, os.O_WRONLY, 0600)
	if e != nil {
		t.Fatal(e)
	}
	_, e = f.WriteAt([]byte("broken"), 0)
	f.Close()
	if e != nil {
		t.Fatal(e)
	}
	var j jobs.Job
	if e = json.Unmarshal(request("POST", "/api/v1/jobs", map[string]any{"kind": "multitrack_export", "idempotency_key": "tamper", "payload": p}, 201), &j); e != nil {
		t.Fatal(e)
	}
	j, e = store.Claim(ctx, time.Minute)
	if e != nil {
		t.Fatal(e)
	}
	out := m.Render(ctx, j, func(int) error { return nil })
	if out.State != jobs.Failed {
		t.Fatalf("changed source: %+v", out)
	}
	if _, e = lib.Root.Lstat(j.ID + ".mp4"); !os.IsNotExist(e) {
		t.Fatalf("unexpected output: %v", e)
	}
	if e = store.Finish(ctx, j.ID, j.LeaseToken, out.State, out.Result, out.Message); e != nil {
		t.Fatal(e)
	}
	saved, e := store.Project(ctx, project.ID)
	if e != nil || saved.Revision != project.Revision || !bytes.Equal(saved.Document, project.Document) {
		t.Fatalf("project changed %v", e)
	}
	// Restart the store and recover the durable project/results.
	lib.Close()
	store.Close()
	reopened, e := jobs.Open(ctx, db)
	if e != nil {
		t.Fatal(e)
	}
	defer reopened.Close()
	saved, e = reopened.Project(ctx, project.ID)
	if e != nil || !bytes.Equal(saved.Document, project.Document) {
		t.Fatalf("reopen %v", e)
	}
	got, e := reopened.Get(ctx, export.Asset.ID)
	if e != nil || got.State != jobs.Succeeded || !strings.Contains(string(got.Result), export.Asset.SHA256) {
		t.Fatalf("durable output %+v %v", got, e)
	}
}
