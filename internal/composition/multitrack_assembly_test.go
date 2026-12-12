package composition

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMultitrackAssemblyFFmpeg(t *testing.T) {
	if os.Getenv("VOD_COMPOSITION_FFMPEG_TEST") != "1" {
		t.Skip("set VOD_COMPOSITION_FFMPEG_TEST=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	s, err := New(Config{Threads: 1, Timeout: 45 * time.Second, MaxOutputBytes: 16 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if ok, e := s.FullRenderCapabilities(ctx); e != nil || !ok {
		t.Fatalf("capability: %v %v", ok, e)
	}
	if dig, e := s.FullRenderProfileDigest(ctx); e != nil || len(dig) != 64 {
		t.Fatalf("profile: %q %v", dig, e)
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "moving.mp4")
	fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-n", "-f", "lavfi", "-i", "testsrc2=s=96x64:r=60:d=4",
		"-f", "lavfi", "-i", "sine=frequency=431:sample_rate=48000:duration=4",
		"-c:v", "libx264", "-threads:v", "1", "-pix_fmt", "yuv420p", "-c:a", "alac", "-threads:a", "1", source)
	resolve := func(_ context.Context, id string) (string, error) {
		if id != videoID {
			return "", errors.New("unexpected source")
		}
		return source, nil
	}
	for _, fps := range []int{30, 60} {
		t.Run(fmt.Sprint(fps), func(t *testing.T) {
			d := MultitrackDocument{Version: MultitrackLongVersion, FPS: fps, Canvas: Canvas{Width: 96, Height: 64}, DurationMS: 1700,
				Tracks: []MultitrackTrack{{ID: "video", Kind: "video", Layers: []MultitrackLayer{
					{ID: "first", AssetID: videoID, StartMS: 0, DurationMS: 700, SourceStartMS: 200, Width: 96, Height: 64},
					{ID: "last", AssetID: videoID, StartMS: 1000, DurationMS: 700, SourceStartMS: 900, Width: 96, Height: 64},
				}}}}
			bounds := []int64{0, 300, 700, 1000, 1700}
			var parts []MultitrackSectionInput
			for i := 1; i < len(bounds); i++ {
				p := filepath.Join(dir, fmt.Sprintf("%d-part '%d'.mp4", fps, i))
				r, e := s.RenderMultitrackSection(ctx, d, bounds[i-1], bounds[i], resolve, p, MultitrackRenderOptions{})
				if e != nil {
					t.Fatalf("render %d: %v", i, e)
				}
				a, ok := r.Output.Audio()
				if !ok || a.Codec != "alac" {
					t.Fatalf("bad section audio %+v", a)
				}
				parts = append(parts, MultitrackSectionInput{Path: p, StartMS: bounds[i-1], EndMS: bounds[i]})
			}
			out := filepath.Join(dir, fmt.Sprintf("%d-final.mp4", fps))
			r, e := s.AssembleMultitrackSections(ctx, d, parts, out, MultitrackRenderOptions{})
			if e != nil {
				t.Fatal(e)
			}
			a, _ := r.Output.Audio()
			v, _ := r.Output.Video()
			if a.Codec != "aac" || v.FrameCount != multitrackFrames(d.DurationMS, fps) || r.ExpectedDurationMS != 1700 || !r.Reencoded {
				t.Fatalf("bad report %+v", r)
			}
			readVideo := func(p string) []byte {
				return fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-i", p, "-map", "0:v:0", "-threads", "1", "-pix_fmt", "yuv420p", "-f", "rawvideo", "-")
			}
			var expected []byte
			for _, p := range parts {
				expected = append(expected, readVideo(p.Path)...)
			}
			if got := readVideo(out); !bytes.Equal(got, expected) {
				t.Fatalf("stream copy differs from decoded sections: %d vs %d", len(got), len(expected))
			}
			readAudio := func(p string) []byte {
				return fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-i", p, "-map", "0:a:0", "-ac", "2", "-ar", "48000", "-f", "s16le", "-")
			}
			var pcm []byte
			for _, p := range parts {
				raw := readAudio(p.Path)
				if len(raw) != int((p.EndMS-p.StartMS)*48*4) {
					t.Fatalf("section PCM sample count %d", len(raw))
				}
				pcm = append(pcm, raw...)
			}
			// Compare the continuous source crossing 300ms to an independently
			// rendered whole range, not merely concatenated intermediate bytes.
			reference := filepath.Join(dir, fmt.Sprintf("%d-reference.mp4", fps))
			if _, e = s.RenderMultitrackSection(ctx, d, 0, d.DurationMS, resolve, reference, MultitrackRenderOptions{}); e != nil {
				t.Fatal(e)
			}
			refPCM := readAudio(reference)
			if len(refPCM) != len(pcm) {
				t.Fatal("reference sample count")
			}
			var phaseDot, phaseX2, phaseY2 float64
			for i := 200 * 48 * 4; i < 400*48*4; i += 2 {
				x := float64(int16(binary.LittleEndian.Uint16(pcm[i:])))
				y := float64(int16(binary.LittleEndian.Uint16(refPCM[i:])))
				phaseDot += x * y
				phaseX2 += x * x
				phaseY2 += y * y
			}
			phaseCorr := phaseDot / math.Sqrt(phaseX2*phaseY2)
			if math.IsNaN(phaseCorr) || phaseCorr < .999 || phaseY2/phaseX2 < .99 || phaseY2/phaseX2 > 1.01 {
				t.Fatalf("continuous source PCM phase around seam: %.6f ratio %.6f", phaseCorr, phaseY2/phaseX2)
			}
			refVideo := readVideo(reference)
			if len(refVideo) != len(expected) {
				t.Fatal("reference video frame count")
			}
			frameBytes := 96 * 64 * 3 / 2
			var maxMAE float64
			for frame := 0; frame < len(expected)/frameBytes; frame++ {
				var delta float64
				for j := frame * frameBytes; j < (frame+1)*frameBytes; j++ {
					delta += math.Abs(float64(expected[j]) - float64(refVideo[j]))
				}
				maxMAE = max(maxMAE, delta/float64(frameBytes))
			}
			if maxMAE > 7 {
				t.Fatalf("section content differs from continuous render: max MAE %.3f", maxMAE)
			}
			t.Logf("continuous source seam: PCM correlation %.6f, energy ratio %.6f; video max MAE %.3f", phaseCorr, phaseY2/phaseX2, maxMAE)
			got := readAudio(out)
			if len(got) < len(pcm) || len(got)-len(pcm) >= 1024*4 {
				t.Fatalf("final PCM samples %d vs %d", len(got)/4, len(pcm)/4)
			}
			for _, w := range [][2]int{{100, 650}, {1050, 1650}} {
				var dot, x2, y2 float64
				for i := w[0] * 48 * 4; i < w[1]*48*4; i += 2 {
					x := float64(int16(binary.LittleEndian.Uint16(pcm[i:])))
					y := float64(int16(binary.LittleEndian.Uint16(got[i:])))
					dot += x * y
					x2 += x * x
					y2 += y * y
				}
				corr := dot / math.Sqrt(x2*y2)
				if math.IsNaN(corr) || corr < .98 {
					t.Fatalf("AAC audio seam/phase mismatch %.5f", corr)
				}
				t.Logf("%dfps %d-%dms audio correlation %.5f", fps, w[0], w[1], corr)
			}
			for i := 750 * 48 * 4; i < 950*48*4; i += 2 {
				if x := int16(binary.LittleEndian.Uint16(pcm[i:])); x != 0 {
					t.Fatal("silent section not losslessly silent")
				}
				if x := int16(binary.LittleEndian.Uint16(got[i:])); x > 32 || x < -32 {
					t.Fatal("unexpected signal in silent gap")
				}
			}
			t.Logf("%d fps: %d exact decoded frames across %d sections, %d presentation audio samples, %d decoded", fps, v.FrameCount, len(parts), len(pcm)/4, len(got)/4)
			if _, e = s.AssembleMultitrackSections(ctx, d, parts, out, MultitrackRenderOptions{}); !errors.Is(e, os.ErrExist) {
				t.Fatalf("overwrite accepted: %v", e)
			}
			bad := append([]MultitrackSectionInput(nil), parts...)
			bad[1].StartMS++
			if _, e = s.AssembleMultitrackSections(ctx, d, bad, filepath.Join(dir, "bad.mp4"), MultitrackRenderOptions{}); !errors.Is(e, ErrInvalid) {
				t.Fatalf("bad coverage: %v", e)
			}
			// A fence/cancellation after the complete audit must never publish.
			if fps == 30 {
				changed := filepath.Join(dir, "changed-codec.mp4")
				fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-n", "-i", parts[1].Path, "-map", "0:v:0", "-map", "0:a:0", "-c:v", "libx264", "-profile:v", "baseline", "-bf", "0", "-threads:v", "1", "-c:a", "copy", "-video_track_timescale", "90000", "-movie_timescale", "1000", changed)
				bad = append([]MultitrackSectionInput(nil), parts...)
				bad[1].Path = changed
				badOut := filepath.Join(dir, "bad-codec-output.mp4")
				if _, e = s.AssembleMultitrackSections(ctx, d, bad, badOut, MultitrackRenderOptions{}); e == nil || !strings.Contains(e.Error(), "stream codec configuration or extradata differs") {
					t.Fatalf("mixed codec profile must be refused: %v", e)
				}
				if _, e = os.Stat(badOut); !errors.Is(e, os.ErrNotExist) {
					t.Fatalf("mixed codec output exists: %v", e)
				}
				fenced := filepath.Join(dir, "fenced.mp4")
				fctx, stop := context.WithCancel(ctx)
				defer stop()
				if _, e = s.AssembleMultitrackSections(fctx, d, parts, fenced, MultitrackRenderOptions{BeforePublish: func(context.Context) error { stop(); return nil }}); !errors.Is(e, context.Canceled) {
					t.Fatalf("canceled publication: %v", e)
				}
				if _, e = os.Stat(fenced); !errors.Is(e, os.ErrNotExist) {
					t.Fatalf("canceled output exists: %v", e)
				}
				// The same immutable files still produce a verified output after cancellation.
				if _, e = s.AssembleMultitrackSections(ctx, d, parts, fenced, MultitrackRenderOptions{}); e != nil {
					t.Fatal("retry", e)
				}
			}
		})
	}
}

func TestMultitrackAssemblyLongCoveragePreflight(t *testing.T) {
	d := MultitrackDocument{Version: MultitrackLongVersion, FPS: 30, Canvas: Canvas{Width: 64, Height: 64}, DurationMS: 800000,
		Tracks: []MultitrackTrack{{ID: "video", Kind: "video", Layers: []MultitrackLayer{{ID: "first", AssetID: videoID, StartMS: 0, DurationMS: 1000, Width: 64, Height: 64}}}}}
	s := &Service{slot: make(chan struct{}, 1), cfg: Config{Timeout: time.Minute}}
	ctx, stop := context.WithCancel(context.Background())
	stop()
	parts := []MultitrackSectionInput{{StartMS: 0, EndMS: 400000}, {StartMS: 400000, EndMS: 800000}}
	_, e := s.AssembleMultitrackSections(ctx, d, parts, "", MultitrackRenderOptions{})
	if !errors.Is(e, context.Canceled) {
		t.Fatalf("full timeline >600s rejected before cancellation: %v", e)
	}
}

// This opt-in smoke is intentionally small in pixels but exceeds the 600s
// single-range limit in actual decoded video and audio, not just preflight.
func TestMultitrackAssemblyFFmpegLongTimeline(t *testing.T) {
	if os.Getenv("VOD_COMPOSITION_LONG_FFMPEG_TEST") != "1" {
		t.Skip("set VOD_COMPOSITION_LONG_FFMPEG_TEST=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	s, err := New(Config{Threads: 1, Timeout: 3 * time.Minute, MaxOutputBytes: 16 << 20})
	if err != nil {
		t.Fatal(err)
	}
	d := MultitrackDocument{Version: MultitrackLongVersion, FPS: 30, Canvas: Canvas{Width: 64, Height: 64}, DurationMS: 600100,
		Tracks: []MultitrackTrack{{ID: "title", Kind: "text", Layers: []MultitrackLayer{{ID: "label", Text: "V3", Color: "#FFFFFF", FontSize: 14, StartMS: 0, DurationMS: 100, Width: 64, Height: 32}}}}}
	dir := t.TempDir()
	parts := []MultitrackSectionInput{{Path: filepath.Join(dir, "a.mp4"), StartMS: 0, EndMS: 300000}, {Path: filepath.Join(dir, "b.mp4"), StartMS: 300000, EndMS: 600100}}
	start := time.Now()
	for _, p := range parts {
		if _, err = s.RenderMultitrackSection(ctx, d, p.StartMS, p.EndMS, nil, p.Path, MultitrackRenderOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	r, err := s.AssembleMultitrackSections(ctx, d, parts, filepath.Join(dir, "long.mp4"), MultitrackRenderOptions{})
	if err != nil {
		t.Fatal(err)
	}
	v, _ := r.Output.Video()
	a, _ := r.Output.Audio()
	if v.FrameCount != 18003 || math.Round(a.DurationSeconds*48000) != 28804800 || r.ExpectedDurationMS != 600100 || a.Codec != "aac" {
		t.Fatalf("long report %+v", r)
	}
	t.Logf("actual %dms output: %d decoded frames, %.0f presentation samples, %d bytes, elapsed %s", r.ExpectedDurationMS, v.FrameCount, a.DurationSeconds*48000, r.Output.SizeBytes, time.Since(start))
}
