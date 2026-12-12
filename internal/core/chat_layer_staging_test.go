package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/chatrender"
	"github.com/whiteexcellent/vod-automation/internal/composition"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func semanticScratchUsage(t *testing.T, dir string) (bytes int64, movs int) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		st, e := entry.Info()
		if e != nil || !st.Mode().IsRegular() {
			t.Fatalf("unexpected scratch entry %s: %v", entry.Name(), e)
		}
		bytes += st.Size()
		if strings.EqualFold(filepath.Ext(entry.Name()), ".mov") {
			movs++
		}
	}
	return
}

func TestSemanticChatPlanFreezeAndTamper(t *testing.T) {
	ctx := context.Background()
	f, cleanup := newChatGraphicsFixture(t)
	defer cleanup()
	windows := []chatrender.Window{{StartMS: 0, EndMS: 500}, {StartMS: 500, EndMS: 1000}}
	p, err := PrepareChatRenderSemanticWindows(ctx, f.Store, f.Library, f.Dir, f.Request, windows, 30, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Cleanup()
	m := p.Manifest
	if m.Version != ChatRenderSemanticManifestVersion || m.Coverage.Complete || len(m.Sections) != 2 || !validProxySHA(m.SnapshotSHA256) {
		t.Fatalf("invalid semantic plan %+v", m)
	}
	if used, movs := semanticScratchUsage(t, f.Dir); movs != 0 || used != m.TotalBytes+m.GraphicsAssetBytes {
		t.Fatalf("planning generated MOV or unaccounted bytes: %d %d", used, movs)
	}
	for _, s := range p.Sections {
		if s.Identity.GraphicsPlacements != 2 || s.Identity.GraphicsFrames != 15 || s.Identity.GraphicsBytes != 0 || s.Identity.GraphicsSHA256 != "" || s.Identity.PlacementBytes <= 0 || !validProxySHA(s.Identity.PlacementSHA256) || s.placementPath == "" || s.GraphicsPath != "" {
			t.Fatalf("invalid frozen window %+v", s.Identity)
		}
		var ass bytes.Buffer
		if err = writeFrozenChatASS(ctx, &ass, s); err != nil {
			t.Fatal(err)
		}
		hash := sha256.Sum256(ass.Bytes())
		if hex.EncodeToString(hash[:]) != s.Identity.SHA256 {
			t.Fatal("copied ASS differs")
		}
	}
	dir, err := os.MkdirTemp(filepath.Dir(f.Dir), "repro-")
	if err != nil {
		t.Fatal(err)
	}
	second, err := PrepareChatRenderSemanticWindows(ctx, f.Store, f.Library, dir, f.Request, windows, 30, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if !sameChatRenderManifest(m, second.Manifest) || !slices.Equal(p.windowProofs(), second.windowProofs()) {
		t.Fatal("same archive did not reproduce exact semantic window proof")
	}
	second.Cleanup()
	if used, movs := semanticScratchUsage(t, dir); used != 0 || movs != 0 {
		t.Fatalf("verified planning cleanup retained files: %d %d", used, movs)
	}
	// Same-size substitution must fail before the nonexistent encoder could
	// be invoked. Cleanup preserves the changed evidence rather than deleting it.
	placement := p.Sections[1].placementPath
	raw, err := os.ReadFile(placement)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)/2] ^= 1
	if err = os.WriteFile(placement, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = p.stageSemanticOverlay(ctx, 1, filepath.Join(f.Dir, "missing.exe"), filepath.Join(f.Dir, "missing.exe"), MaxChatGraphicOverlayBytes); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("changed placement was not rejected before encoder: %v", err)
	}
	p.Cleanup()
	if actual, e := os.ReadFile(placement); e != nil || !bytes.Equal(actual, raw) {
		t.Fatalf("changed plan evidence removed: %v", e)
	}
	if _, movs := semanticScratchUsage(t, f.Dir); movs != 0 {
		t.Fatal("tamper created MOV")
	}
}

func TestSemanticChatPlanBudgetStrictAndArchiveDrift(t *testing.T) {
	ctx := context.Background()
	f, cleanup := newChatGraphicsFixture(t)
	defer cleanup()
	windows := []chatrender.Window{{StartMS: 0, EndMS: 1000}}
	if _, err := PrepareChatRenderSemanticWindows(ctx, f.Store, f.Library, f.Dir, f.Request, windows, 30, 1); !errors.Is(err, ErrChatLayerLimit) {
		t.Fatalf("asset write budget bypassed: %v", err)
	}
	if used, movs := semanticScratchUsage(t, f.Dir); used != 0 || movs != 0 {
		t.Fatalf("failed plan left bytes: %d %d", used, movs)
	}
	p, err := PrepareChatRenderSemanticWindows(ctx, f.Store, f.Library, f.Dir, f.Request, windows, 30, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Cleanup()
	if err = verifySemanticChatArchive(ctx, f.Store, f.Request, p.Manifest); err != nil {
		t.Fatal(err)
	}
	assetPath := p.semantic.graphics.Assets[0].Path
	raw, err := os.ReadFile(assetPath)
	if err != nil {
		t.Fatal(err)
	}
	changed := append([]byte(nil), raw...)
	changed[len(changed)/2] ^= 1
	if err = os.WriteFile(assetPath, changed, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = p.stageSemanticOverlay(ctx, 0, filepath.Join(f.Dir, "missing.exe"), filepath.Join(f.Dir, "missing.exe"), MaxChatGraphicOverlayBytes); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("changed normalized asset accepted: %v", err)
	}
	if err = os.WriteFile(assetPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = f.Store.Append(ctx, chat.Message{Channel: f.Request.Channel, ID: "unsupported", Username: "viewer", Content: "unmapped badge", Timestamp: f.Request.Mapping.ArchiveStart.Add(200 * time.Millisecond), Source: "imported", Badges: json.RawMessage(`[{"badge_id":"999","type":"new"}]`)}); err != nil {
		t.Fatal(err)
	}
	if err = verifySemanticChatArchive(ctx, f.Store, f.Request, p.Manifest); !errors.Is(err, ErrChatSnapshotChanged) {
		t.Fatalf("archive drift accepted: %v", err)
	}
	dir, err := os.MkdirTemp(filepath.Dir(f.Dir), "strict-")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = PrepareChatRenderSemanticWindows(ctx, f.Store, f.Library, dir, f.Request, windows, 30, 1<<20); !errors.Is(err, chatrender.ErrGraphicUnsupported) {
		t.Fatalf("unsupported visible metadata silently fell back: %v", err)
	}
	if used, movs := semanticScratchUsage(t, dir); used != 0 || movs != 0 {
		t.Fatalf("unsupported plan left files: %d %d", used, movs)
	}
	// The caller may intentionally hide categories. The explicit empty
	// placement proof must never trigger an encoder or implicit text fallback.
	req := f.Request
	req.Template.HideBadges = true
	req.Template.HideEmotes = true
	empty, err := PrepareChatRenderSemanticWindows(ctx, f.Store, f.Library, dir, req, windows, 30, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer empty.Cleanup()
	stage, err := empty.stageSemanticOverlay(ctx, 0, filepath.Join(dir, "missing.exe"), filepath.Join(dir, "missing.exe"), MaxChatGraphicOverlayBytes)
	if err != nil || stage.path != "" || stage.identity.GraphicsPlacements != 0 || stage.identity.GraphicsBytes != 0 {
		t.Fatalf("explicit empty window: %v", err)
	}
	if _, err = empty.stageSemanticOverlay(ctx, 0, "", "", MaxChatGraphicOverlayBytes); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("second stage while active accepted: %v", err)
	}
	if _, movs := semanticScratchUsage(t, dir); movs != 0 {
		t.Fatal("empty planned window unexpectedly created MOV")
	}
}

func TestFullRenderChatSemanticIdentity(t *testing.T) {
	plan := fullRenderPlan{Payload: fullRenderPayload{Chat: &ChatLayerRequest{Graphics: &chatrender.GraphicsProfile{Version: 1}}}, Document: composition.MultitrackDocument{FPS: 30}, Sections: []composition.MultitrackRangePlan{{StartMS: 0, EndMS: 1000}}, Catalog: map[string]jobs.Asset{}}
	profile := strings.Repeat("a", 64) + ":" + strings.Repeat("b", 64)
	snapshot := strings.Repeat("c", 64)
	base, err := fullRenderIdentity(plan, profile, "")
	if err != nil {
		t.Fatal(err)
	}
	old, err := fullRenderIdentity(plan, profile, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	legacy := jobs.RenderCheckpoint{PinsSHA256: base, PlanSHA256: old, ChatSnapshotSHA256: snapshot, RendererProfile: profile}
	if err = verifyFullChatCheckpoint(plan, legacy); err != nil {
		t.Fatalf("legacy exact proof rejected: %v", err)
	}
	cp := legacy
	cp.ChatPlanVersion = jobs.RenderChatSemanticPlanVersion
	cp.ChatWindows = []jobs.RenderChatWindowPlan{{StartMS: 0, EndMS: 1000, ASSBytes: 12, ASSSHA256: strings.Repeat("d", 64), PlacementBytes: 24, PlacementSHA256: strings.Repeat("e", 64), Placements: 2, Frames: 30}}
	cp.PlanSHA256, err = fullRenderChatIdentity(plan, profile, snapshot, cp.ChatPlanVersion, cp.ChatWindows)
	if err != nil || cp.PlanSHA256 == old {
		t.Fatalf("semantic plan not domain-separated: %v", err)
	}
	if err = verifyFullChatCheckpoint(plan, cp); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*jobs.RenderCheckpoint){
		"placement": func(c *jobs.RenderCheckpoint) { c.ChatWindows[0].PlacementSHA256 = strings.Repeat("f", 64) },
		"ass":       func(c *jobs.RenderCheckpoint) { c.ChatWindows[0].ASSSHA256 = strings.Repeat("f", 64) },
		"frames":    func(c *jobs.RenderCheckpoint) { c.ChatWindows[0].Frames = 25 },
		"version":   func(c *jobs.RenderCheckpoint) { c.ChatPlanVersion = 0; c.ChatWindows = nil },
	} {
		t.Run(name, func(t *testing.T) {
			bad := cp
			bad.ChatWindows = append([]jobs.RenderChatWindowPlan(nil), cp.ChatWindows...)
			mutate(&bad)
			if e := verifyFullChatCheckpoint(plan, bad); !errors.Is(e, jobs.ErrConflict) {
				t.Fatalf("changed proof accepted: %v", e)
			}
		})
	}
}

// Called only from the one approved tiny real FFmpeg regression. These two
// half-second overlays exercise sequential staging independently of the
// production full-render 60s section length; section receipts here are synthetic.
func exerciseSemanticSequentialOverlays(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	f, cleanup := newChatGraphicsFixture(t)
	defer cleanup()
	p, err := PrepareChatRenderSemanticWindows(ctx, f.Store, f.Library, f.Dir, f.Request, []chatrender.Window{{StartMS: 0, EndMS: 500}, {StartMS: 500, EndMS: 1000}}, 30, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Cleanup()
	planned, movs := semanticScratchUsage(t, f.Dir)
	if movs != 0 || planned != p.Manifest.TotalBytes+p.Manifest.GraphicsAssetBytes {
		t.Fatal("preparation pre-rendered overlay or unaccounted staging")
	}
	project, err := f.Jobs.CreateProject(ctx, "stage fixture", json.RawMessage(`{"kind":"multitrack-v3"}`))
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{"project_id": project.ID, "project_revision": project.Revision, "name": project.Name, "source_pins": []any{}, "chat": f.Request})
	if err != nil {
		t.Fatal(err)
	}
	created, _, err := f.Jobs.Create(ctx, jobs.Request{Kind: FullRenderKind, Key: "stage fixture", Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	j, err := f.Jobs.Claim(ctx, time.Minute)
	if err != nil || j.ID != created.ID {
		t.Fatalf("claim: %s %v", j.ID, err)
	}
	dataID, err := f.Jobs.DataID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	windows := p.windowProofs()
	planSHA, err := jobs.BindRenderChatWindowPlan(strings.Repeat("a", 64), windows)
	if err != nil {
		t.Fatal(err)
	}
	cp, err := f.Jobs.InitRenderCheckpoint(ctx, j, jobs.RenderCheckpoint{Version: 1, DataID: dataID, JobID: j.ID, PlanSHA256: planSHA, PinsSHA256: strings.Repeat("b", 64), ChatSnapshotSHA256: p.Manifest.SnapshotSHA256, RendererProfile: strings.Repeat("c", 64) + ":" + strings.Repeat("d", 64), ChatPlanVersion: jobs.RenderChatSemanticPlanVersion, ChatWindows: windows, EndMS: 1000, SectionCount: 2})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	first, err := p.stageSemanticOverlay(ctx, 0, f.FFmpeg, f.FFprobe, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	peak, movs := semanticScratchUsage(t, f.Dir)
	if movs != 1 || peak != planned+first.identity.GraphicsBytes {
		t.Fatalf("first stage usage %d bytes %d MOV", peak, movs)
	}
	if _, err = p.stageSemanticOverlay(ctx, 1, f.FFmpeg, f.FFprobe, 1<<20); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("parallel overlay stage accepted: %v", err)
	}
	sum := sha256.Sum256([]byte("synthetic section receipt"))
	r := jobs.RenderSectionReceipt{Index: 0, StartMS: 0, EndMS: 500, Bytes: 25, SHA256: hex.EncodeToString(sum[:]), Filename: jobs.RenderSectionFilename(0, j.LeaseToken, "mp4"), ChatWindowSHA256: windows[0].Digest(), OverlaySHA256: first.identity.GraphicsSHA256, OverlayBytes: first.identity.GraphicsBytes}
	if err = p.releaseSemanticOverlay(ctx, f.Jobs, j.ID, first, r); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("overlay removed before receipt: %v", err)
	}
	if err = p.verifySemanticOverlay(ctx, first); err != nil {
		t.Fatal(err)
	}
	cp, err = f.Jobs.AppendRenderSection(ctx, j, cp, r)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.releaseSemanticOverlay(ctx, f.Jobs, j.ID, first, r); err != nil {
		t.Fatal(err)
	}
	if used, count := semanticScratchUsage(t, f.Dir); used != planned || count != 0 {
		t.Fatalf("committed overlay was not removed: %d %d", used, count)
	}
	second, err := p.stageSemanticOverlay(ctx, 1, f.FFmpeg, f.FFprobe, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	used, count := semanticScratchUsage(t, f.Dir)
	if count != 1 || used != planned+second.identity.GraphicsBytes {
		t.Fatalf("second stage usage %d bytes %d MOV", used, count)
	}
	peak = max(peak, used)
	// An uncommitted second overlay must survive attempt cleanup; no later
	// lease may mistake it for a committed section or delete it by name.
	p.Cleanup()
	if used, count = semanticScratchUsage(t, f.Dir); count != 1 || used != second.identity.GraphicsBytes {
		t.Fatalf("uncommitted overlay not retained: %d %d", used, count)
	}
	t.Logf("2 x 0.5s overlays, one MOV peak, plan %d B, overlay %d/%d B, peak logical scratch %d B, uncommitted %d B retained, elapsed %s", planned, first.identity.GraphicsBytes, second.identity.GraphicsBytes, peak, used, time.Since(start))
}
