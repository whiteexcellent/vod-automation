//go:build windows

package media

import (
	"context"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/whiteexcellent/vod-automation/internal/resource"
	"golang.org/x/sys/windows"
)

// Run only via explicit local opt-in; no production queue or provider access.
const qualitySmokeDiskGuard = 48 << 20

type qualityMemoryCounters struct {
	Size, PageFaultCount uint32
	PeakWorkingSetSize, WorkingSetSize,
	QuotaPeakPagedPoolUsage, QuotaPagedPoolUsage,
	QuotaPeakNonPagedPoolUsage, QuotaNonPagedPoolUsage,
	PagefileUsage, PeakPagefileUsage uintptr
}

var qualityGetMemory = windows.NewLazySystemDLL("psapi.dll").NewProc("GetProcessMemoryInfo")

type qualityChild struct {
	peakWorkingSet uint64
	cpu100ns       uint64
}

type qualityObservation struct {
	children                   map[uint32]qualityChild
	samples, memoryErrors      int
	timeErrors, snapshotErrors int
	peakDisk, peakStaging      int64
	canceledActive             bool
	err                        error
}

func qualityFiletime(ft windows.Filetime) uint64 {
	return uint64(ft.HighDateTime)<<32 | uint64(ft.LowDateTime)
}

func (o *qualityObservation) sampleChildren() bool {
	o.samples++
	h, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		o.snapshotErrors++
		return false
	}
	defer windows.CloseHandle(h)
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	active := false
	for err = windows.Process32First(h, &entry); err == nil; err = windows.Process32Next(h, &entry) {
		if entry.ParentProcessID != uint32(os.Getpid()) || !strings.EqualFold(windows.UTF16ToString(entry.ExeFile[:]), "ffmpeg.exe") {
			continue
		}
		active = true
		p, e := windows.OpenProcess(windows.PROCESS_QUERY_INFORMATION|windows.PROCESS_VM_READ, false, entry.ProcessID)
		if e != nil {
			o.memoryErrors++
			o.timeErrors++
			continue
		}
		child := o.children[entry.ProcessID]
		var counters qualityMemoryCounters
		counters.Size = uint32(unsafe.Sizeof(counters))
		ok, _, _ := qualityGetMemory.Call(uintptr(p), uintptr(unsafe.Pointer(&counters)), uintptr(counters.Size))
		if ok != 0 {
			child.peakWorkingSet = max(child.peakWorkingSet, uint64(counters.PeakWorkingSetSize))
		} else {
			o.memoryErrors++
		}
		var creation, exit, kernel, user windows.Filetime
		if windows.GetProcessTimes(p, &creation, &exit, &kernel, &user) == nil {
			child.cpu100ns = max(child.cpu100ns, qualityFiletime(kernel)+qualityFiletime(user))
		} else {
			o.timeErrors++
		}
		windows.CloseHandle(p)
		o.children[entry.ProcessID] = child
	}
	if err != windows.ERROR_NO_MORE_FILES {
		o.snapshotErrors++
	}
	return active
}

func qualityDisk(dir string) (total, staging int64, err error) {
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, e := d.Info()
		if e != nil {
			return e
		}
		total += info.Size()
		rel, e := filepath.Rel(dir, path)
		if e != nil {
			return e
		}
		if strings.HasPrefix(rel, ".vod-media-") {
			staging += info.Size()
		}
		return nil
	})
	return
}

// The live samples are lower bounds; FFmpeg can exit between samples. Memory
// is the largest kernel-reported peak working set of a direct FFmpeg child;
// CPU is the sum of sampled kernel+user time for those children. Neither is
// total machine utilization nor a hard process resource cap.
func qualityObserve(dir string, stop <-chan struct{}, cancel context.CancelFunc, cancelActive bool) qualityObservation {
	o := qualityObservation{children: make(map[uint32]qualityChild)}
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		active := o.sampleChildren()
		size, staged, err := qualityDisk(dir)
		if err == nil {
			o.peakDisk = max(o.peakDisk, size)
			o.peakStaging = max(o.peakStaging, staged)
			if size > qualitySmokeDiskGuard {
				o.err = fmt.Errorf("synthetic disk guard exceeded: %d bytes", size)
				cancel()
				return o
			}
			if cancelActive && active && staged > 0 && !o.canceledActive {
				o.canceledActive = true
				cancel()
			}
		} else if !os.IsNotExist(err) {
			o.err = err
			cancel()
			return o
		}
		select {
		case <-stop:
			return o
		case <-tick.C:
		}
	}
}

func qualityReportObservation(t *testing.T, profile string, threads int, elapsed time.Duration, o qualityObservation) {
	t.Helper()
	var peak, cpu uint64
	for _, child := range o.children {
		peak = max(peak, child.peakWorkingSet)
		cpu += child.cpu100ns
	}
	t.Logf("%s threads=%d wall=%.3fs sampled FFmpeg CPU lower bound=%.3fs observed peak child working set=%.2f MiB peak fixture bytes=%d peak staging bytes=%d (samples=%d children=%d memory/time/snapshot errors=%d/%d/%d)",
		profile, threads, elapsed.Seconds(), float64(cpu)/1e7, float64(peak)/(1<<20), o.peakDisk, o.peakStaging, o.samples, len(o.children), o.memoryErrors, o.timeErrors, o.snapshotErrors)
	if peak == 0 || cpu == 0 {
		t.Log("CPU or working-set sample unavailable or too short; no zero-utilization claim")
	}
}

func qualitySSIM(t *testing.T, ctx context.Context, s *Service, a, b string) float64 {
	t.Helper()
	return qualityFilteredSSIM(t, ctx, s, a, b, "[0:v:0][1:v:0]ssim[out]")
}

// A longer, low-resolution synthetic probe; deliberately not a production VOD
// or a claim about multi-hour/full-resolution performance. Use the same hard
// fixture/output limits and sampled Windows process instrumentation.
func TestProxyTwoMinuteResourceSmoke(t *testing.T) {
	if os.Getenv("VOD_PROXY_RESOURCE_SMOKE") != "1" {
		t.Skip("set VOD_PROXY_RESOURCE_SMOKE=1 for bounded local proxy measurement")
	}
	if err := qualityGetMemory.Find(); err != nil {
		t.Fatal(err)
	}
	s := testService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	dir := t.TempDir()
	path, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		t.Fatal(err)
	}
	var free uint64
	if err = windows.GetDiskFreeSpaceEx(path, &free, nil, nil); err != nil || free < 64<<20 {
		t.Fatalf("insufficient fixture space: %d %v", free, err)
	}
	source := filepath.Join(dir, "source.mp4")
	qualityCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-nostdin", "-n", "-filter_threads", "1", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=60:duration=120", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=120", "-c:v", "libx264", "-preset", "ultrafast", "-crf", "34", "-pix_fmt", "yuv420p", "-threads:v", "1", "-c:a", "aac", "-b:a", "64k", "-t", "120", "-fs", "16777216", source)
	info, err := s.Probe(ctx, source)
	if err != nil || math.Abs(info.DurationSeconds-120) > .1 || info.SizeBytes >= 16<<20 {
		t.Fatalf("unexpected source: %+v %v", info, err)
	}
	digest := qualityDigest(t, source)
	jobCtx, stopJob := context.WithCancel(ctx)
	defer stopJob()
	stop := make(chan struct{})
	observed := make(chan qualityObservation, 1)
	go func() { observed <- qualityObserve(dir, stop, stopJob, false) }()
	output := filepath.Join(dir, "preview.mp4")
	start := time.Now()
	r, e := s.Proxy(jobCtx, ProxyRequest{Input: source, Output: output, Height: 360, Threads: 1, MaxOutputBytes: 16 << 20})
	elapsed := time.Since(start)
	close(stop)
	o := <-observed
	qualityReportObservation(t, "proxy-120s-320x180", 1, elapsed, o)
	if e != nil || o.err != nil {
		t.Fatalf("preview failed: %v / %v", e, o.err)
	}
	v, ok := r.Output.Video()
	if !ok || math.Abs(v.FPS()-60) > .01 || math.Abs(r.Output.DurationSeconds-120) > .1 || qualityDigest(t, source) != digest {
		t.Fatalf("preview identity/cadence: %+v", r)
	}
	t.Logf("source=%d bytes output=%d bytes duration=%.3fs fps=%.3f original SHA256 unchanged=%x", info.SizeBytes, r.Output.SizeBytes, r.Output.DurationSeconds, v.FPS(), digest)
}

func TestMediaQualityResourceSmoke(t *testing.T) {
	if os.Getenv("VOD_MEDIA_QUALITY_SMOKE") != "1" {
		t.Skip("set VOD_MEDIA_QUALITY_SMOKE=1 or run scripts/Media-Quality-Smoke.ps1")
	}
	if err := qualityGetMemory.Find(); err != nil {
		t.Fatalf("Windows process memory API unavailable: %v", err)
	}
	s := testService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	dir := t.TempDir()
	path, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		t.Fatal(err)
	}
	var free uint64
	if err = windows.GetDiskFreeSpaceEx(path, &free, nil, nil); err != nil || free < 64<<20 {
		t.Fatalf("synthetic smoke needs at least 64 MiB available; free=%d err=%v", free, err)
	}
	t.Logf("logical CPUs=%d free disk=%d MiB; 8 MiB per fixture/output, 48 MiB sampled guard", runtime.NumCPU(), free>>20)
	source := qualityFixture(t, ctx, s, dir, "source", "60", 640, 360, 4, "")
	sourceHash := qualityDigest(t, source)
	t.Logf("synthetic source SHA256=%x", sourceHash)
	sourceTimes := qualityFrameTimes(t, ctx, s, source)
	if len(sourceTimes) != 240 {
		t.Fatalf("source frames: %d", len(sourceTimes))
	}
	outputs := make([]string, 0, 3)
	var peakDisk int64
	for _, profile := range []string{"eco", "balanced", "performance"} {
		threads := (resource.Settings{Profile: profile}).Plan().Threads
		jobCtx, stopJob := context.WithCancel(ctx)
		stop := make(chan struct{})
		observed := make(chan qualityObservation, 1)
		go func() { observed <- qualityObserve(dir, stop, stopJob, false) }()
		output := filepath.Join(dir, profile+".mp4")
		start := time.Now()
		r, e := s.Export(jobCtx, ExportRequest{Segments: []Segment{{Input: source}}, Output: output, Mode: ModeEncode,
			Threads: threads, MaxOutputBytes: qualityFixtureLimit})
		elapsed := time.Since(start)
		close(stop)
		o := <-observed
		stopJob()
		if o.err != nil {
			t.Fatal(o.err)
		}
		if e != nil {
			t.Fatalf("%s export: %v", profile, e)
		}
		peakDisk = max(peakDisk, o.peakDisk)
		v, ok := r.Output.Video()
		if !ok || !r.Reencoded || r.Threads != threads || v.Codec != "h264" || v.Width != 640 || v.Height != 360 ||
			v.PixelFormat != "yuv420p" || v.FrameCount != 240 || math.Abs(v.FPS()-60) > .01 ||
			math.Abs(r.Output.DurationSeconds-4) > .04 || r.Output.SizeBytes >= qualityFixtureLimit {
			t.Fatalf("%s output quality mismatch: %+v", profile, r)
		}
		qualityReportObservation(t, profile, threads, elapsed, o)
		qualityCadence(t, qualityFrameTimes(t, ctx, s, output), sourceTimes, profile)
		qualityAudio(t, ctx, s, r.Output, 4)
		ssim := qualitySSIM(t, ctx, s, source, output)
		if ssim < .97 {
			t.Errorf("%s decoded source-to-output SSIM %.6f < .97", profile, ssim)
		}
		t.Logf("%s source bytes=%d output bytes=%d video=%s %s %dx%d %.3f FPS %d frames duration=%.3fs source-to-output SSIM=%.6f warnings=%q",
			profile, r.Inputs[0].SizeBytes, r.Output.SizeBytes, v.Codec, v.PixelFormat, v.Width, v.Height, v.FPS(), v.FrameCount, r.Output.DurationSeconds, ssim, r.Warnings)
		assertNoPartial(t, dir)
		outputs = append(outputs, output)
	}
	for _, output := range outputs[1:] {
		ssim := qualitySSIM(t, ctx, s, outputs[0], output)
		t.Logf("Eco vs %s decoded SSIM=%.6f", filepath.Base(output), ssim)
		if ssim < .99 {
			t.Errorf("resource profile changes decoded visual quality beyond smoke tolerance: %.6f", ssim)
		}
	}
	// Cancel only after a direct FFmpeg child and actual staged bytes are
	// observed, so this is an in-flight cancellation rather than preflight.
	jobCtx, stopJob := context.WithCancel(ctx)
	stop := make(chan struct{})
	observed := make(chan qualityObservation, 1)
	go func() { observed <- qualityObserve(dir, stop, stopJob, true) }()
	output := filepath.Join(dir, "canceled.mp4")
	start := time.Now()
	_, exportErr := s.Export(jobCtx, ExportRequest{Segments: []Segment{{Input: source}}, Output: output, Mode: ModeEncode,
		Threads: 1, MaxOutputBytes: qualityFixtureLimit})
	elapsed := time.Since(start)
	close(stop)
	o := <-observed
	stopJob()
	if o.err != nil {
		t.Fatal(o.err)
	}
	if !o.canceledActive || exportErr != context.Canceled {
		t.Fatalf("active FFmpeg cancellation not verified: observed=%v, error=%v", o.canceledActive, exportErr)
	}
	qualityReportObservation(t, "active cancellation", 1, elapsed, o)
	peakDisk = max(peakDisk, o.peakDisk)
	if _, err := os.Stat(output); !os.IsNotExist(err) {
		t.Fatalf("canceled output visible: %v", err)
	}
	assertNoPartial(t, dir)
	if qualityDigest(t, source) != sourceHash {
		t.Fatal("source hash changed")
	}
	size, staging, err := qualityDisk(dir)
	if err != nil || size > qualitySmokeDiskGuard || staging != 0 {
		t.Fatalf("final disk usage %d staging %d err=%v", size, staging, err)
	}
	t.Logf("maximum observed fixture/staging bytes=%d; final fixture bytes=%d; final staging bytes=%d; source SHA256 unchanged", max(peakDisk, size), size, staging)
}
