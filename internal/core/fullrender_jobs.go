package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/chatrender"
	"github.com/whiteexcellent/vod-automation/internal/composition"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

type fullSource struct {
	asset jobs.Asset
	stat  os.FileInfo
	path  string
}
type fullSourceProof map[string]fullSource

func (m MultitrackJobs) verifyFullSources(ctx context.Context, plan fullRenderPlan) (fullSourceProof, error) {
	proof := fullSourceProof{}
	for id, want := range plan.Catalog {
		eligible, e := finalMediaAsset(ctx, m.Library.Store, id)
		if e != nil || !sameCommittedAsset(eligible, want) {
			return nil, jobs.ErrConflict
		}
		a, f, e := m.Library.OpenAsset(ctx, id)
		if e != nil {
			return nil, e
		}
		st, e := f.Stat()
		if e != nil {
			f.Close()
			return nil, e
		}
		hash, n, e := hashOpenAsset(ctx, f)
		f.Close()
		if e != nil {
			return nil, e
		}
		current, e := m.Library.Root.Lstat(a.Filename)
		if e != nil || !current.Mode().IsRegular() || !os.SameFile(st, current) || !current.ModTime().Equal(st.ModTime()) || n != want.Bytes || hash != want.SHA256 || !sameCommittedAsset(a, want) {
			return nil, jobs.ErrConflict
		}
		proof[id] = fullSource{a, st, filepath.Join(m.Library.Path, a.Filename)}
	}
	// Role and identity may change while other inputs are being hashed.
	if err := m.checkFullSources(ctx, proof); err != nil {
		return nil, err
	}
	return proof, nil
}
func (m MultitrackJobs) checkFullSources(ctx context.Context, proof fullSourceProof) error {
	for id, want := range proof {
		if err := ctx.Err(); err != nil {
			return err
		}
		a, e := finalMediaAsset(ctx, m.Library.Store, id)
		if e != nil || !sameCommittedAsset(a, want.asset) {
			return jobs.ErrConflict
		}
		st, e := m.Library.Root.Lstat(a.Filename)
		if e != nil || !st.Mode().IsRegular() || !os.SameFile(st, want.stat) || st.Size() != a.Bytes || !st.ModTime().Equal(want.stat.ModTime()) {
			return jobs.ErrConflict
		}
	}
	return nil
}
func fullRenderNoFinal(ctx context.Context, l *assets.Library, j jobs.Job) error {
	if len(j.Result) != 0 {
		return jobs.ErrConflict
	}
	if _, e := l.Root.Lstat(j.ID + ".mp4"); !errors.Is(e, os.ErrNotExist) {
		return jobs.ErrConflict
	}
	if _, e := l.Store.Asset(ctx, j.ID); !errors.Is(e, jobs.ErrNotFound) {
		return jobs.ErrConflict
	}
	return nil
}

func fullRenderStop(ctx context.Context, err error, where string) jobs.Outcome {
	if errors.Is(err, assets.ErrSpace) || errors.Is(context.Cause(ctx), assets.ErrSpace) {
		return jobs.Outcome{State: jobs.WaitingSpace, Message: "Full render stopped at disk reserve; verified section receipts retained."}
	}
	if errors.Is(context.Cause(ctx), jobs.ErrConflict) {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Full render storage identity or free-space check failed; retained evidence requires review."}
	}
	if errors.Is(err, jobs.ErrCancelRequested) || errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return jobs.Outcome{State: jobs.Canceled, Message: "Full render interrupted before final publication; verified section receipts retained."}
	}
	if errors.Is(err, chatrender.ErrGraphicUnsupported) {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Full render stopped: visible chat graphic metadata is unsupported or lacks an approved local mapping. No text substitution or unverified output was published."}
	}
	return jobs.Outcome{State: jobs.NeedsReview, Message: "Full render stopped during " + where + ". Verified sections and uncertain artifacts retained for explicit review."}
}

func checkFullCheckpoint(cp jobs.RenderCheckpoint, plan fullRenderPlan, id, base, identity, dataID string) error {
	if cp.JobID != id || cp.DataID != dataID || cp.PlanSHA256 != identity || cp.PinsSHA256 != base || cp.StartMS != 0 || cp.EndMS != plan.Document.DurationMS || cp.SectionCount != len(plan.Sections) || len(cp.Sections) > len(plan.Sections) {
		return jobs.ErrConflict
	}
	for i, r := range cp.Sections {
		s := plan.Sections[i]
		if r.Index != i || r.StartMS != s.StartMS || r.EndMS != s.EndMS || r.Bytes <= 0 || !validProxySHA(r.SHA256) {
			return jobs.ErrConflict
		}
	}
	return nil
}

func verifyFullSections(ctx context.Context, w *fullRenderWorkspace, cp jobs.RenderCheckpoint) ([]composition.MultitrackSectionInput, error) {
	result := make([]composition.MultitrackSectionInput, 0, len(cp.Sections))
	for _, r := range cp.Sections {
		path, e := w.file(r.Filename)
		if e != nil {
			return nil, e
		}
		hash, n, e := hashFullRenderFile(ctx, w.root, r.Filename, r.Bytes, false)
		if e != nil || n != r.Bytes || hash != r.SHA256 {
			return nil, jobs.ErrConflict
		}
		result = append(result, composition.MultitrackSectionInput{Path: path, StartMS: r.StartMS, EndMS: r.EndMS})
	}
	return result, nil
}

// A frozen chat set is prepared once per attempt from one snapshot. Its
// whole identity includes all archive evidence and exact section ASS hashes.
// Resuming cannot mix a later archive revision with completed sections.
func (m MultitrackJobs) prepareFullChat(ctx context.Context, w *fullRenderWorkspace, plan fullRenderPlan, semantic bool) (PreparedChatRenderWindows, func(), error) {
	var empty PreparedChatRenderWindows
	if plan.Payload.Chat == nil {
		return empty, func() {}, nil
	}
	semantic = semantic && plan.Payload.Chat.Graphics != nil
	var headroom int64
	if semantic {
		headroom = fullRenderScratchHeadroom
	}
	budget, e := fullRenderBudgetWithHeadroom(ctx, m.Library, MaxPreparedChatWindowsBytes, headroom)
	if e != nil {
		return empty, func() {}, e
	}
	if e = w.check(); e != nil {
		return empty, func() {}, e
	}
	dir, e := os.MkdirTemp(w.path, "chat-")
	if e != nil {
		return empty, func() {}, e
	}
	windows := make([]chatrender.Window, len(plan.Sections))
	for i, s := range plan.Sections {
		windows[i] = chatrender.Window{StartMS: s.StartMS, EndMS: s.EndMS}
	}
	var prepared PreparedChatRenderWindows
	if semantic {
		prepared, e = PrepareChatRenderSemanticWindows(ctx, m.Chat, m.Library, dir, *plan.Payload.Chat, windows, plan.Document.FPS, budget)
	} else if plan.Payload.Chat.Graphics != nil {
		prepared, e = PrepareChatRenderWindowsWithGraphics(ctx, m.Chat, m.Library, m.FFmpeg, m.FFprobe, dir, *plan.Payload.Chat, windows, plan.Document.FPS, budget)
	} else {
		prepared, e = PrepareChatRenderWindows(ctx, m.Chat, dir, *plan.Payload.Chat, windows, plan.Document.FPS, budget)
	}
	cleanup := func() { prepared.Cleanup(); _ = os.Remove(dir) }
	if e != nil {
		cleanup()
		return empty, func() {}, e
	}
	return prepared, cleanup, nil
}

type fullRenderResultInfo struct {
	PlanSHA256      string `json:"plan_sha256"`
	SectionCount    int    `json:"section_count"`
	ReusedSections  int    `json:"reused_sections"`
	ProjectID       string `json:"project_id"`
	ProjectRevision int64  `json:"project_revision"`
}

func fullRenderResult(p fullRenderPayload, cp jobs.RenderCheckpoint, a jobs.Asset, reused int) (json.RawMessage, error) {
	if cp.Final == nil || (p.Chat != nil) != (cp.ChatSnapshotSHA256 != "") {
		return nil, jobs.ErrConflict
	}
	data := map[string]any{
		"asset": a, "quality": cp.Final.Report, "preview": false,
		"full_render": fullRenderResultInfo{cp.PlanSHA256, len(cp.Sections), reused, p.ProjectID, p.ProjectRevision},
		"source_pins": p.Sources,
	}
	if p.Chat != nil {
		data["coverage_complete"] = false
		data["chat_snapshot_sha256"] = cp.ChatSnapshotSHA256
		if cp.ChatPlanVersion != 0 {
			data["chat_plan_version"] = cp.ChatPlanVersion
		}
	}
	return json.Marshal(data)
}

// Readback uses the producing renderer identity, not the currently installed
// binaries or a newly observed archive. A legacy chat receipt cannot supply
// the preimage of PlanSHA256 and must remain review-only.
func verifyFullChatCheckpoint(plan fullRenderPlan, cp jobs.RenderCheckpoint) error {
	if plan.Payload.Chat == nil {
		if cp.ChatSnapshotSHA256 != "" || cp.RendererProfile != "" || cp.ChatPlanVersion != 0 || len(cp.ChatWindows) != 0 {
			return jobs.ErrConflict
		}
		return nil
	}
	if !validProxySHA(cp.ChatSnapshotSHA256) || cp.RendererProfile == "" {
		return jobs.ErrConflict
	}
	base, err := fullRenderIdentity(plan, cp.RendererProfile, "")
	if err != nil || base != cp.PinsSHA256 {
		return jobs.ErrConflict
	}
	identity, err := fullRenderChatIdentity(plan, cp.RendererProfile, cp.ChatSnapshotSHA256, cp.ChatPlanVersion, cp.ChatWindows)
	if err != nil || identity != cp.PlanSHA256 {
		return jobs.ErrConflict
	}
	return nil
}

func fullRenderChatIdentity(plan fullRenderPlan, profile, snapshot string, version int, windows []jobs.RenderChatWindowPlan) (string, error) {
	legacy, err := fullRenderIdentity(plan, profile, snapshot)
	if err != nil {
		return "", err
	}
	if version == 0 && len(windows) == 0 {
		return legacy, nil
	}
	if version != jobs.RenderChatSemanticPlanVersion || plan.Payload.Chat == nil || plan.Payload.Chat.Graphics == nil ||
		len(windows) != len(plan.Sections) {
		return "", jobs.ErrConflict
	}
	for i, window := range windows {
		s := plan.Sections[i]
		if window.StartMS != s.StartMS || window.EndMS != s.EndMS ||
			(window.Placements > 0 && window.Frames != (s.EndMS-s.StartMS)*int64(plan.Document.FPS)/1000) {
			return "", jobs.ErrConflict
		}
	}
	return jobs.BindRenderChatWindowPlan(legacy, windows)
}

func pinFullFrozenChat(cp *jobs.RenderCheckpoint, plan fullRenderPlan, profile string, frozen PreparedChatRenderWindows) error {
	if frozen.Manifest.Version == ChatRenderSemanticManifestVersion {
		cp.ChatPlanVersion = jobs.RenderChatSemanticPlanVersion
		cp.ChatWindows = frozen.windowProofs()
	}
	identity, err := fullRenderChatIdentity(plan, profile, frozen.Manifest.SnapshotSHA256, cp.ChatPlanVersion, cp.ChatWindows)
	if err != nil {
		return err
	}
	cp.PlanSHA256 = identity
	return pinFullChatCheckpoint(cp, plan, profile, frozen.Manifest.SnapshotSHA256)
}

func pinFullChatCheckpoint(cp *jobs.RenderCheckpoint, plan fullRenderPlan, profile, snapshot string) error {
	if plan.Payload.Chat != nil {
		cp.ChatSnapshotSHA256, cp.RendererProfile = snapshot, profile
	}
	return verifyFullChatCheckpoint(plan, *cp)
}
func fullRenderDisplayName(p fullRenderPayload) string {
	if strings.HasSuffix(strings.ToLower(p.Name), ".mp4") {
		return p.Name
	}
	return p.Name + ".mp4"
}

// Full export has a distinct job kind. Each committed section is immutable,
// the live lease fences every receipt, and only an audited whole output may
// become a registered media asset. Ordinary range jobs remain unchanged.
func (m MultitrackJobs) renderProfile(ctx context.Context, threads int) (string, error) {
	profile, err := fullRenderToolProfile(ctx, m.FFmpeg, m.FFprobe, threads)
	if err != nil {
		return "", err
	}
	engine, err := composition.New(composition.Config{FFmpeg: m.FFmpeg, FFprobe: m.FFprobe, Threads: threads})
	if err != nil {
		return "", err
	}
	encoder, err := engine.FullRenderProfileDigest(ctx)
	if err != nil {
		return "", err
	}
	return profile + ":" + encoder, nil
}

func (m MultitrackJobs) RenderFull(ctx context.Context, j jobs.Job, progress func(int) error) jobs.Outcome {
	plan, err := m.fullPlan(ctx, jobs.Request{Kind: j.Kind, Payload: j.Payload})
	if err != nil {
		return fullRenderStop(ctx, err, "project/source validation")
	}
	release, err := m.Library.Acquire(ctx)
	if err != nil {
		return fullRenderStop(ctx, err, "media slot acquisition")
	}
	defer release()
	ctx, stop := fullRenderDiskGuard(ctx, m.Library)
	defer stop()
	if err = m.Library.Store.CheckLeaseChecked(ctx, j); err != nil {
		return fullRenderStop(ctx, err, "lease validation")
	}
	if err = fullRenderNoFinal(ctx, m.Library, j); err != nil {
		return fullRenderStop(ctx, err, "existing final verification")
	}
	settings, err := m.Library.Store.Resources(ctx)
	if err != nil {
		return fullRenderStop(ctx, err, "resource profile")
	}
	threads := min(4, settings.Plan().Threads)
	profile, err := m.renderProfile(ctx, threads)
	if err != nil {
		return fullRenderStop(ctx, err, "toolchain identity")
	}
	base, err := fullRenderIdentity(plan, profile, "")
	if err != nil {
		return fullRenderStop(ctx, err, "plan identity")
	}
	dataID, err := m.Library.Store.DataID(ctx)
	if err != nil {
		return fullRenderStop(ctx, err, "data identity")
	}
	old, oldErr := m.Library.Store.GetRenderCheckpoint(ctx, j.ID)
	if oldErr != nil && !errors.Is(oldErr, jobs.ErrNotFound) {
		return fullRenderStop(ctx, oldErr, "checkpoint read")
	}
	if oldErr == nil && (old.Final != nil || old.PinsSHA256 != base) {
		return fullRenderStop(ctx, jobs.ErrConflict, "checkpoint identity")
	}
	if errors.Is(oldErr, jobs.ErrNotFound) && j.Attempts > 1 {
		return fullRenderStop(ctx, jobs.ErrConflict, "missing prior checkpoint")
	}
	proof, err := m.verifyFullSources(ctx, plan)
	if err != nil {
		return fullRenderStop(ctx, err, "source hash verification")
	}
	w, err := openFullRenderWorkspace(m.Library, j.ID, base, true)
	if err != nil {
		return fullRenderStop(ctx, err, "workspace identity")
	}
	defer w.Close()
	if _, err = fullRenderBudget(ctx, m.Library, m.Library.MaxBytes); err != nil {
		return fullRenderStop(ctx, err, "storage budget")
	}
	// New graphics jobs use semantic staging; an existing v1 checkpoint
	// must reproduce its old exact MOV-inclusive digest for compatibility.
	semantic := errors.Is(oldErr, jobs.ErrNotFound) || old.ChatPlanVersion == jobs.RenderChatSemanticPlanVersion
	frozen, cleanupChat, err := m.prepareFullChat(ctx, w, plan, semantic)
	if err != nil {
		return fullRenderStop(ctx, err, "frozen chat snapshot")
	}
	defer cleanupChat()
	initial := jobs.RenderCheckpoint{Version: 1, DataID: dataID, JobID: j.ID, PinsSHA256: base, StartMS: 0, EndMS: plan.Document.DurationMS, SectionCount: len(plan.Sections)}
	if err = pinFullFrozenChat(&initial, plan, profile, frozen); err != nil {
		return fullRenderStop(ctx, err, "chat checkpoint provenance")
	}
	identity := initial.PlanSHA256
	cp, err := m.Library.Store.InitRenderCheckpoint(ctx, j, initial)
	if err != nil || checkFullCheckpoint(cp, plan, j.ID, base, identity, dataID) != nil || cp.Final != nil {
		return fullRenderStop(ctx, jobs.ErrConflict, "checkpoint initialization")
	}
	if len(cp.Sections) == 0 {
		if err = w.writeFirstIntent(ctx, j, cp); err != nil {
			return fullRenderStop(ctx, err, "first section intent")
		}
	}
	reused := len(cp.Sections)
	sections, err := verifyFullSections(ctx, w, cp)
	if err != nil {
		return fullRenderStop(ctx, err, "retained section verification")
	}
	guard := func(c context.Context) error {
		if e := m.Library.Store.CheckLeaseChecked(c, j); e != nil {
			return e
		}
		if e := w.check(); e != nil {
			return e
		}
		if e := m.validateFullProject(c, plan.Payload); e != nil {
			return e
		}
		if e := m.checkFullSources(c, proof); e != nil {
			return e
		}
		free, e := m.Library.FreeBytes()
		if e != nil {
			return jobs.ErrConflict
		}
		if free <= uint64(m.Library.Reserve) {
			return assets.ErrSpace
		}
		return c.Err()
	}
	resolve := func(c context.Context, id string) (string, error) {
		item, ok := proof[id]
		if !ok {
			return "", jobs.ErrInvalid
		}
		if e := m.checkFullSources(c, fullSourceProof{id: item}); e != nil {
			return "", e
		}
		return item.path, nil
	}
	for i := len(cp.Sections); i < len(plan.Sections); i++ {
		if err = guard(ctx); err != nil {
			return fullRenderStop(ctx, err, "section guard")
		}
		var stage *stagedChatOverlay
		if cp.ChatPlanVersion == jobs.RenderChatSemanticPlanVersion {
			budget, e := fullRenderBudgetWithHeadroom(ctx, m.Library, MaxChatGraphicOverlayBytes, fullRenderScratchHeadroom)
			if e != nil {
				return fullRenderStop(ctx, e, "chat overlay storage budget")
			}
			stage, e = frozen.stageSemanticOverlay(ctx, i, m.FFmpeg, m.FFprobe, budget)
			if e != nil {
				return fullRenderStop(ctx, e, "chat overlay staging")
			}
			if e = guard(ctx); e != nil {
				return fullRenderStop(ctx, e, "chat overlay guard")
			}
		}
		// The overlay is now included in staging usage; remeasure the free
		// space before choosing the section encoder output cap.
		ceiling := min(m.Library.MaxBytes, int64(composition.MaxMultitrackOutputBytes))
		limit, e := fullRenderBudgetWithHeadroom(ctx, m.Library, ceiling, fullRenderScratchHeadroom)
		if e != nil {
			return fullRenderStop(ctx, e, "section storage budget")
		}
		engine, e := composition.New(composition.Config{FFmpeg: m.FFmpeg, FFprobe: m.FFprobe, Threads: threads, MaxOutputBytes: limit, Timeout: 30 * time.Minute})
		if e != nil {
			return fullRenderStop(ctx, e, "section renderer")
		}
		s := plan.Sections[i]
		filename := jobs.RenderSectionFilename(i, j.LeaseToken, "mp4")
		path, e := w.file(filename)
		if e != nil {
			return fullRenderStop(ctx, e, "section path")
		}
		if _, e = w.root.Lstat(filename); !errors.Is(e, os.ErrNotExist) {
			return fullRenderStop(ctx, jobs.ErrConflict, "uncommitted same-attempt section")
		}
		opts := composition.MultitrackRenderOptions{BeforePublish: guard}
		if plan.Payload.Chat != nil {
			if len(frozen.Sections) != len(plan.Sections) {
				return fullRenderStop(ctx, jobs.ErrConflict, "chat section count")
			}
			chatSection := frozen.Sections[i]
			if stage != nil {
				if e := frozen.verifySemanticOverlay(ctx, stage); e != nil {
					return fullRenderStop(ctx, e, "chat graphics integrity")
				}
				opts.GraphicsPath = stage.path
				opts.BeforePublish = func(c context.Context) error {
					if e := guard(c); e != nil {
						return e
					}
					return frozen.verifySemanticOverlay(c, stage)
				}
			} else {
				if e := VerifyFrozenChatGraphicsSection(chatSection.GraphicsPath, chatSection.Identity); e != nil {
					return fullRenderStop(ctx, e, "chat graphics integrity")
				}
				opts.GraphicsPath = chatSection.GraphicsPath
			}
			opts.WriteASS = func(c context.Context, dst io.Writer) error {
				return writeFrozenChatASS(c, dst, chatSection)
			}
		}
		if _, e = engine.RenderMultitrackSection(ctx, plan.Document, s.StartMS, s.EndMS, resolve, path, opts); e != nil {
			if errors.Is(e, composition.ErrOutputLimit) && limit < ceiling {
				e = assets.ErrSpace
			}
			return fullRenderStop(ctx, e, "section encoding/audit")
		}
		digest, n, e := hashFullRenderFile(ctx, w.root, filename, limit, true)
		if e != nil {
			return fullRenderStop(ctx, e, "section sync/hash")
		}
		if e = guard(ctx); e != nil {
			return fullRenderStop(ctx, e, "section commit guard")
		}
		receipt := jobs.RenderSectionReceipt{Index: i, StartMS: s.StartMS, EndMS: s.EndMS, Bytes: n, SHA256: digest, Filename: filename}
		if stage != nil {
			if e = frozen.verifySemanticOverlay(ctx, stage); e != nil {
				return fullRenderStop(ctx, e, "chat overlay receipt integrity")
			}
			receipt.ChatWindowSHA256 = semanticWindowProof(stage.identity).Digest()
			receipt.OverlaySHA256, receipt.OverlayBytes = stage.identity.GraphicsSHA256, stage.identity.GraphicsBytes
		}
		cp, e = m.Library.Store.AppendRenderSection(ctx, j, cp, receipt)
		if e != nil {
			return fullRenderStop(ctx, e, "durable section commit")
		}
		if stage != nil {
			if e = m.Library.Store.CheckLeaseChecked(ctx, j); e != nil {
				return fullRenderStop(ctx, e, "chat overlay cleanup fence")
			}
			if e = frozen.releaseSemanticOverlay(ctx, m.Library.Store, j.ID, stage, receipt); e != nil {
				return fullRenderStop(ctx, e, "chat overlay cleanup")
			}
		}
		sections = append(sections, composition.MultitrackSectionInput{Path: path, StartMS: s.StartMS, EndMS: s.EndMS})
		if e = progress(min(90, 5+85*len(cp.Sections)/len(plan.Sections))); e != nil {
			return fullRenderStop(ctx, e, "section progress")
		}
	}
	if err = guard(ctx); err != nil {
		return fullRenderStop(ctx, err, "assembly guard")
	}
	sections, err = verifyFullSections(ctx, w, cp)
	if err != nil {
		return fullRenderStop(ctx, err, "assembly input hash")
	}
	if _, err = m.verifyFullSources(ctx, plan); err != nil {
		return fullRenderStop(ctx, err, "final source hash")
	}
	if plan.Payload.Chat != nil {
		if cp.ChatPlanVersion == jobs.RenderChatSemanticPlanVersion {
			err = verifySemanticChatArchive(ctx, m.Chat, *plan.Payload.Chat, frozen.Manifest)
		} else if plan.Payload.Chat.Graphics != nil {
			err = VerifyChatRenderManifestWithGraphics(ctx, m.Chat, m.Library, *plan.Payload.Chat, frozen.Manifest)
		} else {
			err = VerifyChatRenderManifest(ctx, m.Chat, *plan.Payload.Chat, frozen.Manifest)
		}
		if err != nil {
			return fullRenderStop(ctx, err, "archive revision")
		}
	}
	limit, err := fullRenderBudgetWithHeadroom(ctx, m.Library, m.Library.MaxBytes, fullRenderScratchHeadroom)
	if err != nil {
		return fullRenderStop(ctx, err, "final output budget")
	}
	engine, err := composition.New(composition.Config{FFmpeg: m.FFmpeg, FFprobe: m.FFprobe, Threads: threads, MaxOutputBytes: limit, Timeout: 24 * time.Hour})
	if err != nil {
		return fullRenderStop(ctx, err, "assembly renderer")
	}
	finalName := jobs.RenderFinalFilename(j.LeaseToken)
	staged, err := w.file(finalName)
	if err != nil {
		return fullRenderStop(ctx, err, "final stage path")
	}
	if _, err = w.root.Lstat(finalName); !errors.Is(err, os.ErrNotExist) {
		return fullRenderStop(ctx, jobs.ErrConflict, "existing final stage")
	}
	report, err := engine.AssembleMultitrackSections(ctx, plan.Document, sections, staged, composition.MultitrackRenderOptions{BeforePublish: func(c context.Context) error {
		if e := guard(c); e != nil {
			return e
		}
		if _, e := verifyFullSections(c, w, cp); e != nil {
			return e
		}
		if _, e := m.verifyFullSources(c, plan); e != nil {
			return e
		}
		return fullRenderNoFinal(c, m.Library, j)
	}})
	if err != nil {
		if errors.Is(err, composition.ErrOutputLimit) && limit < m.Library.MaxBytes {
			err = assets.ErrSpace
		}
		return fullRenderStop(ctx, err, "whole output assembly/audit")
	}
	for i := range report.Inputs {
		report.Inputs[i].Info.Path = ""
	}
	report.Output.Path = ""
	raw, err := json.Marshal(report)
	if err != nil {
		return fullRenderStop(ctx, err, "quality report")
	}
	raw, err = canonicalRenderJSON(raw)
	if err != nil {
		return fullRenderStop(ctx, err, "quality report identity")
	}
	reportHash := sha256.Sum256(raw)
	digest, n, err := hashFullRenderFile(ctx, w.root, finalName, limit, true)
	if err != nil || n != report.Output.SizeBytes {
		return fullRenderStop(ctx, jobs.ErrConflict, "final sync/hash")
	}
	if err = guard(ctx); err != nil {
		return fullRenderStop(ctx, err, "final receipt guard")
	}
	cp, err = m.Library.Store.SaveRenderFinalProof(ctx, j, cp, jobs.RenderFinalProof{Filename: finalName, OutputFilename: j.ID + ".mp4", Bytes: n, SHA256: digest, ReportSHA256: hex.EncodeToString(reportHash[:]), Report: raw})
	if err != nil {
		return fullRenderStop(ctx, err, "durable final proof")
	}
	finalReview := func() jobs.Outcome {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Durable final proof retained; verify publication and registration before any retry."}
	}
	if err = progress(96); err != nil {
		return finalReview()
	}
	if err = guard(ctx); err != nil {
		return finalReview()
	}
	if err = m.Library.Root.Link(w.name+"/"+finalName, j.ID+".mp4"); err != nil {
		return finalReview()
	}
	// The final file is visible on disk, but the catalog row is created only
	// inside the runner's fenced terminal transaction.
	actual, n2, err := hashFullRenderFile(ctx, m.Library.Root, j.ID+".mp4", n, false)
	if err != nil || actual != digest || n2 != n {
		return finalReview()
	}
	if err = guard(ctx); err != nil {
		return finalReview()
	}
	a := jobs.Asset{ID: j.ID, Name: fullRenderDisplayName(plan.Payload), Filename: j.ID + ".mp4", Bytes: n, SHA256: digest}
	result, err := fullRenderResult(plan.Payload, cp, a, reused)
	if err != nil {
		return finalReview()
	}
	return jobs.Outcome{State: jobs.Succeeded, Result: result}
}

// Explicit resume never changes the job's immutable document. Verification
// under the new live lease precedes reuse. Published final proof has a
// separate readback/reconciliation path and is never encoded again.
func (m MultitrackJobs) ResumeFullRender(ctx context.Context, j jobs.Job) (jobs.Job, error) {
	if j.Kind != FullRenderKind || j.LeaseToken != "" || j.State != jobs.NeedsReview && j.State != jobs.WaitingSpace && j.State != jobs.Canceled {
		return jobs.Job{}, jobs.ErrConflict
	}
	plan, err := m.fullPlan(ctx, jobs.Request{Kind: j.Kind, Payload: j.Payload})
	if err != nil {
		return jobs.Job{}, err
	}
	release, err := m.Library.Acquire(ctx)
	if err != nil {
		return jobs.Job{}, err
	}
	defer release()
	cp, err := m.Library.Store.GetRenderCheckpoint(ctx, j.ID)
	if errors.Is(err, jobs.ErrNotFound) {
		// Failure before initial checkpoint may be safely requeued only when
		// neither a workspace nor a final artifact/asset can have been written.
		if err = fullRenderNoFinal(ctx, m.Library, j); err != nil {
			return jobs.Job{}, err
		}
		settings, e := m.Library.Store.Resources(ctx)
		if e != nil {
			return jobs.Job{}, e
		}
		profile, e := m.renderProfile(ctx, min(4, settings.Plan().Threads))
		if e != nil {
			return jobs.Job{}, e
		}
		base, e := fullRenderIdentity(plan, profile, "")
		if e != nil {
			return jobs.Job{}, e
		}
		proof, e := m.verifyFullSources(ctx, plan)
		if e != nil {
			return jobs.Job{}, e
		}
		w, e := openFullRenderWorkspace(m.Library, j.ID, base, true)
		if e != nil {
			return jobs.Job{}, e
		}
		defer w.Close()
		d, e := w.root.Open(".")
		if e != nil {
			return jobs.Job{}, e
		}
		entries, e := d.ReadDir(2)
		d.Close()
		if e != nil && !errors.Is(e, io.EOF) {
			return jobs.Job{}, e
		}
		if len(entries) != 1 || entries[0].Name() != fullRenderMarker {
			return jobs.Job{}, jobs.ErrConflict
		}
		frozen, cleanup, e := m.prepareFullChat(ctx, w, plan, true)
		if e != nil {
			return jobs.Job{}, e
		}
		defer cleanup()
		dataID, e := m.Library.Store.DataID(ctx)
		if e != nil {
			return jobs.Job{}, e
		}
		cp = jobs.RenderCheckpoint{Version: 1, DataID: dataID, JobID: j.ID, PinsSHA256: base, EndMS: plan.Document.DurationMS, SectionCount: len(plan.Sections)}
		if e = pinFullFrozenChat(&cp, plan, profile, frozen); e != nil {
			return jobs.Job{}, e
		}
		if e = m.validateFullProject(ctx, plan.Payload); e != nil {
			return jobs.Job{}, e
		}
		if e = m.checkFullSources(ctx, proof); e != nil {
			return jobs.Job{}, e
		}
		return m.Library.Store.ResumeRenderCheckpoint(ctx, j, cp, cp.PlanSHA256, base, true, j.State == jobs.Canceled)
	}
	if err != nil {
		return jobs.Job{}, jobs.ErrConflict
	}
	if cp.SectionCount != len(plan.Sections) || cp.EndMS != plan.Document.DurationMS {
		return jobs.Job{}, jobs.ErrConflict
	}
	// A legacy partial checkpoint is still reproducible: the existing
	// partial-resume path below must match its original plan digest, and the
	// next running lease will bind the proven digest before encoding. A
	// legacy final cannot use that path or claim a later snapshot.
	legacyPartialChat := plan.Payload.Chat != nil && cp.Final == nil && cp.ChatSnapshotSHA256 == "" && cp.RendererProfile == ""
	if !legacyPartialChat {
		if err = verifyFullChatCheckpoint(plan, cp); err != nil {
			return jobs.Job{}, err
		}
	}
	w, err := openFullRenderWorkspace(m.Library, j.ID, cp.PinsSHA256, false)
	if err != nil {
		return jobs.Job{}, err
	}
	defer w.Close()
	for i, r := range cp.Sections {
		if i >= len(plan.Sections) || r.StartMS != plan.Sections[i].StartMS || r.EndMS != plan.Sections[i].EndMS {
			return jobs.Job{}, jobs.ErrConflict
		}
		st, e := w.root.Lstat(r.Filename)
		if e != nil || !st.Mode().IsRegular() || st.Size() != r.Bytes {
			return jobs.Job{}, jobs.ErrConflict
		}
	}
	proof, err := m.verifyFullSources(ctx, plan)
	if err != nil {
		return jobs.Job{}, err
	}
	if _, err = verifyFullSections(ctx, w, cp); err != nil {
		return jobs.Job{}, err
	}
	if cp.Final == nil {
		if err = fullRenderNoFinal(ctx, m.Library, j); err != nil {
			return jobs.Job{}, err
		}
		allowFresh := false
		if len(cp.Sections) == 0 {
			d, e := w.root.Open(".")
			if e != nil {
				return jobs.Job{}, e
			}
			entries, e := d.ReadDir(2)
			d.Close()
			if e != nil && !errors.Is(e, io.EOF) {
				return jobs.Job{}, e
			}
			allowFresh = len(entries) == 1 && entries[0].Name() == fullRenderMarker
			if !allowFresh {
				// Only an exact durable first-encode intent permits a new
				// lease to regenerate an uncommitted first section. All old
				// scratch stays protected and quota-accounted.
				allowFresh = w.verifyFirstIntent(cp) == nil
			}
		}
		settings, e := m.Library.Store.Resources(ctx)
		if e != nil {
			return jobs.Job{}, e
		}
		profile, e := m.renderProfile(ctx, min(4, settings.Plan().Threads))
		if e != nil {
			return jobs.Job{}, e
		}
		base, e := fullRenderIdentity(plan, profile, "")
		if e != nil || base != cp.PinsSHA256 {
			return jobs.Job{}, jobs.ErrConflict
		}
		frozen, cleanup, e := m.prepareFullChat(ctx, w, plan, cp.ChatPlanVersion == jobs.RenderChatSemanticPlanVersion)
		if e != nil {
			return jobs.Job{}, e
		}
		defer cleanup()
		reproduced := jobs.RenderCheckpoint{PinsSHA256: base}
		e = pinFullFrozenChat(&reproduced, plan, profile, frozen)
		if e != nil || reproduced.PlanSHA256 != cp.PlanSHA256 {
			return jobs.Job{}, jobs.ErrConflict
		}
		if e = m.validateFullProject(ctx, plan.Payload); e != nil {
			return jobs.Job{}, e
		}
		if e = m.checkFullSources(ctx, proof); e != nil {
			return jobs.Job{}, e
		}
		return m.Library.Store.ResumeRenderCheckpoint(ctx, j, cp, cp.PlanSHA256, cp.PinsSHA256, allowFresh, j.State == jobs.Canceled)
	}
	if j.State != jobs.NeedsReview || j.CancelRequested {
		return jobs.Job{}, jobs.ErrConflict
	}
	if err = m.validateFullProject(ctx, plan.Payload); err != nil {
		return jobs.Job{}, err
	}
	// Reconciliation is readback, not a new encode. Verify the stage and final
	// and require the exact durable pre-publication quality proof.
	digest, n, err := hashFullRenderFile(ctx, w.root, cp.Final.Filename, cp.Final.Bytes, false)
	if err != nil || n != cp.Final.Bytes || digest != cp.Final.SHA256 {
		return jobs.Job{}, jobs.ErrConflict
	}
	final := j.ID + ".mp4"
	if _, err = m.Library.Root.Lstat(final); errors.Is(err, os.ErrNotExist) {
		current, e := m.Library.Store.Get(ctx, j.ID)
		if e != nil || current.State != j.State || current.Attempts != j.Attempts || !current.UpdatedAt.Equal(j.UpdatedAt) || current.CancelRequested {
			return jobs.Job{}, jobs.ErrConflict
		}
		if e = m.checkFullSources(ctx, proof); e != nil {
			return jobs.Job{}, e
		}
		if e = m.Library.Root.Link(w.name+"/"+cp.Final.Filename, final); e != nil {
			return jobs.Job{}, e
		}
	} else if err != nil {
		return jobs.Job{}, err
	}
	digest, n, err = hashFullRenderFile(ctx, m.Library.Root, final, cp.Final.Bytes, false)
	if err != nil || n != cp.Final.Bytes || digest != cp.Final.SHA256 {
		return jobs.Job{}, jobs.ErrConflict
	}
	a := jobs.Asset{ID: j.ID, Name: fullRenderDisplayName(plan.Payload), Filename: final, Bytes: n, SHA256: digest}
	if current, e := m.Library.Store.Asset(ctx, j.ID); e == nil {
		if current.ID != a.ID || current.Name != a.Name || current.Filename != a.Filename || current.Bytes != a.Bytes || current.SHA256 != a.SHA256 {
			return jobs.Job{}, jobs.ErrConflict
		}
		a = current
	} else if !errors.Is(e, jobs.ErrNotFound) {
		return jobs.Job{}, e
	}
	// Store checks the final proof and exact snapshot, and normalizes the
	// committed asset timestamp if an insert is required.
	result, err := fullRenderResult(plan.Payload, cp, a, len(cp.Sections))
	if err != nil {
		return jobs.Job{}, err
	}
	if err = m.checkFullSources(ctx, proof); err != nil {
		return jobs.Job{}, err
	}
	return m.Library.Store.ReconcileFullRender(ctx, j, cp, a, result)
}

// Cleanup runs only after durable success; never delete unreceipted scratch.
// A short callback budget may defer large files, retaining their evidence.
func (m MultitrackJobs) CleanupFullRender(ctx context.Context, id string) error {
	j, err := m.Library.Store.Get(ctx, id)
	if err != nil {
		return err
	}
	if j.Kind != FullRenderKind || j.State != jobs.Succeeded || j.CancelRequested {
		return nil
	}
	release, err := m.Library.Acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	cp, err := m.Library.Store.GetRenderCheckpoint(ctx, id)
	if err != nil || cp.Final == nil {
		return jobs.ErrConflict
	}
	var result struct {
		Asset              jobs.Asset      `json:"asset"`
		Quality            json.RawMessage `json:"quality"`
		ChatSnapshotSHA256 string          `json:"chat_snapshot_sha256"`
		CoverageComplete   *bool           `json:"coverage_complete"`
		ChatPlanVersion    int             `json:"chat_plan_version"`
	}
	if !uniqueCleanupJSON(j.Result) || json.Unmarshal(j.Result, &result) != nil || result.Asset.ID != id || result.Asset.Bytes != cp.Final.Bytes || result.Asset.SHA256 != cp.Final.SHA256 || !bytes.Equal(result.Quality, cp.Final.Report) {
		return jobs.ErrConflict
	}
	if cp.ChatSnapshotSHA256 != "" && (result.ChatSnapshotSHA256 != cp.ChatSnapshotSHA256 || result.CoverageComplete == nil || *result.CoverageComplete || result.ChatPlanVersion != cp.ChatPlanVersion) {
		return jobs.ErrConflict
	}
	a, err := m.Library.Store.Asset(ctx, id)
	if err != nil || a.Bytes != cp.Final.Bytes || a.SHA256 != cp.Final.SHA256 || a.Filename != id+".mp4" {
		return jobs.ErrConflict
	}
	if err = m.Library.VerifyIntegrity(ctx, id); err != nil {
		return err
	}
	w, err := openFullRenderWorkspace(m.Library, id, cp.PinsSHA256, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer w.Close()
	// Exact committed receipts only. On partial cleanup, missing known sections
	// are acceptable only after the final registered asset was reverified.
	for _, r := range cp.Sections {
		st, e := w.root.Lstat(r.Filename)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			return e
		}
		digest, n, e := hashFullRenderFile(ctx, w.root, r.Filename, r.Bytes, false)
		if e != nil || digest != r.SHA256 || n != r.Bytes {
			return jobs.ErrConflict
		}
		if e = gcUnlink(w.root, w.path, r.Filename, st); e != nil {
			return e
		}
	}
	if st, e := w.root.Lstat(cp.Final.Filename); e == nil {
		final, ee := m.Library.Root.Lstat(id + ".mp4")
		if ee != nil || !os.SameFile(st, final) || !st.Mode().IsRegular() || st.Size() != cp.Final.Bytes {
			return jobs.ErrConflict
		}
		// The staged path is an exact hardlink to the already verified final.
		if e = w.root.Remove(cp.Final.Filename); e != nil {
			return e
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return e
	}
	// Keep the small workspace marker and SQLite receipt as durable evidence.
	// Unknown leftovers are protected, not recursively removed.
	return nil
}

// Retry only post-commit cleanup for canonical workspaces on startup. No job
// is requeued; unknown/incomplete files and all non-success jobs are retained.
func (m MultitrackJobs) SweepCompletedFullRenders(ctx context.Context) error {
	d, e := m.Library.Root.Open(".")
	if e != nil {
		return e
	}
	defer d.Close()
	scanned, candidates := 0, 0
	var incomplete bool
	for scanned < 10000 && candidates < 32 {
		if e = ctx.Err(); e != nil {
			return e
		}
		entries, readErr := d.ReadDir(128)
		for _, entry := range entries {
			scanned++
			if !entry.IsDir() || !strings.HasSuffix(entry.Name(), fullRenderWorkSuffix) {
				continue
			}
			id := strings.TrimSuffix(entry.Name(), fullRenderWorkSuffix)
			if !validProxyID(id) {
				continue
			}
			j, err := m.Library.Store.Get(ctx, id)
			if err != nil || j.Kind != FullRenderKind || j.State != jobs.Succeeded || j.CancelRequested {
				continue
			}
			cp, err := m.Library.Store.GetRenderCheckpoint(ctx, id)
			if err != nil || cp.Final == nil {
				continue
			}
			// Skip already-clean workspaces without rehashing the large final.
			st, err := m.Library.Root.Lstat(entry.Name() + "/" + cp.Final.Filename)
			pending := err == nil && st.Mode().IsRegular()
			if !pending {
				for _, r := range cp.Sections {
					if _, err = m.Library.Root.Lstat(entry.Name() + "/" + r.Filename); err == nil {
						pending = true
						break
					}
				}
			}
			if !pending {
				continue
			}
			candidates++
			itemCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err = m.CleanupFullRender(itemCtx, id)
			cancel()
			if err != nil {
				incomplete = true
			}
			if candidates >= 32 || scanned >= 10000 {
				break
			}
		}
		if errors.Is(readErr, io.EOF) {
			if incomplete {
				return jobs.ErrConflict
			}
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
	return jobs.ErrConflict
}
