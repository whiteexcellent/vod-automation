package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"os"
	"path/filepath"

	"github.com/whiteexcellent/vod-automation/internal/chatrender"
)

const (
	maxChatGraphicCanvasPixels       = 1920 * 1080
	maxChatGraphicRasterPixels int64 = 1 << 30
	maxChatGraphicPlanBytes    int64 = 512 << 10
)

// Use the same file handle for digest and bytes, with a bounded read. A
// substitution of a private staged image/plan is never passed to FFmpeg.
func readVerifiedChatGraphicBytes(path string, size, limit int64, digest string) ([]byte, error) {
	if !filepath.IsAbs(path) || size <= 0 || size > limit || !chatSHA256Pattern.MatchString(digest) {
		return nil, ErrChatGraphicAsset
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != size {
		return nil, ErrChatGraphicAsset
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() != size || !os.SameFile(info, st) {
		return nil, ErrChatGraphicAsset
	}
	raw, err := io.ReadAll(io.LimitReader(f, size+1))
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	if int64(len(raw)) != size || hex.EncodeToString(sum[:]) != digest {
		return nil, ErrChatGraphicAsset
	}
	return raw, nil
}

type chatGraphicRasterPlacement struct {
	placement chatrender.GraphicPlacement
	image     image.Image
}

// chatGraphicPNGStream emits a single PNG packet per frame directly through
// FFmpeg's stdin. There is never a directory of per-frame PNGs or a filter
// graph with hundreds of full-canvas overlays. Only one raster and one
// encoded frame are retained; identical adjacent frames reuse their bytes.
type chatGraphicPNGStream struct {
	ctx                                context.Context
	canvas                             *image.NRGBA
	placements                         []chatGraphicRasterPlacement
	alpha                              chatGraphicAlphaSchedule
	fps, frames, frame                 int64
	budget, encodedBytes, rasterPixels int64
	encoded                            bytes.Buffer
	offset                             int
	err                                error
}

func newChatGraphicPNGStream(ctx context.Context, width, height, fps int, frames, budget int64, placements []chatrender.GraphicPlacement, assetsByKey map[chatrender.GraphicKey]PreparedChatGraphicAsset) (*chatGraphicPNGStream, error) {
	if width < 64 || height < 64 || width > 1920 || height > 1920 || width*height > maxChatGraphicCanvasPixels || budget <= 0 || frames <= 0 ||
		!validChatGraphicFPS(fps) || frames > chatrender.MaxWindowMS*int64(fps)/1000 || frames*1000%int64(fps) != 0 ||
		len(placements) > chatrender.MaxGraphicPlacementsPerWindow {
		return nil, ErrChatGraphicVideo
	}
	stream := &chatGraphicPNGStream{ctx: ctx, canvas: image.NewNRGBA(image.Rect(0, 0, width, height)), fps: int64(fps), frames: frames, budget: budget}
	decoded := make(map[chatrender.GraphicKey]image.Image)
	durationMS := frames * 1000 / int64(fps)
	for _, p := range placements {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if p.StartMS < 0 || p.EndMS <= p.StartMS || p.EndMS > durationMS ||
			p.EventStartMS > p.StartMS || p.EventEndMS < p.EndMS || p.EventStartMS < -60000 ||
			p.EventEndMS > durationMS+60000 || p.EventEndMS <= p.EventStartMS ||
			p.FadeMS < 0 || p.FadeMS > 1000 || p.FadeMS*2 > p.EventEndMS-p.EventStartMS ||
			p.X < 0 || p.Y < 0 || p.WidthPx < 8 || p.WidthPx > 48 || p.HeightPx < 8 || p.HeightPx > 48 ||
			p.X > width-p.WidthPx || p.Y > height-p.HeightPx || p.MessageID == "" ||
			(p.Kind != "badge" && p.Kind != "emote") {
			return nil, ErrChatGraphicVideo
		}
		key := chatrender.GraphicKey{Kind: p.Kind, MetadataID: p.MetadataID}
		asset, ok := assetsByKey[key]
		if !ok || asset.Identity.Mapping.AssetID != p.AssetID || asset.Identity.Mapping.SHA256 != p.SHA256 ||
			asset.Identity.Mapping.WidthPx != p.WidthPx || asset.Identity.Mapping.HeightPx != p.HeightPx ||
			asset.Identity.Mapping.Kind != p.Kind || asset.Identity.Mapping.MetadataID != p.MetadataID {
			return nil, ErrChatGraphicAsset
		}
		img := decoded[key]
		if img == nil {
			raw, err := readVerifiedChatGraphicBytes(asset.Path, asset.Identity.NormalizedBytes, MaxChatGraphicNormalizedBytes, asset.Identity.NormalizedSHA256)
			if err != nil {
				return nil, err
			}
			config, err := png.DecodeConfig(bytes.NewReader(raw))
			if err != nil || config.Width != p.WidthPx || config.Height != p.HeightPx {
				return nil, ErrChatGraphicAsset
			}
			img, err = png.Decode(bytes.NewReader(raw))
			if err != nil || img.Bounds().Dx() != p.WidthPx || img.Bounds().Dy() != p.HeightPx {
				return nil, ErrChatGraphicAsset
			}
			decoded[key] = img
		}
		stream.placements = append(stream.placements, chatGraphicRasterPlacement{p, img})
	}
	stream.alpha = newChatGraphicAlphaSchedule(stream.placements, frames, stream.fps)
	return stream, nil
}

func chatGraphicFrameAlpha(p chatrender.GraphicPlacement, frame, fps int64) uint8 {
	// Integer frame time avoids floating-point edge drift and preserves
	// the original event phase when a section starts inside an active row.
	t := frame * 1000
	if t < p.StartMS*fps || t >= p.EndMS*fps {
		return 0
	}
	if p.FadeMS == 0 {
		return 255
	}
	fade := p.FadeMS * fps
	elapsed := min(t-p.EventStartMS*fps, p.EventEndMS*fps-t)
	if elapsed >= fade {
		return 255
	}
	return uint8(max(0, elapsed*255/fade))
}

// The frame calendar holds at most one pending evaluation per placement.
// With the validated 600s/60fps and 256-placement limits it uses at most
// 72,768 bytes (36,000 uint16 heads, 256 uint16 links and 256 alpha bytes).
// Index zero is the empty-list sentinel; actual placement indices are +1.
// It avoids scanning inactive or constant-alpha placements on every frame.
type chatGraphicAlphaSchedule struct {
	heads, links []uint16
	values       []uint8
}

func newChatGraphicAlphaSchedule(placements []chatGraphicRasterPlacement, frames, fps int64) chatGraphicAlphaSchedule {
	s := chatGraphicAlphaSchedule{heads: make([]uint16, frames), links: make([]uint16, len(placements)), values: make([]uint8, len(placements))}
	for i, p := range placements {
		first := (p.placement.StartMS*fps + 999) / 1000
		end := (p.placement.EndMS*fps + 999) / 1000
		if first < end {
			s.enqueue(i, first)
		}
	}
	return s
}

func (s *chatGraphicAlphaSchedule) enqueue(index int, frame int64) {
	if frame >= int64(len(s.heads)) {
		return
	}
	s.links[index] = s.heads[frame]
	s.heads[frame] = uint16(index + 1)
}

// Evaluations are needed at the first visible frame, throughout each fade,
// and at the first frame outside the half-open interval. On the opaque
// plateau jump to the first possible fade-out frame (or the interval end).
// All calculations use the original event's time, even for clipped windows.
func (s *chatGraphicAlphaSchedule) advance(placements []chatGraphicRasterPlacement, frame, fps int64) (changed bool) {
	for id := s.heads[frame]; id != 0; {
		i := int(id) - 1
		id = s.links[i] // save before enqueue rewrites the link
		p := placements[i].placement
		a := chatGraphicFrameAlpha(p, frame, fps)
		changed = changed || a != s.values[i]
		s.values[i] = a
		end := (p.EndMS*fps + 999) / 1000
		if frame >= end {
			continue
		}
		next := end
		if p.FadeMS != 0 {
			t := frame * 1000
			fadeInEnd := (p.EventStartMS + p.FadeMS) * fps
			fadeOutStart := (p.EventEndMS - p.FadeMS) * fps
			if t < fadeInEnd || t > fadeOutStart {
				next = min(end, frame+1)
			} else {
				next = min(end, fadeOutStart/1000+1)
			}
		}
		s.enqueue(i, next)
	}
	s.heads[frame] = 0
	return changed
}

func (s *chatGraphicPNGStream) nextFrame() error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	changed := s.alpha.advance(s.placements, s.frame, s.fps) || s.frame == 0
	if changed {
		s.rasterPixels += int64(s.canvas.Bounds().Dx()) * int64(s.canvas.Bounds().Dy())
		if s.rasterPixels > maxChatGraphicRasterPixels {
			return chatrender.ErrGraphicLimit
		}
		clear(s.canvas.Pix)
		for i, v := range s.placements {
			a := s.alpha.values[i]
			if a == 0 {
				continue
			}
			p := v.placement
			rect := image.Rect(p.X, p.Y, p.X+p.WidthPx, p.Y+p.HeightPx)
			draw.DrawMask(s.canvas, rect, v.image, v.image.Bounds().Min, image.NewUniform(color.Alpha{A: a}), image.Point{}, draw.Over)
		}
		s.encoded.Reset()
		// The canvas has transparent gutters/padding. Force an RGBA PNG
		// even for an all-opaque synthetic frame to keep codec parameters
		// fixed for the entire stream.
		if err := (&png.Encoder{CompressionLevel: png.DefaultCompression}).Encode(&s.encoded, chatGraphicRGBA{s.canvas}); err != nil {
			return err
		}
	}
	n := int64(s.encoded.Len())
	if n <= 0 || n > s.budget-s.encodedBytes {
		return chatrender.ErrGraphicLimit
	}
	s.encodedBytes += n
	s.frame++
	s.offset = 0
	return nil
}

type chatGraphicRGBA struct{ *image.NRGBA }

func (chatGraphicRGBA) Opaque() bool { return false }

func (s *chatGraphicPNGStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if s.err != nil {
		return 0, s.err
	}
	if err := s.ctx.Err(); err != nil {
		s.err = err
		return 0, err
	}
	if s.offset == s.encoded.Len() {
		if s.frame == s.frames {
			return 0, io.EOF
		}
		if err := s.nextFrame(); err != nil {
			s.err = err
			return 0, err
		}
	}
	n := copy(p, s.encoded.Bytes()[s.offset:])
	s.offset += n
	return n, nil
}
