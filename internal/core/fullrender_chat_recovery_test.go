package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/composition"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func TestFullRenderChatCheckpointIdentity(t *testing.T) {
	plan := fullRenderPlan{Payload: fullRenderPayload{Chat: &ChatLayerRequest{}}, Catalog: map[string]jobs.Asset{}}
	profile := strings.Repeat("a", 64) + ":" + strings.Repeat("b", 64)
	snapshot := strings.Repeat("c", 64)
	base, err := fullRenderIdentity(plan, profile, "")
	if err != nil {
		t.Fatal(err)
	}
	identity, err := fullRenderIdentity(plan, profile, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	cp := jobs.RenderCheckpoint{PinsSHA256: base, PlanSHA256: identity}
	if err = verifyFullChatCheckpoint(plan, cp); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("legacy chat checkpoint without snapshot accepted: %v", err)
	}
	if err = pinFullChatCheckpoint(&cp, plan, profile, snapshot); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*jobs.RenderCheckpoint){
		"digest": func(c *jobs.RenderCheckpoint) { c.ChatSnapshotSHA256 = strings.Repeat("d", 64) },
		"profile": func(c *jobs.RenderCheckpoint) {
			c.RendererProfile = strings.Repeat("e", 64) + ":" + strings.Repeat("b", 64)
		},
		"base": func(c *jobs.RenderCheckpoint) { c.PinsSHA256 = strings.Repeat("f", 64) },
		"plan": func(c *jobs.RenderCheckpoint) { c.PlanSHA256 = strings.Repeat("f", 64) },
	} {
		t.Run(name, func(t *testing.T) {
			bad := cp
			mutate(&bad)
			if e := verifyFullChatCheckpoint(plan, bad); !errors.Is(e, jobs.ErrConflict) {
				t.Fatalf("invalid identity accepted: %v", e)
			}
		})
	}
	if err = verifyFullChatCheckpoint(plan, cp); err != nil {
		t.Fatal(err)
	}
}

// Exercise the real full-render engine and final-proof boundary with local
// badge/emote graphics. Recovery must use the exact historical digest even
// when the archive has since changed and the encoder is no longer available.
func TestFullRenderChatGraphicsFinalProofRecovery(t *testing.T) {
	if os.Getenv("VOD_COMPOSITION_FFMPEG_TEST") != "1" {
		t.Skip("set VOD_COMPOSITION_FFMPEG_TEST=1")
	}
	t.Run("sequential-overlay-staging", exerciseSemanticSequentialOverlays)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	f, cleanup := newChatGraphicsFixture(t)
	defer cleanup()
	d := composition.MultitrackDocument{Version: 3, Canvas: composition.Canvas{Width: 320, Height: 180}, FPS: 30, DurationMS: 1000,
		Tracks: []composition.MultitrackTrack{{ID: "background", Kind: "image", Layers: []composition.MultitrackLayer{{ID: "image", AssetID: f.Badge.ID, DurationMS: 1000, Width: 320, Height: 180}}}}}
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	wrapped, err := json.Marshal(multitrackProject{Kind: multitrackLongProjectKind, Document: raw, Chat: &f.Request})
	if err != nil {
		t.Fatal(err)
	}
	project, err := f.Jobs.CreateProject(ctx, "Chat graphics final proof", wrapped)
	if err != nil {
		t.Fatal(err)
	}
	pins := []fullRenderSourcePin{{AssetID: f.Badge.ID, SHA256: f.Badge.SHA256, Bytes: f.Badge.Bytes}, {AssetID: f.Emote.ID, SHA256: f.Emote.SHA256, Bytes: f.Emote.Bytes}}
	sort.Slice(pins, func(i, j int) bool { return pins[i].AssetID < pins[j].AssetID })
	payload, err := json.Marshal(fullRenderPayload{Document: raw, Name: project.Name, ProjectID: project.ID, ProjectRevision: project.Revision, Sources: pins, Chat: &f.Request})
	if err != nil {
		t.Fatal(err)
	}
	m := MultitrackJobs{Library: f.Library, Chat: f.Store, FFmpeg: f.FFmpeg, FFprobe: f.FFprobe, ChatAvailable: true}
	key, err := fullRenderJobKey(payload)
	if err != nil {
		t.Fatal(err)
	}
	created, _, err := f.Jobs.Create(ctx, jobs.Request{Kind: FullRenderKind, Key: key, Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	j, err := f.Jobs.Claim(ctx, 90*time.Second)
	if err != nil || j.ID != created.ID {
		t.Fatalf("claim: %v %v", j.ID, err)
	}
	start := time.Now()
	// First interrupt immediately after the real section receipt. Partial
	// resume must reproduce the semantic plan and reuse that exact file.
	out := m.RenderFull(ctx, j, func(percent int) error {
		// Progress follows durable receipt and verified unlink; no overlay
		// should remain staged on the successful section path.
		matches, e := filepath.Glob(filepath.Join(f.Library.Path, j.ID+fullRenderWorkSuffix, "chat-*", "*.mov"))
		if e != nil || len(matches) != 0 {
			t.Fatalf("receipted overlay still staged: %v %v", matches, e)
		}
		return errors.New("interrupt after durable section receipt")
	})
	if out.State != jobs.NeedsReview {
		t.Fatalf("section boundary: %s %s", out.State, out.Message)
	}
	if err = f.Jobs.Finish(ctx, j.ID, j.LeaseToken, out.State, out.Result, out.Message); err != nil {
		t.Fatal(err)
	}
	partial, err := f.Jobs.GetRenderCheckpoint(ctx, j.ID)
	if err != nil || partial.Final != nil || len(partial.Sections) != 1 || partial.ChatPlanVersion != jobs.RenderChatSemanticPlanVersion {
		t.Fatalf("missing durable partial semantic receipt: %v", err)
	}
	sectionPath := filepath.Join(f.Library.Path, j.ID+fullRenderWorkSuffix, partial.Sections[0].Filename)
	sectionBefore, err := os.Stat(sectionPath)
	if err != nil {
		t.Fatal(err)
	}
	partialReview, err := f.Jobs.Get(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	queued, err := m.ResumeFullRender(ctx, partialReview)
	if err != nil || queued.State != jobs.Queued {
		t.Fatalf("semantic partial resume: %s %v", queued.State, err)
	}
	next, err := f.Jobs.Claim(ctx, 90*time.Second)
	if err != nil || next.ID != j.ID || next.LeaseToken == j.LeaseToken {
		t.Fatalf("semantic reclaim: %v", err)
	}
	j = next
	out = m.RenderFull(ctx, j, func(percent int) error {
		if percent < 96 {
			t.Fatalf("previously receipted section encoded again: progress %d", percent)
		}
		return errors.New("interrupt after exact final proof")
	})
	if out.State != jobs.NeedsReview {
		t.Fatalf("final proof boundary: %s %s", out.State, out.Message)
	}
	if err = f.Jobs.Finish(ctx, j.ID, j.LeaseToken, out.State, out.Result, out.Message); err != nil {
		t.Fatal(err)
	}
	sectionAfter, err := os.Stat(sectionPath)
	if err != nil || !os.SameFile(sectionBefore, sectionAfter) || !sectionBefore.ModTime().Equal(sectionAfter.ModTime()) {
		t.Fatalf("original verified section replaced: %v", err)
	}
	cp, err := f.Jobs.GetRenderCheckpoint(ctx, j.ID)
	if err != nil || cp.Final == nil || !validProxySHA(cp.ChatSnapshotSHA256) {
		t.Fatalf("durable chat proof: %+v %v", cp, err)
	}
	if cp.ChatPlanVersion != jobs.RenderChatSemanticPlanVersion || len(cp.ChatWindows) != 1 || len(cp.Sections) != 1 ||
		cp.Sections[0] != partial.Sections[0] || cp.PlanSHA256 != partial.PlanSHA256 ||
		cp.ChatWindows[0].Placements != 2 || cp.ChatWindows[0].Frames != 30 || cp.Sections[0].ChatWindowSHA256 != cp.ChatWindows[0].Digest() ||
		!validProxySHA(cp.Sections[0].OverlaySHA256) || cp.Sections[0].OverlayBytes <= 0 || cp.Sections[0].OverlayBytes > MaxChatGraphicOverlayBytes {
		t.Fatalf("semantic section proof absent or invalid: %+v", cp)
	}
	if _, err = f.Jobs.Asset(ctx, j.ID); !errors.Is(err, jobs.ErrNotFound) {
		t.Fatalf("premature registration: %v", err)
	}
	if _, err = f.Library.Root.Lstat(j.ID + ".mp4"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("premature publication: %v", err)
	}
	stagePath := filepath.Join(f.Library.Path, j.ID+fullRenderWorkSuffix, cp.Final.Filename)
	stage, err := os.Stat(stagePath)
	if err != nil {
		t.Fatal(err)
	}
	// The live archive is no longer the archive represented by the receipt.
	if _, err = f.Store.Append(ctx, chat.Message{Channel: f.Request.Channel, ID: "late", Username: "viewer", Content: "new message", Timestamp: f.Request.Mapping.ArchiveStart.Add(200 * time.Millisecond), Source: "imported"}); err != nil {
		t.Fatal(err)
	}
	m.FFmpeg, m.FFprobe = filepath.Join(f.Dir, "missing-encoder.exe"), filepath.Join(f.Dir, "missing-probe.exe")
	review, err := f.Jobs.Get(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := m.ResumeFullRender(ctx, review)
	if err != nil || recovered.State != jobs.Succeeded {
		t.Fatalf("recover without encoder: %s %v", recovered.State, err)
	}
	var result struct {
		Snapshot    string          `json:"chat_snapshot_sha256"`
		PlanVersion int             `json:"chat_plan_version"`
		Coverage    *bool           `json:"coverage_complete"`
		Quality     json.RawMessage `json:"quality"`
		Asset       jobs.Asset      `json:"asset"`
	}
	if err = json.Unmarshal(recovered.Result, &result); err != nil || result.PlanVersion != cp.ChatPlanVersion || result.Snapshot != cp.ChatSnapshotSHA256 || result.Coverage == nil || *result.Coverage || !bytes.Equal(result.Quality, cp.Final.Report) || result.Asset.SHA256 != cp.Final.SHA256 {
		t.Fatalf("recovered proof mismatch: %+v %v", result, err)
	}
	final, err := f.Library.Root.Stat(j.ID + ".mp4")
	if err != nil || !os.SameFile(stage, final) {
		t.Fatalf("final is not original staged file: %v", err)
	}
	for _, id := range []string{j.ID, f.Badge.ID, f.Emote.ID} {
		if err = f.Library.VerifyIntegrity(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("recovered exact v2 chat+graphics snapshot %s; original final %s; %d bytes; 1/1 section reused across lease, overlay %d B; archive changed, encoder unavailable; elapsed %s", result.Snapshot, result.Asset.SHA256, result.Asset.Bytes, cp.Sections[0].OverlayBytes, time.Since(start))
}
