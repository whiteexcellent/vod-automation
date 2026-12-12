package download

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/media"
)

// Deliberately opt-in: the media-slot owner must authorize execution. This
// fixture uses only a generated four-second source, local files and injected
// HTTP responses. No network transport, provider or credentials are involved.
func TestAuthorizedQualityNative60FPS(t *testing.T) {
	if os.Getenv("VOD_AUTHORIZED_MEDIA_NATIVE_TEST") != "1" {
		t.Skip("requires explicit native media test slot")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	dir := t.TempDir()
	source := filepath.Join(dir, "source.mp4")
	playlistPath := filepath.Join(dir, "source.m3u8")
	ffmpeg := os.Getenv("VOD_AUTHORIZED_TEST_FFMPEG")
	if ffmpeg == "" {
		ffmpeg = "ffmpeg"
	}
	ffprobe := os.Getenv("VOD_AUTHORIZED_TEST_FFPROBE")
	if ffprobe == "" {
		ffprobe = "ffprobe"
	}
	run := func(binary string, args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("local fixture command failed: %v %s", err, out)
		}
		return out
	}
	run(ffmpeg, "-hide_banner", "-loglevel", "error", "-nostdin", "-filter_threads", "1",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=60",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", "4", "-c:v", "libx264", "-threads", "1", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-g", "120", "-keyint_min", "120", "-sc_threshold", "0", "-bf", "0",
		"-c:a", "aac", "-ar", "48000", "-ac", "2", "-movflags", "+faststart", "-n", source)
	run(ffmpeg, "-hide_banner", "-loglevel", "error", "-nostdin", "-i", source, "-map", "0:v:0", "-map", "0:a:0", "-c", "copy",
		"-f", "hls", "-hls_time", "2", "-hls_playlist_type", "vod", "-hls_segment_type", "mpegts", "-hls_flags", "independent_segments",
		"-hls_segment_filename", "part-%02d.ts", "-n", playlistPath)
	read := func(path string) []byte {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil || len(data) == 0 || len(data) > 8<<20 {
			t.Fatalf("fixture size=%d error=%v", len(data), err)
		}
		return data
	}
	mp4 := read(source)
	playlist := read(playlistPath)
	base, err := validateHLSURL("https://media.example.test/source.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := parsePlaylist(playlist, base, base)
	if err != nil || len(parsed.segments) != 2 {
		t.Fatalf("generated playlist rejected: segments=%d error=%v", len(parsed.segments), err)
	}
	segmentData := map[string][]byte{}
	var ts []byte
	var peakSegmentBytes int64
	for _, uri := range parsed.segments {
		name := filepath.Base(uri.Path)
		if !strings.HasPrefix(name, "part-") || !strings.HasSuffix(name, ".ts") {
			t.Fatal("unexpected local fixture segment")
		}
		data := read(filepath.Join(dir, name))
		peakSegmentBytes = max(peakSegmentBytes, int64(len(data)))
		segmentData[uri.Path] = data
		ts = append(ts, data...)
	}
	if len(ts) > 8<<20 {
		t.Fatal("fixture exceeds bounded test cap")
	}
	directReq := testRequest(t, int64(len(mp4)))
	directReq.CheckpointID = "native_direct"
	direct, err := download(ctx, directReq, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return response(r, 200, int64(len(mp4)), bytes.NewReader(mp4)), nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	requirePublished(t, directReq, false, mp4)
	hlsReq := hlsRequest(t, int64(len(ts)))
	hlsReq.URL = "https://media.example.test/master.m3u8"
	hlsReq.CheckpointID = "native_hls"
	hlsReq.QualityHeight = 180
	// Two exact two-second segments: advertise the measured peak/average
	// payload rates. Do not invent a codec profile string for this fixture.
	if parsed.duration != 4*time.Second {
		t.Fatalf("unexpected fixture playlist duration %s", parsed.duration)
	}
	master := fmt.Sprintf("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=%d,AVERAGE-BANDWIDTH=%d,RESOLUTION=320x180,FRAME-RATE=60.000\nsource.m3u8\n", peakSegmentBytes*4, int64(len(ts))*2)
	hls, err := downloadHLS(ctx, hlsReq, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/master.m3u8":
			return playlistResponse(r, master), nil
		case "/source.m3u8":
			return playlistResponse(r, string(playlist)), nil
		default:
			data, exists := segmentData[r.URL.Path]
			if !exists {
				return nil, fmt.Errorf("unexpected local fixture request")
			}
			return tsResponse(r, data), nil
		}
	}))
	if err != nil || hls.Width != 320 || hls.Height != 180 || hls.FPS != 60 || hls.Segments != 2 || hls.DurationMS != 4000 {
		t.Fatalf("advertised native HLS %+v %v", hls, err)
	}
	requirePublished(t, hlsReq, true, ts)
	// This fixture has no B-frames and a 90 kHz TS clock. Check every
	// transition, including the interior segment boundary. A valid file
	// duration alone cannot distinguish a repeated segment from a good one.
	packetCheck := func(path, stream string, step int64) (int, error) {
		var probe struct {
			Packets []struct {
				PTS *int64 `json:"pts"`
				DTS *int64 `json:"dts"`
			} `json:"packets"`
		}
		raw := run(ffprobe, "-v", "quiet", "-protocol_whitelist", "file", "-format_whitelist", "mpegts", "-select_streams", stream, "-show_entries", "packet=pts,dts", "-of", "json", path)
		if err := json.Unmarshal(raw, &probe); err != nil || len(probe.Packets) < 2 {
			t.Fatalf("missing %s packets: %v", stream, err)
		}
		for i, p := range probe.Packets {
			if p.PTS == nil || p.DTS == nil || *p.PTS != *p.DTS {
				return i, fmt.Errorf("missing or reordered timestamp")
			}
			if i > 0 && *p.PTS-*probe.Packets[i-1].PTS != step {
				return i, fmt.Errorf("timestamp jump at packet %d", i)
			}
		}
		return len(probe.Packets), nil
	}
	bad := filepath.Join(dir, "repeated.ts")
	first := segmentData[parsed.segments[0].Path]
	if err := os.WriteFile(bad, bytes.Repeat(first, 2), 0600); err != nil {
		t.Fatal(err)
	}
	for _, track := range []struct {
		stream  string
		step    int64
		minimum int
	}{{"v:0", 1500, 240}, {"a:0", 1920, 187}} {
		n, err := packetCheck(hlsReq.Destination, track.stream, track.step)
		if err != nil || n < track.minimum {
			t.Fatalf("%s packets %d: %v", track.stream, n, err)
		}
		seam, err := packetCheck(bad, track.stream, track.step)
		if err == nil || seam < 1 {
			t.Fatalf("%s repeated segment escaped detection", track.stream)
		}
		t.Logf("%s continuous packets=%d repeated segment rejected at packet=%d", track.stream, n, seam)
	}
	engine, err := media.New(media.Config{FFmpeg: ffmpeg, FFprobe: ffprobe, MaxConcurrent: 1, ProbeTimeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range []struct {
		name, path string
		bytes      int64
		digest     string
	}{
		{"source", source, int64(len(mp4)), digestBytes(mp4)},
		{"direct", directReq.Destination, direct.Bytes, direct.SHA256},
		{"HLS", hlsReq.Destination, hls.Bytes, hls.SHA256},
	} {
		info, err := engine.Probe(ctx, entry.path)
		if err != nil {
			t.Fatal(err)
		}
		v, video := info.Video()
		a, audio := info.Audio()
		if !video || !audio || v.Width != 320 || v.Height != 180 || v.Codec != "h264" ||
			v.AverageFrameRate == "" || v.AverageFrameRate == "0/0" || math.Abs(v.FPS()-60) > 0.01 ||
			a.Codec != "aac" || a.SampleRate != 48000 || a.Channels != 2 || info.SizeBytes != entry.bytes || math.Abs(info.DurationSeconds-4) > 0.15 {
			t.Fatalf("%s independent probe %+v", entry.name, info)
		}
		timing := info.AudioVideoTiming()
		if timing == nil || timing.EndOffsetSeconds == nil || math.Abs(timing.StartOffsetSeconds) > 0.15 || math.Abs(*timing.EndOffsetSeconds) > 0.15 {
			t.Fatalf("%s A/V timing %+v", entry.name, timing)
		}
		var frameCount struct {
			Streams []struct {
				Count string `json:"nb_read_frames"`
			} `json:"streams"`
		}
		raw := run(ffprobe, "-v", "error", "-protocol_whitelist", "file", "-format_whitelist", "mov,mpegts", "-select_streams", "v:0", "-count_frames", "-show_entries", "stream=nb_read_frames", "-of", "json", entry.path)
		if err := json.Unmarshal(raw, &frameCount); err != nil || len(frameCount.Streams) != 1 {
			t.Fatalf("%s frame-count probe %v", entry.name, err)
		}
		frames, err := strconv.Atoi(frameCount.Streams[0].Count)
		if err != nil || frames != 240 || digestBytes(read(entry.path)) != entry.digest {
			t.Fatalf("%s frames=%d digest=%s err=%v", entry.name, frames, entry.digest, err)
		}
		t.Logf("%s bytes=%d sha256=%s video=%dx%d average=%s frames=%d audio=%s/%d/%d duration=%.6f av_start=%.6f av_end=%.6f", entry.name, entry.bytes, entry.digest, v.Width, v.Height, v.AverageFrameRate, frames, a.Codec, a.SampleRate, a.Channels, info.DurationSeconds, timing.StartOffsetSeconds, *timing.EndOffsetSeconds)
	}
	if digestBytes(read(source)) != direct.SHA256 || digestBytes(ts) != hls.SHA256 {
		t.Fatal("native source or segment payload changed")
	}
}
