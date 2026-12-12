//go:build windows

package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Explicit opt-in with operator-selected, already installed local binaries.
// There is no PATH fallback, driver installation, or production job.
func nativeProbeService(t *testing.T) *Service {
	t.Helper()
	if os.Getenv("VOD_NATIVE_MEDIA_SMOKE") != "1" {
		t.Skip("set VOD_NATIVE_MEDIA_SMOKE=1 and explicit verified native tool paths")
	}
	paths := []string{os.Getenv("VOD_NATIVE_FFMPEG"), os.Getenv("VOD_NATIVE_FFPROBE")}
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			t.Skip("absolute VOD_NATIVE_FFMPEG and VOD_NATIVE_FFPROBE required")
		}
		st, err := os.Lstat(path)
		if err != nil || !st.Mode().IsRegular() {
			t.Skipf("explicit native tool unavailable: %v", err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		h := sha256.New()
		n, e := io.Copy(h, f)
		closeErr := f.Close()
		if e != nil || closeErr != nil || n != st.Size() {
			t.Fatalf("hash local binary: %d %v %v", n, e, closeErr)
		}
		t.Logf("tool %s: %d bytes SHA256 %x", filepath.Base(path), n, h.Sum(nil))
	}
	s, err := New(Config{FFmpeg: paths[0], FFprobe: paths[1], MaxConcurrent: 1, ProbeTimeout: 10 * time.Second, ProcessTimeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("explicit native tools: %v", err)
	}
	for _, tool := range []HardwareProbeTool{HardwareProbeFFmpeg, HardwareProbeFFprobe} {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		out, stderr := boundedBuffer{limit: hardwareProbeJSON}, boundedBuffer{limit: hardwareProbeLogs}
		err := s.runHardwareProbe(ctx, tool, []string{"-version"}, nil, &out, &stderr)
		cancel()
		if err != nil || out.truncated || stderr.truncated || len(stderr.data) != 0 || len(out.data) == 0 {
			t.Fatalf("%s version unavailable: %v", tool, err)
		}
		line, _, _ := strings.Cut(string(out.data), "\n")
		t.Logf("%s -version: %s", tool, strings.TrimSpace(line))
	}
	return s
}

// Observe only this test process's direct ffmpeg.exe children. Fast exits may
// miss every sample; the existing Windows sampler records query failures.
func observeNativeProbe(t *testing.T) func() {
	t.Helper()
	start := time.Now()
	stop, result := make(chan struct{}), make(chan qualityObservation, 1)
	go func() {
		o := qualityObservation{children: make(map[uint32]qualityChild)}
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			o.sampleChildren()
			select {
			case <-stop:
				result <- o
				return
			case <-tick.C:
			}
		}
	}()
	return func() {
		elapsed := time.Since(start)
		close(stop)
		o := <-result
		var peak, cpu uint64
		for _, child := range o.children {
			peak = max(peak, child.peakWorkingSet)
			cpu += child.cpu100ns
		}
		if peak == 0 {
			t.Logf("wall=%s; direct FFmpeg working set unavailable; samples=%d children=%d query errors(memory/time/snapshot)=%d/%d/%d", elapsed, o.samples, len(o.children), o.memoryErrors, o.timeErrors, o.snapshotErrors)
		} else {
			t.Logf("wall=%s; observed direct FFmpeg peak working set=%d bytes, sampled CPU lower bound=%.6fs; samples=%d children=%d query errors(memory/time/snapshot)=%d/%d/%d", elapsed, peak, float64(cpu)/1e7, o.samples, len(o.children), o.memoryErrors, o.timeErrors, o.snapshotErrors)
		}
	}
}

func TestNativeHardwareEncoderSmoke(t *testing.T) {
	s := nativeProbeService(t)
	t.Run("CPU_libx264", func(t *testing.T) {
		defer observeNativeProbe(t)()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		// Use the same fixed 12-frame synthetic input and encode parameters,
		// with the explicit software encoder solely as a baseline. Never pass
		// libx264 to the hardware-candidate allowlist.
		args := hardwareEncodeArgs(HardwareEncoder("libx264"))
		encoded, stderr := boundedBuffer{limit: hardwareProbeBytes}, boundedBuffer{limit: hardwareProbeLogs}
		start := time.Now()
		err := s.runHardwareProbe(ctx, HardwareProbeFFmpeg, args, nil, &encoded, &stderr)
		t.Logf("CPU encode args=%q elapsed=%s bytes=%d err=%v", args, time.Since(start), len(encoded.data), err)
		if err != nil || encoded.truncated || stderr.truncated || len(stderr.data) != 0 || len(encoded.data) == 0 {
			t.Fatalf("CPU baseline encode failed: %v; truncated=%v/%v stderr=%s", err, encoded.truncated, stderr.truncated, stderr.data)
		}
		t.Logf("CPU MP4 SHA256 %x", sha256.Sum256(encoded.data))
		verified, probeLog := boundedBuffer{limit: hardwareProbeJSON}, boundedBuffer{limit: hardwareProbeLogs}
		start = time.Now()
		err = s.runHardwareProbe(ctx, HardwareProbeFFprobe, hardwareVerifyArgs(), bytes.NewReader(encoded.data), &verified, &probeLog)
		ok, parsed := hardwareSampleMatches(verified.data)
		t.Logf("CPU probe args=%q elapsed=%s err=%v JSON=%s", hardwareVerifyArgs(), time.Since(start), err, verified.data)
		if err != nil || verified.truncated || probeLog.truncated || len(probeLog.data) != 0 || !ok || !parsed {
			t.Fatalf("CPU baseline decode mismatch: %v; stderr=%s", err, probeLog.data)
		}
		// Compare the actual encoded bytes against an independently regenerated
		// deterministic testsrc2. FFmpeg streams the decoded frames through PSNR
		// and writes no raw video or disk file. Both inputs begin at PTS zero.
		psnrArgs := []string{"-hide_banner", "-nostdin", "-loglevel", "info", "-nostats", "-xerror", "-filter_complex_threads", "1", "-protocol_whitelist", "pipe", "-format_whitelist", "mov", "-f", "mov", "-threads", "1", "-i", "pipe:0", "-f", "lavfi", "-i", "testsrc2=size=320x192:rate=60:duration=0.2", "-filter_complex", "[0:v]settb=1/60,setpts=PTS-STARTPTS[enc];[1:v]settb=1/60,setpts=PTS-STARTPTS[ref];[enc][ref]psnr=shortest=1[out]", "-map", "[out]", "-frames:v", "12", "-an", "-threads:v", "1", "-f", "null", "-"}
		psnrLog := boundedBuffer{limit: hardwareProbeJSON}
		start = time.Now()
		err = s.runHardwareProbe(ctx, HardwareProbeFFmpeg, psnrArgs, bytes.NewReader(encoded.data), io.Discard, &psnrLog)
		t.Logf("CPU quality args=%q elapsed=%s err=%v", psnrArgs, time.Since(start), err)
		match := regexp.MustCompile(`PSNR y:[^\r\n]*?average:([0-9.]+|inf)`).FindSubmatch(psnrLog.data)
		if err != nil || psnrLog.truncated || len(match) != 2 {
			t.Fatalf("CPU PSNR unavailable: %v, truncated=%v, log=%s", err, psnrLog.truncated, psnrLog.data)
		}
		value, e := strconv.ParseFloat(string(match[1]), 64)
		if e != nil || value < 25 {
			t.Fatalf("CPU fixture quality below 25dB guard: %s %v", match[1], e)
		}
		t.Logf("CPU synthetic reference %s dB average PSNR (fixture-only 25 dB guard)", match[1])
	})
	for _, encoder := range []HardwareEncoder{EncoderNVENC, EncoderQSV, EncoderAMF} {
		t.Run(string(encoder), func(t *testing.T) {
			defer observeNativeProbe(t)()
			// Service owns its fixed args, 10s joint deadline, and bounded
			// output. No retry and no encoder availability inferred from lists.
			t.Logf("candidate encode args=%q; conditional verify args=%q", hardwareEncodeArgs(encoder), hardwareVerifyArgs())
			result := s.ProbeHardwareEncoder(context.Background(), encoder)
			t.Logf("candidate result: encoder=%s state=%s reason=%s", result.Encoder, result.State, result.Reason)
			if result.Encoder != encoder {
				t.Fatalf("wrong encoder identity: %+v", result)
			}
			switch result.State {
			case HardwareProbeSampleVerified:
				if result.Reason != "decoded_sample_matches" {
					t.Fatalf("invalid verified reason: %+v", result)
				}
			case HardwareProbeUnavailable, HardwareProbeUnknown:
				t.Log("native capability not verified; leave hardware disabled")
			default:
				t.Fatalf("unexpected probe state: %+v", result)
			}
		})
	}
}
