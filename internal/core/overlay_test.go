package core

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/chatrender"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

func TestChatOverlayJob(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	engine, err := media.New(media.Config{})
	if err != nil || !engine.HasASS(ctx) {
		t.Skip("FFmpeg/libass unavailable")
	}
	dir := t.TempDir()
	store, err := jobs.Open(ctx, filepath.Join(dir, "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	archive, err := chat.Open(ctx, filepath.Join(dir, "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	lib, err := assets.Open(filepath.Join(dir, "media"), store, 0, 16*assets.MiB)
	if err != nil {
		t.Fatal(err)
	}
	defer lib.Close()
	source := filepath.Join(dir, "source.mp4")
	if b, e := exec.CommandContext(ctx, "ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "color=c=black:s=320x180:r=60", "-t", "2", "-c:v", "libx264", "-threads", "2", "-pix_fmt", "yuv420p", source).CombinedOutput(); e != nil {
		t.Fatalf("fixture: %v %s", e, b)
	}
	f, err := os.Open(source)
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
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	if _, err = archive.Append(ctx, chat.Message{Channel: "test", ID: "one", Username: "Viewer", Content: "Hello", Timestamp: start.Add(100 * time.Millisecond), Source: "imported"}); err != nil {
		t.Fatal(err)
	}
	template := chatrender.DefaultTemplate(320, 180)
	template.Position = "bottom_left"
	template.BackgroundColor = "#22334480"
	template.FontColor = "#FFFF00"
	template.TimestampOffsetMS = 200
	p := overlayPayload{AssetID: a.ID, Channel: "test", Start: start, End: start.Add(2 * time.Second), Template: &template}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	req := jobs.Request{Kind: "chat_overlay", Key: "overlay-test", Payload: raw}
	m := MediaJobs{Library: lib, Engine: engine, Chat: archive}
	if err = m.Validate(ctx, req); err != nil {
		t.Fatal(err)
	}
	j, _, err := store.Create(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := store.Claim(ctx, time.Minute)
	if err != nil || claimed.ID != j.ID {
		t.Fatalf("claim: %+v %v", claimed, err)
	}
	j = claimed
	result := m.Overlay(ctx, j, func(int) error { return nil })
	if result.State != jobs.Succeeded {
		t.Fatalf("overlay state %s: %s", result.State, result.Message)
	}
	var out struct {
		Asset    jobs.Asset
		Quality  media.Report
		Chat     chatrender.Stats
		Coverage bool `json:"coverage_complete"`
	}
	if err = json.Unmarshal(result.Result, &out); err != nil {
		t.Fatal(err)
	}
	v, ok := out.Quality.Output.Video()
	if !ok || v.Width != 320 || v.Height != 180 || v.FPS() < 59.9 || v.FPS() > 60.1 || !out.Quality.Reencoded || out.Chat.Rendered != 1 || out.Coverage {
		t.Fatalf("unexpected overlay result: %+v", out)
	}
	if err = lib.VerifyIntegrity(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if err = lib.VerifyIntegrity(ctx, out.Asset.ID); err != nil {
		t.Fatal(err)
	}
}
