//go:build windows

package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const nativeHardwareExportScratchLimit = 64 << 20

type nativeHardwareExportStream struct {
	Index       int    `json:"index"`
	Codec       string `json:"codec_name"`
	Type        string `json:"codec_type"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	PixelFormat string `json:"pix_fmt"`
	FrameRate   string `json:"r_frame_rate"`
	AverageRate string `json:"avg_frame_rate"`
	Start       string `json:"start_time"`
	Duration    string `json:"duration"`
	Frames      string `json:"nb_read_frames"`
	SampleRate  string `json:"sample_rate"`
	Channels    int    `json:"channels"`
}

type nativeHardwareExportProbe struct {
	Streams []nativeHardwareExportStream `json:"streams"`
	Format  struct {
		Duration string `json:"duration"`
		Size     string `json:"size"`
	} `json:"format"`
}

func nativeHardwareExportScratchBytes(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return errors.New("unexpected symlink in native media scratch")
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("unexpected non-regular entry in native media scratch")
		}
		total += info.Size()
		return nil
	})
	return total, err
}

func nativeHardwareExportHash(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.CopyBuffer(h, f, make([]byte, 64<<10)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func nativeHardwareExportInspect(ctx context.Context, s *Service, path string) (nativeHardwareExportProbe, error) {
	var result nativeHardwareExportProbe
	args := []string{"-v", "error", "-count_frames", "-show_streams", "-show_format", "-show_entries",
		"stream=index,codec_name,codec_type,width,height,pix_fmt,r_frame_rate,avg_frame_rate,start_time,duration,nb_read_frames,sample_rate,channels:format=duration,size",
		"-of", "json", path}
	out, err := s.run(ctx, 10*time.Second, s.ffprobe, true, args...)
	if err != nil {
		return result, err
	}
	if err := json.Unmarshal(out, &result); err != nil {
		return result, err
	}
	if len(result.Streams) == 0 {
		return result, errors.New("independent ffprobe returned no streams")
	}
	return result, nil
}

func nativeHardwareExportFrames(ctx context.Context, s *Service, path string) ([]float64, error) {
	args := []string{"-v", "error", "-select_streams", "v:0", "-show_frames", "-show_entries", "frame=best_effort_timestamp_time", "-of", "json", path}
	out, err := s.run(ctx, 10*time.Second, s.ffprobe, true, args...)
	if err != nil {
		return nil, err
	}
	var raw struct {
		Frames []struct {
			PTS string `json:"best_effort_timestamp_time"`
		} `json:"frames"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, err
	}
	pts := make([]float64, 0, len(raw.Frames))
	for _, frame := range raw.Frames {
		v, err := strconv.ParseFloat(frame.PTS, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, fmt.Errorf("invalid decoded frame PTS %q", frame.PTS)
		}
		pts = append(pts, v)
	}
	return pts, nil
}

func nativeHardwareExportAVOffsets(p nativeHardwareExportProbe) (start, end float64, ok bool) {
	var video, audio *nativeHardwareExportStream
	for i := range p.Streams {
		switch p.Streams[i].Type {
		case "video":
			if video == nil {
				video = &p.Streams[i]
			}
		case "audio":
			if audio == nil {
				audio = &p.Streams[i]
			}
		}
	}
	if video == nil || audio == nil {
		return 0, 0, false
	}
	vStart, ev := strconv.ParseFloat(video.Start, 64)
	aStart, ea := strconv.ParseFloat(audio.Start, 64)
	vDuration, edv := strconv.ParseFloat(video.Duration, 64)
	aDuration, eda := strconv.ParseFloat(audio.Duration, 64)
	if ev != nil || ea != nil || edv != nil || eda != nil || !qualityFinite(vStart) || !qualityFinite(aStart) ||
		!qualityPositive(vDuration) || !qualityPositive(aDuration) {
		return 0, 0, false
	}
	start = aStart - vStart
	end = start + aDuration - vDuration
	return start, end, true
}

func TestNativeHardwareExportAMF(t *testing.T) {
	if os.Getenv("VOD_NATIVE_EXPORT_SMOKE") != "1" {
		t.Skip("set VOD_NATIVE_EXPORT_SMOKE=1 with explicit VOD_NATIVE_FFMPEG and VOD_NATIVE_FFPROBE paths")
	}
	ffmpeg, ffprobe := os.Getenv("VOD_NATIVE_FFMPEG"), os.Getenv("VOD_NATIVE_FFPROBE")
	for _, path := range []string{ffmpeg, ffprobe} {
		if !filepath.IsAbs(path) {
			t.Fatalf("explicit absolute native binary path required: %q", path)
		}
		st, err := os.Lstat(path)
		if err != nil || !st.Mode().IsRegular() {
			t.Fatalf("explicit native binary unavailable: %s (%v)", filepath.Base(path), err)
		}
	}
	s, err := New(Config{FFmpeg: ffmpeg, FFprobe: ffprobe, ProbeTimeout: 10 * time.Second, ProcessTimeout: 90 * time.Second, MaxConcurrent: 1})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 115*time.Second)
	defer cancel()
	scratch, err := os.MkdirTemp("", "vod-amf-native-export-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.RemoveAll(scratch); err != nil {
			t.Errorf("remove native scratch: %v", err)
		}
		if _, err := os.Lstat(scratch); !os.IsNotExist(err) {
			t.Errorf("native scratch cleanup not confirmed: %v", err)
		}
	}()
	source, output := filepath.Join(scratch, "synthetic-source.mp4"), filepath.Join(scratch, "amf-export.mp4")
	genArgs := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-n", "-filter_threads", "1",
		"-f", "lavfi", "-i", "testsrc2=size=320x192:rate=60:duration=1.5",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=1.5",
		"-map", "0:v:0", "-map", "1:a:0", "-c:v", "libx264", "-preset", "ultrafast", "-crf", "26",
		"-pix_fmt", "yuv420p", "-threads:v", "1", "-c:a", "aac", "-b:a", "128k", "-ar", "48000", "-ac", "2", "-threads:a", "1",
		"-t", "1.5", "-fs", strconv.Itoa(8 << 20), source}
	if err := s.runOutput(ctx, 15*time.Second, s.ffmpeg, io.Discard, genArgs...); err != nil {
		t.Fatalf("generate bounded synthetic A/V source: %v", err)
	}
	sourceInfo, err := os.Stat(source)
	if err != nil || sourceInfo.Size() <= 0 || sourceInfo.Size() >= 8<<20 {
		t.Fatalf("synthetic source size outside bound: %v %v", sourceInfo, err)
	}
	sourceSHA, err := nativeHardwareExportHash(source)
	if err != nil {
		t.Fatal(err)
	}
	initialScratch, err := nativeHardwareExportScratchBytes(scratch)
	if err != nil || initialScratch > nativeHardwareExportScratchLimit {
		t.Fatalf("initial scratch budget: %d bytes %v", initialScratch, err)
	}

	monitorStop := make(chan struct{})
	monitorDone := make(chan error, 1)
	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			size, e := nativeHardwareExportScratchBytes(scratch)
			if e != nil {
				cancel()
				monitorDone <- e
				return
			}
			if size > nativeHardwareExportScratchLimit {
				cancel()
				monitorDone <- fmt.Errorf("scratch limit exceeded: %d > %d", size, nativeHardwareExportScratchLimit)
				return
			}
			select {
			case <-monitorStop:
				monitorDone <- nil
				return
			case <-ctx.Done():
				monitorDone <- ctx.Err()
				return
			case <-ticker.C:
			}
		}
	}()
	started := time.Now()
	report, exportErr := s.Export(ctx, ExportRequest{Segments: []Segment{{Input: source}}, Output: output,
		Mode: ModeEncode, HardwareEncoder: EncoderAMF, Threads: 1, MaxOutputBytes: 24 << 20})
	exportElapsed := time.Since(started)
	close(monitorStop)
	monitorErr := <-monitorDone
	t.Logf("Service.Export elapsed=%s err=%v requested=%s used=%s fallback=%s detail=%q probe=%+v params=%q quality=%+v outputSHA256=%s",
		exportElapsed, exportErr, report.RequestedEncoder, report.UsedEncoder, report.FallbackReason,
		report.FallbackDetail, report.HardwareProbe, report.EncoderParameters, report.Quality, report.OutputSHA256)
	entries, entriesErr := os.ReadDir(scratch)
	if entriesErr != nil {
		t.Fatalf("inspect Service.Export staging cleanup: %v", entriesErr)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".vod-media-") {
			t.Fatalf("Service.Export staging directory leaked: %s", entry.Name())
		}
	}
	if marker := os.Getenv("VOD_NATIVE_EXPORT_DONE_MARKER"); marker != "" {
		b, e := json.Marshal(struct {
			Elapsed        string               `json:"elapsed"`
			Error          string               `json:"error,omitempty"`
			Requested      string               `json:"requested"`
			Used           string               `json:"used"`
			FallbackReason string               `json:"fallbackReason,omitempty"`
			Probe          *HardwareProbeResult `json:"probe,omitempty"`
			OutputSHA256   string               `json:"outputSha256,omitempty"`
		}{exportElapsed.String(), errorString(exportErr), report.RequestedEncoder, report.UsedEncoder, report.FallbackReason, report.HardwareProbe, report.OutputSHA256})
		if e == nil {
			e = os.WriteFile(marker, b, 0600)
		}
		if e != nil {
			t.Fatalf("write post-Export marker: %v", e)
		}
	}
	if monitorErr != nil && !errors.Is(monitorErr, context.Canceled) {
		t.Fatalf("native scratch monitor: %v", monitorErr)
	}
	if exportErr != nil {
		if report.HardwareProbe != nil {
			t.Fatalf("explicit AMF Service.Export failed: %v; probe=%+v fallback=%s detail=%q", exportErr, report.HardwareProbe, report.FallbackReason, report.FallbackDetail)
		}
		t.Fatalf("explicit AMF Service.Export failed before candidate probe: %v", exportErr)
	}
	if report.RequestedEncoder != string(EncoderAMF) {
		t.Fatalf("requested encoder mismatch: %q", report.RequestedEncoder)
	}
	switch report.UsedEncoder {
	case string(EncoderAMF):
		if report.HardwareProbe == nil || report.HardwareProbe.State != HardwareProbeSampleVerified || report.HardwareProbe.Reason != "decoded_sample_matches" || report.FallbackReason != "" {
			t.Fatalf("AMF marked used without fresh verified sample: %+v", report)
		}
	case "libx264":
		if report.HardwareProbe == nil || report.FallbackReason == "" {
			t.Fatalf("CPU fallback was not honestly attributed to AMF probe/encode: %+v", report)
		}
		t.Logf("AMF was not used; export succeeded with CPU fallback reason=%s detail=%q", report.FallbackReason, report.FallbackDetail)
	default:
		t.Fatalf("export did not report a known successful encoder: %+v", report)
	}
	if report.Quality == nil || report.Quality.Blocking || report.Quality.Status == QualityRegression {
		t.Fatalf("shared quality gate did not pass: %+v", report.Quality)
	}
	if after, err := nativeHardwareExportHash(source); err != nil || after != sourceSHA {
		t.Fatalf("source SHA changed across export: before=%s after=%s err=%v", sourceSHA, after, err)
	}
	t.Logf("source SHA256 unchanged across Service.Export: %s", sourceSHA)
	outputSHA, err := nativeHardwareExportHash(output)
	if err != nil || outputSHA != report.OutputSHA256 {
		t.Fatalf("published output SHA mismatch: actual=%s report=%s err=%v", outputSHA, report.OutputSHA256, err)
	}
	scratchBytes, err := nativeHardwareExportScratchBytes(scratch)
	if err != nil || scratchBytes > nativeHardwareExportScratchLimit {
		t.Fatalf("final scratch budget: %d bytes %v", scratchBytes, err)
	}
	t.Logf("scratch peak <= %d bytes; after Export=%d bytes; staging cleanup confirmed", nativeHardwareExportScratchLimit, scratchBytes)

	// Independent FFprobe metadata and frame timestamp checks, followed by a
	// complete software decode of both streams. This is not a second AMF probe.
	sourceProbe, err := nativeHardwareExportInspect(ctx, s, source)
	if err != nil {
		t.Fatalf("independent source ffprobe: %v", err)
	}
	outputProbe, err := nativeHardwareExportInspect(ctx, s, output)
	if err != nil {
		t.Fatalf("independent output ffprobe: %v", err)
	}
	var video, audio *nativeHardwareExportStream
	for i := range outputProbe.Streams {
		switch outputProbe.Streams[i].Type {
		case "video":
			if video == nil {
				video = &outputProbe.Streams[i]
			}
		case "audio":
			if audio == nil {
				audio = &outputProbe.Streams[i]
			}
		}
	}
	if video == nil || audio == nil || video.Codec != "h264" || video.Width != 320 || video.Height != 192 ||
		(video.PixelFormat != "yuv420p" && video.PixelFormat != "nv12") || video.Frames != "90" ||
		!hardwareRateMatches(video.FrameRate) || !hardwareRateMatches(video.AverageRate) {
		t.Fatalf("independent output video metadata mismatch: %+v", outputProbe.Streams)
	}
	if audio.Codec != "aac" || audio.SampleRate != "48000" || audio.Channels != 2 {
		t.Fatalf("independent output audio metadata mismatch: %+v", *audio)
	}
	outputDuration, err := strconv.ParseFloat(outputProbe.Format.Duration, 64)
	if err != nil || math.Abs(outputDuration-1.5) > .12 {
		t.Fatalf("independent output duration: %q (%v)", outputProbe.Format.Duration, err)
	}
	pts, err := nativeHardwareExportFrames(ctx, s, output)
	if err != nil || len(pts) != 90 {
		t.Fatalf("independent output frame PTS count: %d %v", len(pts), err)
	}
	for i := 1; i < len(pts); i++ {
		delta := pts[i] - pts[i-1]
		if delta <= 0 || math.Abs(delta-1.0/60.0) > .002 {
			t.Fatalf("nonmonotonic or changed frame cadence at %d: %.9f -> %.9f (delta %.9f)", i, pts[i-1], pts[i], delta)
		}
	}
	sourceStart, sourceEnd, sourceAVOK := nativeHardwareExportAVOffsets(sourceProbe)
	outputStart, outputEnd, outputAVOK := nativeHardwareExportAVOffsets(outputProbe)
	if !sourceAVOK || !outputAVOK || math.Abs(outputStart-sourceStart) > .06 || math.Abs(outputEnd-sourceEnd) > .12 {
		t.Fatalf("independent relative A/V offsets changed: source=(%.6f,%.6f,%v) output=(%.6f,%.6f,%v)", sourceStart, sourceEnd, sourceAVOK, outputStart, outputEnd, outputAVOK)
	}
	decodeArgs := []string{"-hide_banner", "-nostdin", "-v", "error", "-xerror", "-threads", "1", "-i", output,
		"-map", "0:v:0", "-map", "0:a:0", "-f", "null", "-"}
	if err := s.runOutput(ctx, 15*time.Second, s.ffmpeg, io.Discard, decodeArgs...); err != nil {
		t.Fatalf("independent full A/V decode: %v", err)
	}
	t.Logf("independent output: encoder=%s video=%s %dx%d %s frames=%d fps=%s/%s audio=%s %sHz/%dch duration=%.6fs A/V offsets source=(%.6f,%.6f) output=(%.6f,%.6f) decoded=PASS",
		report.UsedEncoder, video.Codec, video.Width, video.Height, video.PixelFormat, len(pts), video.FrameRate, video.AverageRate,
		audio.Codec, audio.SampleRate, audio.Channels, outputDuration, sourceStart, sourceEnd, outputStart, outputEnd)
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
