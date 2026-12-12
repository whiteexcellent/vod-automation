package composition

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// A low-pixel, whole-engine CPU test, not a full-resolution VOD benchmark.
// Every one of 20 sections is independently rendered from a real moving
// source with nonzero 48 kHz audio before the final decoded MP4 audit.
func TestMultitrackAssemblyFFmpegThirtyMinutes(t *testing.T) {
	if os.Getenv("VOD_MULTITRACK_30MIN_SMOKE") != "1" {
		t.Skip("set VOD_MULTITRACK_30MIN_SMOKE=1")
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 175*time.Second)
	defer cancel()
	const chunkMS int64 = 90000
	const count = 20
	const fixtureLimit = 2 << 20
	s, err := New(Config{Threads: 1, Timeout: 170 * time.Second, MaxOutputBytes: fixtureLimit})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	stop := make(chan struct{})
	observed := make(chan smokeObservation, 1)
	go func() { observed <- smokeObserve(dir, stop, cancel, smokeMemoryInfo.Find() == nil) }()
	defer func() {
		close(stop)
		o := <-observed
		if o.diskErr != nil {
			t.Error(o.diskErr)
		}
		peak := uint64(0)
		for _, n := range o.peakByPID {
			peak = max(peak, n)
		}
		t.Logf("elapsed=%s host logical CPUs=%d encoder threads=1 sampled disk peak=%d B; sampled FFmpeg direct-child peak working set=%.2f MiB, samples=%d query errors=%d snapshot errors=%d (not total RSS or CPU time)", time.Since(start), runtime.NumCPU(), o.peakDiskBytes, float64(peak)/smokeMiB, o.samples, o.queryErrors, o.snapshotErrors)
	}()
	source := filepath.Join(dir, "moving-and-tone.mp4")
	fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-n",
		"-f", "lavfi", "-i", "color=c=black:s=64x64:r=60:d=90,drawbox=x=8:y=8:w=20:h=20:color=white:t=fill:enable='lt(mod(t,2),1)',drawbox=x=36:y=36:w=20:h=20:color=white:t=fill:enable='gte(mod(t,2),1)'",
		"-f", "lavfi", "-i", "sine=frequency=431:sample_rate=48000:duration=90,volume='if(lt(mod(t,10),0.5)+gte(mod(t,10),9.5),1,0)':eval=frame:precision=fixed",
		"-c:v", "libx264", "-preset", "veryfast", "-bf", "0", "-g", "120", "-threads:v", "1", "-pix_fmt", "yuv420p", "-c:a", "alac", "-sample_fmt:a", "s16p", "-threads:a", "1", "-fs", fmt.Sprint(fixtureLimit), source)
	src, err := s.media.Probe(ctx, source)
	if err != nil || src.DurationSeconds != 90 || src.SizeBytes >= fixtureLimit {
		t.Fatalf("fixture %+v %v", src, err)
	}
	before := digest(t, source)
	d := MultitrackDocument{Version: MultitrackLongVersion, FPS: 60, Canvas: Canvas{Width: 64, Height: 64}, DurationMS: count * chunkMS}
	track := MultitrackTrack{ID: "video", Kind: "video"}
	for i := 0; i < count; i++ {
		track.Layers = append(track.Layers, MultitrackLayer{ID: fmt.Sprintf("clip%d", i), AssetID: videoID, StartMS: int64(i) * chunkMS, DurationMS: chunkMS, Width: 64, Height: 64})
	}
	d.Tracks = []MultitrackTrack{track}
	plans, err := PlanMultitrackChunks(d, 0, d.DurationMS, chunkMS)
	if err != nil || len(plans) != count {
		t.Fatalf("chunk plans=%d: %v", len(plans), err)
	}
	resolve := func(context.Context, string) (string, error) { return source, nil }
	var parts []MultitrackSectionInput
	var aggregate int64
	for i, p := range plans {
		part := MultitrackSectionInput{Path: filepath.Join(dir, fmt.Sprintf("part-%02d.mp4", i)), StartMS: p.StartMS, EndMS: p.EndMS}
		r, e := s.RenderMultitrackSection(ctx, d, part.StartMS, part.EndMS, resolve, part.Path, MultitrackRenderOptions{})
		if e != nil {
			t.Fatalf("section %d/%d elapsed=%s: %v", i+1, count, time.Since(start), e)
		}
		parts = append(parts, part)
		aggregate += r.Output.SizeBytes
		if (i+1)%5 == 0 {
			t.Logf("rendered %d/%d sections, %d B, wall=%s", i+1, count, aggregate, time.Since(start))
		}
	}
	// Combined maximum fixture and section files 42 MiB, final cap 32 MiB.
	// The live sampler cancels if total logical scratch exceeds 80 MiB.
	assembler, err := New(Config{Threads: 1, Timeout: 170 * time.Second, MaxOutputBytes: 32 << 20})
	if err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(dir, "final.mp4")
	r, err := assembler.AssembleMultitrackSections(ctx, d, parts, output, MultitrackRenderOptions{})
	if err != nil {
		t.Fatalf("assembly after %s: %v", time.Since(start), err)
	}
	v, _ := r.Output.Video()
	a, _ := r.Output.Audio()
	if v.FrameCount != 108000 || v.FPS() != 60 || a.Codec != "aac" || math.Round(a.DurationSeconds*48000) != 86400000 || digest(t, source) != before {
		t.Fatalf("final output/source %+v", r)
	}
	// Verify actual moving luminance and audio signal around the middle join
	// using bounded samples rather than buffering the decoded 30-minute file.
	frame := func(at string) []byte {
		return fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-ss", at, "-i", output, "-map", "0:v:0", "-frames:v", "1", "-threads:v", "1", "-pix_fmt", "yuv420p", "-f", "rawvideo", "-")
	}
	f1, f2 := frame("900.2"), frame("901.2")
	if len(f1) != 64*64*3/2 || len(f2) != len(f1) || f1[10*64+10] < 180 || f1[40*64+40] > 50 || f2[10*64+10] > 50 || f2[40*64+40] < 180 {
		t.Fatal("moving image content was not preserved after middle seam")
	}
	pcm := fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-ss", "899.8", "-i", output, "-map", "0:a:0", "-t", "0.4", "-ac", "2", "-ar", "48000", "-f", "s16le", "-")
	if len(pcm) != 19200*4 {
		t.Fatalf("audio seam sample length=%d", len(pcm))
	}
	for i := 0; i < 2; i++ {
		var energy float64
		for j := i * 9600 * 4; j < (i+1)*9600*4; j += 2 {
			x := float64(int16(binary.LittleEndian.Uint16(pcm[j:])))
			energy += x * x
		}
		if rms := math.Sqrt(energy / 19200); rms < 300 {
			t.Fatalf("audio signal missing on side %d of seam: RMS %.1f", i, rms)
		}
	}
	t.Logf("whole 1800s/60fps: %d decoded frames, %.0f presentation audio samples, %d verified sections, aggregate=%d B final=%d B source=%d B, source digest unchanged; moving video and nonzero audio at middle seam", v.FrameCount, a.DurationSeconds*48000, len(parts), aggregate, r.Output.SizeBytes, src.SizeBytes)
}
