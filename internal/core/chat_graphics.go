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
	_ "image/jpeg"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/chatrender"
	"github.com/whiteexcellent/vod-automation/internal/childproc"
)

const (
	MaxChatGraphicAssetBytes      int64 = 2 << 20
	MaxChatGraphicSourceDimension       = 512
	MaxChatGraphicSourcePixels          = 262144
	MaxChatGraphicNormalizedBytes int64 = 256 << 10
	MaxChatGraphicPlacements            = chatrender.MaxGraphicPlacementsPerWindow
	MaxChatGraphicOverlayBytes    int64 = 32 << 20
	MaxChatGraphicProbeOutput           = 64 << 10
)

var (
	ErrChatGraphicAsset = errors.New("chat graphic asset is not an authorized bounded local image")
	ErrChatGraphicVideo = errors.New("chat graphic overlay video failed validation")
)

type ChatGraphicAssetIdentity struct {
	Mapping          chatrender.GraphicMapping `json:"mapping"`
	SourceBytes      int64                     `json:"source_bytes"`
	SourceFormat     string                    `json:"source_format"`
	NormalizedBytes  int64                     `json:"normalized_bytes"`
	NormalizedSHA256 string                    `json:"normalized_sha256"`
}

type PreparedChatGraphicAsset struct {
	Identity ChatGraphicAssetIdentity `json:"identity"`
	Path     string                   `json:"-"`
}

type preparedChatGraphicsAssets struct {
	Fingerprint string
	Bytes       int64
	Assets      []PreparedChatGraphicAsset
	ByKey       map[chatrender.GraphicKey]PreparedChatGraphicAsset
}

func (p *preparedChatGraphicsAssets) cleanup() {
	if p == nil {
		return
	}
	for _, a := range p.Assets {
		if a.Path != "" {
			_ = os.Remove(a.Path)
		}
	}
}

func validChatGraphicsDir(dir string) error {
	if !filepath.IsAbs(dir) {
		return ErrChatGraphicAsset
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 ||
		(runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return ErrChatGraphicAsset
	}
	return nil
}

func fitChatGraphic(src image.Image, width, height int) *image.NRGBA {
	bounds := src.Bounds()
	sw, sh := bounds.Dx(), bounds.Dy()
	dw, dh := width, height
	if sw*height > sh*width {
		dh = max(1, sh*width/sw)
	} else {
		dw = max(1, sw*height/sh)
	}
	dst := image.NewNRGBA(image.Rect(0, 0, width, height))
	ox, oy := (width-dw)/2, (height-dh)/2
	for y := 0; y < dh; y++ {
		sy := bounds.Min.Y + min(sh-1, y*sh/dh)
		for x := 0; x < dw; x++ {
			sx := bounds.Min.X + min(sw-1, x*sw/dw)
			dst.SetNRGBA(ox+x, oy+y, color.NRGBAModel.Convert(src.At(sx, sy)).(color.NRGBA))
		}
	}
	return dst
}

func prepareChatGraphicsAssets(ctx context.Context, library *assets.Library, dir string, profile *chatrender.GraphicsProfile) (preparedChatGraphicsAssets, error) {
	return prepareChatGraphicsAssetsBounded(ctx, library, dir, profile, int64(chatrender.MaxGraphicMappings)*MaxChatGraphicNormalizedBytes)
}

func prepareChatGraphicsAssetsBounded(ctx context.Context, library *assets.Library, dir string, profile *chatrender.GraphicsProfile, budget int64) (preparedChatGraphicsAssets, error) {
	var out preparedChatGraphicsAssets
	if library == nil || profile == nil || profile.Validate() != nil || validChatGraphicsDir(dir) != nil || budget <= 0 {
		return out, ErrChatGraphicAsset
	}
	out.ByKey = make(map[chatrender.GraphicKey]PreparedChatGraphicAsset, len(profile.Mappings))
	ok := false
	defer func() {
		if !ok {
			out.cleanup()
		}
	}()
	for _, mapping := range profile.Mappings {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		asset, file, err := library.OpenAsset(ctx, mapping.AssetID)
		if err != nil {
			return out, errors.Join(ErrChatGraphicAsset, err)
		}
		if asset.ID != mapping.AssetID || asset.SHA256 != mapping.SHA256 ||
			asset.Bytes < 1 || asset.Bytes > MaxChatGraphicAssetBytes {
			_ = file.Close()
			return out, ErrChatGraphicAsset
		}
		ext := strings.ToLower(filepath.Ext(asset.Filename))
		if ext != ".png" && ext != ".jpg" && ext != ".jpeg" {
			_ = file.Close()
			return out, ErrChatGraphicAsset
		}
		raw, readErr := io.ReadAll(io.LimitReader(file, MaxChatGraphicAssetBytes+1))
		closeErr := file.Close()
		if readErr != nil {
			return out, readErr
		}
		if closeErr != nil {
			return out, closeErr
		}
		if int64(len(raw)) != asset.Bytes || int64(len(raw)) > MaxChatGraphicAssetBytes {
			return out, ErrChatGraphicAsset
		}
		sourceHash := sha256.Sum256(raw)
		if hex.EncodeToString(sourceHash[:]) != mapping.SHA256 {
			return out, ErrChatGraphicAsset
		}
		config, format, err := image.DecodeConfig(bytes.NewReader(raw))
		if err != nil || config.Width < 1 || config.Height < 1 ||
			config.Width > MaxChatGraphicSourceDimension || config.Height > MaxChatGraphicSourceDimension ||
			int64(config.Width)*int64(config.Height) > MaxChatGraphicSourcePixels ||
			(format != "png" && format != "jpeg") ||
			(format == "png" && ext != ".png") || (format == "jpeg" && ext != ".jpg" && ext != ".jpeg") {
			return out, ErrChatGraphicAsset
		}
		decoded, decodedFormat, err := image.Decode(bytes.NewReader(raw))
		if err != nil || decodedFormat != format || decoded.Bounds().Dx() != config.Width || decoded.Bounds().Dy() != config.Height {
			return out, ErrChatGraphicAsset
		}
		normalized := fitChatGraphic(decoded, mapping.WidthPx, mapping.HeightPx)
		var pngBytes bytes.Buffer
		if err = (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&pngBytes, normalized); err != nil {
			return out, err
		}
		if int64(pngBytes.Len()) < 1 || int64(pngBytes.Len()) > MaxChatGraphicNormalizedBytes {
			return out, ErrChatGraphicAsset
		}
		if int64(pngBytes.Len()) > budget-out.Bytes {
			return out, ErrChatLayerLimit
		}
		normalizedHash := sha256.Sum256(pngBytes.Bytes())
		f, err := os.CreateTemp(dir, "chat-graphic-*.png")
		if err != nil {
			return out, err
		}
		path := f.Name()
		if _, err = f.Write(pngBytes.Bytes()); err == nil {
			err = f.Sync()
		}
		closeErr = f.Close()
		if err == nil {
			err = closeErr
		}
		if err != nil {
			_ = os.Remove(path)
			return out, err
		}
		identity := ChatGraphicAssetIdentity{
			Mapping: mapping, SourceBytes: asset.Bytes, SourceFormat: format,
			NormalizedBytes: int64(pngBytes.Len()), NormalizedSHA256: hex.EncodeToString(normalizedHash[:]),
		}
		prepared := PreparedChatGraphicAsset{Identity: identity, Path: path}
		out.Assets = append(out.Assets, prepared)
		out.ByKey[chatrender.GraphicKey{Kind: mapping.Kind, MetadataID: mapping.MetadataID}] = prepared
		out.Bytes += identity.NormalizedBytes
	}
	if out.Bytes > int64(len(profile.Mappings))*MaxChatGraphicNormalizedBytes {
		return out, ErrChatGraphicAsset
	}
	sort.Slice(out.Assets, func(i, j int) bool {
		a, b := out.Assets[i].Identity.Mapping, out.Assets[j].Identity.Mapping
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.MetadataID < b.MetadataID
	})
	fingerprint, err := chatGraphicsFingerprint(profile, preparedChatGraphicIdentities(out.Assets))
	if err != nil {
		return out, err
	}
	out.Fingerprint = fingerprint
	ok = true
	return out, nil
}

func preparedChatGraphicIdentities(assets []PreparedChatGraphicAsset) []ChatGraphicAssetIdentity {
	out := make([]ChatGraphicAssetIdentity, len(assets))
	for i, a := range assets {
		out[i] = a.Identity
	}
	return out
}

func verifyPreparedChatGraphicAsset(asset PreparedChatGraphicAsset) error {
	if !filepath.IsAbs(asset.Path) || asset.Identity.NormalizedBytes <= 0 ||
		asset.Identity.NormalizedBytes > MaxChatGraphicNormalizedBytes ||
		!chatSHA256Pattern.MatchString(asset.Identity.NormalizedSHA256) {
		return ErrChatGraphicAsset
	}
	info, err := os.Lstat(asset.Path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() != asset.Identity.NormalizedBytes {
		return ErrChatGraphicAsset
	}
	f, err := os.Open(asset.Path)
	if err != nil {
		return ErrChatGraphicAsset
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, MaxChatGraphicNormalizedBytes+1))
	if err != nil || n != asset.Identity.NormalizedBytes || hex.EncodeToString(h.Sum(nil)) != asset.Identity.NormalizedSHA256 {
		return ErrChatGraphicAsset
	}
	return nil
}

func chatGraphicsFingerprint(profile *chatrender.GraphicsProfile, identities []ChatGraphicAssetIdentity) (string, error) {
	if profile == nil {
		if len(identities) != 0 {
			return "", ErrChatGraphicAsset
		}
		return "", nil
	}
	profileHash, err := profile.Fingerprint()
	if err != nil {
		return "", err
	}
	ordered := append([]ChatGraphicAssetIdentity(nil), identities...)
	sort.Slice(ordered, func(i, j int) bool {
		a, b := ordered[i].Mapping, ordered[j].Mapping
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.MetadataID < b.MetadataID
	})
	raw, err := json.Marshal(struct {
		Profile string                     `json:"profile"`
		Assets  []ChatGraphicAssetIdentity `json:"assets"`
	}{profileHash, ordered})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

type chatGraphicVideoProbe struct {
	Streams []struct {
		CodecName   string `json:"codec_name"`
		Width       int    `json:"width"`
		Height      int    `json:"height"`
		FrameRate   string `json:"r_frame_rate"`
		Frames      string `json:"nb_frames"`
		PixelFormat string `json:"pix_fmt"`
	} `json:"streams"`
}

type limitedChatBuffer struct {
	b   bytes.Buffer
	max int
}

func (b *limitedChatBuffer) Write(p []byte) (int, error) {
	remaining := b.max - b.b.Len()
	if remaining <= 0 {
		return len(p), nil
	}
	if len(p) > remaining {
		_, _ = b.b.Write(p[:remaining])
		return len(p), nil
	}
	return b.b.Write(p)
}

func (b *limitedChatBuffer) String() string { return b.b.String() }

type PreparedChatGraphicsOverlay struct {
	Path       string
	Filename   string
	Bytes      int64
	SHA256     string
	Frames     int64
	Placements int64
}

func renderChatGraphicsOverlay(ctx context.Context, ffmpeg, ffprobe, dir string, width, height, fps int, window chatrender.Window, placements []chatrender.GraphicPlacement, assetsByKey map[chatrender.GraphicKey]PreparedChatGraphicAsset, maxBytes int64) (PreparedChatGraphicsOverlay, error) {
	return renderChatGraphicsOverlayMode(ctx, ffmpeg, ffprobe, dir, width, height, fps, window, placements, assetsByKey, maxBytes, false)
}

// A full-render attempt preserves uncertain overlay files after the stage
// starts. Only a verified overlay with a durable section receipt is removed.
func renderChatGraphicsOverlayMode(ctx context.Context, ffmpeg, ffprobe, dir string, width, height, fps int, window chatrender.Window, placements []chatrender.GraphicPlacement, assetsByKey map[chatrender.GraphicKey]PreparedChatGraphicAsset, maxBytes int64, retainUncertain bool) (PreparedChatGraphicsOverlay, error) {
	var out PreparedChatGraphicsOverlay
	if ffmpeg == "" || ffprobe == "" || validChatGraphicsDir(dir) != nil ||
		!validChatGraphicFPS(fps) || window.Validate(window.EndMS) != nil ||
		window.EndMS <= window.StartMS || len(placements) == 0 || len(placements) > MaxChatGraphicPlacements ||
		maxBytes <= 0 || maxBytes > MaxChatGraphicOverlayBytes ||
		width < 64 || height < 64 || width > 1920 || height > 1920 || width*height > maxChatGraphicCanvasPixels ||
		window.StartMS%10 != 0 || window.EndMS%10 != 0 ||
		window.StartMS*int64(fps)%1000 != 0 || window.EndMS*int64(fps)%1000 != 0 {
		return out, ErrChatGraphicVideo
	}
	durationMS := window.EndMS - window.StartMS
	if durationMS*int64(fps)%1000 != 0 {
		return out, ErrChatGraphicVideo
	}
	frames := durationMS * int64(fps) / 1000
	if frames < 1 || frames > int64(chatrender.MaxWindowMS)*60/1000 {
		return out, ErrChatGraphicVideo
	}
	ordered := append([]chatrender.GraphicPlacement(nil), placements...)
	sort.SliceStable(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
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
	streamCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	stream, err := newChatGraphicPNGStream(streamCtx, width, height, fps, frames, maxBytes, ordered, assetsByKey)
	if err != nil {
		return out, err
	}
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin",
		"-protocol_whitelist", "pipe", "-f", "image2pipe", "-framerate", strconv.Itoa(fps), "-c:v", "png", "-i", "pipe:0"}
	f, err := os.CreateTemp(dir, "chat-graphics-*.mov")
	if err != nil {
		return out, err
	}
	path := f.Name()
	if err = f.Close(); err != nil {
		if !retainUncertain {
			_ = os.Remove(path)
		}
		return out, err
	}
	keep := false
	defer func() {
		if !keep && !retainUncertain {
			_ = os.Remove(path)
		}
	}()
	args = append(args, "-fflags", "+bitexact", "-map", "0:v:0", "-map_metadata", "-1", "-an",
		"-c:v", "copy",
		"-video_track_timescale", "90000", "-movie_timescale", "1000",
		"-frames:v", strconv.FormatInt(frames, 10), "-fs", strconv.FormatInt(maxBytes+1, 10), "-y", path)
	cmd := exec.CommandContext(streamCtx, ffmpeg, args...)
	cmd.Stdin = stream
	cmd.Stdout = io.Discard
	stderr := &limitedChatBuffer{max: MaxChatGraphicProbeOutput}
	cmd.Stderr = stderr
	cmd.WaitDelay = 5 * time.Second
	err = childproc.Run(cmd)
	if stream.err != nil {
		return out, stream.err
	}
	if err != nil {
		return out, fmt.Errorf("%w: %v: %s", ErrChatGraphicVideo, err, stderr.String())
	}
	if stream.frame != frames || stream.offset != stream.encoded.Len() {
		return out, ErrChatGraphicVideo
	}
	if err = ctx.Err(); err != nil {
		return out, err
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() < 1 || info.Size() > maxBytes {
		return out, ErrChatGraphicVideo
	}
	stderr.b.Reset()
	probe := exec.CommandContext(ctx, ffprobe, "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=codec_name,width,height,r_frame_rate,nb_frames,pix_fmt", "-of", "json", path)
	probe.Stdout = stderr
	probe.Stderr = io.Discard
	probe.WaitDelay = 5 * time.Second
	if err = childproc.Run(probe); err != nil {
		return out, fmt.Errorf("%w: ffprobe: %v", ErrChatGraphicVideo, err)
	}
	var report chatGraphicVideoProbe
	if err = json.Unmarshal([]byte(stderr.String()), &report); err != nil || len(report.Streams) != 1 {
		return out, ErrChatGraphicVideo
	}
	video := report.Streams[0]
	if video.CodecName != "png" || video.Width != width || video.Height != height || video.PixelFormat != "rgba" ||
		video.FrameRate != strconv.Itoa(fps)+"/1" || video.Frames != strconv.FormatInt(frames, 10) {
		return out, ErrChatGraphicVideo
	}
	file, err := os.Open(path)
	if err != nil {
		return out, err
	}
	h := sha256.New()
	n, copyErr := io.Copy(h, io.LimitReader(file, MaxChatGraphicOverlayBytes+1))
	closeErr := file.Close()
	if copyErr != nil {
		return out, copyErr
	}
	if closeErr != nil {
		return out, closeErr
	}
	if n != info.Size() || n > maxBytes {
		return out, ErrChatGraphicVideo
	}
	out = PreparedChatGraphicsOverlay{Path: path, Filename: filepath.Base(path), Bytes: n, SHA256: hex.EncodeToString(h.Sum(nil)), Frames: frames, Placements: int64(len(ordered))}
	keep = true
	return out, nil
}

func validChatGraphicFPS(fps int) bool {
	switch fps {
	case 24, 25, 30, 50, 60:
		return true
	}
	return false
}

func chatGraphicSeconds(ms int64) string { return fmt.Sprintf("%d.%03d", ms/1000, ms%1000) }
