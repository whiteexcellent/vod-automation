package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/chatrender"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

type chatGraphicsFixture struct {
	Store   *chat.Store
	Jobs    *jobs.Store
	Library *assets.Library
	Request ChatLayerRequest
	Dir     string
	FFmpeg  string
	FFprobe string
	Badge   jobs.Asset
	Emote   jobs.Asset
}

func newChatGraphicsFixture(t *testing.T) (*chatGraphicsFixture, func()) {
	t.Helper()
	// A skipped test never receives the fixture's close function. Resolve
	// both tools before opening the SQLite databases or media directory.
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("FFmpeg unavailable")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("FFprobe unavailable")
	}
	ctx := context.Background()
	root := t.TempDir()
	jobStore, err := jobs.Open(ctx, filepath.Join(root, "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	library, err := assets.Open(filepath.Join(root, "media"), jobStore, 0, 8<<20)
	if err != nil {
		_ = jobStore.Close()
		t.Fatal(err)
	}
	store, err := chat.Open(ctx, filepath.Join(root, "chat.sqlite"))
	if err != nil {
		_ = library.Close()
		_ = jobStore.Close()
		t.Fatal(err)
	}
	makePNG := func(c color.NRGBA) []byte {
		img := image.NewNRGBA(image.Rect(0, 0, 8, 8))
		for y := 0; y < 8; y++ {
			for x := 0; x < 8; x++ {
				img.SetNRGBA(x, y, c)
			}
		}
		var b bytes.Buffer
		if e := png.Encode(&b, img); e != nil {
			t.Fatal(e)
		}
		return b.Bytes()
	}
	red := makePNG(color.NRGBA{R: 255, A: 255})
	blueImage := image.NewNRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			blueImage.SetNRGBA(x, y, color.NRGBA{B: 255, A: 255})
		}
	}
	var blueBuffer bytes.Buffer
	if err = jpeg.Encode(&blueBuffer, blueImage, &jpeg.Options{Quality: 100}); err != nil {
		t.Fatal(err)
	}
	blue := blueBuffer.Bytes()
	badge, err := library.Import(ctx, "badge.png", int64(len(red)), bytes.NewReader(red))
	if err != nil {
		t.Fatal(err)
	}
	emote, err := library.Import(ctx, "emote.jpg", int64(len(blue)), bytes.NewReader(blue))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	message := chat.Message{
		Channel: "fixture", ID: "one", Username: "viewer", Content: "Kappa",
		Timestamp: start.Add(100 * time.Millisecond), Source: "imported",
		Badges: json.RawMessage(`[{"badge_id":"1","type":"moderator"}]`),
		Emotes: json.RawMessage(`[{"emote_id":"2","positions":[{"s":0,"e":5}]}]`),
	}
	if _, err = store.Append(ctx, message); err != nil {
		t.Fatal(err)
	}
	template := chatrender.DefaultTemplate(320, 180)
	template.X, template.Y, template.Width, template.Height = 0, 0, 320, 120
	template.Position = "top_left"
	template.FontSize, template.MaxLines = 12, 2
	template.BackgroundColor = "#00000000"
	template.MessageDurationMS = 1000
	profile := &chatrender.GraphicsProfile{Version: 1, Mappings: []chatrender.GraphicMapping{
		{Kind: "badge", MetadataID: "1", AssetID: badge.ID, SHA256: badge.SHA256, WidthPx: 16, HeightPx: 16},
		{Kind: "emote", MetadataID: "2", AssetID: emote.ID, SHA256: emote.SHA256, WidthPx: 16, HeightPx: 16},
	}}
	req := ChatLayerRequest{Channel: "fixture", Mapping: chatrender.TimelineMapping{ArchiveStart: start, ArchiveEnd: start.Add(time.Second), TimelineDurationMS: 1000}, Template: template, Graphics: profile}
	dir := filepath.Join(root, "scratch")
	if err = os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	fixture := &chatGraphicsFixture{Store: store, Jobs: jobStore, Library: library, Request: req, Dir: dir, FFmpeg: ffmpeg, FFprobe: ffprobe, Badge: badge, Emote: emote}
	cleanup := func() { _ = store.Close(); _ = library.Close(); _ = jobStore.Close() }
	return fixture, cleanup
}

func decodeRGBA(t *testing.T, ffmpeg, path string, seconds string) []byte {
	t.Helper()
	cmd := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-i", path, "-t", seconds, "-an", "-pix_fmt", "rgba", "-f", "rawvideo", "-")
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("decode graphics MOV: %v", err)
	}
	return raw
}

func TestP0AuthorizedLocalGraphicsFreezeAndFFmpegVisual(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	f, cleanup := newChatGraphicsFixture(t)
	defer cleanup()
	windows := []chatrender.Window{{StartMS: 0, EndMS: 1000}}
	prepared, err := PrepareChatRenderWindowsWithGraphics(ctx, f.Store, f.Library, f.FFmpeg, f.FFprobe, f.Dir, f.Request, windows, 30, 128<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Cleanup()
	m := prepared.Manifest
	if m.GraphicsFingerprint == "" || len(m.GraphicsAssets) != 2 || m.GraphicsAssets[0].SourceFormat != "png" || m.GraphicsAssets[1].SourceFormat != "jpeg" || m.GraphicsAssetBytes <= 0 || m.Coverage.Complete ||
		m.Sections[0].GraphicsPlacements != 2 || m.Sections[0].GraphicsFrames != 30 ||
		prepared.Sections[0].GraphicsPath == "" || m.Sections[0].GraphicsBytes <= 0 || m.Sections[0].GraphicsSHA256 == "" {
		t.Fatalf("graphics manifest %+v", m)
	}
	if err = VerifyChatRenderManifestWithGraphics(ctx, f.Store, f.Library, f.Request, m); err != nil {
		t.Fatalf("verify graphics manifest %v", err)
	}
	if err = VerifyFrozenChatRenderSection(prepared.Sections[0].Path, m.Sections[0]); err != nil {
		t.Fatalf("ASS integrity %v", err)
	}
	if err = VerifyFrozenChatGraphicsSection(prepared.Sections[0].GraphicsPath, m.Sections[0]); err != nil {
		t.Fatalf("graphics integrity %v", err)
	}
	// Decode the transparent overlay over black. Both local fixture assets
	// must be visible at their deterministic badge/emote rails.
	cmd := exec.CommandContext(ctx, f.FFmpeg, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "color=c=black:s=320x180:r=30:d=1",
		"-i", prepared.Sections[0].GraphicsPath, "-filter_complex", "[0:v][1:v]overlay=x=0:y=0:format=auto:shortest=1[v]",
		"-map", "[v]", "-frames:v", "30", "-pix_fmt", "rgb24", "-f", "rawvideo", "-")
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("composite overlay: %v", err)
	}
	const frameBytes = 320 * 180 * 3
	if len(raw) != 30*frameBytes {
		t.Fatalf("composite frame count %d", len(raw)/frameBytes)
	}
	redPixels, bluePixels := 0, 0
	frame := raw[5*frameBytes : 6*frameBytes]
	for i := 0; i < len(frame); i += 3 {
		r, g, b := frame[i], frame[i+1], frame[i+2]
		if r > 220 && g < 30 && b < 30 {
			redPixels++
		}
		if b > 220 && r < 30 && g < 30 {
			bluePixels++
		}
	}
	if redPixels < 100 || bluePixels < 100 {
		t.Fatalf("graphics not visibly composited red=%d blue=%d", redPixels, bluePixels)
	}
	// Regeneration under the same archive and same local asset bytes must
	// produce the same whole-job and per-section identities.
	restored, err := RestoreChatRenderWindowsWithGraphics(ctx, f.Store, f.Library, f.FFmpeg, f.FFprobe, f.Dir, f.Request, m, 128<<20)
	if err != nil {
		t.Fatalf("same snapshot restore: %v", err)
	}
	defer restored.Cleanup()
	if restored.Manifest.SnapshotSHA256 != m.SnapshotSHA256 ||
		restored.Manifest.Sections[0].GraphicsSHA256 != m.Sections[0].GraphicsSHA256 ||
		restored.Manifest.Sections[0].SHA256 != m.Sections[0].SHA256 {
		t.Fatalf("nondeterministic regeneration old=%+v new=%+v", m.Sections[0], restored.Manifest.Sections[0])
	}
	// The source image is local and content-addressed. Same-size tampering
	// must be rejected before any regenerated section can be returned.
	local, err := f.Library.LocalPath(ctx, f.Badge.ID)
	if err != nil {
		t.Fatal(err)
	}
	imageBytes, err := os.ReadFile(local)
	if err != nil {
		t.Fatal(err)
	}
	imageBytes[len(imageBytes)/2] ^= 0xff
	if err = os.WriteFile(local, imageBytes, 0600); err != nil {
		t.Fatal(err)
	}
	if err = VerifyChatRenderManifestWithGraphics(ctx, f.Store, f.Library, f.Request, m); err == nil {
		t.Fatal("tampered local image still verified")
	}
	if _, err = RestoreChatRenderWindowsWithGraphics(ctx, f.Store, f.Library, f.FFmpeg, f.FFprobe, f.Dir, f.Request, m, 128<<20); err == nil {
		t.Fatal("resume accepted changed local graphic asset")
	}
}

func TestP0GraphicsRangeReplayMatchesFullSectionCrop(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	f, cleanup := newChatGraphicsFixture(t)
	defer cleanup()
	full, err := PrepareChatRenderWindowsWithGraphics(ctx, f.Store, f.Library, f.FFmpeg, f.FFprobe, f.Dir, f.Request, []chatrender.Window{{StartMS: 0, EndMS: 1000}}, 30, 128<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer full.Cleanup()
	window, err := PrepareChatRenderWindowWithGraphics(ctx, f.Store, f.Library, f.FFmpeg, f.FFprobe, f.Dir, f.Request, chatrender.Window{StartMS: 200, EndMS: 800}, 30, 128<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer window.Cleanup()
	if window.Manifest.Window != (chatrender.Window{StartMS: 200, EndMS: 800}) ||
		window.Manifest.Identity.GraphicsPlacements != 2 || window.GraphicsPath == "" {
		t.Fatalf("range result %+v", window.Manifest)
	}
	fullFrames := decodeRGBA(t, f.FFmpeg, full.Sections[0].GraphicsPath, "1")
	rangeFrames := decodeRGBA(t, f.FFmpeg, window.GraphicsPath, "0.6")
	const frameBytes = 320 * 180 * 4
	if len(fullFrames) != 30*frameBytes || len(rangeFrames) != 18*frameBytes {
		t.Fatalf("frame count full=%d range=%d", len(fullFrames)/frameBytes, len(rangeFrames)/frameBytes)
	}
	want := fullFrames[6*frameBytes : 24*frameBytes]
	if !bytes.Equal(rangeFrames, want) {
		t.Fatal("arbitrary range graphics differ from full timeline crop")
	}
}

func TestP0GraphicsFadePhaseAndBudget(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	f, cleanup := newChatGraphicsFixture(t)
	defer cleanup()
	f.Request.Template.FadeMS = 300
	full, err := PrepareChatRenderWindowsWithGraphics(ctx, f.Store, f.Library, f.FFmpeg, f.FFprobe, f.Dir, f.Request, []chatrender.Window{{StartMS: 0, EndMS: 1000}}, 30, 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer full.Cleanup()
	ranged, err := PrepareChatRenderWindowWithGraphics(ctx, f.Store, f.Library, f.FFmpeg, f.FFprobe, f.Dir, f.Request, chatrender.Window{StartMS: 200, EndMS: 800}, 30, 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer ranged.Cleanup()
	all := decodeRGBA(t, f.FFmpeg, full.Sections[0].GraphicsPath, "1")
	part := decodeRGBA(t, f.FFmpeg, ranged.GraphicsPath, "0.6")
	const frameBytes = 320 * 180 * 4
	if len(all) != 30*frameBytes || len(part) != 18*frameBytes || !bytes.Equal(part, all[6*frameBytes:24*frameBytes]) {
		t.Fatal("graphics fade phase changed at arbitrary range boundary")
	}
	maxAlpha := func(frame int) byte {
		var maximum byte
		for i := frame*frameBytes + 3; i < (frame+1)*frameBytes; i += 4 {
			maximum = max(maximum, all[i])
		}
		return maximum
	}
	if maxAlpha(0) != 0 || maxAlpha(3) != 0 || maxAlpha(6) < 83 || maxAlpha(6) > 86 ||
		maxAlpha(12) != 255 || maxAlpha(27) < 83 || maxAlpha(27) > 86 {
		t.Fatalf("unexpected fade samples: %d %d %d %d %d", maxAlpha(0), maxAlpha(3), maxAlpha(6), maxAlpha(12), maxAlpha(27))
	}
	// Include both staged plan and encoded overlay in the same aggregate
	// byte budget, and leave no newly published files on rejection.
	entries, err := os.ReadDir(f.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = PrepareChatRenderWindowsWithGraphics(ctx, f.Store, f.Library, f.FFmpeg, f.FFprobe, f.Dir, f.Request, []chatrender.Window{{StartMS: 0, EndMS: 1000}}, 30, full.Manifest.GraphicsAssetBytes+full.Manifest.Sections[0].Bytes+1024); err == nil {
		t.Fatal("insufficient aggregate graphic budget accepted")
	}
	after, err := os.ReadDir(f.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(entries) {
		t.Fatalf("failed graphics preparation leaked files: %d -> %d", len(entries), len(after))
	}
}

func TestP0GraphicsRejectsUnsafeAndUnapprovedAssets(t *testing.T) {
	ctx := context.Background()
	f, cleanup := newChatGraphicsFixture(t)
	defer cleanup()
	profile := *f.Request.Graphics
	profile.Mappings = append([]chatrender.GraphicMapping(nil), profile.Mappings...)
	profile.Mappings[0].SHA256 = strings.Repeat("0", 64)
	req := f.Request
	req.Graphics = &profile
	if _, err := PrepareChatRenderWindowsWithGraphics(ctx, f.Store, f.Library, f.FFmpeg, f.FFprobe, f.Dir, req, []chatrender.Window{{StartMS: 0, EndMS: 1000}}, 30, 128<<20); !errors.Is(err, ErrChatGraphicAsset) {
		t.Fatalf("mismatched hash accepted %v", err)
	}
	// The library allows a local image extension, but a mismatched encoded
	// format is rejected by the bounded decoder before any FFmpeg input.
	img := image.NewNRGBA(image.Rect(0, 0, 8, 8))
	var wrongFormat bytes.Buffer
	if err := png.Encode(&wrongFormat, img); err != nil {
		t.Fatal(err)
	}
	asset, err := f.Library.Import(ctx, "mismatch.jpg", int64(wrongFormat.Len()), bytes.NewReader(wrongFormat.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	profile = *f.Request.Graphics
	profile.Mappings = append([]chatrender.GraphicMapping(nil), profile.Mappings...)
	profile.Mappings = append(profile.Mappings, chatrender.GraphicMapping{Kind: "badge", MetadataID: "unsupported", AssetID: asset.ID, SHA256: asset.SHA256, WidthPx: 16, HeightPx: 16})
	req = f.Request
	req.Graphics = &profile
	if _, err = PrepareChatRenderWindowsWithGraphics(ctx, f.Store, f.Library, f.FFmpeg, f.FFprobe, f.Dir, req, []chatrender.Window{{StartMS: 0, EndMS: 1000}}, 30, 128<<20); !errors.Is(err, ErrChatGraphicAsset) {
		t.Fatalf("mismatched image format accepted %v", err)
	}
}

func TestP0GraphicsDecodeResourceLimits(t *testing.T) {
	ctx := context.Background()
	f, cleanup := newChatGraphicsFixture(t)
	defer cleanup()
	large := bytes.Repeat([]byte{0x5a}, int(MaxChatGraphicAssetBytes+1))
	largeAsset, err := f.Library.Import(ctx, "large.png", int64(len(large)), bytes.NewReader(large))
	if err != nil {
		t.Fatal(err)
	}
	profile := &chatrender.GraphicsProfile{Version: 1, Mappings: []chatrender.GraphicMapping{
		{Kind: "badge", MetadataID: "large", AssetID: largeAsset.ID, SHA256: largeAsset.SHA256, WidthPx: 16, HeightPx: 16},
	}}
	if _, err = prepareChatGraphicsAssets(ctx, f.Library, f.Dir, profile); !errors.Is(err, ErrChatGraphicAsset) {
		t.Fatalf("oversized local image accepted %v", err)
	}
	tooWide := image.NewNRGBA(image.Rect(0, 0, MaxChatGraphicSourceDimension+1, 1))
	var raw bytes.Buffer
	if err = png.Encode(&raw, tooWide); err != nil {
		t.Fatal(err)
	}
	wideAsset, err := f.Library.Import(ctx, "wide.png", int64(raw.Len()), bytes.NewReader(raw.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	profile = &chatrender.GraphicsProfile{Version: 1, Mappings: []chatrender.GraphicMapping{
		{Kind: "badge", MetadataID: "wide", AssetID: wideAsset.ID, SHA256: wideAsset.SHA256, WidthPx: 16, HeightPx: 16},
	}}
	if _, err = prepareChatGraphicsAssets(ctx, f.Library, f.Dir, profile); !errors.Is(err, ErrChatGraphicAsset) {
		t.Fatalf("oversized dimensions accepted %v", err)
	}
	files, err := os.ReadDir(f.Dir)
	if err != nil || len(files) != 0 {
		t.Fatalf("failed asset preparation left files %v %v", files, err)
	}
}
