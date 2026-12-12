package media

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestProxyProfilesAndCadence(t *testing.T) {
	s := testService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	dir := t.TempDir()
	for _, tc := range []struct {
		name, rate, filter               string
		height, width, outHeight, frames int
	}{
		{"60fps", "60", "", 360, 640, 360, 120},
		{"vfr", "120", "select='lt(n,120)*not(mod(n,2))+gte(n,120)*not(mod(n,5))'", 540, 960, 540, 84},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := qualityFixture(t, ctx, s, dir, tc.name, tc.rate, 1024, 576, 2, tc.filter)
			original := qualityDigest(t, source)
			times := qualityFrameTimes(t, ctx, s, source)
			if len(times) != tc.frames {
				t.Fatalf("unexpected source frames: %d", len(times))
			}
			dest := filepath.Join(dir, tc.name+"-preview.mp4")
			report, err := s.Proxy(ctx, ProxyRequest{Input: source, Output: dest, Height: tc.height, Threads: 2, MaxOutputBytes: qualityFixtureLimit})
			if err != nil {
				t.Fatalf("preview: %v", err)
			}
			v, ok := report.Output.Video()
			if !ok || v.Width != tc.width || v.Height != tc.outHeight || v.Codec != "h264" || v.PixelFormat != "yuv420p" ||
				!report.Reencoded || report.CadenceMode != "passthrough" || report.ProfileHeight != tc.height ||
				report.StartMS != 0 || report.EndMS != 2000 || math.Abs(report.Output.DurationSeconds-2) > .06 ||
				report.Output.SizeBytes < 1 || report.Output.SizeBytes >= qualityFixtureLimit {
				t.Fatalf("wrong preview report: %+v, video=%+v", report, v)
			}
			digest := qualityDigest(t, dest)
			if hex.EncodeToString(digest[:]) != report.OutputSHA256 {
				t.Fatal("reported preview SHA256 mismatch")
			}
			qualityCadence(t, qualityFrameTimes(t, ctx, s, dest), times, tc.name+" preview")
			qualityAudio(t, ctx, s, report.Output, 2)
			graph := fmt.Sprintf("[0:v:0]scale=%d:%d:flags=lanczos,setsar=1,setpts=PTS-STARTPTS[a];[1:v:0]setpts=PTS-STARTPTS[b];[a][b]ssim=shortest=1[out]", tc.width, tc.outHeight)
			ssim := qualityFilteredSSIM(t, ctx, s, source, dest, graph)
			t.Logf("preview scaled source decoded-content SSIM %.6f", ssim)
			if ssim < .80 {
				t.Errorf("preview quality/content mismatch: SSIM %.6f", ssim)
			}
			t.Logf("preview %dx%d %s %.3fs %d bytes (source %d bytes), avg %.3ffps, %s", v.Width, v.Height, v.Codec,
				report.Output.DurationSeconds, report.Output.SizeBytes, report.Input.SizeBytes, v.FPS(), report.OutputSHA256)
			if qualityDigest(t, source) != original {
				t.Fatal("source changed")
			}
			if _, err = os.Stat(filepath.Join(dir, ProxyWorkspaceName(dest))); !os.IsNotExist(err) {
				t.Fatalf("staging not cleaned: %v", err)
			}
			if _, err = s.Proxy(ctx, ProxyRequest{Input: source, Output: dest, Height: tc.height, MaxOutputBytes: qualityFixtureLimit}); !errors.Is(err, ErrProxyEvidence) {
				t.Fatalf("replay of published derivative: %v", err)
			}
			if qualityDigest(t, dest) != digest {
				t.Fatal("existing preview was replaced")
			}
		})
	}
}

func TestProxyBoundsCancellationAndRange(t *testing.T) {
	s := testService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	dir := t.TempDir()
	source := qualityFixture(t, ctx, s, dir, "source", "60", 320, 180, 2, "")
	original := qualityDigest(t, source)
	req := ProxyRequest{Input: source, Height: 360, Threads: 1, MaxOutputBytes: qualityFixtureLimit}
	req.Output = filepath.Join(dir, "range.mp4")
	req.Start, req.End = 517*time.Millisecond, 1483*time.Millisecond
	report, err := s.Proxy(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	v, _ := report.Output.Video()
	if v.Width != 320 || v.Height != 180 || math.Abs(report.Output.DurationSeconds-.966) > .06 {
		t.Fatalf("upscale or trim changed: %+v", report)
	}
	var expected []float64
	for _, pts := range qualityFrameTimes(t, ctx, s, source) {
		if pts >= req.Start.Seconds() && pts < req.End.Seconds() {
			expected = append(expected, pts)
		}
	}
	qualityCadence(t, qualityFrameTimes(t, ctx, s, req.Output), expected, "preview range")

	req.Start, req.End = 0, 0
	req.Output = filepath.Join(dir, "small.mp4")
	req.MaxOutputBytes = 1024
	if _, err = s.Proxy(ctx, req); !errors.Is(err, ErrOutputLimit) {
		t.Fatalf("output limit: %v", err)
	}
	assertProxyAbsent(t, req.Output)

	req.Output = filepath.Join(dir, "cancel.mp4")
	req.MaxOutputBytes = qualityFixtureLimit
	cancelCtx, cancelRender := context.WithCancel(ctx)
	defer cancelRender()
	req.BeforePublish = func(c context.Context) error {
		cancelRender()
		return c.Err()
	}
	if _, err = s.Proxy(cancelCtx, req); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation before publication: %v", err)
	}
	assertProxyAbsent(t, req.Output)

	req.Output = filepath.Join(dir, "stale.mp4")
	req.BeforePublish = nil
	stale := filepath.Join(dir, ProxyWorkspaceName(req.Output))
	if err = os.Mkdir(stale, 0700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(stale, "prior")
	if err = os.WriteFile(sentinel, []byte("prior attempt"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Proxy(ctx, req); !errors.Is(err, ErrProxyEvidence) {
		t.Fatalf("stale workspace: %v", err)
	}
	if got, err := os.ReadFile(sentinel); err != nil || string(got) != "prior attempt" {
		t.Fatal("stale workspace changed", err)
	}
	if qualityDigest(t, source) != original {
		t.Fatal("source changed after failed renders")
	}
}

func assertProxyAbsent(t *testing.T, dest string) {
	t.Helper()
	for _, path := range []string{dest, filepath.Join(filepath.Dir(dest), ProxyWorkspaceName(dest))} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("unexpected file or workspace: %s (%v)", path, err)
		}
	}
}
