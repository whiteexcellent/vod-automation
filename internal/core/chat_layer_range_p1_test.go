package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/chatrender"
)

func TestP1ChatRangeMutualTimeGrid(t *testing.T) {
	ctx := context.Background()
	s, err := chat.Open(ctx, filepath.Join(t.TempDir(), "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	req := ChatLayerRequest{Channel: "fixture", Mapping: chatrender.TimelineMapping{ArchiveStart: start, ArchiveEnd: start.Add(time.Second), TimelineDurationMS: 1000}, Template: chatrender.DefaultTemplate(320, 180)}
	for _, tc := range []struct {
		fps  int
		step int64
	}{{24, 250}, {25, 40}, {30, 100}, {50, 20}, {60, 50}} {
		var out bytes.Buffer
		window := chatrender.Window{StartMS: tc.step, EndMS: tc.step * 2}
		got, e := WriteChatRenderRange(ctx, s, &out, req, window, tc.fps, 1<<20)
		if e != nil || got.Window != window || got.FPS != tc.fps || got.Bytes != int64(out.Len()) || got.Coverage.Complete {
			t.Fatalf("valid %d fps %+v %v", tc.fps, got, e)
		}
	}
	for _, tc := range []struct {
		fps  int
		a, b int64
	}{
		{24, 125, 500}, // frame-aligned, not ASS-aligned
		{24, 250, 375},
		{24, 10, 500}, // ASS-aligned, not frame-aligned
		{60, 10, 100},
		{30, 0, 50},
		{30, 100, 100},
		{25, -40, 40},
		{50, 0, 1020},
		{29, 0, 1000},
	} {
		var out bytes.Buffer
		_, e := WriteChatRenderRange(ctx, s, &out, req, chatrender.Window{StartMS: tc.a, EndMS: tc.b}, tc.fps, 1<<20)
		if !errors.Is(e, chatrender.ErrInvalid) || out.Len() != 0 {
			t.Fatalf("accepted invalid grid %+v %v bytes=%d", tc, e, out.Len())
		}
	}
	// A frame-aligned project may have a sub-centisecond final endpoint.
	// That endpoint is not a valid chat cut, even though ordinary Window
	// validation permits the legacy renderer to floor its last ASS time.
	req.Mapping.ArchiveEnd = start.Add(1125 * time.Millisecond)
	req.Mapping.TimelineDurationMS = 1125
	var out bytes.Buffer
	if _, err = WriteChatRenderRange(ctx, s, &out, req, chatrender.Window{StartMS: 250, EndMS: 1125}, 24, 1<<20); !errors.Is(err, chatrender.ErrInvalid) || out.Len() != 0 {
		t.Fatalf("rounded final endpoint %v", err)
	}
	if _, err = WriteChatRenderRange(ctx, s, &out, req, chatrender.Window{StartMS: 250, EndMS: 1000}, 24, 1<<20); err != nil {
		t.Fatalf("valid interior range %v", err)
	}
}

// Use the same SQLite snapshot and production reader with a tiny injected
// observation limit; no large archive or video encoder is required.
func TestP1ChatRangeCumulativeObservationBudget(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	root := t.TempDir()
	s, err := chat.Open(ctx, filepath.Join(root, "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, ms := range []int64{500, 1200, 1400, 2200} {
		m := chat.Message{Channel: "fixture", ID: fmt.Sprintf("msg-%d", i), Username: "viewer", Content: fmt.Sprintf("observation %d", i), Timestamp: start.Add(time.Duration(ms) * time.Millisecond), Source: "imported"}
		if i == 0 {
			m.Source, m.EventID = "official_webhook", "delivery"
		}
		if i == 2 {
			m.Username = "excluded"
		}
		if _, err = s.Append(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	tt := chatrender.DefaultTemplate(320, 180)
	tt.MessageDurationMS, tt.FadeMS = 1500, 300
	req := ChatLayerRequest{Channel: "fixture", Mapping: chatrender.TimelineMapping{ArchiveStart: start, ArchiveEnd: start.Add(3 * time.Second), TimelineDurationMS: 3000}, Template: tt, Filter: chat.Filter{Username: "viewer"}}
	window := chatrender.Window{StartMS: 1000, EndMS: 2000}
	var baseline bytes.Buffer
	// Reference is the original sequential renderer, including discarded ASS
	// and its lookahead, rather than the new prefix-replay implementation.
	err = s.WithArchiveSnapshot(ctx, func(reader chat.ArchiveReader) error {
		r, e := chatrender.NewWindowRenderer(reader, req.Channel, req.Mapping, req.Template, req.Filter)
		if e != nil {
			return e
		}
		var prefix bytes.Buffer
		if _, e = r.RenderWindow(ctx, &prefix, chatrender.Window{StartMS: 0, EndMS: 1000}); e != nil {
			return e
		}
		_, e = r.RenderWindow(ctx, &baseline, window)
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "scratch")
	if err = os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int64{1, 2} {
		var out bytes.Buffer
		got, e := writeChatRenderRange(ctx, s, &out, req, window, 30, 1<<20, limit)
		if !errors.Is(e, ErrChatRenderScanLimit) || got.Bytes != 0 || got.SHA256 != "" {
			t.Fatalf("budget %d returned success evidence: %+v %v", limit, got, e)
		}
		prepared, e := prepareChatWindows(ctx, s, dir, req, []chatrender.Window{window}, 1<<20, limit, true)
		if !errors.Is(e, ErrChatRenderScanLimit) || prepared.Bytes != 0 || len(prepared.Windows) != 0 {
			t.Fatalf("budget %d prepared %+v %v", limit, prepared, e)
		}
		if files, e := os.ReadDir(dir); e != nil || len(files) != 0 {
			t.Fatalf("budget failure retained partial ASS: %v %v", files, e)
		}
	}
	var exact bytes.Buffer
	got, err := writeChatRenderRange(ctx, s, &exact, req, window, 30, 1<<20, 3)
	sum := sha256.Sum256(exact.Bytes())
	if err != nil || !bytes.Equal(exact.Bytes(), baseline.Bytes()) || got.Bytes != int64(exact.Len()) ||
		got.SHA256 != hex.EncodeToString(sum[:]) || got.Stats.Scanned != 1 || got.Stats.LookaheadScanned != 1 ||
		got.Stats.CarriedFragments == 0 || got.Coverage.Complete || got.Coverage.ObservedCount != 4 ||
		got.Coverage.OfficialCount != 1 || got.Coverage.ImportedCount != 3 {
		t.Fatalf("exact budget changed carry, timing, or coverage: %+v %v", got, err)
	}
	prepared, err := prepareChatWindows(ctx, s, dir, req, []chatrender.Window{window}, 1<<20, 3, true)
	if err != nil || len(prepared.Windows) != 1 {
		t.Fatalf("exact staging budget: %+v %v", prepared, err)
	}
	defer prepared.Cleanup()
	raw, err := os.ReadFile(prepared.Windows[0].Path)
	if err != nil || !bytes.Equal(raw, baseline.Bytes()) {
		t.Fatalf("exact staged ASS changed: %v", err)
	}
}

func TestP1ChatRangeExactCarryAndFFmpeg(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dir := t.TempDir()
	s, err := chat.Open(ctx, filepath.Join(dir, "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, ms := range []int64{50, 350, 750, 1200, 1450, 1600, 2000, 2600} {
		m := chat.Message{Channel: "fixture", ID: fmt.Sprintf("%02d", i), Username: "viewer", Content: fmt.Sprintf("message %d", i), Timestamp: start.Add(time.Duration(ms) * time.Millisecond), Source: "imported"}
		if i == 0 {
			m.Source = "official_webhook"
			m.EventID = "delivery"
		}
		if _, err = s.Append(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	tt := chatrender.DefaultTemplate(320, 180)
	tt.Width, tt.Height, tt.FontSize, tt.MaxLines = 280, 70, 16, 2
	tt.BackgroundColor = "#FF0000"
	tt.FadeMS = 350
	tt.MessageDurationMS = 1400
	tt.TimestampOffsetMS = 100
	req := ChatLayerRequest{Channel: "fixture", Mapping: chatrender.TimelineMapping{ArchiveStart: start, ArchiveEnd: start.Add(3 * time.Second), TimelineStartMS: 200, TimelineDurationMS: 4000}, Template: tt, Filter: chat.Filter{Username: "viewer"}}
	window := chatrender.Window{StartMS: 1250, EndMS: 2750}
	var out bytes.Buffer
	got, err := WriteChatRenderRange(ctx, s, &out, req, window, 24, 1<<20)
	sum := sha256.Sum256(out.Bytes())
	if err != nil || got.Stats.CarriedFragments == 0 || got.SHA256 != hex.EncodeToString(sum[:]) || got.Bytes != int64(out.Len()) ||
		got.Coverage.Complete || got.Coverage.ObservedCount != 8 || got.Coverage.OfficialCount != 1 || got.Coverage.ImportedCount != 7 || !got.ArchiveStart.Equal(start) || !got.ArchiveEnd.Equal(req.Mapping.ArchiveEnd) {
		t.Fatalf("range result %+v %v", got, err)
	}
	full := new(bytes.Buffer)
	if err = s.WithArchiveSnapshot(ctx, func(r chat.ArchiveReader) error {
		_, e := chatrender.RenderMapped(ctx, full, r, req.Channel, req.Mapping, req.Template, req.Filter)
		return e
	}); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "full.ass"), full.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "range.ass"), out.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	// Fail closed on an output budget error; no success digest/report.
	var small bytes.Buffer
	bad, e := WriteChatRenderRange(ctx, s, &small, req, window, 24, 1)
	if !errors.Is(e, ErrChatLayerLimit) || bad.SHA256 != "" || bad.Bytes != 0 || bad.Stats.Fragments != 0 {
		t.Fatalf("partial result %+v %v", bad, e)
	}
	canceled, stop := context.WithCancel(ctx)
	stop()
	if _, e = WriteChatRenderRange(canceled, s, &small, req, window, 24, 1<<20); !errors.Is(e, context.Canceled) {
		t.Fatalf("cancellation %v", e)
	}
	ffmpeg, e := exec.LookPath("ffmpeg")
	if e != nil {
		t.Skip("FFmpeg unavailable; range contract validated")
	}
	filters, e := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-filters").CombinedOutput()
	if e != nil {
		t.Fatalf("FFmpeg probe %v %s", e, filters)
	}
	if !strings.Contains(string(filters), " ass ") {
		t.Skip("libass unavailable; range contract validated")
	}
	render := func(name string, seconds string) []byte {
		t.Helper()
		cmd := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "color=c=black:s=320x180:r=24:d="+seconds, "-vf", "ass="+name, "-threads", "1", "-pix_fmt", "rgb24", "-f", "rawvideo", "-")
		cmd.Dir = dir
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		raw, e := cmd.Output()
		if e != nil {
			t.Fatalf("FFmpeg %v %s", e, stderr.String())
		}
		return raw
	}
	a, b := render("full.ass", "4"), render("range.ass", "1.5")
	const frame = 320 * 180 * 3
	if len(a) != 96*frame || len(b) != 36*frame {
		t.Fatalf("frame counts full=%d range=%d", len(a)/frame, len(b)/frame)
	}
	want := a[30*frame : 66*frame]
	for i, v := range b {
		d := int(v) - int(want[i])
		if d < 0 {
			d = -d
		}
		if d > 3 {
			t.Fatalf("range frame %d differs from full timeline by %d at byte %d", i/frame, d, i)
		}
	}
}
