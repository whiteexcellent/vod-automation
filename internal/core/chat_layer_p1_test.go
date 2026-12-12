package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/chatrender"
)

func TestP1PreparedChatLayerFFmpegMappedTimeline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	root := t.TempDir()
	s, err := chat.Open(ctx, filepath.Join(root, "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	scratch := filepath.Join(root, "scratch")
	if err = os.Mkdir(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, m := range []chat.Message{
		{Channel: "fixture", ID: "one", Username: "u", Content: "Hello", Timestamp: start.Add(100 * time.Millisecond), Source: "imported", Badges: json.RawMessage(`[{"type":"mod"}]`), Emotes: json.RawMessage(`[{"name":"smile","url":"https://invalid.test/asset"}]`)},
		{Channel: "fixture", ID: "two", Username: "other", Content: "Excluded", Timestamp: start.Add(time.Second), Source: "imported"},
	} {
		if _, err = s.Append(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	tt := chatrender.DefaultTemplate(320, 180)
	tt.Position = "top_left"
	tt.Width, tt.Height, tt.FontSize, tt.MaxLines = 280, 70, 16, 2
	tt.BackgroundColor = "#FF0000"
	tt.FontColor = "#FFFFFF"
	tt.MessageDurationMS = 1200
	tt.TimestampOffsetMS = 200
	req := ChatLayerRequest{Channel: "fixture", Mapping: chatrender.TimelineMapping{ArchiveStart: start, ArchiveEnd: start.Add(2 * time.Second), TimelineStartMS: 1000, TimelineDurationMS: 4000}, Template: tt, Filter: chat.Filter{Username: "u"}}
	prepared, err := PrepareChatLayer(ctx, s, scratch, req)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(prepared.Path)
	if filepath.Dir(prepared.Path) != scratch || filepath.Base(prepared.Path) != prepared.Filename || prepared.Stats.Seen != 1 || prepared.Stats.Rendered != 1 || prepared.CoverageComplete || prepared.Bytes <= 0 {
		t.Fatalf("prepared %+v", prepared)
	}
	b, err := os.ReadFile(prepared.Path)
	if err != nil || int64(len(b)) != prepared.Bytes || !bytes.Contains(b, []byte("[badge: mod]")) || bytes.Contains(b, []byte("https://")) || bytes.Contains(b, []byte("Excluded")) {
		t.Fatalf("bad ASS %v %s", err, b)
	}
	report, err := json.Marshal(prepared)
	if err != nil || bytes.Contains(report, []byte(prepared.Filename)) {
		t.Fatalf("scratch path leaked %s %v", report, err)
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("FFmpeg unavailable; prepared file contract validated")
	}
	filterProbe, err := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-filters").CombinedOutput()
	if err != nil {
		t.Fatalf("FFmpeg capability probe: %v %s", err, filterProbe)
	}
	if !strings.Contains(string(filterProbe), " ass ") {
		t.Skip("libass unavailable; prepared file contract validated")
	}
	// Sample a frame before the clip, one during the message interval, and
	// one after the clip. Only the middle frame may have rendered pixels.
	cmd := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "color=c=black:s=320x180:r=10:d=4", "-vf", "ass="+prepared.Filename+",select=eq(n\\,5)+eq(n\\,20)+eq(n\\,35)", "-fps_mode", "vfr", "-frames:v", "3", "-threads", "1", "-pix_fmt", "rgb24", "-f", "rawvideo", "-")
	cmd.Dir = scratch
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("FFmpeg synthetic: %v %s", err, stderr.String())
	}
	const frame = 320 * 180 * 3
	if len(raw) != 3*frame {
		t.Fatalf("unexpected frame bytes %d", len(raw))
	}
	white, red := 0, 0
	for i := 0; i < frame; i += 3 {
		if raw[i] > 25 || raw[i+1] > 25 || raw[i+2] > 25 || raw[2*frame+i] > 25 || raw[2*frame+i+1] > 25 || raw[2*frame+i+2] > 25 {
			t.Fatal("chat overlay leaked beyond mapped clip")
		}
		r, g, b := raw[frame+i], raw[frame+i+1], raw[frame+i+2]
		if r > 200 && g < 40 && b < 40 {
			red++
		}
		if r > 200 && g > 200 && b > 200 {
			white++
		}
	}
	if red < 100 || white < 5 {
		t.Fatalf("no visible panel/text red=%d white=%d", red, white)
	}
}

func TestP1PreparedChatLayerCleanupAndBound(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := chat.Open(ctx, filepath.Join(root, "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	scratch := filepath.Join(root, "scratch")
	if err = os.Mkdir(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	req := ChatLayerRequest{Channel: "invalid/slash", Mapping: chatrender.TimelineMapping{ArchiveStart: start, ArchiveEnd: start.Add(time.Second), TimelineDurationMS: 1000}, Template: chatrender.DefaultTemplate(320, 180)}
	if _, err = PrepareChatLayer(ctx, s, scratch, req); !errors.Is(err, chatrender.ErrInvalid) {
		t.Fatalf("invalid channel %v", err)
	}
	req.Channel = "fixture"
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = PrepareChatLayer(cancelCtx, s, scratch, req); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel %v", err)
	}
	files, err := os.ReadDir(scratch)
	if err != nil || len(files) != 0 {
		t.Fatalf("partial scratch %v %v", files, err)
	}
	var buf bytes.Buffer
	w := boundedChatWriter{w: &buf, remaining: 4}
	if n, e := w.Write([]byte("1234")); e != nil || n != 4 {
		t.Fatalf("within budget %d %v", n, e)
	}
	if n, e := w.Write([]byte("5")); !errors.Is(e, ErrChatLayerLimit) || n != 0 || buf.String() != "1234" {
		t.Fatalf("overflow %d %v %q", n, e, buf.String())
	}
}
