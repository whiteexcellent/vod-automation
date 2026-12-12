package chatrender

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/chat"
)

// Use actual local libass and compare the complete frame stream against
// the existing single ASS renderer, not just dialogue text. No network
// or external media; windows exercise carry, fade phase and eviction.
func TestP1WindowRenderMatchesFullASS(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("FFmpeg unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	probe, err := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-filters").CombinedOutput()
	if err != nil {
		t.Fatalf("probe %v %s", err, probe)
	}
	if !strings.Contains(string(probe), " ass ") {
		t.Skip("libass unavailable")
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	source := &fixtureSource{items: []chat.Positioned{
		message(start, 100*time.Millisecond, "a", "user", "early"),
		message(start, 420*time.Millisecond, "b", "user", "second"),
		message(start, 810*time.Millisecond, "c", "user", "third"),
		message(start, 1100*time.Millisecond, "d", "user", "eviction"),
		message(start, 1800*time.Millisecond, "e", "user", "carry"),
		message(start, 2900*time.Millisecond, "f", "user", "tail"),
	}}
	tt := testTemplate()
	tt.FadeMS = 350
	tt.MessageDurationMS = 1500
	tt.TimestampOffsetMS = 100
	mapping := TimelineMapping{ArchiveStart: start, ArchiveEnd: start.Add(3200 * time.Millisecond), TimelineStartMS: 400, TimelineDurationMS: 4000}
	dir := t.TempDir()
	render := func(name string, durationMS int64) []byte {
		t.Helper()
		cmd := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", fmt.Sprintf("color=c=black:s=320x180:r=20:d=%.3f", float64(durationMS)/1000), "-vf", "ass="+name, "-threads", "1", "-pix_fmt", "rgb24", "-f", "rawvideo", "-")
		cmd.Dir = dir
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		raw, e := cmd.Output()
		if e != nil {
			t.Fatalf("FFmpeg %v %s", e, stderr.String())
		}
		return raw
	}
	var full bytes.Buffer
	if _, err = RenderMapped(ctx, &full, source, "example", mapping, tt, chat.Filter{}); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "full.ass"), full.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	want := render("full.ass", 4000)
	r, err := NewWindowRenderer(source, "example", mapping, tt, chat.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	var totalFragments, carried, scanned int64
	for _, w := range []Window{{0, 1000}, {1000, 2000}, {2000, 3000}, {3000, 4000}} {
		var out bytes.Buffer
		stats, e := r.RenderWindow(ctx, &out, w)
		if e != nil {
			t.Fatal(e)
		}
		totalFragments += stats.Fragments
		carried += stats.CarriedFragments
		scanned += stats.Scanned
		name := fmt.Sprintf("window-%d.ass", w.StartMS)
		if e = os.WriteFile(filepath.Join(dir, name), out.Bytes(), 0600); e != nil {
			t.Fatal(e)
		}
		got := render(name, w.EndMS-w.StartMS)
		const frameSize = 320 * 180 * 3
		a, b := int(w.StartMS/50)*frameSize, int(w.EndMS/50)*frameSize
		if b > len(want) || len(got) != b-a {
			t.Fatalf("window length %d expected %d", len(got), b-a)
		}
		if !bytes.Equal(got, want[a:b]) {
			// Small pixel rounding differences are possible across separate
			// FFmpeg invocations, but a restarted fade or missing row is not.
			changed, maxDiff := 0, 0
			for i, v := range got {
				d := int(v) - int(want[a+i])
				if d < 0 {
					d = -d
				}
				if d > 3 {
					changed++
				}
				maxDiff = max(maxDiff, d)
			}
			if changed > 0 {
				t.Fatalf("window %d differs: %d pixels/channels >3, max=%d\n%s", w.StartMS, changed, maxDiff, out.String())
			}
		}
	}
	if scanned != int64(len(source.items)) || carried == 0 || totalFragments <= scanned {
		t.Fatalf("unexpected session stats scanned=%d carried=%d fragments=%d", scanned, carried, totalFragments)
	}
}

type boundedWindowSource struct {
	fixtureSource
	ranges [][2]time.Time
}

func (s *boundedWindowSource) Range(ctx context.Context, channel string, start, end time.Time, after chat.Cursor, limit int) ([]chat.Positioned, *chat.Cursor, error) {
	s.ranges = append(s.ranges, [2]time.Time{start, end})
	return s.fixtureSource.Range(ctx, channel, start, end, after, limit)
}

func TestP1WindowRendererLongRangeOffsetAndReadBounds(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tt := testTemplate()
	tt.TimestampOffsetMS = 60 * 60 * 1000
	mapping := TimelineMapping{ArchiveStart: start, ArchiveEnd: start.Add(120 * time.Hour), TimelineStartMS: 0, TimelineDurationMS: 120 * 60 * 60 * 1000}
	source := &boundedWindowSource{fixtureSource: fixtureSource{items: []chat.Positioned{message(start, 100*time.Millisecond, "a", "user", "shifted")}}}
	r, err := NewWindowRenderer(source, "example", mapping, tt, chat.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err = r.RenderWindow(ctx, &out, Window{StartMS: 1000, EndMS: 2000}); err == nil {
		t.Fatal("accepted non-contiguous seek")
	}
	for a := int64(0); a < 60*60*1000; a += MaxWindowMS {
		out.Reset()
		if _, err = r.RenderWindow(ctx, &out, Window{a, a + MaxWindowMS}); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out.String(), "shifted") {
			t.Fatal("positive offset appeared before mapped time")
		}
	}
	if len(source.ranges) != 0 {
		t.Fatalf("unnecessary archive scans before offset %+v", source.ranges)
	}
	out.Reset()
	stats, err := r.RenderWindow(ctx, &out, Window{60 * 60 * 1000, 60*60*1000 + MaxWindowMS})
	if err != nil || stats.Scanned != 1 || stats.Fragments != 1 || !strings.Contains(out.String(), "Dialogue: 1,0:00:00.10,0:00:01.10,Chat") {
		t.Fatalf("long window %+v %v\n%s", stats, err, out.String())
	}
	for _, q := range source.ranges {
		if q[1].Sub(q[0]) > time.Duration(MaxWindowMS+tt.MessageDurationMS)*time.Millisecond {
			t.Fatalf("unbounded archive scan %v", q)
		}
	}
}
