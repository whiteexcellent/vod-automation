package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

const qualityFixtureLimit = 8 << 20

func qualityCommand(t *testing.T, ctx context.Context, binary string, args ...string) []byte {
	t.Helper()
	out, err := exec.CommandContext(ctx, binary, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("synthetic command failed: %v: %s", err, out)
	}
	return out
}

func qualityCommandMeasured(t *testing.T, ctx context.Context, binary string, args ...string) ([]byte, time.Duration, time.Duration) {
	t.Helper()
	cmd := exec.CommandContext(ctx, binary, args...)
	start := time.Now()
	out, err := cmd.CombinedOutput()
	wall := time.Since(start)
	if err != nil {
		t.Fatalf("measured synthetic command failed: %v: %s", err, out)
	}
	var cpu time.Duration
	if cmd.ProcessState != nil {
		cpu = cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()
	}
	return out, wall, cpu
}

func qualityFixture(t *testing.T, ctx context.Context, s *Service, dir, name, rate string, width, height, duration int, vf string) string {
	t.Helper()
	path := filepath.Join(dir, name+".mp4")
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-n", "-filter_threads", "1",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=%dx%d:rate=%s:duration=%d", width, height, rate, duration),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:sample_rate=48000:duration=%d", duration)}
	if vf != "" {
		args = append(args, "-vf", vf, "-fps_mode:v", "vfr", "-enc_time_base:v", "filter")
	}
	args = append(args, "-c:v", "libx264", "-preset", "veryfast", "-crf", "20", "-pix_fmt", "yuv420p",
		"-threads:v", "1", "-g", "120", "-c:a", "aac", "-b:a", "192k", "-ac", "2", "-threads:a", "1",
		"-t", strconv.Itoa(duration), "-fs", strconv.Itoa(qualityFixtureLimit), path)
	qualityCommand(t, ctx, s.ffmpeg, args...)
	info, err := s.Probe(ctx, path)
	if err != nil || math.Abs(info.DurationSeconds-float64(duration)) > .05 || info.SizeBytes >= qualityFixtureLimit {
		t.Fatalf("unexpected or truncated fixture: %+v, %v", info, err)
	}
	return path
}

func qualityDigest(t *testing.T, path string) [32]byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	var digest [32]byte
	copy(digest[:], h.Sum(nil))
	return digest
}

func qualityPacketHashes(t *testing.T, ctx context.Context, s *Service, path string) map[int][]string {
	t.Helper()
	out := qualityCommand(t, ctx, s.ffprobe, "-v", "error", "-show_packets", "-show_data_hash", "sha256",
		"-show_entries", "packet=stream_index,data_hash", "-of", "json", path)
	var raw struct {
		Packets []struct {
			Index int    `json:"stream_index"`
			Hash  string `json:"data_hash"`
		} `json:"packets"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		t.Fatal(err)
	}
	result := make(map[int][]string)
	for _, p := range raw.Packets {
		if !strings.HasPrefix(p.Hash, "SHA256:") {
			t.Fatal("missing packet SHA256")
		}
		result[p.Index] = append(result[p.Index], p.Hash)
	}
	if len(result) != 2 {
		t.Fatalf("expected two packet streams, found %d", len(result))
	}
	return result
}

func qualityFrameTimes(t *testing.T, ctx context.Context, s *Service, path string) []float64 {
	t.Helper()
	out := qualityCommand(t, ctx, s.ffprobe, "-v", "error", "-select_streams", "v:0",
		"-show_frames", "-show_entries", "frame=best_effort_timestamp_time", "-of", "json", path)
	var raw struct {
		Frames []struct {
			PTS string `json:"best_effort_timestamp_time"`
		} `json:"frames"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		t.Fatal(err)
	}
	times := make([]float64, 0, len(raw.Frames))
	for _, f := range raw.Frames {
		value, err := strconv.ParseFloat(f.PTS, 64)
		if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || (len(times) > 0 && value <= times[len(times)-1]) {
			t.Fatalf("invalid frame PTS %q (%v)", f.PTS, err)
		}
		times = append(times, value)
	}
	if len(times) == 0 {
		t.Fatal("no decoded frame timestamps")
	}
	return times
}

func qualityCadence(t *testing.T, got, want []float64, label string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s frame count: got %d, want %d", label, len(got), len(want))
	}
	maxDelta := 0.0
	for i := range got {
		maxDelta = math.Max(maxDelta, math.Abs((got[i]-got[0])-(want[i]-want[0])))
	}
	t.Logf("%s: %d decoded frames, maximum normalized PTS delta %.6fs", label, len(got), maxDelta)
	if maxDelta > .002 {
		t.Errorf("%s cadence changed by %.6fs (2ms tolerance)", label, maxDelta)
	}
}

func qualityAudio(t *testing.T, ctx context.Context, s *Service, info MediaInfo, duration float64) {
	t.Helper()
	a, ok := info.Audio()
	if !ok || a.Codec != "aac" || a.Channels != 2 || a.SampleRate != 48000 ||
		math.Abs(a.DurationSeconds-duration) > .06 {
		t.Fatalf("unexpected audio: %+v, want duration %.3fs", a, duration)
	}
	out := string(qualityCommand(t, ctx, s.ffmpeg, "-hide_banner", "-nostdin", "-loglevel", "info",
		"-threads", "1", "-i", info.Path, "-map", "0:a:0", "-af", "volumedetect", "-f", "null", "-"))
	for _, line := range strings.Split(out, "\n") {
		if _, after, ok := strings.Cut(line, "mean_volume:"); ok {
			fields := strings.Fields(after)
			if len(fields) > 0 {
				db, err := strconv.ParseFloat(fields[0], 64)
				if err != nil || math.IsNaN(db) || db < -40 || db > -5 {
					t.Fatalf("unexpected audio mean volume: %s", line)
				}
				t.Logf("AAC audio %d Hz, %d channels, %.3fs, mean volume %.1f dBFS", a.SampleRate, a.Channels, a.DurationSeconds, db)
				return
			}
		}
	}
	t.Fatal("missing decoded volume measurement")
}

func qualityFilteredSSIM(t *testing.T, ctx context.Context, s *Service, a, b, filter string) float64 {
	t.Helper()
	raw := qualityCommand(t, ctx, s.ffmpeg, "-hide_banner", "-nostdin", "-loglevel", "info",
		"-threads", "1", "-i", a, "-threads", "1", "-i", b, "-filter_complex_threads", "1",
		"-filter_complex", filter, "-map", "[out]", "-an", "-threads", "1", "-f", "null", "-")
	found := regexp.MustCompile(`All:([0-9.]+)`).FindStringSubmatch(string(raw))
	if len(found) != 2 {
		t.Fatal("missing SSIM result")
	}
	v, err := strconv.ParseFloat(found[1], 64)
	if err != nil || math.IsNaN(v) || v < 0 || v > 1 {
		t.Fatalf("invalid SSIM: %v %v", v, err)
	}
	return v
}

// Compare compressed payloads, decoded presentation cadence and non-keyframe
// trim against independently probed source frames, rather than metadata alone.
func TestMediaQualityMixedCadence(t *testing.T) {
	s := testService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	dir := t.TempDir()
	source := qualityFixture(t, ctx, s, dir, "cfr60", "60", 160, 90, 2, "")
	vfr := qualityFixture(t, ctx, s, dir, "vfr", "120", 160, 90, 2, "select='lt(n,120)*not(mod(n,2))+gte(n,120)*not(mod(n,5))'")
	orig, origVFR := qualityDigest(t, source), qualityDigest(t, vfr)
	cfrTimes, vfrTimes := qualityFrameTimes(t, ctx, s, source), qualityFrameTimes(t, ctx, s, vfr)
	if len(cfrTimes) != 120 || len(vfrTimes) != 84 {
		t.Fatalf("fixture frame counts: CFR=%d VFR=%d", len(cfrTimes), len(vfrTimes))
	}
	remux := filepath.Join(dir, "remux.mp4")
	r, err := s.Remux(ctx, vfr, remux)
	if err != nil || r.Reencoded {
		t.Fatalf("remux: %+v, %v", r, err)
	}
	if r.Quality == nil || r.Quality.Blocking || !r.Quality.PacketPTSVerified || r.Quality.MetadataOnly {
		t.Fatalf("VFR remux did not prove ordered compressed timestamps: %+v", r.Quality)
	}
	validationCheck(t, *r.Quality, "evidence.video.decodedFrameCount", QualityPreserved, false)
	validationCheck(t, *r.Quality, "evidence.video.decodedFramePTS", QualityPreserved, false)
	validationCheck(t, *r.Quality, "evidence.video.decodedCadence", QualityPreserved, false)
	validationCheck(t, *r.Quality, "evidence.audio[0].packet.trimSideData", QualityPreserved, false)
	sourceVideo, _ := r.Inputs[0].Video()
	outputVideo, _ := r.Output.Video()
	sourceFPS, outputFPS := qualityRatio(sourceVideo.AverageFrameRate), qualityRatio(outputVideo.AverageFrameRate)
	t.Logf("VFR aggregate header FPS: %.6f -> %.6f", sourceFPS, outputFPS)
	if math.Abs(sourceFPS-outputFPS) > sourceFPS*.01 {
		validationCheck(t, *r.Quality, fullCopyVFRRateField, QualityTransformed, false)
	}
	before, after := qualityPacketHashes(t, ctx, s, vfr), qualityPacketHashes(t, ctx, s, remux)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("remux changed compressed packet payload hashes or ordering within a stream")
	}
	t.Logf("remux packet SHA256 equality: video=%d audio=%d", len(before[0]), len(before[1]))
	qualityCadence(t, qualityFrameTimes(t, ctx, s, remux), vfrTimes, "VFR remux")
	qualityAudio(t, ctx, s, r.Output, 2)
	decodePCM := func(path string) []byte {
		return qualityCommand(t, ctx, s.ffmpeg, "-hide_banner", "-nostdin", "-loglevel", "error", "-threads", "1", "-i", path, "-map", "0:a:0", "-c:a", "pcm_s16le", "-f", "s16le", "-")
	}
	sourcePCM, remuxPCM := decodePCM(vfr), decodePCM(remux)
	if len(sourcePCM) == 0 || !bytes.Equal(sourcePCM, remuxPCM) {
		t.Fatalf("VFR remux decoded audio changed: source=%d output=%d bytes", len(sourcePCM), len(remuxPCM))
	}
	t.Logf("VFR remux exact decoded stereo PCM: %d samples/channel", len(sourcePCM)/4)

	mixed := filepath.Join(dir, "mixed.mp4")
	r, err = s.Export(ctx, ExportRequest{Output: mixed, Segments: []Segment{{Input: source}, {Input: vfr}}, Mode: ModeEncode, MaxOutputBytes: qualityFixtureLimit})
	if err != nil || !r.Reencoded {
		t.Fatalf("mixed export: %+v, %v", r, err)
	}
	mixedTimes := qualityFrameTimes(t, ctx, s, mixed)
	if len(mixedTimes) != len(cfrTimes)+len(vfrTimes) {
		t.Fatalf("mixed export frame count: %d, want %d", len(mixedTimes), len(cfrTimes)+len(vfrTimes))
	}
	qualityCadence(t, mixedTimes[:len(cfrTimes)], cfrTimes, "mixed CFR portion")
	qualityCadence(t, mixedTimes[len(cfrTimes):], vfrTimes, "mixed VFR portion")
	if math.Abs(mixedTimes[len(cfrTimes)]-mixedTimes[0]-2) > .035 || math.Abs(r.Output.DurationSeconds-4) > .06 {
		t.Errorf("mixed boundary/duration: %.6fs / %.6fs", mixedTimes[len(cfrTimes)], r.Output.DurationSeconds)
	}
	qualityAudio(t, ctx, s, r.Output, 4)

	trimmed := filepath.Join(dir, "trim.mp4")
	start, end := 517*time.Millisecond, 1483*time.Millisecond
	r, err = s.Trim(ctx, source, trimmed, start, end, ModeAuto)
	if err != nil || !r.Reencoded {
		t.Fatalf("trim: %+v, %v", r, err)
	}
	var expected []float64
	for _, pts := range cfrTimes {
		if pts >= start.Seconds() && pts < end.Seconds() {
			expected = append(expected, pts)
		}
	}
	trimTimes := qualityFrameTimes(t, ctx, s, trimmed)
	qualityCadence(t, trimTimes, expected, "non-keyframe trim")
	if math.Abs(r.Output.DurationSeconds-(end-start).Seconds()) > .04 || trimTimes[0] > .017 {
		t.Errorf("trim timing: first PTS=%.6fs, duration=%.6fs", trimTimes[0], r.Output.DurationSeconds)
	}
	qualityAudio(t, ctx, s, r.Output, (end - start).Seconds())
	// Decode the source independently and select the exact requested interval.
	// This detects a wrong seek offset even when output timestamps and length look correct.
	trimGraph := fmt.Sprintf("[0:v:0]trim=start=%.6f:end=%.6f,setpts=PTS-STARTPTS[a];[1:v:0]setpts=PTS-STARTPTS[b];[a][b]ssim=shortest=1[out]", start.Seconds(), end.Seconds())
	trimSSIM := qualityFilteredSSIM(t, ctx, s, source, trimmed, trimGraph)
	t.Logf("non-keyframe trim decoded content SSIM=%.6f", trimSSIM)
	if trimSSIM < .98 {
		t.Errorf("trim decoded content differs from requested source interval: SSIM %.6f", trimSSIM)
	}

	// A disk-ceiling failure must not publish output or alter either source.
	// The test also checks that the private staging directory vanishes.
	tooSmall := filepath.Join(dir, "limit.mp4")
	_, err = s.Export(ctx, ExportRequest{Output: tooSmall, Segments: []Segment{{Input: source}}, MaxOutputBytes: 1024})
	if !errors.Is(err, ErrOutputLimit) {
		t.Fatalf("disk ceiling: %v", err)
	}
	if _, err := os.Stat(tooSmall); !os.IsNotExist(err) {
		t.Fatalf("limited output published: %v", err)
	}
	if qualityDigest(t, source) != orig || qualityDigest(t, vfr) != origVFR {
		t.Fatal("source content changed")
	}
	assertNoPartial(t, dir)
}

// Distinct, complete CFR sources with lossless, unprimed audio must still
// support stream copy. Verify the real compressed packet sequence, decoded
// 60 FPS timing and every decoded audio sample across the seam.
func TestExportCopyConcatEvidenceNative(t *testing.T) {
	s := testService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	dir := t.TempDir()
	makeSource := func(name string, frequency int, hue int) string {
		p := filepath.Join(dir, name+".mp4")
		qualityCommand(t, ctx, s.ffmpeg, "-hide_banner", "-nostdin", "-loglevel", "error", "-n",
			"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=60:duration=1",
			"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=%d:sample_rate=48000:duration=1", frequency),
			"-filter_threads", "1", "-vf", fmt.Sprintf("hue=h=%d", hue), "-c:v", "libx264", "-preset", "veryfast",
			"-threads:v", "1", "-pix_fmt", "yuv420p", "-c:a", "alac", "-ac", "2", "-threads:a", "1", p)
		return p
	}
	a, b := makeSource("first", 440, 0), makeSource("second", 880, 90)
	origA, origB := qualityDigest(t, a), qualityDigest(t, b)
	out := filepath.Join(dir, "concat.mp4")
	r, err := s.Concat(ctx, []string{a, b}, out, ModeCopy)
	if err != nil || r.Reencoded || r.AudioMode != ModeCopy || r.Quality == nil || !r.Quality.PacketPTSVerified {
		t.Fatalf("safe copy concat: %+v %v", r, err)
	}
	validationCheck(t, *r.Quality, "evidence.concat.packetSeams", QualityPreserved, false)
	pa, pb, po := qualityPacketHashes(t, ctx, s, a), qualityPacketHashes(t, ctx, s, b), qualityPacketHashes(t, ctx, s, out)
	for index, first := range pa {
		want := append(append([]string(nil), first...), pb[index]...)
		if !reflect.DeepEqual(want, po[index]) {
			t.Fatalf("stream %d: ordered packet payload differs; want=%d got=%d", index, len(want), len(po[index]))
		}
	}
	ta, tb, to := qualityFrameTimes(t, ctx, s, a), qualityFrameTimes(t, ctx, s, b), qualityFrameTimes(t, ctx, s, out)
	if len(ta) != 60 || len(tb) != 60 || len(to) != 120 || math.Abs(to[60]-to[0]-1) > .001 {
		t.Fatalf("60 FPS seam: first=%d second=%d output=%d", len(ta), len(tb), len(to))
	}
	qualityCadence(t, to[:60], ta, "copy concat first")
	qualityCadence(t, to[60:], tb, "copy concat second")
	pcm := func(p string) []byte {
		return qualityCommand(t, ctx, s.ffmpeg, "-hide_banner", "-nostdin", "-loglevel", "error",
			"-threads", "1", "-i", p, "-map", "0:a:0", "-c:a", "pcm_s16le", "-f", "s16le", "-")
	}
	pcmA, pcmB, pcmOut := pcm(a), pcm(b), pcm(out)
	if len(pcmA) != 48000*2*2 || len(pcmB) != len(pcmA) || !bytes.Equal(pcmOut, append(pcmA, pcmB...)) {
		t.Fatalf("decoded audio sample continuity mismatch: %d %d %d bytes", len(pcmA), len(pcmB), len(pcmOut))
	}
	if qualityDigest(t, a) != origA || qualityDigest(t, b) != origB {
		t.Fatal("copy concat changed source bytes")
	}
	t.Logf("copy concat: %d video frames, %d audio packets, %d decoded stereo samples per channel", len(to), len(po[1]), len(pcmOut)/4)
	assertNoPartial(t, dir)
}

// This 120-second synthetic two-source fixture exercises the bounded streaming
// proof with CFR, VFR, ALAC audio and mov_text subtitles. It never reads user
// media; all inputs are generated from fixed lavfi sources and local SRT text.
func TestMediaQualityLongStreamingConcat(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skipf("FFmpeg unavailable: %v", err)
	}
	s, err := New(Config{FFmpeg: ffmpeg, ProbeTimeout: 15 * time.Second, ProcessTimeout: 180 * time.Second, MaxConcurrent: 1})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()
	dir := t.TempDir()
	makeSource := func(name string, frequency int, subtitle string, vfr bool) (string, time.Duration, time.Duration) {
		t.Helper()
		srt := filepath.Join(dir, name+".srt")
		body := "1\n00:00:05,000 --> 00:00:10,000\n" + subtitle + " first\n\n" +
			"2\n00:00:25,000 --> 00:00:30,000\n" + subtitle + " middle\n\n" +
			"3\n00:00:55,000 --> 00:01:00,000\n" + subtitle + " final\n"
		if err := os.WriteFile(srt, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name+".mp4")
		args := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-n", "-filter_threads", "1",
			"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=60:duration=60",
			"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=%d:sample_rate=48000:duration=60", frequency),
			"-i", srt, "-map", "0:v:0", "-map", "1:a:0", "-map", "2:s:0"}
		if vfr {
			args = append(args, "-vf", "select='lt(n,1800)*not(mod(n,2))+gte(n,1800)*not(mod(n,3))'")
		}
		args = append(args, "-fps_mode:v", "vfr", "-enc_time_base:v", "1/60000",
			"-c:v", "libx264", "-preset", "ultrafast", "-crf", "30", "-threads:v", "1", "-pix_fmt", "yuv420p", "-g", "120",
			"-c:a", "alac", "-ac", "2", "-threads:a", "1", "-c:s", "mov_text", "-t", "60", "-video_track_timescale", "60000", path)
		_, wall, cpu := qualityCommandMeasured(t, ctx, s.ffmpeg, args...)
		return path, wall, cpu
	}
	first, firstWall, firstCPU := makeSource("synthetic-cfr", 440, "source A", false)
	second, secondWall, secondCPU := makeSource("synthetic-vfr", 880, "source B", true)
	firstSHA, secondSHA := qualityDigest(t, first), qualityDigest(t, second)
	a, err := s.Probe(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Probe(ctx, second)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Streams) != 3 || len(b.Streams) != 3 || !copyCompatible(a, b) ||
		!qualityLongPacketEligible(a) || !qualityLongPacketEligible(b) {
		t.Fatalf("synthetic CFR/VFR stream inventory not copy compatible: A=%+v B=%+v", a.Streams, b.Streams)
	}
	if _, ok := qualityLongDecodeEligible(a); !ok {
		t.Fatal("synthetic CFR fixture exceeds the declared long decode budget")
	}
	if _, ok := qualityLongDecodeEligible(b); !ok {
		t.Fatal("synthetic VFR fixture exceeds the declared long decode budget")
	}
	output := filepath.Join(dir, "synthetic-long-concat.mp4")
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	report, err := s.Export(ctx, ExportRequest{
		Output: output, Segments: []Segment{{Input: first}, {Input: second}},
		Mode: ModeCopy, Threads: 1, MaxOutputBytes: 128 << 20,
	})
	exportWall := time.Since(start)
	if err != nil {
		t.Fatalf("120-second streaming copy concat: %+v %v", report, err)
	}
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	if report.Mode != ModeCopy || report.Reencoded || report.UsedEncoder != "copy" ||
		report.Quality == nil || report.Quality.Blocking || !report.Quality.PacketPTSVerified {
		t.Fatalf("long streaming concat report: %+v", report)
	}
	validationCheck(t, *report.Quality, "evidence.concat.stream[0].packetSequence", QualityPreserved, false)
	validationCheck(t, *report.Quality, "evidence.concat.stream[1].packetSequence", QualityPreserved, false)
	validationCheck(t, *report.Quality, "evidence.concat.stream[2].packetSequence", QualityPreserved, false)
	validationCheck(t, *report.Quality, "evidence.video.decodedFrameCount", QualityPreserved, false)
	validationCheck(t, *report.Quality, "evidence.video.decodedFramePTS", QualityPreserved, false)
	validationCheck(t, *report.Quality, "evidence.video.decodedCadence", QualityPreserved, false)
	validationCheck(t, *report.Quality, "evidence.video.internalJoins", QualityPreserved, false)
	outputSHA := qualityDigest(t, output)
	if fmt.Sprintf("%x", outputSHA) != report.OutputSHA256 {
		t.Fatalf("published output SHA mismatch: report=%s actual=%x", report.OutputSHA256, outputSHA)
	}
	firstFrames := qualityFrameTimes(t, ctx, s, first)
	secondFrames := qualityFrameTimes(t, ctx, s, second)
	outputFrames := qualityFrameTimes(t, ctx, s, output)
	if len(firstFrames) < 3000 || len(secondFrames) < 1000 || len(outputFrames) != len(firstFrames)+len(secondFrames) {
		t.Fatalf("long fixture decoded frame counts: CFR=%d VFR=%d output=%d", len(firstFrames), len(secondFrames), len(outputFrames))
	}
	qualityCadence(t, outputFrames[:len(firstFrames)], firstFrames, "long CFR segment")
	qualityCadence(t, outputFrames[len(firstFrames):], secondFrames, "long VFR segment")
	decodePCM := func(path string) ([]byte, time.Duration, time.Duration) {
		return qualityCommandMeasured(t, ctx, s.ffmpeg, "-hide_banner", "-nostdin", "-loglevel", "error", "-threads", "1",
			"-i", path, "-map", "0:a:0", "-c:a", "pcm_s16le", "-f", "s16le", "-")
	}
	pcmA, pcmAWall, pcmACPU := decodePCM(first)
	pcmB, pcmBWall, pcmBCPU := decodePCM(second)
	pcmOut, pcmOutWall, pcmOutCPU := decodePCM(output)
	wantPCM := append(append([]byte(nil), pcmA...), pcmB...)
	if len(pcmA) != 60*48000*2*2 || len(pcmB) != len(pcmA) || !bytes.Equal(pcmOut, wantPCM) {
		t.Fatalf("long ALAC decoded sample continuity: A=%d B=%d output=%d", len(pcmA), len(pcmB), len(pcmOut))
	}
	if qualityDigest(t, first) != firstSHA || qualityDigest(t, second) != secondSHA {
		t.Fatal("long synthetic source changed during copy concat")
	}
	info, err := os.Stat(output)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("synthetic provenance: lavfi testsrc2 160x90/60fps + sine 48kHz; CFR 60s and VFR 60s select(30s/30s: every 2nd/every 3rd frame); local SRT mov_text; ALAC stereo; all generated in %s", dir)
	t.Logf("source SHA256: CFR=%x VFR=%x", firstSHA, secondSHA)
	t.Logf("output SHA256=%s bytes=%d frames=%d (CFR=%d,VFR=%d) exact ALAC PCM=%d bytes", report.OutputSHA256, info.Size(), len(outputFrames), len(firstFrames), len(secondFrames), len(pcmOut))
	t.Logf("wall: fixture CFR=%s VFR=%s export=%s PCM decode A/B/out=%s/%s/%s; child CPU: fixture CFR=%s VFR=%s PCM A/B/out=%s/%s/%s; Go heap sys before/after=%d/%d bytes, total alloc delta=%d bytes",
		firstWall, secondWall, exportWall, pcmAWall, pcmBWall, pcmOutWall,
		firstCPU, secondCPU, pcmACPU, pcmBCPU, pcmOutCPU, before.HeapSys, after.HeapSys, after.TotalAlloc-before.TotalAlloc)
	assertNoPartial(t, dir)
}
