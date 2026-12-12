package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/chatrender"
)

type ChatRenderWindowManifest struct {
	Version             int                        `json:"version"`
	Channel             string                     `json:"channel"`
	FPS                 int                        `json:"fps"`
	Window              chatrender.Window          `json:"window"`
	ArchiveStart        time.Time                  `json:"archive_start"`
	ArchiveEnd          time.Time                  `json:"archive_end"`
	ArchiveFingerprint  chat.ArchiveFingerprint    `json:"archive_fingerprint"`
	GraphicsFingerprint string                     `json:"graphics_fingerprint"`
	GraphicsAssetBytes  int64                      `json:"graphics_asset_bytes"`
	GraphicsAssets      []ChatGraphicAssetIdentity `json:"graphics_assets"`
	RenderSHA256        string                     `json:"render_sha256"`
	SnapshotSHA256      string                     `json:"snapshot_sha256"`
	TotalBytes          int64                      `json:"total_bytes"`
	Coverage            chat.Coverage              `json:"coverage"`
	Identity            ChatRenderSectionIdentity  `json:"identity"`
}

type PreparedChatRenderWindow struct {
	Manifest         ChatRenderWindowManifest  `json:"manifest"`
	Identity         ChatRenderSectionIdentity `json:"identity"`
	ASSPath          string                    `json:"-"`
	ASSFilename      string                    `json:"-"`
	GraphicsPath     string                    `json:"-"`
	GraphicsFilename string                    `json:"-"`
}

func (p PreparedChatRenderWindow) Cleanup() {
	if p.ASSPath != "" {
		_ = os.Remove(p.ASSPath)
	}
	if p.GraphicsPath != "" {
		_ = os.Remove(p.GraphicsPath)
	}
}

func resolveChatGraphicsTool(configured, name string) (string, error) {
	if configured == "" {
		return exec.LookPath(name)
	}
	if filepath.IsAbs(configured) {
		info, err := os.Stat(configured)
		if err != nil || info.IsDir() {
			return "", ErrChatGraphicVideo
		}
		return configured, nil
	}
	return exec.LookPath(configured)
}

func chatRenderWindowSnapshotSHA256(m ChatRenderWindowManifest) (string, error) {
	raw, err := json.Marshal(struct {
		Version             int                        `json:"version"`
		Channel             string                     `json:"channel"`
		FPS                 int                        `json:"fps"`
		Window              chatrender.Window          `json:"window"`
		ArchiveStart        time.Time                  `json:"archive_start"`
		ArchiveEnd          time.Time                  `json:"archive_end"`
		ArchiveFingerprint  chat.ArchiveFingerprint    `json:"archive_fingerprint"`
		GraphicsFingerprint string                     `json:"graphics_fingerprint"`
		GraphicsAssetBytes  int64                      `json:"graphics_asset_bytes"`
		GraphicsAssets      []ChatGraphicAssetIdentity `json:"graphics_assets"`
		RenderSHA256        string                     `json:"render_sha256"`
		TotalBytes          int64                      `json:"total_bytes"`
		Coverage            chat.Coverage              `json:"coverage"`
		Identity            ChatRenderSectionIdentity  `json:"identity"`
	}{m.Version, m.Channel, m.FPS, m.Window, m.ArchiveStart.UTC(), m.ArchiveEnd.UTC(), m.ArchiveFingerprint, m.GraphicsFingerprint, m.GraphicsAssetBytes, m.GraphicsAssets, m.RenderSHA256, m.TotalBytes, m.Coverage, m.Identity})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func validateChatRenderWindowManifest(req ChatLayerRequest, m ChatRenderWindowManifest, maxTotalBytes int64) error {
	if req.Graphics == nil || m.Version != ChatRenderManifestVersion || !validChatLayerChannel(req.Channel) ||
		req.Channel != m.Channel || m.FPS <= 0 || req.Mapping.Validate() != nil || req.Template.Validate() != nil ||
		req.Filter.Validate() != nil || req.Graphics.ValidateForTemplate(req.Template) != nil ||
		chatrender.ValidateFrameWindow(m.Window, req.Mapping.TimelineDurationMS, m.FPS) != nil ||
		!m.ArchiveStart.Equal(req.Mapping.ArchiveStart) || !m.ArchiveEnd.Equal(req.Mapping.ArchiveEnd) ||
		!chatSHA256Pattern.MatchString(m.ArchiveFingerprint.SHA256) ||
		!chatSHA256Pattern.MatchString(m.GraphicsFingerprint) ||
		!chatSHA256Pattern.MatchString(m.RenderSHA256) ||
		!chatSHA256Pattern.MatchString(m.SnapshotSHA256) ||
		m.Coverage.Complete || m.Identity.Bytes <= 0 || m.Identity.Bytes > MaxPreparedChatLayerBytes ||
		!chatSHA256Pattern.MatchString(m.Identity.SHA256) || m.TotalBytes <= 0 ||
		m.TotalBytes > maxTotalBytes || m.GraphicsAssetBytes <= 0 || m.Identity.Index != 0 || m.Identity.Window != m.Window {
		return chatrender.ErrInvalid
	}
	if len(m.GraphicsAssets) != len(req.Graphics.Mappings) {
		return chatrender.ErrInvalid
	}
	var assetBytes int64
	for _, asset := range m.GraphicsAssets {
		want, ok := req.Graphics.Mapping(asset.Mapping.Kind, asset.Mapping.MetadataID)
		if !ok || want != asset.Mapping || asset.SourceBytes < 1 || asset.SourceBytes > MaxChatGraphicAssetBytes ||
			(asset.SourceFormat != "png" && asset.SourceFormat != "jpeg") ||
			asset.NormalizedBytes < 1 || asset.NormalizedBytes > MaxChatGraphicNormalizedBytes ||
			!chatSHA256Pattern.MatchString(asset.NormalizedSHA256) {
			return chatrender.ErrInvalid
		}
		assetBytes += asset.NormalizedBytes
	}
	fingerprint, err := chatGraphicsFingerprint(req.Graphics, m.GraphicsAssets)
	if err != nil || fingerprint != m.GraphicsFingerprint || assetBytes != m.GraphicsAssetBytes {
		return chatrender.ErrInvalid
	}
	if m.Identity.GraphicsPlacements == 0 {
		if m.Identity.GraphicsBytes != 0 || m.Identity.GraphicsSHA256 != "" || m.Identity.GraphicsFrames != 0 {
			return chatrender.ErrInvalid
		}
	} else if m.Identity.GraphicsPlacements < 0 || m.Identity.GraphicsPlacements > MaxChatGraphicPlacements ||
		m.Identity.GraphicsBytes <= 0 || m.Identity.GraphicsBytes > MaxChatGraphicOverlayBytes ||
		!chatSHA256Pattern.MatchString(m.Identity.GraphicsSHA256) ||
		m.Identity.GraphicsFrames != (m.Window.EndMS-m.Window.StartMS)*int64(m.FPS)/1000 {
		return chatrender.ErrInvalid
	}
	if m.TotalBytes != m.Identity.Bytes+m.Identity.GraphicsBytes || m.TotalBytes+m.GraphicsAssetBytes > maxTotalBytes ||
		m.ArchiveFingerprint.MessageCount != m.Coverage.ObservedCount ||
		m.Coverage.ObservedCount != m.Coverage.OfficialCount+m.Coverage.ImportedCount+m.Coverage.OtherSourceCount ||
		m.Coverage.UnobservedMS < 0 || m.Coverage.UnobservedMS > m.ArchiveEnd.Sub(m.ArchiveStart).Milliseconds() {
		return chatrender.ErrInvalid
	}
	if m.Identity.Stats.Scanned < 0 || m.Identity.Stats.LookaheadScanned < 0 || m.Identity.Stats.Fragments < 0 ||
		m.Identity.Stats.CarriedFragments < 0 || m.Identity.Stats.Replaced < 0 || m.Identity.Stats.Skipped < 0 ||
		m.Identity.Stats.BadgeGraphics < 0 || m.Identity.Stats.EmoteGraphics < 0 {
		return chatrender.ErrInvalid
	}
	renderSHA, err := chatRenderSpecSHA256(req, m.FPS, []chatrender.Window{m.Window})
	if err != nil || renderSHA != m.RenderSHA256 {
		return ErrChatSnapshotChanged
	}
	digest, err := chatRenderWindowSnapshotSHA256(m)
	if err != nil || digest != m.SnapshotSHA256 {
		return chatrender.ErrInvalid
	}
	return nil
}

// PrepareChatRenderWindowWithGraphics freezes an arbitrary engine range.
// It replays the exact prefix from timeline zero on the same archive snapshot,
// discarding prefix ASS/placements, then writes only the requested range.
// The transparent graphics MOV has range-local timestamps and full canvas.
func PrepareChatRenderWindowWithGraphics(ctx context.Context, store *chat.Store, library *assets.Library, ffmpeg, ffprobe, dir string, req ChatLayerRequest, window chatrender.Window, fps int, maxTotalBytes int64) (PreparedChatRenderWindow, error) {
	return prepareChatRenderWindowWithGraphics(ctx, store, library, ffmpeg, ffprobe, dir, req, window, fps, maxTotalBytes, nil)
}

func RestoreChatRenderWindowWithGraphics(ctx context.Context, store *chat.Store, library *assets.Library, ffmpeg, ffprobe, dir string, req ChatLayerRequest, persisted ChatRenderWindowManifest, maxTotalBytes int64) (PreparedChatRenderWindow, error) {
	if err := validateChatRenderWindowManifest(req, persisted, maxTotalBytes); err != nil {
		return PreparedChatRenderWindow{}, err
	}
	return prepareChatRenderWindowWithGraphics(ctx, store, library, ffmpeg, ffprobe, dir, req, persisted.Window, persisted.FPS, maxTotalBytes, &persisted)
}

func prepareChatRenderWindowWithGraphics(ctx context.Context, store *chat.Store, library *assets.Library, ffmpeg, ffprobe, dir string, req ChatLayerRequest, window chatrender.Window, fps int, maxTotalBytes int64, expected *ChatRenderWindowManifest) (PreparedChatRenderWindow, error) {
	var out PreparedChatRenderWindow
	if store == nil || req.Graphics == nil || !filepath.IsAbs(dir) || req.Mapping.Validate() != nil ||
		req.Template.Validate() != nil || req.Filter.Validate() != nil || req.Graphics.ValidateForTemplate(req.Template) != nil ||
		chatrender.ValidateFrameWindow(window, req.Mapping.TimelineDurationMS, fps) != nil ||
		maxTotalBytes <= 0 || maxTotalBytes > MaxChatRenderTotalBytes {
		return out, chatrender.ErrInvalid
	}
	if err := validChatGraphicsDir(dir); err != nil {
		return out, err
	}
	ffmpeg, err := resolveChatGraphicsTool(ffmpeg, "ffmpeg")
	if err != nil {
		return out, err
	}
	ffprobe, err = resolveChatGraphicsTool(ffprobe, "ffprobe")
	if err != nil {
		return out, err
	}
	graphics, err := prepareChatGraphicsAssets(ctx, library, dir, req.Graphics)
	if err != nil {
		return out, err
	}
	defer graphics.cleanup()
	if graphics.Bytes >= maxTotalBytes {
		return out, ErrChatGraphicAsset
	}
	renderSHA, err := chatRenderSpecSHA256(req, fps, []chatrender.Window{window})
	if err != nil {
		return out, err
	}
	ok := false
	defer func() {
		if !ok {
			out.Cleanup()
		}
	}()
	var frozenPlacements []chatrender.GraphicPlacement
	var manifest ChatRenderWindowManifest
	err = store.WithArchiveSnapshot(ctx, func(reader chat.ArchiveReader) error {
		fingerprint, e := reader.Fingerprint(ctx, req.Channel, req.Mapping.ArchiveStart, req.Mapping.ArchiveEnd)
		if e != nil {
			return e
		}
		coverage, e := reader.Coverage(ctx, req.Channel, req.Mapping.ArchiveStart, req.Mapping.ArchiveEnd)
		if e != nil {
			return e
		}
		if coverage.Complete {
			return chat.ErrInvalid
		}
		identities := preparedChatGraphicIdentities(graphics.Assets)
		if expected != nil && (expected.ArchiveFingerprint != fingerprint || expected.RenderSHA256 != renderSHA ||
			expected.GraphicsFingerprint != graphics.Fingerprint || !sameChatGraphicAssets(expected.GraphicsAssets, identities)) {
			return ErrChatSnapshotChanged
		}
		renderer, e := chatrender.NewWindowRendererWithGraphics(reader, req.Channel, req.Mapping, req.Template, req.Filter, req.Graphics)
		if e != nil {
			return e
		}
		var scanned int64
		for start := int64(0); start < window.StartMS; {
			end := min(start+chatrender.MaxWindowMS, window.StartMS)
			prefix := chatrender.Window{StartMS: start, EndMS: end}
			prefixStats, advanceErr := renderer.AdvanceWindow(ctx, prefix)
			if advanceErr != nil {
				return advanceErr
			}
			scanned += prefixStats.Scanned + prefixStats.LookaheadScanned
			if scanned > MaxChatRenderScanCount {
				return chatrender.ErrGraphicLimit
			}
			start = end
		}
		assBudget := min(MaxPreparedChatLayerBytes, maxTotalBytes-graphics.Bytes)
		if assBudget <= 0 {
			return ErrChatLayerLimit
		}
		f, e := os.CreateTemp(dir, "chat-range-*.ass")
		if e != nil {
			return e
		}
		out.ASSPath = f.Name()
		out.ASSFilename = filepath.Base(out.ASSPath)
		h := sha256.New()
		bw := &boundedChatWriter{w: io.MultiWriter(f, h), remaining: assBudget}
		stats, placements, renderErr := renderer.RenderWindowWithGraphics(ctx, bw, window)
		if renderErr == nil {
			renderErr = f.Sync()
		}
		closeErr := f.Close()
		if renderErr != nil {
			return renderErr
		}
		if closeErr != nil {
			return closeErr
		}
		assBytes := assBudget - bw.remaining
		if assBytes <= 0 {
			return chatrender.ErrInvalid
		}
		if scanned+stats.Scanned+stats.LookaheadScanned > MaxChatRenderScanCount {
			return chatrender.ErrGraphicLimit
		}
		var placementCount int64
		if len(placements) > 0 {
			if len(placements) > MaxChatGraphicPlacements {
				return chatrender.ErrGraphicLimit
			}
			raw, marshalErr := json.Marshal(placements)
			if marshalErr != nil || int64(len(raw)) > maxChatGraphicPlanBytes {
				return chatrender.ErrGraphicLimit
			}
			frozenPlacements = append([]chatrender.GraphicPlacement(nil), placements...)
			placementCount = int64(len(placements))
		}
		manifest = ChatRenderWindowManifest{
			Version: ChatRenderManifestVersion, Channel: req.Channel, FPS: fps, Window: window,
			ArchiveStart: req.Mapping.ArchiveStart.UTC(), ArchiveEnd: req.Mapping.ArchiveEnd.UTC(),
			ArchiveFingerprint: fingerprint, GraphicsFingerprint: graphics.Fingerprint,
			GraphicsAssetBytes: graphics.Bytes, GraphicsAssets: identities, RenderSHA256: renderSHA, Coverage: coverage,
			Identity: ChatRenderSectionIdentity{Index: 0, Window: window, Bytes: assBytes, SHA256: hex.EncodeToString(h.Sum(nil)), Stats: stats, GraphicsPlacements: placementCount},
		}
		return nil
	})
	if err != nil {
		return PreparedChatRenderWindow{}, err
	}
	if len(frozenPlacements) != 0 {
		remaining := maxTotalBytes - graphics.Bytes - manifest.Identity.Bytes
		budget := min(MaxChatGraphicOverlayBytes, remaining)
		overlay, e := renderChatGraphicsOverlay(ctx, ffmpeg, ffprobe, dir, req.Template.CanvasWidth, req.Template.CanvasHeight, fps, window, frozenPlacements, graphics.ByKey, budget)
		if e != nil {
			return PreparedChatRenderWindow{}, e
		}
		out.GraphicsPath, out.GraphicsFilename = overlay.Path, overlay.Filename
		manifest.Identity.GraphicsBytes = overlay.Bytes
		manifest.Identity.GraphicsSHA256 = overlay.SHA256
		manifest.Identity.GraphicsFrames = overlay.Frames
		manifest.Identity.GraphicsPlacements = overlay.Placements
	}
	manifest.TotalBytes = manifest.Identity.Bytes + manifest.Identity.GraphicsBytes
	if manifest.TotalBytes+manifest.GraphicsAssetBytes > maxTotalBytes {
		return PreparedChatRenderWindow{}, ErrChatLayerLimit
	}
	manifest.SnapshotSHA256, err = chatRenderWindowSnapshotSHA256(manifest)
	if err != nil {
		return PreparedChatRenderWindow{}, err
	}
	if expected != nil && !sameChatRenderWindowManifest(manifest, *expected) {
		return PreparedChatRenderWindow{}, ErrChatSnapshotChanged
	}
	out.Identity = manifest.Identity
	out.Manifest = manifest
	ok = true
	return out, nil
}

func sameChatRenderWindowManifest(a, b ChatRenderWindowManifest) bool {
	x, errA := json.Marshal(a)
	y, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(x) == string(y)
}

func VerifyChatRenderWindowWithGraphics(ctx context.Context, store *chat.Store, library *assets.Library, req ChatLayerRequest, manifest ChatRenderWindowManifest) error {
	if store == nil || library == nil {
		return chatrender.ErrInvalid
	}
	if err := validateChatRenderWindowManifest(req, manifest, MaxChatRenderTotalBytes); err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "vod-chat-window-verify-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	prepared, err := prepareChatGraphicsAssets(ctx, library, dir, req.Graphics)
	if err != nil {
		return err
	}
	defer prepared.cleanup()
	if prepared.Fingerprint != manifest.GraphicsFingerprint || !sameChatGraphicAssets(preparedChatGraphicIdentities(prepared.Assets), manifest.GraphicsAssets) {
		return ErrChatSnapshotChanged
	}
	return store.WithArchiveSnapshot(ctx, func(reader chat.ArchiveReader) error {
		fp, e := reader.Fingerprint(ctx, req.Channel, req.Mapping.ArchiveStart, req.Mapping.ArchiveEnd)
		if e != nil {
			return e
		}
		coverage, e := reader.Coverage(ctx, req.Channel, req.Mapping.ArchiveStart, req.Mapping.ArchiveEnd)
		if e != nil {
			return e
		}
		if fp != manifest.ArchiveFingerprint || !sameCoverage(coverage, manifest.Coverage) {
			return ErrChatSnapshotChanged
		}
		return nil
	})
}
