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

// A two-hour project is not a two-hour media fixture. Only its selected,
// late window is encoded. Missing media outside the range remains editable.
func TestLongTimelineRangeCore(t *testing.T) {
	if os.Getenv("VOD_COMPOSITION_FFMPEG_TEST") != "1" {
		t.Skip("set VOD_COMPOSITION_FFMPEG_TEST=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	dir := t.TempDir()
	store, err := jobs.Open(ctx, filepath.Join(dir, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	lib, err := assets.Open(filepath.Join(dir, "media"), store, 0, 64*assets.MiB)
	if err != nil {
		t.Fatal(err)
	}
	defer lib.Close()
	archive, err := chat.Open(ctx, filepath.Join(dir, "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	path := filepath.Join(dir, "source.mp4")
	if out, e := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=s=160x90:r=30", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-t", "3", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-threads", "1", "-c:a", "aac", path).CombinedOutput(); e != nil {
		t.Fatalf("fixture: %v %s", e, out)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		t.Fatal(err)
	}
	a, err := lib.Import(ctx, "source.mp4", st.Size(), f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	const duration int64 = 7200000
	start, end := duration-2000, duration-1000
	doc := composition.MultitrackDocument{Version: 3, Canvas: composition.Canvas{Width: 160, Height: 90}, FPS: 30, DurationMS: duration, Tracks: []composition.MultitrackTrack{{ID: "video", Kind: "video", Layers: []composition.MultitrackLayer{
		{ID: "offline", AssetID: strings.Repeat("a", 32), StartMS: 0, DurationMS: 1000, Width: 160, Height: 90},
		{ID: "late", AssetID: a.ID, StartMS: duration - 3000, DurationMS: 3000, Width: 160, Height: 90, FadeInMS: 2000},
	}}}}
	utc := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	if _, err = archive.Append(ctx, chat.Message{Channel: "fixture", ID: "m1", Username: "viewer", Content: "late window", Timestamp: utc.Add(100 * time.Millisecond), Source: "imported"}); err != nil {
		t.Fatal(err)
	}
	ch := ChatLayerRequest{Channel: "fixture", Mapping: chatrender.TimelineMapping{ArchiveStart: utc, ArchiveEnd: utc.Add(3 * time.Second), TimelineStartMS: duration - 3000, TimelineDurationMS: duration}, Template: chatrender.DefaultTemplate(160, 90)}
	raw, _ := json.Marshal(doc)
	wrapped, _ := json.Marshal(multitrackProject{Kind: multitrackLongProjectKind, Document: raw, Chat: &ch})
	m := MultitrackJobs{Library: lib, Chat: archive, ChatAvailable: true}
	s := (&Server{Store: store, Library: lib, Chat: archive, Bus: jobs.NewBus(), Mode: "pc", AllowedHosts: map[string]bool{"127.0.0.1:8765": true}, Capabilities: map[string]Capability{"multitrack_preview": {Available: true}, "multitrack_export": {Available: true}}, ValidateJob: m.Validate}).Handler()
	data, _ := store.DataID(ctx)
	request := func(method, url string, body any, code int) []byte {
		t.Helper()
		b, _ := json.Marshal(body)
		r := httptest.NewRequest(method, "http://127.0.0.1:8765"+url, bytes.NewReader(b))
		r.RemoteAddr = "127.0.0.1:1234"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-VOD-Data-ID", data)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("%s %s: %d %s", method, url, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	var project jobs.Project
	if err = json.Unmarshal(request("POST", "/api/v1/projects", map[string]any{"name": "Two hour sparse project", "document": json.RawMessage(wrapped)}, 201), &project); err != nil {
		t.Fatal(err)
	}
	p := multitrackPayload{Document: raw, Chat: &ch, RangeStartMS: &start, RangeEndMS: &end}
	bad := p
	bad.RangeEndMS = nil
	request("POST", "/api/v1/jobs", map[string]any{"kind": "multitrack_preview", "idempotency_key": "half-range", "payload": bad}, 400)
	bad = p
	bad.RangeStartMS = nil
	bad.RangeEndMS = nil
	request("POST", "/api/v1/jobs", map[string]any{"kind": "multitrack_export", "idempotency_key": "unbounded", "payload": bad}, 400)
	bad = p
	off := start + 1
	bad.RangeStartMS = &off
	request("POST", "/api/v1/jobs", map[string]any{"kind": "multitrack_preview", "idempotency_key": "unaligned", "payload": bad}, 400)
	type result struct {
		Asset   jobs.Asset
		Quality composition.Report
		Start   int64           `json:"range_start_ms"`
		End     int64           `json:"range_end_ms"`
		Chat    ChatRangeResult `json:"chat_range"`
	}
	render := func(kind, key string) result {
		t.Helper()
		body := map[string]any{"kind": kind, "idempotency_key": key, "payload": p}
		var j jobs.Job
		if e := json.Unmarshal(request("POST", "/api/v1/jobs", body, 201), &j); e != nil {
			t.Fatal(e)
		}
		request("POST", "/api/v1/jobs", body, 200)
		claim, e := store.Claim(ctx, time.Minute)
		if e != nil || claim.ID != j.ID {
			t.Fatalf("claim %v", e)
		}
		out := m.Render(ctx, claim, func(int) error { return nil })
		if out.State != jobs.Succeeded {
			t.Fatalf("%s: %s %s", kind, out.State, out.Message)
		}
		if e = store.Finish(ctx, claim.ID, claim.LeaseToken, out.State, out.Result, out.Message); e != nil {
			t.Fatal(e)
		}
		var r result
		if e = json.Unmarshal(out.Result, &r); e != nil {
			t.Fatal(e)
		}
		if r.Start != start || r.End != end || r.Quality.Version != 3 || r.Chat.SHA256 == "" || r.Chat.Coverage.Complete {
			t.Fatalf("range result %+v", r)
		}
		return r
	}
	preview, export := render("multitrack_preview", "late-preview"), render("multitrack_export", "late-export")
	frames := func(a jobs.Asset) []byte {
		t.Helper()
		p, e := lib.LocalPath(ctx, a.ID)
		if e != nil {
			t.Fatal(e)
		}
		b, e := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-i", p, "-map", "0:v", "-f", "framemd5", "-").CombinedOutput()
		if e != nil {
			t.Fatalf("frames: %v %s", e, b)
		}
		return b
	}
	if !bytes.Equal(frames(preview.Asset), frames(export.Asset)) || preview.Chat.SHA256 != export.Chat.SHA256 {
		t.Fatal("same range preview/export differs")
	}
	if err = lib.VerifyIntegrity(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	current, err := store.Project(ctx, project.ID)
	if err != nil || current.Revision != project.Revision || !bytes.Equal(current.Document, project.Document) {
		t.Fatalf("project modified: %v", err)
	}
	t.Logf("2h sparse project; 1s late window: preview %d bytes export %d bytes; decoded frames and ASS hash identical; offline media outside range preserved", preview.Asset.Bytes, export.Asset.Bytes)
}
