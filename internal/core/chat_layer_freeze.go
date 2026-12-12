package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/chatrender"
)

const (
	ChatRenderManifestVersion         = 1
	ChatRenderSemanticManifestVersion = 2
	MaxChatRenderSections             = 2048
	MaxChatRenderTotalBytes           = int64(256 << 20)
	MaxChatRenderScanCount            = int64(5_000_000)
)

var (
	ErrChatSnapshotChanged = errors.New("chat archive or render identity changed since section preparation")
	ErrFrozenChatSection   = errors.New("frozen chat section file is missing or changed")
	ErrFrozenChatGraphics  = errors.New("frozen chat graphics video is missing or changed")
	chatSHA256Pattern      = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

// ChatRenderSectionIdentity is the durable identity prime stores with each
// section checkpoint. It contains no local path or caller-controlled filename.
type ChatRenderSectionIdentity struct {
	Index              int                    `json:"index"`
	Window             chatrender.Window      `json:"window"`
	Bytes              int64                  `json:"bytes"`
	SHA256             string                 `json:"sha256"`
	GraphicsBytes      int64                  `json:"graphics_bytes,omitempty"`
	GraphicsSHA256     string                 `json:"graphics_sha256,omitempty"`
	GraphicsFrames     int64                  `json:"graphics_frames,omitempty"`
	GraphicsPlacements int64                  `json:"graphics_placements,omitempty"`
	PlacementBytes     int64                  `json:"placement_bytes,omitempty"`
	PlacementSHA256    string                 `json:"placement_sha256,omitempty"`
	Stats              chatrender.WindowStats `json:"stats"`
}

// ChatRenderManifest identifies one immutable chat archive revision and the
// exact ASS bytes prepared for every ordered section. Coverage is observational
// and remains incomplete; a matching fingerprint never proves delivery.
type ChatRenderManifest struct {
	Version             int                         `json:"version"`
	Channel             string                      `json:"channel"`
	FPS                 int                         `json:"fps"`
	ArchiveStart        time.Time                   `json:"archive_start"`
	ArchiveEnd          time.Time                   `json:"archive_end"`
	ArchiveFingerprint  chat.ArchiveFingerprint     `json:"archive_fingerprint"`
	GraphicsFingerprint string                      `json:"graphics_fingerprint,omitempty"`
	GraphicsAssetBytes  int64                       `json:"graphics_asset_bytes,omitempty"`
	GraphicsAssets      []ChatGraphicAssetIdentity  `json:"graphics_assets,omitempty"`
	RenderSHA256        string                      `json:"render_sha256"`
	SnapshotSHA256      string                      `json:"snapshot_sha256"`
	TotalBytes          int64                       `json:"total_bytes"`
	Coverage            chat.Coverage               `json:"coverage"`
	Sections            []ChatRenderSectionIdentity `json:"sections"`
}

type PreparedChatRenderSection struct {
	Identity         ChatRenderSectionIdentity `json:"identity"`
	Path             string                    `json:"-"`
	Filename         string                    `json:"-"`
	GraphicsPath     string                    `json:"-"`
	GraphicsFilename string                    `json:"-"`
	placementPath    string
}

type PreparedChatRenderWindows struct {
	Manifest ChatRenderManifest          `json:"manifest"`
	Sections []PreparedChatRenderSection `json:"sections"`
	semantic *semanticChatStages
}

func (p PreparedChatRenderWindows) Cleanup() {
	if p.semantic != nil {
		p.cleanupSemantic()
		return
	}
	for _, section := range p.Sections {
		if section.Path != "" {
			_ = os.Remove(section.Path)
		}
		if section.GraphicsPath != "" {
			_ = os.Remove(section.GraphicsPath)
		}
	}
}

func chatRenderSpecSHA256(req ChatLayerRequest, fps int, windows []chatrender.Window) (string, error) {
	value := struct {
		Channel  string                      `json:"channel"`
		Mapping  chatrender.TimelineMapping  `json:"mapping"`
		Template chatrender.Template         `json:"template"`
		Filter   chat.Filter                 `json:"filter"`
		Graphics *chatrender.GraphicsProfile `json:"graphics,omitempty"`
		FPS      int                         `json:"fps"`
		Windows  []chatrender.Window         `json:"windows"`
	}{req.Channel, req.Mapping, req.Template, req.Filter, req.Graphics, fps, windows}
	raw, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func chatRenderSnapshotSHA256(m ChatRenderManifest) (string, error) {
	value := struct {
		Version             int                         `json:"version"`
		Channel             string                      `json:"channel"`
		FPS                 int                         `json:"fps"`
		ArchiveStart        time.Time                   `json:"archive_start"`
		ArchiveEnd          time.Time                   `json:"archive_end"`
		ArchiveFingerprint  chat.ArchiveFingerprint     `json:"archive_fingerprint"`
		GraphicsFingerprint string                      `json:"graphics_fingerprint,omitempty"`
		GraphicsAssetBytes  int64                       `json:"graphics_asset_bytes,omitempty"`
		GraphicsAssets      []ChatGraphicAssetIdentity  `json:"graphics_assets,omitempty"`
		RenderSHA256        string                      `json:"render_sha256"`
		TotalBytes          int64                       `json:"total_bytes"`
		Coverage            chat.Coverage               `json:"coverage"`
		Sections            []ChatRenderSectionIdentity `json:"sections"`
	}{
		m.Version, m.Channel, m.FPS, m.ArchiveStart.UTC(), m.ArchiveEnd.UTC(),
		m.ArchiveFingerprint, m.GraphicsFingerprint, m.GraphicsAssetBytes, m.GraphicsAssets,
		m.RenderSHA256, m.TotalBytes, m.Coverage, m.Sections,
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func validateChatRenderWindows(req ChatLayerRequest, windows []chatrender.Window, fps int, maxTotalBytes int64) error {
	if !validChatLayerChannel(req.Channel) || req.Channel != strings.ToLower(req.Channel) ||
		req.Mapping.Validate() != nil || req.Template.Validate() != nil || req.Filter.Validate() != nil || req.Graphics.ValidateForTemplate(req.Template) != nil ||
		len(windows) == 0 || len(windows) > MaxChatRenderSections ||
		maxTotalBytes <= 0 || maxTotalBytes > MaxChatRenderTotalBytes {
		return chatrender.ErrInvalid
	}
	var next int64
	for _, window := range windows {
		if window.StartMS != next || chatrender.ValidateFrameWindow(window, req.Mapping.TimelineDurationMS, fps) != nil {
			return chatrender.ErrInvalid
		}
		next = window.EndMS
	}
	if next != req.Mapping.TimelineDurationMS {
		return chatrender.ErrInvalid
	}
	return nil
}

func validateChatRenderManifest(req ChatLayerRequest, manifest ChatRenderManifest, maxTotalBytes int64) error {
	semantic := manifest.Version == ChatRenderSemanticManifestVersion
	if (manifest.Version != ChatRenderManifestVersion && !semantic) || (semantic && req.Graphics == nil) ||
		validateChatRenderWindows(req, sectionWindows(manifest.Sections), manifest.FPS, maxTotalBytes) != nil ||
		!chatSHA256Pattern.MatchString(manifest.ArchiveFingerprint.SHA256) ||
		!chatSHA256Pattern.MatchString(manifest.RenderSHA256) ||
		!chatSHA256Pattern.MatchString(manifest.SnapshotSHA256) ||
		manifest.Coverage.Complete || manifest.TotalBytes <= 0 ||
		manifest.TotalBytes > maxTotalBytes || manifest.TotalBytes > MaxChatRenderTotalBytes ||
		manifest.ArchiveFingerprint.MessageCount < 0 ||
		manifest.ArchiveFingerprint.SignedEventCount < 0 ||
		manifest.ArchiveFingerprint.ConflictCount < 0 {
		return chatrender.ErrInvalid
	}
	if manifest.Channel != req.Channel ||
		!manifest.ArchiveStart.Equal(req.Mapping.ArchiveStart) ||
		!manifest.ArchiveEnd.Equal(req.Mapping.ArchiveEnd) {
		return ErrChatSnapshotChanged
	}
	if req.Graphics == nil {
		if manifest.GraphicsFingerprint != "" || manifest.GraphicsAssetBytes != 0 || len(manifest.GraphicsAssets) != 0 {
			return ErrChatSnapshotChanged
		}
	} else {
		if req.Graphics.ValidateForTemplate(req.Template) != nil ||
			!chatSHA256Pattern.MatchString(manifest.GraphicsFingerprint) ||
			len(manifest.GraphicsAssets) != len(req.Graphics.Mappings) ||
			manifest.GraphicsAssetBytes <= 0 {
			return chatrender.ErrInvalid
		}
		seen := make(map[chatrender.GraphicKey]bool, len(manifest.GraphicsAssets))
		var assetBytes int64
		for _, asset := range manifest.GraphicsAssets {
			mapping := asset.Mapping
			key := chatrender.GraphicKey{Kind: mapping.Kind, MetadataID: mapping.MetadataID}
			expected, ok := req.Graphics.Mapping(mapping.Kind, mapping.MetadataID)
			if !ok || expected != mapping || seen[key] || asset.SourceBytes < 1 ||
				asset.SourceBytes > MaxChatGraphicAssetBytes ||
				(asset.SourceFormat != "png" && asset.SourceFormat != "jpeg") ||
				asset.NormalizedBytes < 1 || asset.NormalizedBytes > MaxChatGraphicNormalizedBytes ||
				!chatSHA256Pattern.MatchString(asset.NormalizedSHA256) {
				return chatrender.ErrInvalid
			}
			seen[key] = true
			assetBytes += asset.NormalizedBytes
		}
		if assetBytes != manifest.GraphicsAssetBytes {
			return chatrender.ErrInvalid
		}
		fingerprint, err := chatGraphicsFingerprint(req.Graphics, manifest.GraphicsAssets)
		if err != nil || fingerprint != manifest.GraphicsFingerprint {
			return chatrender.ErrInvalid
		}
	}
	renderSHA, err := chatRenderSpecSHA256(req, manifest.FPS, sectionWindows(manifest.Sections))
	if err != nil || renderSHA != manifest.RenderSHA256 {
		return ErrChatSnapshotChanged
	}
	var totalBytes, totalScanned int64
	for i, section := range manifest.Sections {
		if section.Index != i || section.Bytes <= 0 || section.Bytes > MaxPreparedChatLayerBytes ||
			!chatSHA256Pattern.MatchString(section.SHA256) ||
			section.Stats.Scanned < 0 || section.Stats.LookaheadScanned < 0 ||
			section.Stats.Fragments < 0 || section.Stats.CarriedFragments < 0 ||
			section.Stats.Replaced < 0 || section.Stats.Skipped < 0 ||
			section.Stats.TextTruncated < 0 || section.Stats.BadgeLabels < 0 || section.Stats.EmoteLabels < 0 {
			return chatrender.ErrInvalid
		}
		if !semantic && (section.PlacementBytes != 0 || section.PlacementSHA256 != "") {
			return chatrender.ErrInvalid
		}
		if semantic {
			if section.GraphicsBytes != 0 || section.GraphicsSHA256 != "" ||
				section.Stats.BadgeLabels != 0 || section.Stats.EmoteLabels != 0 ||
				section.Stats.GraphicFallbacks != 0 || section.Stats.BadgeGraphics < 0 || section.Stats.EmoteGraphics < 0 ||
				section.GraphicsPlacements < 0 || section.GraphicsPlacements > MaxChatGraphicPlacements ||
				(section.GraphicsPlacements == 0 && (section.PlacementBytes != 0 || section.PlacementSHA256 != "" || section.GraphicsFrames != 0)) ||
				(section.GraphicsPlacements > 0 && (section.PlacementBytes < 1 || section.PlacementBytes > maxChatGraphicPlanBytes ||
					!chatSHA256Pattern.MatchString(section.PlacementSHA256) ||
					section.GraphicsFrames != (section.Window.EndMS-section.Window.StartMS)*int64(manifest.FPS)/1000)) {
				return chatrender.ErrInvalid
			}
			totalBytes += section.PlacementBytes
		} else if req.Graphics == nil {
			if section.GraphicsBytes != 0 || section.GraphicsSHA256 != "" || section.GraphicsFrames != 0 || section.GraphicsPlacements != 0 {
				return chatrender.ErrInvalid
			}
		} else if section.GraphicsPlacements < 0 || section.GraphicsFrames < 0 ||
			section.GraphicsBytes < 0 || section.GraphicsBytes > MaxChatGraphicOverlayBytes ||
			(section.GraphicsPlacements == 0 && (section.GraphicsBytes != 0 || section.GraphicsSHA256 != "" || section.GraphicsFrames != 0)) ||
			(section.GraphicsPlacements > 0 && (section.GraphicsBytes < 1 || !chatSHA256Pattern.MatchString(section.GraphicsSHA256) ||
				section.GraphicsFrames != (section.Window.EndMS-section.Window.StartMS)*int64(manifest.FPS)/1000)) {
			return chatrender.ErrInvalid
		}
		totalBytes += section.Bytes
		totalBytes += section.GraphicsBytes
		totalScanned += section.Stats.Scanned + section.Stats.LookaheadScanned
	}
	if totalBytes != manifest.TotalBytes || totalBytes+manifest.GraphicsAssetBytes > maxTotalBytes || totalScanned > MaxChatRenderScanCount ||
		manifest.ArchiveFingerprint.MessageCount != manifest.Coverage.ObservedCount ||
		manifest.Coverage.ObservedCount < 0 ||
		manifest.Coverage.ObservedCount != manifest.Coverage.OfficialCount+manifest.Coverage.ImportedCount+manifest.Coverage.OtherSourceCount ||
		manifest.Coverage.UnobservedMS < 0 ||
		manifest.Coverage.UnobservedMS > manifest.ArchiveEnd.Sub(manifest.ArchiveStart).Milliseconds() ||
		len(manifest.Coverage.Unobserved) > 102 {
		return chatrender.ErrInvalid
	}
	digest, err := chatRenderSnapshotSHA256(manifest)
	if err != nil || digest != manifest.SnapshotSHA256 {
		return chatrender.ErrInvalid
	}
	return nil
}

func sectionWindows(sections []ChatRenderSectionIdentity) []chatrender.Window {
	out := make([]chatrender.Window, len(sections))
	for i, section := range sections {
		out[i] = section.Window
	}
	return out
}

// PrepareChatRenderWindows freezes every section from a single archive
// snapshot. All ASS files and their SHA256 identities are complete before
// the snapshot closes and before the caller starts section encoding.
//
// The caller persists Manifest (including SnapshotSHA256 and each section
// identity), retains these files for the whole job, and verifies each file
// before handing it to FFmpeg. Never prepare each section in a new snapshot.
func PrepareChatRenderWindows(ctx context.Context, store *chat.Store, dir string, req ChatLayerRequest, windows []chatrender.Window, fps int, maxTotalBytes int64) (PreparedChatRenderWindows, error) {
	if req.Graphics != nil {
		return PreparedChatRenderWindows{}, chatrender.ErrInvalid
	}
	return prepareChatRenderWindows(ctx, store, dir, req, windows, fps, maxTotalBytes, nil, nil, "", "")
}

// RestoreChatRenderWindows is the resume path. It validates the persisted
// identity, pins one new archive snapshot, rejects any changed archive or
// render spec before staging, then regenerates all section files and compares
// every per-section SHA/byte identity and the whole manifest digest. A caller
// cannot render a later section from a newer archive after resuming an older
// section from frozen bytes.
func RestoreChatRenderWindows(ctx context.Context, store *chat.Store, dir string, req ChatLayerRequest, persisted ChatRenderManifest, maxTotalBytes int64) (PreparedChatRenderWindows, error) {
	if req.Graphics != nil || persisted.Version != ChatRenderManifestVersion {
		return PreparedChatRenderWindows{}, chatrender.ErrInvalid
	}
	if err := validateChatRenderManifest(req, persisted, maxTotalBytes); err != nil {
		return PreparedChatRenderWindows{}, err
	}
	return prepareChatRenderWindows(ctx, store, dir, req, sectionWindows(persisted.Sections), persisted.FPS, maxTotalBytes, &persisted, nil, "", "")
}

// PrepareChatRenderWindowsWithGraphics freezes approved local badge/emote
// images and all ASS/graphics section outputs from one chat archive snapshot.
// The FFmpeg overlay is a full-canvas transparent PNG-codec MOV; it is an
// additional single video input for the composition worker.
func PrepareChatRenderWindowsWithGraphics(ctx context.Context, store *chat.Store, library *assets.Library, ffmpeg, ffprobe, dir string, req ChatLayerRequest, windows []chatrender.Window, fps int, maxTotalBytes int64) (PreparedChatRenderWindows, error) {
	if req.Graphics == nil {
		return PreparedChatRenderWindows{}, chatrender.ErrInvalid
	}
	var err error
	ffmpeg, err = resolveChatGraphicsTool(ffmpeg, "ffmpeg")
	if err != nil {
		return PreparedChatRenderWindows{}, err
	}
	ffprobe, err = resolveChatGraphicsTool(ffprobe, "ffprobe")
	if err != nil {
		return PreparedChatRenderWindows{}, err
	}
	prepared, err := prepareChatGraphicsAssets(ctx, library, dir, req.Graphics)
	if err != nil {
		return PreparedChatRenderWindows{}, err
	}
	defer prepared.cleanup()
	return prepareChatRenderWindows(ctx, store, dir, req, windows, fps, maxTotalBytes, nil, &prepared, ffmpeg, ffprobe)
}

// RestoreChatRenderWindowsWithGraphics regenerates every section from one
// current archive snapshot and exact local image assets, then compares the
// full manifest and all section outputs before allowing resume.
func RestoreChatRenderWindowsWithGraphics(ctx context.Context, store *chat.Store, library *assets.Library, ffmpeg, ffprobe, dir string, req ChatLayerRequest, persisted ChatRenderManifest, maxTotalBytes int64) (PreparedChatRenderWindows, error) {
	if req.Graphics == nil || persisted.Version != ChatRenderManifestVersion {
		return PreparedChatRenderWindows{}, chatrender.ErrInvalid
	}
	if err := validateChatRenderManifest(req, persisted, maxTotalBytes); err != nil {
		return PreparedChatRenderWindows{}, err
	}
	var err error
	ffmpeg, err = resolveChatGraphicsTool(ffmpeg, "ffmpeg")
	if err != nil {
		return PreparedChatRenderWindows{}, err
	}
	ffprobe, err = resolveChatGraphicsTool(ffprobe, "ffprobe")
	if err != nil {
		return PreparedChatRenderWindows{}, err
	}
	prepared, err := prepareChatGraphicsAssets(ctx, library, dir, req.Graphics)
	if err != nil {
		return PreparedChatRenderWindows{}, err
	}
	defer prepared.cleanup()
	return prepareChatRenderWindows(ctx, store, dir, req, sectionWindows(persisted.Sections), persisted.FPS, maxTotalBytes, &persisted, &prepared, ffmpeg, ffprobe)
}

func prepareChatRenderWindows(ctx context.Context, store *chat.Store, dir string, req ChatLayerRequest, windows []chatrender.Window, fps int, maxTotalBytes int64, expected *ChatRenderManifest, graphics *preparedChatGraphicsAssets, ffmpeg, ffprobe string) (PreparedChatRenderWindows, error) {
	return prepareChatRenderWindowsMode(ctx, store, dir, req, windows, fps, maxTotalBytes, expected, graphics, ffmpeg, ffprobe, false)
}

func prepareChatRenderWindowsMode(ctx context.Context, store *chat.Store, dir string, req ChatLayerRequest, windows []chatrender.Window, fps int, maxTotalBytes int64, expected *ChatRenderManifest, graphics *preparedChatGraphicsAssets, ffmpeg, ffprobe string, semantic bool) (PreparedChatRenderWindows, error) {
	var out PreparedChatRenderWindows
	if store == nil || !filepath.IsAbs(dir) || validateChatRenderWindows(req, windows, fps, maxTotalBytes) != nil {
		return out, chatrender.ErrInvalid
	}
	if (req.Graphics == nil) != (graphics == nil) || (semantic && graphics == nil) ||
		(graphics != nil && ((!semantic && (ffmpeg == "" || ffprobe == "")) || graphics.Fingerprint == "")) {
		return out, chatrender.ErrInvalid
	}
	if graphics != nil && graphics.Bytes >= maxTotalBytes {
		return out, ErrChatGraphicAsset
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return out, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return out, chatrender.ErrInvalid
	}
	renderSHA, err := chatRenderSpecSHA256(req, fps, windows)
	if err != nil {
		return out, err
	}
	ok := false
	placementPaths := make([]string, len(windows))
	placementSizes := make([]int64, len(windows))
	placementHashes := make([]string, len(windows))
	var stagedPlanBytes int64
	defer func() {
		if !ok {
			out.Cleanup()
		}
		for _, path := range placementPaths {
			if ok && semantic {
				break
			}
			if path != "" {
				_ = os.Remove(path)
			}
		}
	}()
	var manifest ChatRenderManifest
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
		var graphicsFingerprint string
		var graphicsIdentities []ChatGraphicAssetIdentity
		var graphicsAssetBytes int64
		if graphics != nil {
			graphicsFingerprint = graphics.Fingerprint
			graphicsIdentities = preparedChatGraphicIdentities(graphics.Assets)
			graphicsAssetBytes = graphics.Bytes
		}
		if expected != nil {
			if expected.ArchiveFingerprint != fingerprint || expected.RenderSHA256 != renderSHA ||
				expected.Channel != req.Channel || expected.FPS != fps ||
				!expected.ArchiveStart.Equal(req.Mapping.ArchiveStart) ||
				!expected.ArchiveEnd.Equal(req.Mapping.ArchiveEnd) ||
				expected.GraphicsFingerprint != graphicsFingerprint ||
				expected.GraphicsAssetBytes != graphicsAssetBytes ||
				!sameChatGraphicAssets(expected.GraphicsAssets, graphicsIdentities) {
				return ErrChatSnapshotChanged
			}
		}
		var renderer *chatrender.WindowRenderer
		if semantic {
			renderer, e = chatrender.NewStrictWindowRendererWithGraphics(reader, req.Channel, req.Mapping, req.Template, req.Filter, req.Graphics)
		} else {
			renderer, e = chatrender.NewWindowRendererWithGraphics(reader, req.Channel, req.Mapping, req.Template, req.Filter, req.Graphics)
		}
		if e != nil {
			return e
		}
		manifest = ChatRenderManifest{
			Version: ChatRenderManifestVersion, Channel: req.Channel, FPS: fps,
			ArchiveStart: req.Mapping.ArchiveStart.UTC(), ArchiveEnd: req.Mapping.ArchiveEnd.UTC(),
			ArchiveFingerprint: fingerprint, GraphicsFingerprint: graphicsFingerprint,
			GraphicsAssetBytes: graphicsAssetBytes, GraphicsAssets: graphicsIdentities,
			RenderSHA256: renderSHA, Coverage: coverage,
			Sections: make([]ChatRenderSectionIdentity, 0, len(windows)),
		}
		if semantic {
			manifest.Version = ChatRenderSemanticManifestVersion
		}
		var scanned int64
		for index, window := range windows {
			if e = ctx.Err(); e != nil {
				return e
			}
			budget := min(MaxPreparedChatLayerBytes, maxTotalBytes-manifest.TotalBytes-manifest.GraphicsAssetBytes-stagedPlanBytes)
			if budget <= 0 {
				return ErrChatLayerLimit
			}
			f, createErr := os.CreateTemp(dir, "chat-section-*.ass")
			if createErr != nil {
				return createErr
			}
			path := f.Name()
			section := PreparedChatRenderSection{Path: path, Filename: filepath.Base(path)}
			out.Sections = append(out.Sections, section)
			h := sha256.New()
			bounded := &boundedChatWriter{w: io.MultiWriter(f, h), remaining: budget}
			var stats chatrender.WindowStats
			var placements []chatrender.GraphicPlacement
			var renderErr error
			if graphics != nil {
				stats, placements, renderErr = renderer.RenderWindowWithGraphics(ctx, bounded, window)
			} else {
				stats, renderErr = renderer.RenderWindow(ctx, bounded, window)
			}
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
			bytesWritten := budget - bounded.remaining
			if bytesWritten <= 0 {
				return chatrender.ErrInvalid
			}
			identity := ChatRenderSectionIdentity{
				Index: index, Window: window, Bytes: bytesWritten,
				SHA256: hex.EncodeToString(h.Sum(nil)), Stats: stats,
			}
			if graphics != nil && len(placements) > 0 {
				if len(placements) > MaxChatGraphicPlacements {
					return chatrender.ErrGraphicLimit
				}
				raw, marshalErr := json.Marshal(placements)
				if marshalErr != nil || int64(len(raw)) > maxChatGraphicPlanBytes ||
					int64(len(raw)) > maxTotalBytes-manifest.TotalBytes-manifest.GraphicsAssetBytes-stagedPlanBytes-bytesWritten {
					return chatrender.ErrGraphicLimit
				}
				pf, createErr := os.CreateTemp(dir, "chat-placements-*.json")
				if createErr != nil {
					return createErr
				}
				placementPaths[index] = pf.Name()
				if _, createErr = pf.Write(raw); createErr == nil {
					createErr = pf.Sync()
				}
				closeErr := pf.Close()
				if createErr == nil {
					createErr = closeErr
				}
				if createErr != nil {
					return createErr
				}
				sum := sha256.Sum256(raw)
				placementSizes[index] = int64(len(raw))
				placementHashes[index] = hex.EncodeToString(sum[:])
				stagedPlanBytes += placementSizes[index]
				identity.GraphicsPlacements = int64(len(placements))
				identity.GraphicsFrames = (window.EndMS - window.StartMS) * int64(fps) / 1000
				if semantic {
					identity.PlacementBytes, identity.PlacementSHA256 = placementSizes[index], placementHashes[index]
					out.Sections[len(out.Sections)-1].placementPath = placementPaths[index]
				}
			}
			out.Sections[len(out.Sections)-1].Identity = identity
			manifest.Sections = append(manifest.Sections, identity)
			manifest.TotalBytes += bytesWritten
			scanned += stats.Scanned + stats.LookaheadScanned
			if scanned > MaxChatRenderScanCount {
				return fmt.Errorf("%w: whole-job chat scan limit exceeded", chatrender.ErrInvalid)
			}
		}
		return nil
	})
	if err != nil {
		out.Cleanup()
		return PreparedChatRenderWindows{}, err
	}
	if graphics != nil && !semantic {
		for i, placementPath := range placementPaths {
			if placementPath == "" {
				continue
			}
			if err = ctx.Err(); err != nil {
				out.Cleanup()
				return PreparedChatRenderWindows{}, err
			}
			raw, readErr := readVerifiedChatGraphicBytes(placementPath, placementSizes[i], maxChatGraphicPlanBytes, placementHashes[i])
			if readErr != nil {
				out.Cleanup()
				return PreparedChatRenderWindows{}, readErr
			}
			var placements []chatrender.GraphicPlacement
			if readErr = json.Unmarshal(raw, &placements); readErr != nil || len(placements) != int(manifest.Sections[i].GraphicsPlacements) {
				out.Cleanup()
				return PreparedChatRenderWindows{}, ErrChatGraphicVideo
			}
			if readErr = os.Remove(placementPath); readErr != nil {
				return PreparedChatRenderWindows{}, readErr
			}
			placementPaths[i] = ""
			stagedPlanBytes -= placementSizes[i]
			remaining := maxTotalBytes - manifest.TotalBytes - manifest.GraphicsAssetBytes - stagedPlanBytes
			budget := min(MaxChatGraphicOverlayBytes, remaining)
			overlay, renderErr := renderChatGraphicsOverlay(ctx, ffmpeg, ffprobe, dir,
				req.Template.CanvasWidth, req.Template.CanvasHeight, fps, windows[i], placements, graphics.ByKey, budget)
			if renderErr != nil {
				out.Cleanup()
				return PreparedChatRenderWindows{}, renderErr
			}
			section := &out.Sections[i]
			section.GraphicsPath, section.GraphicsFilename = overlay.Path, overlay.Filename
			section.Identity.GraphicsBytes = overlay.Bytes
			section.Identity.GraphicsSHA256 = overlay.SHA256
			section.Identity.GraphicsFrames = overlay.Frames
			section.Identity.GraphicsPlacements = overlay.Placements
			manifest.Sections[i] = section.Identity
			manifest.TotalBytes += overlay.Bytes
		}
	}
	if semantic {
		manifest.TotalBytes += stagedPlanBytes
	}
	digest, digestErr := chatRenderSnapshotSHA256(manifest)
	if digestErr != nil {
		out.Cleanup()
		return PreparedChatRenderWindows{}, digestErr
	}
	manifest.SnapshotSHA256 = digest
	if semantic {
		if err = validateChatRenderManifest(req, manifest, maxTotalBytes); err != nil {
			return PreparedChatRenderWindows{}, err
		}
	}
	if expected != nil {
		if manifest.SnapshotSHA256 != expected.SnapshotSHA256 ||
			!sameChatRenderManifest(manifest, *expected) {
			out.Cleanup()
			return PreparedChatRenderWindows{}, ErrChatSnapshotChanged
		}
	}
	out.Manifest = manifest
	ok = true
	return out, nil
}

func sameChatRenderManifest(a, b ChatRenderManifest) bool {
	aRaw, errA := json.Marshal(a)
	bRaw, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(aRaw) == string(bRaw)
}

// VerifyChatRenderManifest checks the live archive against the durable
// snapshot identity before any resumed section is allowed to render.
func VerifyChatRenderManifest(ctx context.Context, store *chat.Store, req ChatLayerRequest, manifest ChatRenderManifest) error {
	if store == nil || req.Graphics != nil {
		return chatrender.ErrInvalid
	}
	if err := validateChatRenderManifest(req, manifest, MaxChatRenderTotalBytes); err != nil {
		return err
	}
	return store.WithArchiveSnapshot(ctx, func(reader chat.ArchiveReader) error {
		fingerprint, err := reader.Fingerprint(ctx, req.Channel, req.Mapping.ArchiveStart, req.Mapping.ArchiveEnd)
		if err != nil {
			return err
		}
		coverage, err := reader.Coverage(ctx, req.Channel, req.Mapping.ArchiveStart, req.Mapping.ArchiveEnd)
		if err != nil {
			return err
		}
		if fingerprint != manifest.ArchiveFingerprint || !sameCoverage(coverage, manifest.Coverage) {
			return ErrChatSnapshotChanged
		}
		return nil
	})
}

// VerifyChatRenderManifestWithGraphics validates both the archive snapshot
// and the exact approved local image assets without generating overlay video.
func VerifyChatRenderManifestWithGraphics(ctx context.Context, store *chat.Store, library *assets.Library, req ChatLayerRequest, manifest ChatRenderManifest) error {
	if store == nil || library == nil || req.Graphics == nil {
		return chatrender.ErrInvalid
	}
	if err := validateChatRenderManifest(req, manifest, MaxChatRenderTotalBytes); err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "vod-chat-graphics-verify-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	prepared, err := prepareChatGraphicsAssets(ctx, library, dir, req.Graphics)
	if err != nil {
		return err
	}
	defer prepared.cleanup()
	if prepared.Fingerprint != manifest.GraphicsFingerprint ||
		!sameChatGraphicAssets(preparedChatGraphicIdentities(prepared.Assets), manifest.GraphicsAssets) {
		return ErrChatSnapshotChanged
	}
	return store.WithArchiveSnapshot(ctx, func(reader chat.ArchiveReader) error {
		fingerprint, err := reader.Fingerprint(ctx, req.Channel, req.Mapping.ArchiveStart, req.Mapping.ArchiveEnd)
		if err != nil {
			return err
		}
		coverage, err := reader.Coverage(ctx, req.Channel, req.Mapping.ArchiveStart, req.Mapping.ArchiveEnd)
		if err != nil {
			return err
		}
		if fingerprint != manifest.ArchiveFingerprint || !sameCoverage(coverage, manifest.Coverage) {
			return ErrChatSnapshotChanged
		}
		return nil
	})
}

func sameChatGraphicAssets(a, b []ChatGraphicAssetIdentity) bool {
	x, errA := json.Marshal(a)
	y, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(x) == string(y)
}

func sameCoverage(a, b chat.Coverage) bool {
	x, errA := json.Marshal(a)
	y, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(x) == string(y)
}

// VerifyFrozenChatRenderSection checks the exact ASS bytes before FFmpeg
// consumes them. Path must come from the trusted Prepared result or the
// caller's private job scratch directory, never from project JSON.
func VerifyFrozenChatRenderSection(path string, identity ChatRenderSectionIdentity) error {
	if !filepath.IsAbs(path) || identity.Index < 0 || identity.Bytes <= 0 ||
		identity.Bytes > MaxPreparedChatLayerBytes || !chatSHA256Pattern.MatchString(identity.SHA256) {
		return ErrFrozenChatSection
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() != identity.Bytes {
		return ErrFrozenChatSection
	}
	f, err := os.Open(path)
	if err != nil {
		return ErrFrozenChatSection
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.CopyN(h, f, identity.Bytes+1)
	if err != nil && !errors.Is(err, io.EOF) {
		return ErrFrozenChatSection
	}
	if n != identity.Bytes || hex.EncodeToString(h.Sum(nil)) != identity.SHA256 {
		return ErrFrozenChatSection
	}
	return nil
}

// VerifyFrozenChatGraphicsSection checks the transparent overlay bytes before
// the composition worker consumes them. It rejects symlinks and changed files.
func VerifyFrozenChatGraphicsSection(path string, identity ChatRenderSectionIdentity) error {
	if identity.GraphicsPlacements == 0 {
		if path != "" || identity.GraphicsBytes != 0 || identity.GraphicsSHA256 != "" || identity.GraphicsFrames != 0 {
			return ErrFrozenChatGraphics
		}
		return nil
	}
	if !filepath.IsAbs(path) || identity.GraphicsBytes <= 0 || identity.GraphicsBytes > MaxChatGraphicOverlayBytes ||
		!chatSHA256Pattern.MatchString(identity.GraphicsSHA256) || identity.GraphicsFrames <= 0 {
		return ErrFrozenChatGraphics
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() != identity.GraphicsBytes {
		return ErrFrozenChatGraphics
	}
	f, err := os.Open(path)
	if err != nil {
		return ErrFrozenChatGraphics
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.CopyN(h, f, identity.GraphicsBytes+1)
	if err != nil && !errors.Is(err, io.EOF) {
		return ErrFrozenChatGraphics
	}
	if n != identity.GraphicsBytes || hex.EncodeToString(h.Sum(nil)) != identity.GraphicsSHA256 {
		return ErrFrozenChatGraphics
	}
	return nil
}
