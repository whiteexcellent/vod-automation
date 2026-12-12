package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/chatrender"
	"github.com/whiteexcellent/vod-automation/internal/composition"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

const multitrackProjectKind = "multitrack-v2"
const multitrackLongProjectKind = "multitrack-v3"
const multitrackPreviewMS = 30000
const multitrackPreviewBytes = 64 << 20

type MultitrackJobs struct {
	Library         *assets.Library
	Chat            *chat.Store
	FFmpeg, FFprobe string
	ChatAvailable   bool
}

type multitrackPayload struct {
	Document     json.RawMessage   `json:"document"`
	Name         string            `json:"name,omitempty"`
	Chat         *ChatLayerRequest `json:"chat,omitempty"`
	RangeStartMS *int64            `json:"range_start_ms,omitempty"`
	RangeEndMS   *int64            `json:"range_end_ms,omitempty"`
}
type multitrackProject struct {
	Kind     string            `json:"kind"`
	Document json.RawMessage   `json:"document"`
	Chat     *ChatLayerRequest `json:"chat,omitempty"`
}

func validateMultitrackChat(d composition.MultitrackDocument, p *ChatLayerRequest) error {
	if p == nil {
		return nil
	}
	if !validChatLayerChannel(p.Channel) || p.Mapping.Validate() != nil || p.Template.Validate() != nil || p.Filter.Validate() != nil ||
		p.Mapping.TimelineDurationMS != d.DurationMS || p.Template.CanvasWidth != d.Canvas.Width || p.Template.CanvasHeight != d.Canvas.Height {
		return jobs.ErrInvalid
	}
	if p.Graphics != nil && (d.Version != composition.MultitrackLongVersion || p.Graphics.ValidateForTemplate(p.Template) != nil) {
		return jobs.ErrInvalid
	}
	return nil
}

func validChatLayerChannel(s string) bool {
	if len(s) < 1 || len(s) > 25 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// Keep legacy document formats untouched. New documents are validated on
// every save, while missing media references remain editable/recoverable.
func validateVersionedProject(raw json.RawMessage) error {
	var tag struct {
		Kind string `json:"kind"`
	}
	if json.Unmarshal(raw, &tag) != nil {
		return jobs.ErrInvalid
	}
	if !strings.HasPrefix(tag.Kind, "multitrack-") {
		return nil
	}
	var p multitrackProject
	if (tag.Kind != multitrackProjectKind && tag.Kind != multitrackLongProjectKind) || !uniqueCleanupJSON(raw) || strictJSON(raw, &p) != nil {
		return jobs.ErrInvalid
	}
	d, err := composition.DecodeMultitrack(bytes.NewReader(p.Document))
	if err != nil || (p.Kind == multitrackProjectKind && d.Version != composition.MultitrackVersion) || (p.Kind == multitrackLongProjectKind && d.Version != composition.MultitrackLongVersion) {
		return jobs.ErrInvalid
	}
	return validateMultitrackChat(d, p.Chat)
}

// A long document is an editable plan, not permission to run an unbounded
// encoder. Select one exact range; planning validates its active graph budget.
func multitrackJobRange(p multitrackPayload, d composition.MultitrackDocument, kind string) (composition.MultitrackRangePlan, error) {
	if (p.RangeStartMS == nil) != (p.RangeEndMS == nil) {
		return composition.MultitrackRangePlan{}, jobs.ErrInvalid
	}
	start, end := int64(0), d.DurationMS
	if p.RangeStartMS != nil {
		start, end = *p.RangeStartMS, *p.RangeEndMS
	}
	if kind == "multitrack_preview" && end-start > multitrackPreviewMS {
		return composition.MultitrackRangePlan{}, jobs.ErrInvalid
	}
	plan, err := composition.PlanMultitrackRange(d, start, end)
	if err != nil {
		return composition.MultitrackRangePlan{}, jobs.ErrInvalid
	}
	if p.Chat != nil && (p.RangeStartMS != nil || d.Version == composition.MultitrackLongVersion) && chatrender.ValidateFrameWindow(chatrender.Window{StartMS: start, EndMS: end}, d.DurationMS, d.FPS) != nil {
		return composition.MultitrackRangePlan{}, jobs.ErrInvalid
	}
	return plan, nil
}

func (m MultitrackJobs) parse(ctx context.Context, r jobs.Request) (multitrackPayload, composition.MultitrackDocument, map[string]jobs.Asset, error) {
	var p multitrackPayload
	var d composition.MultitrackDocument
	if m.Library == nil || r.Kind != "multitrack_export" && r.Kind != "multitrack_preview" ||
		!uniqueCleanupJSON(r.Payload) || strictJSON(r.Payload, &p) != nil || len(p.Name) > 180 {
		return p, d, nil, jobs.ErrInvalid
	}
	d, err := composition.DecodeMultitrack(bytes.NewReader(p.Document))
	if err != nil {
		return p, d, nil, jobs.ErrInvalid
	}
	if validateMultitrackChat(d, p.Chat) != nil || p.Chat != nil && (m.Chat == nil || !m.ChatAvailable) {
		return p, d, nil, jobs.ErrInvalid
	}
	plan, err := multitrackJobRange(p, d, r.Kind)
	if err != nil {
		return p, d, nil, err
	}
	catalog := make(map[string]jobs.Asset)
	for _, ref := range plan.References {
		a, ok := catalog[ref.AssetID]
		if !ok {
			a, err = finalMediaAsset(ctx, m.Library.Store, ref.AssetID)
			if err != nil {
				return p, d, nil, err
			}
			catalog[ref.AssetID] = a
		}
		if !strings.HasPrefix(assets.MediaType(a.Name), ref.Kind+"/") {
			return p, d, nil, jobs.ErrInvalid
		}
	}
	if err = m.addGraphicCatalog(ctx, p.Chat, catalog); err != nil {
		return p, d, nil, err
	}
	return p, d, catalog, nil
}

// Graphics are exact local assets, not provider URLs. Include them in the
// same media identity and pre-publication integrity guards as timeline inputs.
func (m MultitrackJobs) addGraphicCatalog(ctx context.Context, req *ChatLayerRequest, catalog map[string]jobs.Asset) error {
	if req == nil || req.Graphics == nil {
		return nil
	}
	for _, mapping := range req.Graphics.Mappings {
		a, err := finalMediaAsset(ctx, m.Library.Store, mapping.AssetID)
		if err != nil {
			return err
		}
		ext := strings.ToLower(filepath.Ext(a.Filename))
		if a.SHA256 != mapping.SHA256 || a.Bytes < 1 || a.Bytes > MaxChatGraphicAssetBytes || (ext != ".png" && ext != ".jpg" && ext != ".jpeg") {
			return jobs.ErrConflict
		}
		catalog[a.ID] = a
	}
	return nil
}

func (m MultitrackJobs) Validate(ctx context.Context, r jobs.Request) error {
	_, _, _, err := m.parse(ctx, r)
	return err
}

func (m MultitrackJobs) Render(ctx context.Context, j jobs.Job, progress func(int) error) jobs.Outcome {
	p, d, catalog, err := m.parse(ctx, jobs.Request{Kind: j.Kind, Payload: j.Payload})
	if err != nil {
		return jobs.Outcome{State: jobs.Failed, Message: "Invalid timeline or missing catalog media. Project and source files are unchanged."}
	}
	plan, err := multitrackJobRange(p, d, j.Kind)
	if err != nil {
		return fail(err)
	}
	ranged := p.RangeStartMS != nil || d.Version == composition.MultitrackLongVersion
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	release, err := m.Library.Acquire(ctx)
	if err != nil {
		return fail(err)
	}
	defer release()
	if err = m.Library.Store.CheckLeaseChecked(ctx, j); err != nil {
		return fail(err)
	}
	final := j.ID + ".mp4"
	artifactExists := func() bool { _, e := m.Library.Root.Lstat(final); return !errors.Is(e, os.ErrNotExist) }
	_, registeredErr := m.Library.Store.Asset(ctx, j.ID)
	if artifactExists() || len(j.Result) != 0 || !errors.Is(registeredErr, jobs.ErrNotFound) {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Existing or uncertain render artifact; inspect before retrying."}
	}
	settings, err := m.Library.Store.Resources(ctx)
	if err != nil {
		return fail(err)
	}
	free, err := m.Library.FreeBytes()
	if err != nil {
		return fail(err)
	}
	reserve := uint64(m.Library.Reserve)
	if p.Chat != nil {
		reserve += uint64(MaxPreparedChatLayerBytes)
		if p.Chat.Graphics != nil {
			reserve += uint64(MaxChatRenderTotalBytes)
		}
	}
	if free <= reserve || free-reserve < 1<<20 {
		return jobs.Outcome{State: jobs.WaitingSpace, Message: "Not enough render space."}
	}
	limit := int64(min(free-reserve, uint64(m.Library.MaxBytes), uint64(composition.MaxMultitrackOutputBytes)))
	if j.Kind == "multitrack_preview" {
		limit = min(limit, int64(multitrackPreviewBytes))
	}
	renderCtx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var graphics *PreparedChatRenderWindow
	if p.Chat != nil && p.Chat.Graphics != nil {
		dir, e := os.MkdirTemp(m.Library.Path, ".vod-chat-range-")
		if e != nil {
			return fail(e)
		}
		defer os.Remove(dir)
		prepared, e := PrepareChatRenderWindowWithGraphics(renderCtx, m.Chat, m.Library, m.FFmpeg, m.FFprobe, dir, *p.Chat, chatrender.Window{StartMS: plan.StartMS, EndMS: plan.EndMS}, d.FPS, MaxChatRenderTotalBytes)
		if e != nil {
			return fail(e)
		}
		graphics = &prepared
		defer graphics.Cleanup()
		if e = VerifyFrozenChatRenderSection(graphics.ASSPath, graphics.Identity); e != nil {
			return fail(e)
		}
		if e = VerifyFrozenChatGraphicsSection(graphics.GraphicsPath, graphics.Identity); e != nil {
			return fail(e)
		}
	}
	updates := make(chan composition.Progress, 8)
	progressDone := make(chan struct{})
	go func() {
		defer close(progressDone)
		last := 0
		for u := range updates {
			v := 5
			if u.ExpectedSeconds > 0 {
				v = min(95, 5+int(90*u.ProcessedSeconds/u.ExpectedSeconds))
			}
			if v >= last+5 {
				if e := progress(v); e != nil {
					stop(e)
				}
				last = v
			}
		}
	}()
	diskStop := make(chan struct{})
	diskDone := make(chan struct{})
	go func() {
		defer close(diskDone)
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-diskStop:
				return
			case <-renderCtx.Done():
				return
			case <-ticker.C:
				now, e := m.Library.FreeBytes()
				if e != nil || now < uint64(m.Library.Reserve) {
					stop(assets.ErrSpace)
					return
				}
			}
		}
	}()
	verify := func(c context.Context, id string) (string, error) {
		want, ok := catalog[id]
		if !ok {
			return "", jobs.ErrInvalid
		}
		current, e := finalMediaAsset(c, m.Library.Store, id)
		if e != nil || current.ID != want.ID || current.Filename != want.Filename || current.Bytes != want.Bytes || current.SHA256 != want.SHA256 {
			return "", jobs.ErrConflict
		}
		if e = m.Library.VerifyIntegrity(c, id); e != nil {
			return "", e
		}
		return m.Library.LocalPath(c, id)
	}
	paths := make(map[string]string)
	resolve := func(c context.Context, id string) (string, error) {
		if path, ok := paths[id]; ok {
			return path, nil
		}
		path, e := verify(c, id)
		if e == nil {
			paths[id] = path
		}
		return path, e
	}
	var chatStats chatrender.Stats
	var chatRange ChatRangeResult
	var chatDigest string
	var chatFingerprint chat.ArchiveFingerprint
	opts := composition.MultitrackRenderOptions{BeforePublish: func(c context.Context) error {
		for id := range catalog {
			if _, e := verify(c, id); e != nil {
				return e
			}
		}
		if graphics != nil {
			if e := VerifyFrozenChatGraphicsSection(graphics.GraphicsPath, graphics.Identity); e != nil {
				return e
			}
			if e := VerifyChatRenderWindowWithGraphics(c, m.Chat, m.Library, *p.Chat, graphics.Manifest); e != nil {
				return e
			}
		} else if p.Chat != nil {
			if e := verifyMappedChatFingerprint(c, m.Chat, *p.Chat, chatFingerprint); e != nil {
				return e
			}
		}
		free, e := m.Library.FreeBytes()
		if e != nil || free < uint64(m.Library.Reserve) {
			return assets.ErrSpace
		}
		return m.Library.Store.CheckLeaseChecked(c, j)
	}}
	if graphics != nil {
		opts.GraphicsPath = graphics.GraphicsPath
		opts.WriteASS = func(c context.Context, w io.Writer) error {
			return writeFrozenChatASS(c, w, PreparedChatRenderSection{Path: graphics.ASSPath, Identity: graphics.Identity})
		}
	} else if p.Chat != nil {
		opts.WriteASS = func(c context.Context, w io.Writer) error {
			if ranged {
				var e error
				chatRange, e = WriteChatRenderRange(c, m.Chat, w, *p.Chat, chatrender.Window{StartMS: plan.StartMS, EndMS: plan.EndMS}, d.FPS, MaxPreparedChatLayerBytes)
				chatFingerprint = chatRange.archiveFingerprint
				return e
			}
			var e error
			chatStats, chatDigest, chatFingerprint, e = writeMappedChatWithFingerprint(c, m.Chat, w, *p.Chat)
			return e
		}
	}
	engine, err := composition.New(composition.Config{FFmpeg: m.FFmpeg, FFprobe: m.FFprobe, Threads: min(4, settings.Plan().Threads), MaxOutputBytes: limit, Timeout: 30 * time.Minute, Progress: updates})
	var report composition.Report
	if err == nil {
		if ranged {
			report, err = engine.RenderMultitrackRangeWithOptions(renderCtx, d, plan.StartMS, plan.EndMS, resolve, filepath.Join(m.Library.Path, final), opts)
		} else {
			report, err = engine.RenderMultitrackWithOptions(renderCtx, d, resolve, filepath.Join(m.Library.Path, final), opts)
		}
	}
	close(updates)
	<-progressDone
	close(diskStop)
	<-diskDone
	if err != nil {
		if artifactExists() {
			return jobs.Outcome{State: jobs.NeedsReview, Message: "Render publication is uncertain; preserve the artifact for review."}
		}
		if errors.Is(err, assets.ErrSpace) || errors.Is(context.Cause(renderCtx), assets.ErrSpace) {
			return jobs.Outcome{State: jobs.WaitingSpace, Message: "Render stopped at storage reserve."}
		}
		if errors.Is(err, composition.ErrOutputLimit) {
			if j.Kind == "multitrack_preview" {
				return jobs.Outcome{State: jobs.Failed, Message: "Preview exceeds 64 MiB or local output limit; shorten the timeline."}
			}
			return jobs.Outcome{State: jobs.Failed, Message: "Multitrack output exceeded its byte limit; shorten the timeline or adjust local limits."}
		}
		if errors.Is(err, context.Canceled) || errors.Is(context.Cause(renderCtx), jobs.ErrCancelRequested) {
			return jobs.Outcome{State: jobs.Canceled, Message: "Render interrupted before publication."}
		}
		if errors.Is(err, ErrChatSnapshotChanged) {
			return jobs.Outcome{State: jobs.Failed, Message: "Mapped chat archive changed during rendering; render the current archive again. No output was published."}
		}
		return jobs.Outcome{State: jobs.Failed, Message: "Multitrack render rejected or failed. Check source integrity, time ranges and supported layer/codec limits."}
	}
	name := strings.TrimSpace(p.Name)
	if name == "" {
		name = "Multitrack " + j.ID[:8]
	}
	if j.Kind == "multitrack_preview" {
		name = "Timeline preview " + j.ID[:8]
	}
	if !strings.HasSuffix(strings.ToLower(name), ".mp4") {
		name += ".mp4"
	}
	a, err := m.Library.RegisterRenderedForJob(ctx, j, name, "")
	if err != nil {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Render published but lease-bound registration failed; inspect the output."}
	}
	for i := range report.Inputs {
		report.Inputs[i].Info.Path = ""
	}
	report.Output.Path = ""
	result := map[string]any{"asset": a, "quality": report, "preview": j.Kind == "multitrack_preview"}
	if ranged {
		result["range_start_ms"] = plan.StartMS
		result["range_end_ms"] = plan.EndMS
	}
	if p.Chat != nil {
		if graphics != nil {
			result["chat_graphics"] = graphics.Manifest
		} else if ranged {
			result["chat_range"] = chatRange
		} else {
			result["chat"] = chatStats
			result["chat_sha256"] = chatDigest
		}
		result["coverage_complete"] = false
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Render registered but result could not be persisted."}
	}
	return jobs.Outcome{State: jobs.Succeeded, Result: raw}
}
