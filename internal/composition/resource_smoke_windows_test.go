package composition

import (
	"context"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/whiteexcellent/vod-automation/internal/resource"
	"golang.org/x/sys/windows"
)

// Windows-only, explicitly opt-in, synthetic media smoke:
// VOD_COMPOSITION_RESOURCE_SMOKE=1 go test ./internal/composition -run ^TestResourceProfileSmoke$ -count=1 -v
// No Core, queue, provider credentials or production assets are used.
const smokeMiB = 1 << 20
const smokeFileLimit = 20 * smokeMiB

type smokeProcessMemory struct {
	Size, PageFaultCount uint32
	PeakWorkingSetSize, WorkingSetSize,
	QuotaPeakPagedPoolUsage, QuotaPagedPoolUsage,
	QuotaPeakNonPagedPoolUsage, QuotaNonPagedPoolUsage,
	PagefileUsage, PeakPagefileUsage uintptr
}

var smokeMemoryInfo = windows.NewLazySystemDLL("psapi.dll").NewProc("GetProcessMemoryInfo")

type smokeObservation struct {
	peakByPID                            map[uint32]uint64
	queryErrors, snapshotErrors, samples int
	peakDiskBytes                        int64
	diskErr                              error
}

func smokeDiskUsage(dir string) (int64, error) {
	var size int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			size += info.Size()
		}
		return nil
	})
	return size, err
}

// Sample only ffmpeg.exe processes started directly by this test process.
// GetProcessMemoryInfo reports the kernel's peak working set up to the
// query instant; a child exiting between samples can escape measurement.
func (o *smokeObservation) observeFFmpeg() {
	o.samples++
	h, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		o.snapshotErrors++
		return
	}
	defer windows.CloseHandle(h)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(h, &entry); err == nil; err = windows.Process32Next(h, &entry) {
		if entry.ParentProcessID != uint32(os.Getpid()) || !strings.EqualFold(windows.UTF16ToString(entry.ExeFile[:]), "ffmpeg.exe") {
			continue
		}
		child, err := windows.OpenProcess(windows.PROCESS_QUERY_INFORMATION|windows.PROCESS_VM_READ, false, entry.ProcessID)
		if err != nil {
			o.queryErrors++
			continue
		}
		var counters smokeProcessMemory
		counters.Size = uint32(unsafe.Sizeof(counters))
		ok, _, _ := smokeMemoryInfo.Call(uintptr(child), uintptr(unsafe.Pointer(&counters)), uintptr(counters.Size))
		windows.CloseHandle(child)
		if ok == 0 {
			o.queryErrors++
			continue
		}
		o.peakByPID[entry.ProcessID] = max(o.peakByPID[entry.ProcessID], uint64(counters.PeakWorkingSetSize))
	}
	if err != windows.ERROR_NO_MORE_FILES {
		o.snapshotErrors++
	}
}

func smokeObserve(dir string, stop <-chan struct{}, cancel context.CancelFunc, measure bool) smokeObservation {
	o := smokeObservation{peakByPID: make(map[uint32]uint64)}
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		if measure {
			o.observeFFmpeg()
		}
		size, err := smokeDiskUsage(dir)
		// Atomic publication/cleanup can remove a staging file during a walk.
		if err == nil {
			o.peakDiskBytes = max(o.peakDiskBytes, size)
			if size > 80*smokeMiB {
				o.diskErr = fmt.Errorf("smoke exceeded 80 MiB guard: %d bytes", size)
				cancel()
				return o
			}
		} else if !os.IsNotExist(err) {
			o.diskErr = err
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

func TestResourceProfileSmoke(t *testing.T) {
	if os.Getenv("VOD_COMPOSITION_RESOURCE_SMOKE") != "1" {
		t.Skip("set VOD_COMPOSITION_RESOURCE_SMOKE=1 for bounded local resource smoke")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	dirUTF16, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		t.Fatal(err)
	}
	var free uint64
	if err = windows.GetDiskFreeSpaceEx(dirUTF16, &free, nil, nil); err != nil || free < 128*smokeMiB {
		t.Fatalf("insufficient free space for bounded smoke: %d bytes, %v", free, err)
	}
	t.Logf("host logical CPUs=%d, free disk=%d MiB; 20 MiB per media file, 80 MiB sampled guard", runtime.NumCPU(), free/smokeMiB)
	source := filepath.Join(dir, "source.mp4")
	fixtureCommand(t, ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-n",
		"-f", "lavfi", "-i", "testsrc2=size=1920x1080:rate=60:duration=4",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=4",
		"-c:v", "libx264", "-preset", "veryfast", "-crf", "20", "-threads:v", "1", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-b:a", "192k", "-ac", "2", "-threads:a", "1", "-t", "4", "-fs", strconv.Itoa(smokeFileLimit), source)
	sourceHash := digest(t, source)
	t.Logf("source SHA256=%x", sourceHash)
	doc := Document{Version: Version, Clip: Clip{AssetID: videoID, StartMS: 0, EndMS: 4000},
		Layers: []Layer{{Kind: "text", Text: "Resource smoke", Color: "#FFFFFF", FontSize: 48, X: 48, Y: 48, StartMS: 500, EndMS: 3500}}}
	measure := smokeMemoryInfo.Find() == nil
	if !measure {
		t.Log("GetProcessMemoryInfo unavailable; working set will not be reported")
	}
	var totalPeak int64
	outputs := make([]string, 0, 2)
	for _, profile := range []string{"eco", "balanced"} {
		// Match the actual composition Core job thread mapping.
		threads := min(4, (resource.Settings{Profile: profile}).Plan().Threads)
		engine, err := New(Config{Threads: threads, Timeout: 50 * time.Second, MaxOutputBytes: smokeFileLimit})
		if err != nil {
			t.Fatal(err)
		}
		renderCtx, stopRender := context.WithCancel(ctx)
		stop := make(chan struct{})
		observed := make(chan smokeObservation, 1)
		go func() { observed <- smokeObserve(dir, stop, stopRender, measure) }()
		out := filepath.Join(dir, profile+".mp4")
		start := time.Now()
		rep, err := engine.Render(renderCtx, doc, func(_ context.Context, id string) (string, error) {
			if id != videoID {
				return "", fmt.Errorf("unexpected source: %s", id)
			}
			return source, nil
		}, out)
		elapsed := time.Since(start)
		close(stop)
		o := <-observed
		stopRender()
		if o.diskErr != nil {
			t.Fatal(o.diskErr)
		}
		if err != nil {
			t.Fatalf("%s render: %v", profile, err)
		}
		totalPeak = max(totalPeak, o.peakDiskBytes)
		v, vok := rep.Output.Video()
		a, aok := rep.Output.Audio()
		if !vok || !aok || v.Width != 1920 || v.Height != 1080 || v.FrameCount != 240 || math.Abs(v.FPS()-60) > .01 ||
			v.Codec != "h264" || v.PixelFormat != "yuv420p" || a.Codec != "aac" || a.SampleRate != 48000 || a.Channels != 2 ||
			math.Abs(rep.Output.DurationSeconds-4) > .05 || !rep.Reencoded || rep.Output.SizeBytes >= smokeFileLimit {
			t.Fatalf("%s output metadata mismatch: %+v", profile, rep)
		}
		if len(rep.Inputs) != 1 {
			t.Fatalf("unexpected source report: %+v", rep.Inputs)
		}
		srcV, _ := rep.Inputs[0].Info.Video()
		srcA, _ := rep.Inputs[0].Info.Audio()
		if srcV.Width != 1920 || srcV.Height != 1080 || math.Abs(srcV.FPS()-60) > .01 || srcV.FrameCount != 240 ||
			srcA.SampleRate != 48000 || srcA.Channels != 2 || math.Abs(rep.Inputs[0].Info.DurationSeconds-4) > .05 {
			t.Fatalf("fixture metadata mismatch: %+v", rep.Inputs[0])
		}
		if digest(t, source) != sourceHash {
			t.Fatal("source modified")
		}
		peak := uint64(0)
		for _, n := range o.peakByPID {
			peak = max(peak, n)
		}
		t.Logf("%s threads=%d wall=%.3fs: source bytes=%d, output bytes=%d, video=%s %s %dx%d %.3ffps %d frames %.3fs, audio=%s %dHz %dch %d bps %.3fs, SHA256=%x",
			profile, threads, elapsed.Seconds(), rep.Inputs[0].Info.SizeBytes, rep.Output.SizeBytes, v.Codec, v.PixelFormat, v.Width, v.Height, v.FPS(), v.FrameCount, v.DurationSeconds,
			a.Codec, a.SampleRate, a.Channels, a.BitRate, a.DurationSeconds, digest(t, out))
		if peak > 0 {
			t.Logf("%s observed kernel peak FFmpeg working set=%.1f MiB (%d distinct direct children, %d samples, %d query errors, %d snapshot errors; not aggregate process-tree memory)", profile, float64(peak)/smokeMiB, len(o.peakByPID), o.samples, o.queryErrors, o.snapshotErrors)
		} else {
			t.Logf("%s FFmpeg peak working set not measurable (no successful live child query; %d samples, %d query errors, %d snapshot errors)", profile, o.samples, o.queryErrors, o.snapshotErrors)
		}
		t.Logf("%s quality report: %s", profile, strings.Join(rep.Warnings, "; "))
		outputs = append(outputs, out)
	}
	// Compare decoded pictures directly, streaming only. Different codec
	// thread counts can legitimately change bitstreams at the same CRF.
	ssimCmd := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "info", "-nostdin",
		"-threads", "1", "-i", outputs[0], "-threads", "1", "-i", outputs[1], "-filter_complex_threads", "1",
		"-filter_complex", "[0:v:0][1:v:0]ssim[out]", "-map", "[out]", "-an", "-threads", "1", "-f", "null", "-")
	ssimRaw, err := ssimCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("decoded SSIM comparison failed: %v: %s", err, ssimRaw)
	}
	ssim := regexp.MustCompile(`All:([0-9.]+)`).FindStringSubmatch(string(ssimRaw))
	if len(ssim) != 2 {
		t.Fatal("no SSIM metric returned")
	}
	value, err := strconv.ParseFloat(ssim[1], 64)
	if err != nil || value < .99 {
		t.Fatalf("profile visual difference exceeds smoke threshold: %v %v", value, err)
	}
	size, err := smokeDiskUsage(dir)
	if err != nil || size > 100*smokeMiB {
		t.Fatalf("final smoke storage: %d bytes, %v", size, err)
	}
	totalPeak = max(totalPeak, size)
	if digest(t, source) != sourceHash {
		t.Fatal("source modified after comparison")
	}
	t.Logf("decoded Eco/Balanced video SSIM=%.6f; maximum observed media/staging bytes=%d (%.2f MiB); original SHA256 unchanged; temporary test directory removed by testing cleanup", value, totalPeak, float64(totalPeak)/smokeMiB)
}
