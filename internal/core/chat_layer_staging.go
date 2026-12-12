package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/chatrender"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

// A semantic plan owns a private, quota-accounted scratch directory, its
// frozen ASS and placement files and normalized local graphics. It never
// creates a MOV during preparation. At most one current-attempt overlay may
// exist; abandoned overlays from an interrupted lease remain protected.
type semanticChatStages struct {
	dir                string
	root               *os.Root
	graphics           preparedChatGraphicsAssets
	width, height, fps int
	active             *stagedChatOverlay
	failed             bool
	closed             bool
}

type stagedChatOverlay struct {
	index    int
	path     string
	identity ChatRenderSectionIdentity
	stat     os.FileInfo
}

// PrepareChatRenderSemanticWindows pins one archive read snapshot across all
// windows. It writes only bounded ASS, canonical placement JSON and normalized
// assets. Encoding starts later, outside the archive transaction.
func PrepareChatRenderSemanticWindows(ctx context.Context, store *chat.Store, library *assets.Library, dir string, req ChatLayerRequest, windows []chatrender.Window, fps int, maxTotalBytes int64) (PreparedChatRenderWindows, error) {
	if req.Graphics == nil || validateChatRenderWindows(req, windows, fps, maxTotalBytes) != nil || validChatGraphicsDir(dir) != nil {
		return PreparedChatRenderWindows{}, chatrender.ErrInvalid
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return PreparedChatRenderWindows{}, err
	}
	stages := &semanticChatStages{dir: dir, root: root, width: req.Template.CanvasWidth, height: req.Template.CanvasHeight, fps: fps}
	if err = stages.check(); err != nil {
		root.Close()
		return PreparedChatRenderWindows{}, err
	}
	graphics, err := prepareChatGraphicsAssetsBounded(ctx, library, dir, req.Graphics, maxTotalBytes)
	if err != nil {
		root.Close()
		return PreparedChatRenderWindows{}, err
	}
	out, err := prepareChatRenderWindowsMode(ctx, store, dir, req, windows, fps, maxTotalBytes, nil, &graphics, "", "", true)
	if err != nil {
		graphics.cleanup()
		root.Close()
		return PreparedChatRenderWindows{}, err
	}
	stages.graphics = graphics
	out.semantic = stages
	return out, nil
}

func (s *semanticChatStages) check() error {
	if s == nil || s.closed || s.root == nil {
		return jobs.ErrConflict
	}
	held, err := s.root.Stat(".")
	if err != nil {
		return err
	}
	current, err := gcExistingPath(s.dir, true)
	if err != nil || !os.SameFile(held, current) {
		return jobs.ErrConflict
	}
	return nil
}

func (s *semanticChatStages) name(path string) (string, error) {
	if err := s.check(); err != nil {
		return "", err
	}
	name := filepath.Base(path)
	if name == "." || name == "" || filepath.Join(s.dir, name) != path {
		return "", jobs.ErrConflict
	}
	return name, nil
}

func (s *semanticChatStages) verify(ctx context.Context, path string, size int64, digest string, sync bool) (os.FileInfo, error) {
	name, err := s.name(path)
	if err != nil || size <= 0 || !validProxySHA(digest) {
		return nil, jobs.ErrConflict
	}
	before, err := s.root.Lstat(name)
	if err != nil || !before.Mode().IsRegular() || before.Size() != size {
		return nil, jobs.ErrConflict
	}
	hash, n, err := hashFullRenderFile(ctx, s.root, name, size, sync)
	if err != nil {
		return nil, err
	}
	after, err := s.root.Lstat(name)
	if err != nil || hash != digest || n != size || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		return nil, jobs.ErrConflict
	}
	return after, nil
}

func (s *semanticChatStages) removeVerified(ctx context.Context, path string, size int64, digest string, original os.FileInfo) error {
	name, err := s.name(path)
	if err != nil {
		return err
	}
	st, err := s.verify(ctx, path, size, digest, false)
	if err != nil {
		return err
	}
	if original != nil && (!os.SameFile(st, original) || !st.ModTime().Equal(original.ModTime())) {
		return jobs.ErrConflict
	}
	return gcUnlink(s.root, s.dir, name, st)
}

func (p PreparedChatRenderWindows) cleanupSemantic() {
	s := p.semantic
	if s == nil || s.closed {
		return
	}
	defer func() { s.closed = true; _ = s.root.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Only reproducible plan files are disposable here. A produced overlay
	// without a proven durable receipt is never deleted by this cleanup.
	for _, section := range p.Sections {
		_ = s.removeVerified(ctx, section.Path, section.Identity.Bytes, section.Identity.SHA256, nil)
		if section.placementPath != "" {
			_ = s.removeVerified(ctx, section.placementPath, section.Identity.PlacementBytes, section.Identity.PlacementSHA256, nil)
		}
	}
	for _, asset := range s.graphics.Assets {
		_ = s.removeVerified(ctx, asset.Path, asset.Identity.NormalizedBytes, asset.Identity.NormalizedSHA256, nil)
	}
}

func (p PreparedChatRenderWindows) windowProofs() []jobs.RenderChatWindowPlan {
	if p.Manifest.Version != ChatRenderSemanticManifestVersion {
		return nil
	}
	proofs := make([]jobs.RenderChatWindowPlan, len(p.Manifest.Sections))
	for i, s := range p.Manifest.Sections {
		proofs[i] = semanticWindowProof(s)
	}
	return proofs
}

func semanticWindowProof(s ChatRenderSectionIdentity) jobs.RenderChatWindowPlan {
	return jobs.RenderChatWindowPlan{
		StartMS: s.Window.StartMS, EndMS: s.Window.EndMS, ASSBytes: s.Bytes, ASSSHA256: s.SHA256,
		PlacementBytes: s.PlacementBytes, PlacementSHA256: s.PlacementSHA256, Placements: s.GraphicsPlacements, Frames: s.GraphicsFrames,
	}
}

// stageSemanticOverlay enforces one live stage, including empty windows.
// It validates the exact planned bytes before entering FFmpeg. The caller
// recomputes the composition output budget after the overlay is on disk.
func (p PreparedChatRenderWindows) stageSemanticOverlay(ctx context.Context, index int, ffmpeg, ffprobe string, maxBytes int64) (*stagedChatOverlay, error) {
	s := p.semantic
	if s == nil || s.active != nil || s.failed || p.Manifest.Version != ChatRenderSemanticManifestVersion ||
		index < 0 || index >= len(p.Sections) || index >= len(p.Manifest.Sections) ||
		maxBytes <= 0 || maxBytes > MaxChatGraphicOverlayBytes {
		return nil, jobs.ErrConflict
	}
	if err := s.check(); err != nil {
		return nil, err
	}
	section := p.Sections[index]
	id := section.Identity
	if id != p.Manifest.Sections[index] || id.Index != index || section.GraphicsPath != "" || id.GraphicsBytes != 0 || id.GraphicsSHA256 != "" {
		return nil, jobs.ErrConflict
	}
	if _, err := s.verify(ctx, section.Path, id.Bytes, id.SHA256, false); err != nil {
		return nil, err
	}
	// Even an unused configured graphic must still match its frozen mapping.
	for _, asset := range s.graphics.Assets {
		if _, err := s.verify(ctx, asset.Path, asset.Identity.NormalizedBytes, asset.Identity.NormalizedSHA256, false); err != nil {
			return nil, err
		}
	}
	stage := &stagedChatOverlay{index: index, identity: id}
	if id.GraphicsPlacements == 0 {
		if section.placementPath != "" || id.PlacementBytes != 0 || id.PlacementSHA256 != "" || id.GraphicsFrames != 0 {
			return nil, jobs.ErrConflict
		}
		s.active = stage
		return stage, nil
	}
	if _, err := s.verify(ctx, section.placementPath, id.PlacementBytes, id.PlacementSHA256, false); err != nil {
		return nil, err
	}
	raw, err := readVerifiedChatGraphicBytes(section.placementPath, id.PlacementBytes, maxChatGraphicPlanBytes, id.PlacementSHA256)
	if err != nil {
		return nil, err
	}
	var placements []chatrender.GraphicPlacement
	if json.Unmarshal(raw, &placements) != nil || int64(len(placements)) != id.GraphicsPlacements {
		return nil, ErrChatGraphicVideo
	}
	canonical, err := json.Marshal(placements)
	if err != nil || !bytes.Equal(raw, canonical) {
		return nil, ErrChatGraphicVideo
	}
	ffmpeg, err = resolveChatGraphicsTool(ffmpeg, "ffmpeg")
	if err != nil {
		return nil, err
	}
	ffprobe, err = resolveChatGraphicsTool(ffprobe, "ffprobe")
	if err != nil {
		return nil, err
	}
	s.failed = true
	overlay, err := renderChatGraphicsOverlayMode(ctx, ffmpeg, ffprobe, s.dir, s.width, s.height, s.fps, id.Window, placements, s.graphics.ByKey, maxBytes, true)
	if err != nil {
		return nil, err
	}
	if overlay.Frames != id.GraphicsFrames || overlay.Placements != id.GraphicsPlacements || overlay.Bytes > maxBytes {
		return nil, ErrChatGraphicVideo
	}
	stage.path = overlay.Path
	stage.identity.GraphicsBytes, stage.identity.GraphicsSHA256 = overlay.Bytes, overlay.SHA256
	stage.stat, err = s.verify(ctx, stage.path, overlay.Bytes, overlay.SHA256, true)
	if err != nil {
		return nil, err
	}
	s.active, s.failed = stage, false
	return stage, nil
}

func (p PreparedChatRenderWindows) verifySemanticOverlay(ctx context.Context, stage *stagedChatOverlay) error {
	s := p.semantic
	if s == nil || stage == nil || s.active != stage || s.failed {
		return jobs.ErrConflict
	}
	if err := s.check(); err != nil {
		return err
	}
	if stage.identity.GraphicsPlacements == 0 {
		return VerifyFrozenChatGraphicsSection(stage.path, stage.identity)
	}
	st, err := s.verify(ctx, stage.path, stage.identity.GraphicsBytes, stage.identity.GraphicsSHA256, false)
	if err != nil || stage.stat == nil || !os.SameFile(st, stage.stat) || !st.ModTime().Equal(stage.stat.ModTime()) {
		return jobs.ErrConflict
	}
	return nil
}

// releaseSemanticOverlay is called after AppendRenderSection commits. Read the
// durable receipt back before unlinking the exact verified file. Any ambiguity
// retains the overlay and stops this attempt before a second can be staged.
func (p PreparedChatRenderWindows) releaseSemanticOverlay(ctx context.Context, store *jobs.Store, jobID string, stage *stagedChatOverlay, expected jobs.RenderSectionReceipt) error {
	if store == nil || stage == nil || expected.Index != stage.index {
		return jobs.ErrConflict
	}
	cp, err := store.GetRenderCheckpoint(ctx, jobID)
	if err != nil || cp.ChatPlanVersion != jobs.RenderChatSemanticPlanVersion || stage.index >= len(cp.Sections) ||
		cp.Sections[stage.index] != expected || expected.ChatWindowSHA256 != cp.ChatWindows[stage.index].Digest() ||
		expected.ChatWindowSHA256 != semanticWindowProof(stage.identity).Digest() ||
		expected.OverlaySHA256 != stage.identity.GraphicsSHA256 || expected.OverlayBytes != stage.identity.GraphicsBytes {
		return jobs.ErrConflict
	}
	if err = p.verifySemanticOverlay(ctx, stage); err != nil {
		return err
	}
	if stage.path != "" {
		if err = p.semantic.removeVerified(ctx, stage.path, stage.identity.GraphicsBytes, stage.identity.GraphicsSHA256, stage.stat); err != nil {
			return err
		}
	}
	p.semantic.active = nil
	return nil
}

// Copy and hash the same open ASS bytes handed to the trusted renderer.
// Checking a file and reopening it without hashing the copied bytes would
// allow a changed same-size ASS to be accepted.
func writeFrozenChatASS(ctx context.Context, dst io.Writer, section PreparedChatRenderSection) error {
	id := section.Identity
	if id.Bytes <= 0 || id.Bytes > MaxPreparedChatLayerBytes || !validProxySHA(id.SHA256) || !filepath.IsAbs(section.Path) {
		return ErrFrozenChatSection
	}
	before, err := os.Lstat(section.Path)
	if err != nil || !before.Mode().IsRegular() || before.Size() != id.Bytes {
		return ErrFrozenChatSection
	}
	f, err := os.Open(section.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(before, opened) || opened.Size() != id.Bytes {
		return ErrFrozenChatSection
	}
	h := sha256.New()
	n, err := io.CopyBuffer(io.MultiWriter(dst, h), io.LimitReader(hashContextReader{ctx: ctx, r: f}, id.Bytes+1), make([]byte, 64<<10))
	if err != nil {
		return err
	}
	after, err := os.Lstat(section.Path)
	if err != nil || n != id.Bytes || hex.EncodeToString(h.Sum(nil)) != id.SHA256 || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
		return ErrFrozenChatSection
	}
	return ctx.Err()
}

// Final assembly checks the same archive evidence without preparing another
// overlay. Original image bytes are separately verified by full-render pins.
func verifySemanticChatArchive(ctx context.Context, store *chat.Store, req ChatLayerRequest, manifest ChatRenderManifest) error {
	if store == nil || manifest.Version != ChatRenderSemanticManifestVersion {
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
