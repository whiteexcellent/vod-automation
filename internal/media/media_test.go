package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBoundedBuffer(t *testing.T) {
	b := boundedBuffer{limit: 4}
	if n, err := b.Write([]byte("abcdef")); n != 6 || err != nil {
		t.Fatalf("write = %d, %v", n, err)
	}
	if n, err := b.Write([]byte("gh")); n != 2 || err != nil {
		t.Fatalf("write = %d, %v", n, err)
	}
	if string(b.data) != "abcd" || !b.truncated {
		t.Fatalf("buffer = %+v", b)
	}
}

func TestProgressWriter(t *testing.T) {
	var updates []Progress
	w := &progressWriter{
		record: Progress{ExpectedSeconds: 2},
		update: func(p Progress) { updates = append(updates, p) },
	}
	_, _ = w.Write([]byte("frame=3\nout_time_"))
	_, _ = w.Write([]byte("us=500000\ntotal_size=128\nspeed=1x\nprogress=continue\n"))
	_, _ = w.Write([]byte(strings.Repeat("x", 5000) + "\nout_time_us=2100000\nprogress=end\n"))
	if len(updates) != 2 || updates[0].Fraction != 0.25 || updates[0].Bytes != 128 || updates[0].Frame != 3 || updates[0].EncodingFinished ||
		updates[1].Fraction != 1 || !updates[1].EncodingFinished {
		t.Fatalf("updates: %+v", updates)
	}
}

// The test executable acts as a controllable subprocess on Windows and Unix.
func TestMediaHelperProcess(t *testing.T) {
	mode := os.Getenv("VOD_MEDIA_TEST_HELPER")
	switch mode {
	case "sleep":
		time.Sleep(30 * time.Second)
		os.Exit(0)
	case "overflow":
		_, _ = os.Stdout.Write(bytes.Repeat([]byte("x"), probeOutputLimit+1))
		os.Exit(0)
	case "failure":
		_, _ = fmt.Fprint(os.Stderr, "fixture failure")
		os.Exit(7)
	}
}

func TestRunnerBoundsAndCancellation(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{slots: make(chan struct{}, 1)}
	t.Setenv("VOD_MEDIA_TEST_HELPER", "sleep")
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = s.run(ctx, 10*time.Second, exe, true, "-test.run=^TestMediaHelperProcess$")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancellation: %v", err)
	}
	if time.Since(start) > 8*time.Second {
		t.Fatal("cancelled subprocess did not return promptly")
	}
	t.Setenv("VOD_MEDIA_TEST_HELPER", "overflow")
	_, err = s.run(context.Background(), 10*time.Second, exe, true, "-test.run=^TestMediaHelperProcess$")
	if err == nil || !strings.Contains(err.Error(), "exceeds limit") {
		t.Fatalf("overflow: %v", err)
	}
	t.Setenv("VOD_MEDIA_TEST_HELPER", "failure")
	_, err = s.run(context.Background(), 10*time.Second, exe, true, "-test.run=^TestMediaHelperProcess$")
	if err == nil || !strings.Contains(err.Error(), "fixture failure") {
		t.Fatalf("diagnostics: %v", err)
	}
}

func TestPublishRefusesExistingDestination(t *testing.T) {
	dir := t.TempDir()
	src, target := filepath.Join(dir, "temp.mp4"), filepath.Join(dir, "existing.mp4")
	if err := os.WriteFile(src, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := publishFile(src, target); err == nil {
		t.Fatal("publish replaced existing destination")
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "original" {
		t.Fatalf("target modified: %q %v", got, err)
	}
}

func TestSegmentValidation(t *testing.T) {
	info := MediaInfo{DurationSeconds: 2}
	for _, seg := range []Segment{
		{Start: -time.Second},
		{End: -time.Second},
		{Start: time.Second, End: time.Second},
		{Start: 2 * time.Second},
		{End: 3 * time.Second},
	} {
		if err := validateSegment(seg, info); err == nil {
			t.Fatalf("accepted invalid segment: %+v", seg)
		}
	}
	if err := validateSegment(Segment{Start: time.Second, End: 2 * time.Second}, info); err != nil {
		t.Fatal(err)
	}
}

func testService(t *testing.T) *Service {
	t.Helper()
	s, err := New(Config{ProbeTimeout: 15 * time.Second, ProcessTimeout: 45 * time.Second})
	if err != nil {
		t.Skipf("FFmpeg/ffprobe unavailable: %v", err)
	}
	return s
}

func fixture(t *testing.T, s *Service, path string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-n",
		"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=60",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", "2", "-c:v", "libx264", "-threads:v", "2", "-pix_fmt", "yuv420p", "-c:a", "aac", path}
	if out, err := exec.CommandContext(ctx, s.ffmpeg, args...).CombinedOutput(); err != nil {
		t.Fatalf("create synthetic video: %v: %s", err, out)
	}
}

func checkMedia(t *testing.T, info MediaInfo, wantDuration float64) {
	t.Helper()
	v, ok := info.Video()
	if !ok || v.Width != 160 || v.Height != 90 || v.FPS() < 59 || v.FPS() > 61 {
		t.Fatalf("unexpected video: %+v", v)
	}
	if _, ok := info.Audio(); !ok {
		t.Fatal("missing audio")
	}
	if info.DurationSeconds < wantDuration-0.12 || info.DurationSeconds > wantDuration+0.12 {
		t.Fatalf("duration %.4f, wanted %.4f", info.DurationSeconds, wantDuration)
	}
}

func assertNoPartial(t *testing.T, dir string) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, ".vod-media-*"))
	if err != nil || len(paths) != 0 {
		t.Fatalf("partial directories: %v, %v", paths, err)
	}
}

func TestSyntheticMediaWorkflow(t *testing.T) {
	s := testService(t)
	ctx := context.Background()
	caps, err := s.Capabilities(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !caps.SoftwareH264 || !caps.SoftwareAAC {
		t.Skip("FFmpeg build lacks libx264 or AAC")
	}
	dir := t.TempDir()
	input := filepath.Join(dir, "source's video.mp4")
	fixture(t, s, input)
	original, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	info, err := s.Probe(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	checkMedia(t, info, 2)
	// A disguised local playlist must not be opened as an input demuxer.
	disguised := filepath.Join(dir, "playlist.mp4")
	if err := os.WriteFile(disguised, []byte("ffconcat version 1.0\n"+concatFileLine(input)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Probe(ctx, disguised); err == nil {
		t.Fatal("local concat playlist masquerading as an MP4 was accepted")
	}
	remux := filepath.Join(dir, "remux.mkv")
	r, err := s.Remux(ctx, input, remux)
	if err != nil {
		t.Fatal(err)
	}
	if r.Reencoded || r.Mode != ModeCopy || r.Output.Path != remux {
		t.Fatalf("remux report %+v", r)
	}
	checkMedia(t, r.Output, 2)
	trim := filepath.Join(dir, "trim.mp4")
	r, err = s.Trim(ctx, input, trim, 500*time.Millisecond, 1500*time.Millisecond, ModeAuto)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Reencoded || r.Mode != ModeEncode {
		t.Fatalf("trim report %+v", r)
	}
	checkMedia(t, r.Output, 1)
	progress := make(chan Progress, 16)
	bounded := filepath.Join(dir, "bounded.mp4")
	r, err = s.Export(ctx, ExportRequest{
		Output: bounded, Segments: []Segment{{Input: input}}, MaxOutputBytes: info.SizeBytes * 4, Progress: progress,
	})
	if err != nil {
		t.Fatalf("bounded export: %v", err)
	}
	checkMedia(t, r.Output, 2)
	close(progress)
	finished := false
	for p := range progress {
		finished = finished || p.EncodingFinished
	}
	if !finished {
		t.Fatal("missing FFmpeg progress end record")
	}
	tooLarge := filepath.Join(dir, "over-limit.mp4")
	if _, err := s.Export(ctx, ExportRequest{
		Output: tooLarge, Segments: []Segment{{Input: input}}, MaxOutputBytes: 1024,
	}); !errors.Is(err, ErrOutputLimit) {
		t.Fatalf("output size guard: %v", err)
	}
	if _, err := os.Stat(tooLarge); !os.IsNotExist(err) {
		t.Fatalf("over-limit output visible: %v", err)
	}
	concat := filepath.Join(dir, "concat.mp4")
	// Independent AAC files contain encoder priming. Verify that the
	// overlapping compressed timestamps are rejected in explicit Copy.
	r, err = s.Concat(ctx, []string{input, input}, concat, ModeCopy)
	if !errors.Is(err, ErrCopyConcatUnsafe) || !errors.Is(err, errCopyConcatAACSeam) ||
		!strings.Contains(err.Error(), "explicit encode") || r.Mode != ModeCopy ||
		r.Reencoded || r.UsedEncoder != "" || r.Quality == nil || !r.Quality.Blocking {
		t.Fatalf("unsafe AAC copy concat: %+v %v", r, err)
	}
	t.Logf("measured AAC copy refusal: %v", err)
	if _, err := os.Stat(concat); !os.IsNotExist(err) {
		t.Fatalf("unsafe AAC concat published: %v", err)
	}
	assertNoPartial(t, dir)
	// Auto may select a fresh encode only after conclusive bounded seam
	// evidence. Explicit Encode remains an independently tested route.
	sourceTimes := qualityFrameTimes(t, ctx, s, input)
	for _, tc := range []struct {
		mode         Mode
		path, reason string
	}{
		{ModeAuto, concat, "aac_concat_packet_seam"},
		{ModeEncode, filepath.Join(dir, "concat-explicit.mp4"), "explicit_encode"},
	} {
		r, err = s.Concat(ctx, []string{input, input}, tc.path, tc.mode)
		if err != nil || !r.Reencoded || r.Mode != ModeEncode || r.AudioMode != ModeEncode ||
			r.Reason != tc.reason || r.RequestedEncoder != "libx264" || r.UsedEncoder != "libx264" ||
			r.FallbackReason != "" || r.Quality == nil || r.Quality.Blocking {
			t.Fatalf("AAC concat %s: %+v %v", tc.mode, r, err)
		}
		if tc.mode == ModeAuto {
			validationCheck(t, *r.Quality, "evidence.concat.copyDecision", QualityTransformed, false)
		}
		checkMedia(t, r.Output, 4)
		concatTimes := qualityFrameTimes(t, ctx, s, tc.path)
		if len(sourceTimes) != 120 || len(concatTimes) != 240 {
			t.Fatalf("AAC encode video frame counts: source=%d output=%d", len(sourceTimes), len(concatTimes))
		}
		qualityCadence(t, concatTimes[:120], sourceTimes, string(tc.mode)+" AAC first segment")
		qualityCadence(t, concatTimes[120:], sourceTimes, string(tc.mode)+" AAC second segment")
		if join := concatTimes[120] - concatTimes[0]; join < 1.999 || join > 2.001 {
			t.Fatalf("AAC encode seam: %.9fs", join)
		}
		a, _ := r.Output.Audio()
		if a.SampleRate != 48000 || a.Channels != 1 || a.Codec != "aac" || a.DurationSeconds < 3.98 || a.DurationSeconds > 4.03 {
			t.Fatalf("AAC encode audio: %+v", a)
		}
		pcm := qualityCommand(t, ctx, s.ffmpeg, "-hide_banner", "-nostdin", "-loglevel", "error", "-threads", "1", "-i", tc.path, "-map", "0:a:0", "-c:a", "pcm_s16le", "-f", "s16le", "-")
		samples := len(pcm) / 2
		if len(pcm)%2 != 0 || samples < 192000-1024 || samples > 192000+1024 {
			t.Fatalf("AAC encode decoded samples: %d", samples)
		}
		if bytes.Equal(pcm[190000:194000], make([]byte, 4000)) {
			t.Fatal("AAC encode produced silence across the join")
		}
		t.Logf("%s AAC encode: %d decoded frames, %d decoded mono samples, reason=%s", tc.mode, len(concatTimes), samples, r.Reason)
	}
	edited := filepath.Join(dir, "edited.mp4")
	r, err = s.Export(ctx, ExportRequest{Output: edited, Segments: []Segment{
		{Input: input, Start: 250 * time.Millisecond, End: 750 * time.Millisecond},
		{Input: input, Start: time.Second, End: 1500 * time.Millisecond},
	}})
	if err != nil {
		t.Fatal(err)
	}
	checkMedia(t, r.Output, 1)
	if !r.Reencoded {
		t.Fatal("edited concat did not reencode")
	}
	if _, err = s.Remux(ctx, input, remux); err == nil {
		t.Fatal("existing output accepted")
	}
	if _, err = s.Remux(ctx, input, input); err == nil {
		t.Fatal("source overwrite accepted")
	}
	bad := filepath.Join(dir, "bad.invalidextension")
	if _, err = s.Remux(ctx, input, bad); err == nil {
		t.Fatal("invalid output format accepted")
	}
	if _, err = os.Stat(bad); !os.IsNotExist(err) {
		t.Fatalf("failed output visible: %v", err)
	}
	// H.264/AAC are not valid WebM codecs; exercise a failed FFmpeg process
	// after the temporary output directory has been created.
	incompatible := filepath.Join(dir, "bad.webm")
	if _, err = s.Remux(ctx, input, incompatible); err == nil {
		t.Fatal("incompatible WebM stream copy accepted")
	}
	if _, err = os.Stat(incompatible); !os.IsNotExist(err) {
		t.Fatalf("failed WebM output visible: %v", err)
	}
	cancelled := filepath.Join(dir, "cancelled.mp4")
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = s.Remux(cancelCtx, input, cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled export: %v", err)
	}
	if _, err = os.Stat(cancelled); !os.IsNotExist(err) {
		t.Fatalf("cancelled output visible: %v", err)
	}
	got, err := os.ReadFile(input)
	if err != nil || !bytes.Equal(got, original) {
		t.Fatalf("source changed: %v", err)
	}
	assertNoPartial(t, dir)
}
