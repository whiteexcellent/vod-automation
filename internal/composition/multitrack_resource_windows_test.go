package composition

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// Longer synthetic overlap, not an acceptance measurement for a real VOD.
// Reuses the existing bounded Windows child-process memory/disk sampler.
func TestMultitrackResourceSmoke(t *testing.T) {
	if os.Getenv("VOD_MULTITRACK_RESOURCE_SMOKE") != "1" {
		t.Skip("set VOD_MULTITRACK_RESOURCE_SMOKE=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()
	ffmpeg, e := exec.LookPath("ffmpeg")
	if e != nil {
		t.Fatal(e)
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "source.mp4")
	fixtureCommand(t, ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-n", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=30:duration=120", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=120", "-c:v", "libx264", "-preset", "veryfast", "-crf", "25", "-threads:v", "1", "-pix_fmt", "yuv420p", "-c:a", "aac", "-b:a", "96k", "-threads:a", "1", "-t", "120", "-fs", strconv.Itoa(smokeFileLimit), source)
	before := digest(t, source)
	d := MultitrackDocument{Version: 2, Canvas: Canvas{Width: 320, Height: 180}, FPS: 30, DurationMS: 120000, Tracks: []MultitrackTrack{
		{ID: "base", Kind: "video", Layers: []MultitrackLayer{{ID: "base", AssetID: videoID, Width: 320, Height: 180, DurationMS: 120000, Gain: mtPtr(.6)}}},
		{ID: "overlap", Kind: "video", Layers: []MultitrackLayer{{ID: "pip", AssetID: videoID, Width: 160, Height: 90, StartMS: 20000, DurationMS: 60000, SourceStartMS: 10000, X: mtPtr(235), Y: mtPtr(65), Gain: mtPtr(0), FadeInMS: 1000, FadeOutMS: 1000}}},
		{ID: "text", Kind: "text", Layers: []MultitrackLayer{{ID: "title", Text: "120s overlap", Color: "#FFFFFF", FontSize: 20, Width: 250, Height: 40, StartMS: 1000, DurationMS: 118000, X: mtPtr(160), Y: mtPtr(155)}}},
	}}
	engine, e := New(Config{Threads: 1, Timeout: 130 * time.Second, MaxOutputBytes: smokeFileLimit})
	if e != nil {
		t.Fatal(e)
	}
	renderCtx, stopRender := context.WithCancel(ctx)
	defer stopRender()
	stop := make(chan struct{})
	observed := make(chan smokeObservation, 1)
	go func() { observed <- smokeObserve(dir, stop, stopRender, smokeMemoryInfo.Find() == nil) }()
	output := filepath.Join(dir, "output.mp4")
	start := time.Now()
	report, e := engine.RenderMultitrack(renderCtx, d, func(_ context.Context, id string) (string, error) {
		if id != videoID {
			return "", fmt.Errorf("unknown source")
		}
		return source, nil
	}, output)
	elapsed := time.Since(start)
	close(stop)
	o := <-observed
	if o.diskErr != nil {
		t.Fatal(o.diskErr)
	}
	if e != nil {
		t.Fatal(e)
	}
	if digest(t, source) != before {
		t.Fatal("source modified")
	}
	v, ok := report.Output.Video()
	if !ok || v.FrameCount != 3600 || v.FPS() != 30 || report.Output.SizeBytes >= smokeFileLimit {
		t.Fatalf("wrong output %+v", report)
	}
	peak := uint64(0)
	for _, n := range o.peakByPID {
		peak = max(peak, n)
	}
	t.Logf("120s 320x180 30fps overlapping video/text, threads=1, wall=%.3fs, frames=%d, output=%d B, peak sampled disk=%d B, source digest unchanged", elapsed.Seconds(), v.FrameCount, report.Output.SizeBytes, o.peakDiskBytes)
	t.Logf("observed FFmpeg direct-child peak working set %.2f MiB (%d samples, %d query errors, %d snapshot errors; not process tree)", float64(peak)/smokeMiB, o.samples, o.queryErrors, o.snapshotErrors)
}

// Sample the direct FFmpeg children and temporary disk while processing a
// bounded late range, not while pretending to render a full twelve-hour VOD.
func TestMultitrackLongRangeResourceSmoke(t *testing.T) {
	if os.Getenv("VOD_MULTITRACK_RESOURCE_SMOKE") != "1" {
		t.Skip("set VOD_MULTITRACK_RESOURCE_SMOKE=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	s, err := New(Config{Threads: 1, Timeout: 90 * time.Second, MaxOutputBytes: smokeFileLimit})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "long.mp4")
	fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-n", "-f", "lavfi", "-i", "testsrc2=s=160x90:r=30:d=620", "-c:v", "libx264", "-preset", "veryfast", "-crf", "34", "-threads:v", "1", "-g", "60", "-pix_fmt", "yuv420p", "-an", "-fs", strconv.Itoa(smokeFileLimit), src)
	info, err := s.media.Probe(ctx, src)
	if err != nil || info.DurationSeconds < 619.99 {
		t.Fatalf("long fixture: %+v %v", info, err)
	}
	before := digest(t, src)
	const late = int64(5 * 60 * 60 * 1000)
	d := MultitrackDocument{Version: MultitrackLongVersion, Canvas: Canvas{Width: 160, Height: 90}, FPS: 30, DurationMS: MaxMultitrackLongDurationMS, Tracks: []MultitrackTrack{{ID: "video", Kind: "video", Layers: []MultitrackLayer{{ID: "clip", AssetID: videoID, Width: 160, Height: 90, StartMS: late, DurationMS: 120000, SourceStartMS: 500000}}}}}
	renderCtx, stopRender := context.WithCancel(ctx)
	defer stopRender()
	stop := make(chan struct{})
	observed := make(chan smokeObservation, 1)
	go func() { observed <- smokeObserve(dir, stop, stopRender, smokeMemoryInfo.Find() == nil) }()
	start := time.Now()
	report, err := s.RenderMultitrackRangeWithOptions(renderCtx, d, late+60000, late+90000, func(_ context.Context, id string) (string, error) {
		if id != videoID {
			return "", fmt.Errorf("unknown source")
		}
		return src, nil
	}, filepath.Join(dir, "range.mp4"), MultitrackRenderOptions{})
	elapsed := time.Since(start)
	close(stop)
	o := <-observed
	if o.diskErr != nil {
		t.Fatal(o.diskErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	v, ok := report.Output.Video()
	if !ok || v.FrameCount != 900 || v.FPS() != 30 || digest(t, src) != before {
		t.Fatalf("output/source mismatch: %+v", report)
	}
	peak := uint64(0)
	for _, n := range o.peakByPID {
		peak = max(peak, n)
	}
	t.Logf("V3 620s 160x90 source=%d B, source range 560-590s, timeline 5h+60s, threads=1, wall=%.3fs, output=%d B, frames=%d, peak sampled disk=%d B, source digest unchanged", info.SizeBytes, elapsed.Seconds(), report.Output.SizeBytes, v.FrameCount, o.peakDiskBytes)
	t.Logf("observed FFmpeg direct-child peak working set %.2f MiB (%d samples, %d query errors, %d snapshot errors; not process tree)", float64(peak)/smokeMiB, o.samples, o.queryErrors, o.snapshotErrors)
}

// Bounded measurement of whole-project section encoding, decoded audits and
// final assembly. Sampling is of direct child processes, not system RAM.
func TestMultitrackFullResourceSmoke(t *testing.T) {
	if os.Getenv("VOD_MULTITRACK_FULL_RESOURCE_SMOKE") != "1" {
		t.Skip("set VOD_MULTITRACK_FULL_RESOURCE_SMOKE=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	s, e := New(Config{Threads: 1, Timeout: 120 * time.Second, MaxOutputBytes: smokeFileLimit})
	if e != nil {
		t.Fatal(e)
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "source.mp4")
	fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-n", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=30:duration=120", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=120", "-c:v", "libx264", "-preset", "veryfast", "-crf", "34", "-threads:v", "1", "-pix_fmt", "yuv420p", "-c:a", "aac", "-b:a", "64k", "-t", "120", src)
	before := digest(t, src)
	info, e := s.media.Probe(ctx, src)
	if e != nil {
		t.Fatal(e)
	}
	d := MultitrackDocument{Version: MultitrackLongVersion, Canvas: Canvas{Width: 160, Height: 90}, FPS: 30, DurationMS: 120000, Tracks: []MultitrackTrack{{ID: "v", Kind: "video", Layers: []MultitrackLayer{{ID: "clip", AssetID: videoID, DurationMS: 120000, Width: 160, Height: 90}}}}}
	renderCtx, stopRender := context.WithCancel(ctx)
	defer stopRender()
	stop := make(chan struct{})
	observed := make(chan smokeObservation, 1)
	go func() { observed <- smokeObserve(dir, stop, stopRender, smokeMemoryInfo.Find() == nil) }()
	start := time.Now()
	var inputs []MultitrackSectionInput
	resolve := func(_ context.Context, id string) (string, error) {
		if id != videoID {
			return "", fmt.Errorf("unknown source")
		}
		return src, nil
	}
	for i := 0; i < 2; i++ {
		p := filepath.Join(dir, fmt.Sprintf("section-%d.mp4", i))
		a, b := int64(i)*60000, int64(i+1)*60000
		_, e = s.RenderMultitrackSection(renderCtx, d, a, b, resolve, p, MultitrackRenderOptions{})
		if e != nil {
			break
		}
		inputs = append(inputs, MultitrackSectionInput{Path: p, StartMS: a, EndMS: b})
	}
	var report Report
	if e == nil {
		report, e = s.AssembleMultitrackSections(renderCtx, d, inputs, filepath.Join(dir, "full.mp4"), MultitrackRenderOptions{})
	}
	elapsed := time.Since(start)
	close(stop)
	o := <-observed
	if o.diskErr != nil {
		t.Fatal(o.diskErr)
	}
	if e != nil {
		t.Fatal(e)
	}
	v, ok := report.Output.Video()
	if !ok || v.FrameCount != 3600 || v.FPS() != 30 || digest(t, src) != before {
		t.Fatalf("output/source mismatch %+v", report)
	}
	peak := uint64(0)
	for _, n := range o.peakByPID {
		peak = max(peak, n)
	}
	t.Logf("V3 full 120s 160x90 30fps, 2 sections, source=%d B, wall=%.3fs, final=%d B, frames=%d, peak logical sampled disk=%d B; source digest unchanged", info.SizeBytes, elapsed.Seconds(), report.Output.SizeBytes, v.FrameCount, o.peakDiskBytes)
	t.Logf("observed direct FFmpeg child peak %.2f MiB (%d samples, %d query errors, %d snapshot errors; not process tree)", float64(peak)/smokeMiB, o.samples, o.queryErrors, o.snapshotErrors)
}
