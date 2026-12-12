package composition

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	mt4hScratchLimit int64 = 256 << 20
	mt4hOutputLimit  int64 = 128 << 20
)

type mt4hProcess struct {
	pid, parent uint32
}

type mt4hObservation struct {
	peakDiskBytes, peakTreeWorkingSet, peakProcessWorkingSet uint64
	queryErrors, snapshotErrors, samples                     int
	diskErr                                                  error
}

// Sample every descendant of this test process, not just direct FFmpeg
// children. WorkingSetSize is summed per sample for a process-tree peak;
// PeakWorkingSetSize is also retained as the largest individual child peak.
// This remains sampled evidence, not a kernel-enforced RAM limit.
func mt4hObserve(dir string, stop <-chan struct{}, cancel context.CancelFunc, measure bool) mt4hObservation {
	o := mt4hObservation{}
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		o.samples++
		if measure {
			h, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
			if err != nil {
				o.snapshotErrors++
			} else {
				var processes []mt4hProcess
				entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
				for err = windows.Process32First(h, &entry); err == nil; err = windows.Process32Next(h, &entry) {
					processes = append(processes, mt4hProcess{pid: entry.ProcessID, parent: entry.ParentProcessID})
				}
				if err != windows.ERROR_NO_MORE_FILES {
					o.snapshotErrors++
				}
				_ = windows.CloseHandle(h)
				descendants := map[uint32]bool{uint32(os.Getpid()): true}
				for changed := true; changed; {
					changed = false
					for _, p := range processes {
						if !descendants[p.pid] && descendants[p.parent] {
							descendants[p.pid] = true
							changed = true
						}
					}
				}
				var treeWorkingSet uint64
				for _, p := range processes {
					if p.pid == uint32(os.Getpid()) || !descendants[p.pid] {
						continue
					}
					child, e := windows.OpenProcess(windows.PROCESS_QUERY_INFORMATION|windows.PROCESS_VM_READ, false, p.pid)
					if e != nil {
						o.queryErrors++
						continue
					}
					var counters smokeProcessMemory
					counters.Size = uint32(unsafe.Sizeof(counters))
					ok, _, _ := smokeMemoryInfo.Call(uintptr(child), uintptr(unsafe.Pointer(&counters)), uintptr(counters.Size))
					_ = windows.CloseHandle(child)
					if ok == 0 {
						o.queryErrors++
						continue
					}
					treeWorkingSet += uint64(counters.WorkingSetSize)
					o.peakProcessWorkingSet = max(o.peakProcessWorkingSet, uint64(counters.PeakWorkingSetSize))
				}
				o.peakTreeWorkingSet = max(o.peakTreeWorkingSet, treeWorkingSet)
			}
		}
		size, err := smokeDiskUsage(dir)
		if err == nil {
			o.peakDiskBytes = max(o.peakDiskBytes, uint64(size))
			if size > mt4hScratchLimit {
				o.diskErr = fmt.Errorf("four-hour synthetic scratch exceeded 256 MiB guard: %d bytes", size)
				cancel()
				return o
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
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

// Four hours are represented as 160 independently rendered 90-second
// sections. This test is opt-in and runs one FFmpeg child workload at a time.
func TestMultitrackAssemblyFFmpegFourHours(t *testing.T) {
	if os.Getenv("VOD_MULTITRACK_4H_SMOKE") != "1" {
		t.Skip("set VOD_MULTITRACK_4H_SMOKE=1")
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 1180*time.Second)
	defer cancel()
	const chunkMS int64 = 90000
	const count = 160
	const fixtureLimit = 2 << 20
	s, err := New(Config{Threads: 1, Timeout: 1160 * time.Second, MaxOutputBytes: fixtureLimit})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	stop := make(chan struct{})
	observed := make(chan mt4hObservation, 1)
	go func() { observed <- mt4hObserve(dir, stop, cancel, smokeMemoryInfo.Find() == nil) }()
	defer func() {
		close(stop)
		o := <-observed
		if o.diskErr != nil {
			t.Error(o.diskErr)
		}
		t.Logf("elapsed=%s host logical CPUs=%d encoder threads=1 sampled scratch peak=%d B (256 MiB cap); sampled FFmpeg process-tree peak working set=%.2f MiB, largest individual child peak=%.2f MiB, samples=%d query errors=%d snapshot errors=%d (sampled, not total Core RSS or CPU time)", time.Since(start), runtime.NumCPU(), o.peakDiskBytes, float64(o.peakTreeWorkingSet)/smokeMiB, float64(o.peakProcessWorkingSet)/smokeMiB, o.samples, o.queryErrors, o.snapshotErrors)
	}()

	source := filepath.Join(dir, "moving-and-tone.mp4")
	fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-n",
		"-f", "lavfi", "-i", "color=c=black:s=64x64:r=60:d=90,drawbox=x=8:y=8:w=20:h=20:color=white:t=fill:enable='lt(mod(t,2),1)',drawbox=x=36:y=36:w=20:h=20:color=white:t=fill:enable='gte(mod(t,2),1)',format=yuv420p",
		"-f", "lavfi", "-i", "sine=frequency=431:sample_rate=48000:duration=90,volume='if(lt(mod(t,10),0.5)+gte(mod(t,10),9.5),1,0)':eval=frame:precision=fixed",
		"-c:v", "libx264", "-preset", "veryfast", "-bf", "0", "-g", "120", "-threads:v", "1", "-pix_fmt", "yuv420p", "-c:a", "alac", "-sample_fmt:a", "s16p", "-threads:a", "1", "-fs", fmt.Sprint(fixtureLimit), source)
	src, err := s.media.Probe(ctx, source)
	if err != nil || src.DurationSeconds != 90 || src.SizeBytes >= fixtureLimit {
		t.Fatalf("fixture %+v %v", src, err)
	}
	before := digest(t, source)
	d := MultitrackDocument{Version: MultitrackLongVersion, FPS: 60, Canvas: Canvas{Width: 64, Height: 64}, DurationMS: count * chunkMS}
	track := MultitrackTrack{ID: "video", Kind: "video"}
	for i := 0; i < count; i++ {
		track.Layers = append(track.Layers, MultitrackLayer{ID: fmt.Sprintf("clip%d", i), AssetID: videoID, StartMS: int64(i) * chunkMS, DurationMS: chunkMS, Width: 64, Height: 64})
	}
	d.Tracks = []MultitrackTrack{track}
	plans, err := PlanMultitrackChunks(d, 0, d.DurationMS, chunkMS)
	if err != nil || len(plans) != count {
		t.Fatalf("chunk plans=%d: %v", len(plans), err)
	}
	resolve := func(context.Context, string) (string, error) { return source, nil }
	var parts []MultitrackSectionInput
	var aggregate int64
	for i, p := range plans {
		part := MultitrackSectionInput{Path: filepath.Join(dir, fmt.Sprintf("part-%03d.mp4", i)), StartMS: p.StartMS, EndMS: p.EndMS}
		r, e := s.RenderMultitrackSection(ctx, d, part.StartMS, part.EndMS, resolve, part.Path, MultitrackRenderOptions{})
		if e != nil {
			t.Fatalf("section %d/%d elapsed=%s: %v", i+1, count, time.Since(start), e)
		}
		parts = append(parts, part)
		aggregate += r.Output.SizeBytes
		if (i+1)%20 == 0 {
			t.Logf("rendered %d/%d sections, %d B, wall=%s", i+1, count, aggregate, time.Since(start))
		}
	}
	assembler, err := New(Config{Threads: 1, Timeout: 1160 * time.Second, MaxOutputBytes: mt4hOutputLimit})
	if err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(dir, "final.mp4")
	r, err := assembler.AssembleMultitrackSections(ctx, d, parts, output, MultitrackRenderOptions{})
	if err != nil {
		t.Fatalf("assembly after %s: %v", time.Since(start), err)
	}
	v, _ := r.Output.Video()
	a, _ := r.Output.Audio()
	if v.FrameCount != 864000 || v.FPS() != 60 || a.Codec != "aac" || math.Round(a.DurationSeconds*48000) != 691200000 || digest(t, source) != before {
		t.Fatalf("final output/source %+v", r)
	}
	if r.Output.SizeBytes <= 0 || r.Output.SizeBytes >= mt4hOutputLimit {
		t.Fatalf("final output exceeds 128 MiB cap: %d", r.Output.SizeBytes)
	}

	// Keep only one decoded 64x64 YUV420 frame at a time around the 1h, 2h,
	// and last-section boundaries; no full decode is buffered.
	frame := func(at string) []byte {
		return fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-ss", at, "-i", output, "-map", "0:v:0", "-frames:v", "1", "-threads:v", "1", "-pix_fmt", "yuv420p", "-f", "rawvideo", "-")
	}
	for _, seam := range []struct{ before, after string }{
		{"3599.2", "3600.2"},
		{"7199.2", "7200.2"},
		{"14309.2", "14310.2"},
	} {
		f1, f2 := frame(seam.before), frame(seam.after)
		if len(f1) != 64*64*3/2 || len(f2) != len(f1) ||
			f1[10*64+10] > 50 || f1[40*64+40] < 180 ||
			f2[10*64+10] < 180 || f2[40*64+40] > 50 {
			t.Fatalf("moving image content was not preserved around seam %s/%s", seam.before, seam.after)
		}
	}

	// Decode only two short PCM windows on either side of each seam. This
	// bounds decoded audio memory independently of the four-hour duration.
	for _, at := range []string{"3599.8", "7199.8", "14309.8"} {
		pcm := fixtureCommand(t, ctx, s.ffmpeg, "-hide_banner", "-loglevel", "error", "-ss", at, "-i", output, "-map", "0:a:0", "-t", "0.4", "-ac", "2", "-ar", "48000", "-threads:a", "1", "-f", "s16le", "-")
		if len(pcm) != 19200*4 {
			t.Fatalf("audio seam sample length at %s=%d", at, len(pcm))
		}
		for i := 0; i < 2; i++ {
			var energy float64
			for j := i * 9600 * 4; j < (i+1)*9600*4; j += 2 {
				x := float64(int16(binary.LittleEndian.Uint16(pcm[j:])))
				energy += x * x
			}
			if rms := math.Sqrt(energy / 19200); rms < 300 {
				t.Fatalf("audio signal missing at %s side %d of seam: RMS %.1f", at, i, rms)
			}
		}
	}
	after := digest(t, source)
	if after != before {
		t.Fatal("synthetic source changed during 4-hour assembly")
	}
	t.Logf("whole 14400s/60fps: %d decoded frames, %.0f presentation audio samples, %d verified sections, aggregate=%d B final=%d B source=%d B source SHA256=%x unchanged; moving video and nonzero audio at 1h, 2h and final seam", v.FrameCount, a.DurationSeconds*48000, len(parts), aggregate, r.Output.SizeBytes, src.SizeBytes, before)
}
