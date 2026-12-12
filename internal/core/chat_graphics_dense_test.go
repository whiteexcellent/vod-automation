package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/chatrender"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

// Include short, clipped, overlapping, faded and constant intervals. The
// seed is fixed and the plan remains at the production placement limit.
func denseCalendarPlacements(duration int64) []chatGraphicRasterPlacement {
	rng := rand.New(rand.NewSource(11))
	ps := make([]chatGraphicRasterPlacement, chatrender.MaxGraphicPlacementsPerWindow)
	for i := range ps {
		start := rng.Int63n(duration)
		length := 1 + rng.Int63n(min(duration, 60000))
		end := min(duration, start+length)
		eventStart, eventEnd := start, end
		if i%7 == 0 {
			start, eventStart = 0, -500
			end, eventEnd = min(duration, length), min(duration, length)
		}
		if i%11 == 0 {
			start, eventStart = max(0, duration-length), max(0, duration-length)
			end, eventEnd = duration, duration+500
		}
		fade := min(rng.Int63n(1001), (eventEnd-eventStart)/2)
		if i%5 == 0 {
			fade = 0
		}
		ps[i].placement = chatrender.GraphicPlacement{StartMS: start, EndMS: end, EventStartMS: eventStart, EventEndMS: eventEnd, FadeMS: fade}
	}
	return ps
}

// Reference: the former stream checked every placement on every frame.
func scanDenseAlpha(ps []chatGraphicRasterPlacement, a []uint8, frame, fps int64) (changed bool) {
	for i, p := range ps {
		next := chatGraphicFrameAlpha(p.placement, frame, fps)
		changed = changed || next != a[i]
		a[i] = next
	}
	return changed
}

func TestDenseChatGraphicCalendarAllFrameRates(t *testing.T) {
	const duration = chatrender.MaxWindowMS
	ps := denseCalendarPlacements(duration)
	// Explicit subframe intervals, event boundary, opaque plateau, and a
	// carry that is already fully opaque at the window's first frame.
	ps[0].placement = chatrender.GraphicPlacement{StartMS: 1, EndMS: 2, EventStartMS: 1, EventEndMS: 2}
	ps[1].placement = chatrender.GraphicPlacement{StartMS: 0, EndMS: 1000, EventStartMS: -1000, EventEndMS: 2000, FadeMS: 1000}
	ps[2].placement = chatrender.GraphicPlacement{StartMS: 500, EndMS: 2500, EventStartMS: 500, EventEndMS: 2500, FadeMS: 1000}
	for _, fps := range []int64{24, 25, 30, 50, 60} {
		t.Run(fmt.Sprint(fps), func(t *testing.T) {
			frames := duration * fps / 1000
			s := newChatGraphicAlphaSchedule(ps, frames, fps)
			want := make([]uint8, len(ps))
			changes := 0
			for f := int64(0); f < frames; f++ {
				expectedChange := scanDenseAlpha(ps, want, f, fps)
				if got := s.advance(ps, f, fps); got != expectedChange || !slices.Equal(s.values, want) {
					t.Fatalf("frame %d: calendar differs from full scan", f)
				}
				if expectedChange {
					changes++
				}
			}
			if len(s.heads)*2+len(s.links)*2+len(s.values) > 72768 {
				t.Fatal("calendar exceeded the bounded memory model")
			}
			t.Logf("%d frames, %d placements, %d alpha-changing frames", frames, len(ps), changes)
		})
	}
}

var denseCalendarBenchmarkSink int

func BenchmarkDenseChatGraphicCalendar(b *testing.B) {
	const fps = int64(60)
	for _, fixture := range []struct {
		name   string
		frames int64
		ps     []chatGraphicRasterPlacement
	}{
		{"long", chatrender.MaxWindowMS * fps / 1000, denseCalendarPlacements(chatrender.MaxWindowMS)},
		{"burst", chatrender.MaxWindowMS * fps / 1000, denseCalendarPlacements(2000)},
		{"short-burst", 2 * fps, denseCalendarPlacements(2000)},
	} {
		frames := fixture.frames
		for _, calendar := range []bool{false, true} {
			name := "scan"
			if calendar {
				name = "calendar"
			}
			b.Run(fixture.name+"/"+name, func(b *testing.B) {
				b.ReportAllocs()
				b.ReportMetric(float64(frames), "frames/op")
				for n := 0; n < b.N; n++ {
					changes := 0
					if calendar {
						s := newChatGraphicAlphaSchedule(fixture.ps, frames, fps)
						for f := int64(0); f < frames; f++ {
							if s.advance(fixture.ps, f, fps) {
								changes++
							}
						}
					} else {
						a := make([]uint8, len(fixture.ps))
						for f := int64(0); f < frames; f++ {
							if scanDenseAlpha(fixture.ps, a, f, fps) {
								changes++
							}
						}
					}
					denseCalendarBenchmarkSink = changes
				}
			})
		}
	}
}

func denseGraphicPNG(t *testing.T, c color.NRGBA) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			v := c
			v.A = uint8(int(c.A) * (x + y + 1) / 15)
			img.SetNRGBA(x, y, v)
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestDenseChatGraphicStreamPixelOrderAndBudget(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	byKey := make(map[chatrender.GraphicKey]PreparedChatGraphicAsset)
	var mappings []chatrender.GraphicMapping
	for i, c := range []color.NRGBA{{R: 220, G: 60, A: 210}, {G: 70, B: 240, A: 180}} {
		raw := denseGraphicPNG(t, c)
		sum := sha256.Sum256(raw)
		hash := hex.EncodeToString(sum[:])
		kind := []string{"badge", "emote"}[i]
		m := chatrender.GraphicMapping{Kind: kind, MetadataID: fmt.Sprint(i), AssetID: strings.Repeat(fmt.Sprint(i+1), 32), SHA256: hash, WidthPx: 8, HeightPx: 8}
		path := filepath.Join(dir, kind+".png")
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		byKey[chatrender.GraphicKey{Kind: kind, MetadataID: m.MetadataID}] = PreparedChatGraphicAsset{Path: path, Identity: ChatGraphicAssetIdentity{Mapping: m, NormalizedBytes: int64(len(raw)), NormalizedSHA256: hash}}
		mappings = append(mappings, m)
	}
	const fps, frames = 60, 120
	fixture := denseCalendarPlacements(2000)
	ps := make([]chatrender.GraphicPlacement, len(fixture))
	for i, v := range fixture {
		p, m := v.placement, mappings[i%2]
		p.Kind, p.MetadataID, p.AssetID, p.SHA256 = m.Kind, m.MetadataID, m.AssetID, m.SHA256
		p.WidthPx, p.HeightPx, p.MessageID = 8, 8, fmt.Sprint(i)
		p.X, p.Y = (i%6)*5, (i%7)*5 // intentional overlap; original order matters
		ps[i] = p
	}
	s, err := newChatGraphicPNGStream(ctx, 64, 64, fps, frames, 16<<20, ps, byKey)
	if err != nil {
		t.Fatal(err)
	}
	var wantEncoded, actualDigestInput bytes.Buffer
	want := image.NewNRGBA(image.Rect(0, 0, 64, 64))
	alpha := make([]uint8, len(ps))
	var wantBytes, changedFrames int64
	for f := int64(0); f < frames; f++ {
		changed := scanDenseAlpha(s.placements, alpha, f, fps) || f == 0
		if changed {
			changedFrames++
			clear(want.Pix)
			for i, v := range s.placements {
				if alpha[i] == 0 {
					continue
				}
				p := v.placement
				draw.DrawMask(want, image.Rect(p.X, p.Y, p.X+p.WidthPx, p.Y+p.HeightPx), v.image, v.image.Bounds().Min, image.NewUniform(color.Alpha{A: alpha[i]}), image.Point{}, draw.Over)
			}
			wantEncoded.Reset()
			if err = (&png.Encoder{CompressionLevel: png.DefaultCompression}).Encode(&wantEncoded, chatGraphicRGBA{want}); err != nil {
				t.Fatal(err)
			}
		}
		if err = s.nextFrame(); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(s.encoded.Bytes(), wantEncoded.Bytes()) {
			t.Fatalf("frame %d: encoded PNG differs from previous full scan", f)
		}
		decoded, e := png.Decode(bytes.NewReader(s.encoded.Bytes()))
		if e != nil {
			t.Fatal(e)
		}
		got := image.NewNRGBA(want.Bounds())
		draw.Draw(got, got.Bounds(), decoded, decoded.Bounds().Min, draw.Src)
		if !bytes.Equal(got.Pix, want.Pix) {
			t.Fatalf("frame %d: decoded pixels differ", f)
		}
		wantBytes += int64(wantEncoded.Len())
		actualDigestInput.Write(s.encoded.Bytes())
	}
	if s.encodedBytes != wantBytes || s.rasterPixels != changedFrames*64*64 || s.frame != frames {
		t.Fatalf("budget counters changed: %d %d %d", s.encodedBytes, s.rasterPixels, s.frame)
	}
	t.Logf("%d decoded frames, %d placements, %d raster frames, %d PNG bytes, SHA256 %x", frames, len(ps), changedFrames, wantBytes, sha256.Sum256(actualDigestInput.Bytes()))
	// Public reader must retain the exact failure and not publish a packet.
	for _, limit := range []string{"encoded", "raster"} {
		t.Run(limit, func(t *testing.T) {
			budget := int64(1)
			if limit == "raster" {
				budget = 16 << 20
			}
			stream, e := newChatGraphicPNGStream(ctx, 64, 64, fps, frames, budget, ps, byKey)
			if e != nil {
				t.Fatal(e)
			}
			if limit == "raster" {
				stream.rasterPixels = maxChatGraphicRasterPixels
			}
			for i := 0; i < 2; i++ {
				if n, e := stream.Read(make([]byte, 32)); n != 0 || !errors.Is(e, chatrender.ErrGraphicLimit) || stream.frame != 0 || stream.encodedBytes != 0 {
					t.Fatalf("budget failure published packet: %d %v", n, e)
				}
			}
		})
	}
	// Long constant intervals reuse a packet, but every frame still consumes
	// encoded-byte budget. This reader also exercises partial reads and EOF.
	constant := ps[:1:1]
	constant[0].StartMS, constant[0].EndMS = 0, 1000
	constant[0].EventStartMS, constant[0].EventEndMS, constant[0].FadeMS = 0, 1000, 0
	repeated, err := newChatGraphicPNGStream(ctx, 64, 64, 25, 25, 16<<20, constant, byKey)
	if err != nil {
		t.Fatal(err)
	}
	if n, e := io.Copy(io.Discard, repeated); e != nil || n != repeated.encodedBytes || repeated.rasterPixels != 64*64 || n != 25*int64(repeated.encoded.Len()) {
		t.Fatalf("constant packet accounting: %d %v", n, e)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	cancelled, err := newChatGraphicPNGStream(cancelCtx, 64, 64, fps, frames, 16<<20, ps, byKey)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	cancel()
	if n, err := cancelled.Read(make([]byte, 32)); n != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %d %v", n, err)
	}
}

func TestDenseSemanticChatWindowLimitAndReplay(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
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
	raw := denseGraphicPNG(t, color.NRGBA{R: 240, A: 255})
	asset, err := library.Import(ctx, "dense.png", int64(len(raw)), bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	profile := &chatrender.GraphicsProfile{Version: 1, Mappings: []chatrender.GraphicMapping{
		{Kind: "badge", MetadataID: "1", AssetID: asset.ID, SHA256: asset.SHA256, WidthPx: 8, HeightPx: 8},
		{Kind: "emote", MetadataID: "2", AssetID: asset.ID, SHA256: asset.SHA256, WidthPx: 8, HeightPx: 8},
	}}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	appendMessage := func(i int, ms int64) {
		t.Helper()
		ok, e := store.Append(ctx, chat.Message{Channel: "fixture", ID: fmt.Sprintf("dense-%03d", i), Username: "viewer", Content: "Kappa", Timestamp: start.Add(time.Duration(ms) * time.Millisecond), Source: "imported", Badges: json.RawMessage(`[{"badge_id":"1","type":"moderator"}]`), Emotes: json.RawMessage(`[{"emote_id":"2","positions":[{"s":0,"e":5}]}]`)})
		if e != nil || !ok {
			t.Fatalf("append synthetic row: %v %v", ok, e)
		}
	}
	for i := 0; i < 128; i++ {
		ms := 293600 + int64(i)*100
		if i >= 64 {
			ms += 100
		}
		appendMessage(i, ms)
	}
	template := chatrender.DefaultTemplate(320, 180)
	template.X, template.Y, template.Width, template.Height = 0, 0, 320, 120
	template.Position, template.FontSize, template.MaxLines = "top_left", 12, 2
	template.BackgroundColor, template.MessageDurationMS, template.FadeMS = "#00000000", 1000, 400
	req := ChatLayerRequest{Channel: "fixture", Mapping: chatrender.TimelineMapping{ArchiveStart: start, ArchiveEnd: start.Add(600 * time.Second), TimelineDurationMS: 600000}, Template: template, Graphics: profile}
	dir := filepath.Join(root, "scratch")
	if err = os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	const quota = 1 << 20
	whole := []chatrender.Window{{StartMS: 0, EndMS: 600000}}
	prepare := func(windows []chatrender.Window) PreparedChatRenderWindows {
		t.Helper()
		began := time.Now()
		p, e := PrepareChatRenderSemanticWindows(ctx, store, library, dir, req, windows, 60, quota)
		if e != nil {
			t.Fatal(e)
		}
		if used, movs := semanticScratchUsage(t, dir); used != p.Manifest.TotalBytes+p.Manifest.GraphicsAssetBytes || used > quota || movs != 0 || p.Manifest.Coverage.Complete {
			p.Cleanup()
			t.Fatalf("semantic accounting or coverage: %d bytes, %d MOVs, complete=%v", used, movs, p.Manifest.Coverage.Complete)
		}
		t.Logf("%d semantic windows: %d plan bytes + %d asset bytes, %s, snapshot %s", len(windows), p.Manifest.TotalBytes, p.Manifest.GraphicsAssetBytes, time.Since(began), p.Manifest.SnapshotSHA256)
		return p
	}
	p := prepare(whole)
	defer p.Cleanup()
	section := p.Manifest.Sections[0]
	if section.GraphicsPlacements != 256 || section.GraphicsFrames != 36000 || section.Stats.BadgeGraphics != 128 || section.Stats.EmoteGraphics != 128 || section.Stats.GraphicFallbacks != 0 || section.Stats.BadgeLabels != 0 || section.Stats.EmoteLabels != 0 {
		t.Fatalf("whole dense plan: %+v", section)
	}
	manifest, proofs := p.Manifest, p.windowProofs()
	p.Cleanup()
	if used, movs := semanticScratchUsage(t, dir); used != 0 || movs != 0 {
		t.Fatalf("cleanup: %d %d", used, movs)
	}
	replayed := prepare(whole)
	defer replayed.Cleanup()
	if !sameChatRenderManifest(manifest, replayed.Manifest) || !slices.Equal(proofs, replayed.windowProofs()) {
		t.Fatal("same archive changed semantic identity")
	}
	replayed.Cleanup()
	appendMessage(128, 590000)
	if _, err = PrepareChatRenderSemanticWindows(ctx, store, library, dir, req, whole, 60, quota); !errors.Is(err, chatrender.ErrGraphicLimit) {
		t.Fatalf("258 placements did not fail closed: %v", err)
	}
	if used, movs := semanticScratchUsage(t, dir); used != 0 || movs != 0 {
		t.Fatalf("rejected plan left %d bytes and %d MOVs", used, movs)
	}
	// An explicit, frame-aligned split can fit without changing the cap or
	// dropping a placement. Both fragments of a carried graphic are frozen.
	split := prepare([]chatrender.Window{{StartMS: 0, EndMS: 300000}, {StartMS: 300000, EndMS: 600000}})
	defer split.Cleanup()
	if a, b := split.Manifest.Sections[0], split.Manifest.Sections[1]; a.GraphicsPlacements != 128 || b.GraphicsPlacements != 134 || b.Stats.CarriedFragments != 2 || a.GraphicsFrames != 18000 || b.GraphicsFrames != 18000 {
		t.Fatalf("split did not preserve carried graphics: %+v / %+v", a, b)
	}
	for _, section := range split.Sections {
		var placements []chatrender.GraphicPlacement
		raw, e := readVerifiedChatGraphicBytes(section.placementPath, section.Identity.PlacementBytes, maxChatGraphicPlanBytes, section.Identity.PlacementSHA256)
		if e != nil || json.Unmarshal(raw, &placements) != nil || int64(len(placements)) != section.Identity.GraphicsPlacements {
			t.Fatalf("split placement proof: %v", e)
		}
	}
	split.Cleanup()
	if used, movs := semanticScratchUsage(t, dir); used != 0 || movs != 0 {
		t.Fatalf("split cleanup: %d %d", used, movs)
	}
}
