package media

import (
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
	before, after := qualityPacketHashes(t, ctx, s, vfr), qualityPacketHashes(t, ctx, s, remux)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("remux changed compressed packet payload hashes or ordering within a stream")
	}
	t.Logf("remux packet SHA256 equality: video=%d audio=%d", len(before[0]), len(before[1]))
	qualityCadence(t, qualityFrameTimes(t, ctx, s, remux), vfrTimes, "VFR remux")
	qualityAudio(t, ctx, s, r.Output, 2)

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
