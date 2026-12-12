//go:build windows

package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/chatrender"
	"github.com/whiteexcellent/vod-automation/internal/childproc"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"golang.org/x/sys/windows"
)

const denseNativeScratchCap = 128 << 20

type denseNativeMemoryCounters struct {
	Size, PageFaultCount uint32
	PeakWorkingSetSize, WorkingSetSize, QuotaPeakPagedPoolUsage, QuotaPagedPoolUsage,
	QuotaPeakNonPagedPoolUsage, QuotaNonPagedPoolUsage, PagefileUsage, PeakPagefileUsage uintptr
}

type denseNativeObservation struct {
	peakDisk                             int64
	peakByName                           map[string]uint64
	samples, queryErrors, snapshotErrors int
	err                                  error
}

// A sampled logical disk guard and direct-child working-set observation;
// neither is a physical disk/RAM cap. The fixed plan/overlay quotas are the
// primary scratch bounds. No raw video file or directory of PNGs is created.
func observeDenseNative(t *testing.T, root string, cancel context.CancelFunc) func() {
	t.Helper()
	stop, result := make(chan struct{}), make(chan denseNativeObservation, 1)
	go func() {
		o := denseNativeObservation{peakByName: make(map[string]uint64)}
		getMemory := windows.NewLazySystemDLL("psapi.dll").NewProc("GetProcessMemoryInfo")
		memoryAvailable := getMemory.Find() == nil
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for {
			o.samples++
			var size int64
			err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
				if err != nil {
					if os.IsNotExist(err) {
						return nil
					}
					return err
				}
				if !d.Type().IsRegular() {
					return nil
				}
				info, e := d.Info()
				if os.IsNotExist(e) {
					return nil
				}
				if e != nil {
					return e
				}
				size += info.Size()
				return nil
			})
			o.peakDisk = max(o.peakDisk, size)
			if err != nil || size > denseNativeScratchCap {
				o.err = fmt.Errorf("synthetic scratch guard: %d bytes, %v", size, err)
				cancel()
				result <- o
				return
			}
			if memoryAvailable {
				h, e := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
				if e != nil {
					o.snapshotErrors++
				} else {
					entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
					for e = windows.Process32First(h, &entry); e == nil; e = windows.Process32Next(h, &entry) {
						name := strings.ToLower(windows.UTF16ToString(entry.ExeFile[:]))
						if entry.ParentProcessID != uint32(os.Getpid()) || (name != "ffmpeg.exe" && name != "ffprobe.exe") {
							continue
						}
						p, err := windows.OpenProcess(windows.PROCESS_QUERY_INFORMATION|windows.PROCESS_VM_READ, false, entry.ProcessID)
						if err != nil {
							o.queryErrors++
							continue
						}
						var c denseNativeMemoryCounters
						c.Size = uint32(unsafe.Sizeof(c))
						ok, _, _ := getMemory.Call(uintptr(p), uintptr(unsafe.Pointer(&c)), uintptr(c.Size))
						_ = windows.CloseHandle(p)
						if ok == 0 {
							o.queryErrors++
						} else {
							o.peakByName[name] = max(o.peakByName[name], uint64(c.PeakWorkingSetSize))
						}
					}
					if e != windows.ERROR_NO_MORE_FILES {
						o.snapshotErrors++
					}
					_ = windows.CloseHandle(h)
				}
			}
			select {
			case <-stop:
				result <- o
				return
			case <-tick.C:
			}
		}
	}()
	return func() {
		close(stop)
		o := <-result
		t.Logf("sampled logical fixture peak=%d bytes; samples=%d process query/snapshot errors=%d/%d", o.peakDisk, o.samples, o.queryErrors, o.snapshotErrors)
		for _, name := range []string{"ffmpeg.exe", "ffprobe.exe"} {
			if peak := o.peakByName[name]; peak != 0 {
				t.Logf("observed direct %s peak working set=%d bytes", name, peak)
			} else {
				t.Logf("%s working set unavailable (no successful sample)", name)
			}
		}
		if o.err != nil {
			t.Error(o.err)
		}
	}
}

// Hash a frame at a time directly from FFmpeg's pipe, never retaining raw
// decoded video. Enforce both byte count and every expected RGBA frame hash.
type denseNativeFrameSink struct {
	want                       [][sha256.Size]byte
	frameBytes, offset, frames int
	total                      int64
	h, all                     hash.Hash
}

func (s *denseNativeFrameSink) Write(p []byte) (int, error) {
	n := 0
	for len(p) != 0 {
		if s.frames >= len(s.want) {
			return n, errors.New("extra decoded frame bytes")
		}
		m := min(len(p), s.frameBytes-s.offset)
		_, _ = s.h.Write(p[:m])
		_, _ = s.all.Write(p[:m])
		s.offset += m
		s.total += int64(m)
		n += m
		p = p[m:]
		if s.offset == s.frameBytes {
			var got [sha256.Size]byte
			copy(got[:], s.h.Sum(nil))
			if got != s.want[s.frames] {
				return n, fmt.Errorf("decoded RGBA frame %d differs: %x != %x", s.frames, got, s.want[s.frames])
			}
			s.frames++
			s.offset = 0
			s.h.Reset()
		}
	}
	return n, nil
}

type denseNativeCapture struct {
	b         bytes.Buffer
	max       int
	truncated bool
}

func (c *denseNativeCapture) Write(p []byte) (int, error) {
	n := len(p)
	remaining := c.max - c.b.Len()
	if n > remaining {
		c.truncated = true
		p = p[:remaining]
	}
	_, _ = c.b.Write(p)
	return n, nil
}

func TestDenseNativeSemanticOverlay1080p60(t *testing.T) {
	if os.Getenv("VOD_NATIVE_MEDIA_SMOKE") != "1" {
		t.Skip("explicit native smoke opt-in required")
	}
	ffmpeg, ffprobe := os.Getenv("VOD_NATIVE_FFMPEG"), os.Getenv("VOD_NATIVE_FFPROBE")
	for _, path := range []string{ffmpeg, ffprobe} {
		if !filepath.IsAbs(path) {
			t.Skip("explicit absolute native tool paths required")
		}
		st, err := os.Lstat(path)
		if err != nil || !st.Mode().IsRegular() {
			t.Skipf("native tool unavailable: %v", err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		h := sha256.New()
		n, e := io.Copy(h, f)
		closeErr := f.Close()
		if e != nil || closeErr != nil || n != st.Size() {
			t.Fatalf("hash tool: %d %v %v", n, e, closeErr)
		}
		t.Logf("tool %s: %d bytes SHA256 %x", filepath.Base(path), n, h.Sum(nil))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	root := t.TempDir()
	defer observeDenseNative(t, root, cancel)()
	jobStore, err := jobs.Open(ctx, filepath.Join(root, "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer jobStore.Close()
	library, err := assets.Open(filepath.Join(root, "media"), jobStore, 0, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer library.Close()
	store, err := chat.Open(ctx, filepath.Join(root, "chat.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	profile := &chatrender.GraphicsProfile{Version: chatrender.GraphicsProfileVersion}
	for i, c := range []color.NRGBA{{R: 230, G: 40, A: 210}, {G: 80, B: 240, A: 180}} {
		kind := []string{"badge", "emote"}[i]
		raw := denseGraphicPNG(t, c)
		a, e := library.Import(ctx, kind+".png", int64(len(raw)), bytes.NewReader(raw))
		if e != nil {
			t.Fatal(e)
		}
		profile.Mappings = append(profile.Mappings, chatrender.GraphicMapping{Kind: kind, MetadataID: fmt.Sprint(i + 1), AssetID: a.ID, SHA256: a.SHA256, WidthPx: 24, HeightPx: 24})
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 128; i++ {
		ok, e := store.Append(ctx, chat.Message{Channel: "fixture", ID: fmt.Sprintf("native-%03d", i), Username: "viewer", Content: "Kappa", Timestamp: start.Add(time.Duration(100+i*10) * time.Millisecond), Source: "imported", Badges: json.RawMessage(`[{"badge_id":"1","type":"moderator"}]`), Emotes: json.RawMessage(`[{"emote_id":"2","positions":[{"s":0,"e":5}]}]`)})
		if e != nil || !ok {
			t.Fatalf("append synthetic row: %v %v", ok, e)
		}
	}
	const width, height, fps, frames = 1920, 1080, 60, 120
	template := chatrender.DefaultTemplate(width, height)
	template.X, template.Y, template.Width, template.Height = 0, 0, 640, 850
	template.Position, template.FontSize, template.MaxLines = "top_left", 24, 16
	template.BackgroundColor, template.MessageDurationMS, template.FadeMS = "#00000000", 500, 150
	req := ChatLayerRequest{Channel: "fixture", Mapping: chatrender.TimelineMapping{ArchiveStart: start, ArchiveEnd: start.Add(2 * time.Second), TimelineDurationMS: 2000}, Template: template, Graphics: profile}
	dir := filepath.Join(root, "scratch")
	if err = os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	begin := time.Now()
	p, err := PrepareChatRenderSemanticWindows(ctx, store, library, dir, req, []chatrender.Window{{StartMS: 0, EndMS: 2000}}, fps, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Cleanup()
	section := p.Sections[0]
	if p.Manifest.Version != ChatRenderSemanticManifestVersion || p.Manifest.Coverage.Complete || section.Identity.GraphicsPlacements != 256 || section.Identity.GraphicsFrames != frames || section.Identity.Stats.GraphicFallbacks != 0 || section.Identity.Stats.BadgeLabels != 0 || section.Identity.Stats.EmoteLabels != 0 {
		t.Fatalf("unexpected dense semantic plan: %+v", section.Identity)
	}
	planned, movs := semanticScratchUsage(t, dir)
	if movs != 0 || planned != p.Manifest.TotalBytes+p.Manifest.GraphicsAssetBytes || planned > 1<<20 {
		t.Fatalf("plan scratch: %d bytes %d MOVs", planned, movs)
	}
	t.Logf("plan %d bytes, %d placements, %d frames, snapshot=%s, elapsed=%s", planned, section.Identity.GraphicsPlacements, section.Identity.GraphicsFrames, p.Manifest.SnapshotSHA256, time.Since(begin))
	// Freeze one independent scan/draw reference frame at a time from the
	// canonical placement JSON and exact normalized assets. No PNG stream
	// or scheduling function is used to produce the expected hashes.
	raw, err := readVerifiedChatGraphicBytes(section.placementPath, section.Identity.PlacementBytes, maxChatGraphicPlanBytes, section.Identity.PlacementSHA256)
	if err != nil {
		t.Fatal(err)
	}
	var placements []chatrender.GraphicPlacement
	if err = json.Unmarshal(raw, &placements); err != nil || len(placements) != 256 {
		t.Fatalf("placement proof: %v", err)
	}
	sort.SliceStable(placements, func(i, j int) bool {
		a, b := placements[i], placements[j]
		if a.StartMS != b.StartMS {
			return a.StartMS < b.StartMS
		}
		if a.MessageID != b.MessageID {
			return a.MessageID < b.MessageID
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.MetadataID != b.MetadataID {
			return a.MetadataID < b.MetadataID
		}
		if a.Y != b.Y {
			return a.Y < b.Y
		}
		return a.X < b.X
	})
	images := make(map[chatrender.GraphicKey]image.Image)
	for key, a := range p.semantic.graphics.ByKey {
		raw, e := readVerifiedChatGraphicBytes(a.Path, a.Identity.NormalizedBytes, MaxChatGraphicNormalizedBytes, a.Identity.NormalizedSHA256)
		if e != nil {
			t.Fatal(e)
		}
		img, e := png.Decode(bytes.NewReader(raw))
		if e != nil {
			t.Fatal(e)
		}
		images[key] = img
	}
	canvas := image.NewNRGBA(image.Rect(0, 0, width, height))
	want := make([][sha256.Size]byte, frames)
	var visibleFrames int
	for f := range want {
		if err = ctx.Err(); err != nil {
			t.Fatal(err)
		}
		clear(canvas.Pix)
		visible := false
		for _, v := range placements {
			a := chatGraphicFrameAlpha(v, int64(f), fps)
			if a == 0 {
				continue
			}
			visible = true
			img := images[chatrender.GraphicKey{Kind: v.Kind, MetadataID: v.MetadataID}]
			draw.DrawMask(canvas, image.Rect(v.X, v.Y, v.X+v.WidthPx, v.Y+v.HeightPx), img, img.Bounds().Min, image.NewUniform(color.Alpha{A: a}), image.Point{}, draw.Over)
		}
		if visible {
			visibleFrames++
		}
		want[f] = sha256.Sum256(canvas.Pix)
	}
	if visibleFrames == 0 || visibleFrames == frames {
		t.Fatalf("fixture must include visible and transparent frames: %d", visibleFrames)
	}
	// One sequential real overlay invocation, bounded by the original 32 MiB
	// cap and the parent's earlier deadline. No retry on failure.
	begin = time.Now()
	stage, err := p.stageSemanticOverlay(ctx, 0, ffmpeg, ffprobe, MaxChatGraphicOverlayBytes)
	if err != nil {
		t.Fatalf("native stage failed: %v", err)
	}
	t.Logf("stage overlay=%d bytes SHA256 %s elapsed=%s; visible reference frames=%d", stage.identity.GraphicsBytes, stage.identity.GraphicsSHA256, time.Since(begin), visibleFrames)
	if err = p.verifySemanticOverlay(ctx, stage); err != nil {
		t.Fatal(err)
	}
	if used, count := semanticScratchUsage(t, dir); count != 1 || used != planned+stage.identity.GraphicsBytes || used > denseNativeScratchCap {
		t.Fatalf("stage scratch: %d bytes %d MOVs", used, count)
	}
	if _, err = p.stageSemanticOverlay(ctx, 0, ffmpeg, ffprobe, MaxChatGraphicOverlayBytes); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("second live overlay accepted: %v", err)
	}
	// Check decoded frames and exact PTS independently of the header probe
	// already used by stageSemanticOverlay. JSON is bounded, no raw capture.
	probeArgs := []string{"-v", "error", "-protocol_whitelist", "file", "-format_whitelist", "mov", "-f", "mov", "-err_detect", "explode", "-threads", "1", "-count_frames", "-show_frames", "-show_entries", "stream=codec_name,codec_type,width,height,pix_fmt,r_frame_rate,avg_frame_rate,time_base,nb_read_frames:frame=best_effort_timestamp", "-of", "json", "-i", stage.path}
	probe := exec.CommandContext(ctx, ffprobe, probeArgs...)
	probe.WaitDelay = time.Second
	probeOut, probeErr := &denseNativeCapture{max: 64 << 10}, &denseNativeCapture{max: 8 << 10}
	probe.Stdout, probe.Stderr = probeOut, probeErr
	begin = time.Now()
	err = childproc.Run(probe)
	t.Logf("native decoded-count/PTS probe elapsed=%s err=%v args=%q", time.Since(begin), err, probeArgs[:len(probeArgs)-1])
	if err != nil || probeOut.truncated || probeErr.truncated || probeErr.b.Len() != 0 {
		t.Fatalf("decoded count probe: %v %s", err, probeErr.b.String())
	}
	var report struct {
		Streams []struct {
			Codec    string `json:"codec_name"`
			Type     string `json:"codec_type"`
			Width    int    `json:"width"`
			Height   int    `json:"height"`
			Pixel    string `json:"pix_fmt"`
			Rate     string `json:"r_frame_rate"`
			Avg      string `json:"avg_frame_rate"`
			Timebase string `json:"time_base"`
			Count    string `json:"nb_read_frames"`
		} `json:"streams"`
		Frames []struct {
			PTS *int64 `json:"best_effort_timestamp"`
		} `json:"frames"`
	}
	if err = json.Unmarshal(probeOut.b.Bytes(), &report); err != nil || len(report.Streams) != 1 || len(report.Frames) != frames {
		t.Fatalf("decoded count: %d/%d streams/frames %v", len(report.Streams), len(report.Frames), err)
	}
	v := report.Streams[0]
	if v.Codec != "png" || v.Type != "video" || v.Width != width || v.Height != height || v.Pixel != "rgba" || v.Rate != "60/1" || v.Avg != "60/1" || v.Timebase != "1/90000" || v.Count != "120" {
		t.Fatalf("decoded stream mismatch: %+v", v)
	}
	for i, f := range report.Frames {
		if f.PTS == nil || *f.PTS != int64(i)*1500 {
			t.Fatalf("frame %d PTS mismatch: %v", i, f.PTS)
		}
	}
	// Pass decoded RGBA through the per-frame hash sink. At no time is the
	// ~995 MB decoded stream materialized in memory or on disk.
	sink := &denseNativeFrameSink{want: want, frameBytes: width * height * 4, h: sha256.New(), all: sha256.New()}
	decodeArgs := []string{"-hide_banner", "-nostdin", "-v", "error", "-xerror", "-protocol_whitelist", "file", "-format_whitelist", "mov", "-f", "mov", "-err_detect", "explode", "-threads", "1", "-i", stage.path, "-map", "0:v:0", "-an", "-sn", "-dn", "-fps_mode", "passthrough", "-pix_fmt", "rgba", "-c:v", "rawvideo", "-threads:v", "1", "-f", "rawvideo", "pipe:1"}
	decode := exec.CommandContext(ctx, ffmpeg, decodeArgs...)
	decode.WaitDelay = time.Second
	stderr := &denseNativeCapture{max: 8 << 10}
	decode.Stdout, decode.Stderr = sink, stderr
	begin = time.Now()
	err = childproc.Run(decode)
	t.Logf("native RGBA decode elapsed=%s err=%v frames=%d bytes=%d concatenated SHA256=%x", time.Since(begin), err, sink.frames, sink.total, sink.all.Sum(nil))
	if err != nil || stderr.truncated || stderr.b.Len() != 0 || sink.frames != frames || sink.offset != 0 || sink.total != int64(frames*width*height*4) {
		t.Fatalf("streamed RGBA verification: %v %s", err, stderr.b.String())
	}
	if err = p.verifySemanticOverlay(ctx, stage); err != nil {
		t.Fatal(err)
	}
	if err = verifySemanticChatArchive(ctx, store, req, p.Manifest); err != nil {
		t.Fatal(err)
	}
	// Synthetic active stage is intentionally uncommitted. Verify attempt
	// cleanup preserves its receipt-less MOV while deleting the plan files.
	p.Cleanup()
	if used, count := semanticScratchUsage(t, dir); count != 1 || used != stage.identity.GraphicsBytes {
		t.Fatalf("uncommitted overlay retention: %d bytes %d MOVs", used, count)
	}
	file, err := os.Open(stage.path)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	n, e := io.Copy(h, io.LimitReader(file, MaxChatGraphicOverlayBytes+1))
	closeErr := file.Close()
	if e != nil || closeErr != nil || n != stage.identity.GraphicsBytes || hex.EncodeToString(h.Sum(nil)) != stage.identity.GraphicsSHA256 {
		t.Fatalf("retained overlay identity: %d %v %v", n, e, closeErr)
	}
	t.Logf("native semantic overlay verified: %d exact RGBA frames, 1920x1080, nominal/average 60/1, PTS step 1500/90000, %d-byte receipt-less stage retained until synthetic fixture cleanup", sink.frames, n)
}
