package composition

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestMultitrackAssemblyInputCap(t *testing.T) {
	cap := MaxMultitrackAssemblyInputBytes
	if got, err := mtAddSectionBytes(cap-1, 1); err != nil || got != cap {
		t.Fatalf("exact input cap: %d, %v", got, err)
	}
	for _, tc := range [][2]int64{{cap, 1}, {0, cap + 1}, {1, math.MaxInt64}, {0, 0}, {-1, 1}, {0, -1}} {
		if _, err := mtAddSectionBytes(tc[0], tc[1]); !errors.Is(err, ErrMultitrackAssemblyInputLimit) || errors.Is(err, ErrOutputLimit) {
			t.Fatalf("aggregate input cap %v: %v", tc, err)
		}
	}
}

// Noise produces lossless ALAC sections substantially larger than the AAC
// result. The cap represents only the bytes still available for a NEW file.
func TestMultitrackAssemblyFFmpegRemainingBudget(t *testing.T) {
	if os.Getenv("VOD_COMPOSITION_FFMPEG_TEST") != "1" {
		t.Skip("set VOD_COMPOSITION_FFMPEG_TEST=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	s, err := New(Config{Threads: 1, Timeout: 30 * time.Second, MaxOutputBytes: 8 << 20})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "noise.mp4")
	fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-n",
		"-f", "lavfi", "-i", "testsrc2=s=64x64:r=60:d=4",
		"-f", "lavfi", "-i", "anoisesrc=color=white:amplitude=0.3:sample_rate=48000:duration=4:seed=41",
		"-c:v", "libx264", "-threads:v", "1", "-pix_fmt", "yuv420p", "-c:a", "alac", "-threads:a", "1", source)
	d := MultitrackDocument{Version: MultitrackLongVersion, FPS: 60, Canvas: Canvas{Width: 64, Height: 64}, DurationMS: 4000,
		Tracks: []MultitrackTrack{{ID: "video", Kind: "video", Layers: []MultitrackLayer{{ID: "clip", AssetID: videoID, DurationMS: 4000, Width: 64, Height: 64}}}}}
	resolve := func(context.Context, string) (string, error) { return source, nil }
	parts := []MultitrackSectionInput{{Path: filepath.Join(dir, "one.mp4"), StartMS: 0, EndMS: 2000}, {Path: filepath.Join(dir, "two.mp4"), StartMS: 2000, EndMS: 4000}}
	var aggregate int64
	for _, part := range parts {
		r, e := s.RenderMultitrackSection(ctx, d, part.StartMS, part.EndMS, resolve, part.Path, MultitrackRenderOptions{})
		if e != nil {
			t.Fatal(e)
		}
		aggregate += r.Output.SizeBytes
	}
	r, err := s.AssembleMultitrackSections(ctx, d, parts, filepath.Join(dir, "reference.mp4"), MultitrackRenderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	budget := (aggregate + r.Output.SizeBytes) / 2
	if budget <= r.Output.SizeBytes || budget >= aggregate {
		t.Fatalf("fixture needs input > output: input=%d final=%d", aggregate, r.Output.SizeBytes)
	}
	bounded, err := New(Config{Threads: 1, Timeout: 30 * time.Second, MaxOutputBytes: budget})
	if err != nil {
		t.Fatal(err)
	}
	out, err := bounded.AssembleMultitrackSections(ctx, d, parts, filepath.Join(dir, "bounded.mp4"), MultitrackRenderOptions{})
	if err != nil {
		t.Fatalf("aggregate=%d remaining=%d final=%d: %v", aggregate, budget, r.Output.SizeBytes, err)
	}
	if out.Output.SizeBytes >= budget || out.Output.SizeBytes != r.Output.SizeBytes {
		t.Fatalf("output budget/determinism: %d reference %d budget %d", out.Output.SizeBytes, r.Output.SizeBytes, budget)
	}
	tooSmall, err := New(Config{Threads: 1, Timeout: 30 * time.Second, MaxOutputBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	denied := filepath.Join(dir, "denied.mp4")
	if _, err = tooSmall.AssembleMultitrackSections(ctx, d, parts, denied, MultitrackRenderOptions{}); err == nil {
		t.Fatal("too-small output budget accepted")
	}
	if _, err = os.Stat(denied); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("output published on failure: %v", err)
	}
	t.Logf("aggregate ALAC %d B > remaining output budget %d B > verified AAC MP4 %d B", aggregate, budget, out.Output.SizeBytes)
}
