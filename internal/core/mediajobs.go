package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/chatrender"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

type MediaJobs struct {
	Library *assets.Library
	Engine  *media.Service
	Chat    *chat.Store
}
type probePayload struct {
	AssetID string `json:"asset_id"`
}
type segmentPayload struct {
	AssetID string `json:"asset_id"`
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
}
type exportPayload struct {
	Segments []segmentPayload `json:"segments"`
	Mode     string           `json:"mode"`
	Name     string           `json:"name"`
}

type overlayPayload struct {
	AssetID  string               `json:"asset_id"`
	Channel  string               `json:"channel"`
	Start    time.Time            `json:"start"`
	End      time.Time            `json:"end"`
	Template *chatrender.Template `json:"template,omitempty"`
	Name     string               `json:"name,omitempty"`
}

func (m MediaJobs) validateOverlay(ctx context.Context, p overlayPayload) error {
	if m.Chat == nil || p.AssetID == "" || p.Start.IsZero() || p.End.Sub(p.Start) < 10*time.Millisecond || p.End.Sub(p.Start) > 99*time.Hour || len(p.Name) > 180 || len(p.Channel) < 1 || len(p.Channel) > 25 {
		return jobs.ErrInvalid
	}
	for _, c := range p.Channel {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return jobs.ErrInvalid
		}
	}
	if p.Template != nil && p.Template.Validate() != nil {
		return jobs.ErrInvalid
	}
	_, err := m.Library.Store.Asset(ctx, p.AssetID)
	return err
}

func (m MediaJobs) Validate(ctx context.Context, r jobs.Request) error {
	switch r.Kind {
	case "media_hls_download":
		var p downloadPayload
		if strictJSON(r.Payload, &p) != nil {
			return jobs.ErrInvalid
		}
		return validateHLSDownload(p)
	case "chat_overlay":
		var p overlayPayload
		if strictJSON(r.Payload, &p) != nil {
			return jobs.ErrInvalid
		}
		return m.validateOverlay(ctx, p)
	case "media_download":
		var p downloadPayload
		if strictJSON(r.Payload, &p) != nil {
			return jobs.ErrInvalid
		}
		return validateDownload(p)
	case "media_probe":
		var p probePayload
		if err := strictJSON(r.Payload, &p); err != nil || p.AssetID == "" {
			return jobs.ErrInvalid
		}
		_, err := m.Library.Store.Asset(ctx, p.AssetID)
		return err
	case "media_export":
		var p exportPayload
		if err := strictJSON(r.Payload, &p); err != nil {
			return jobs.ErrInvalid
		}
		if len(p.Segments) < 1 || len(p.Segments) > 32 || len(p.Name) > 180 {
			return jobs.ErrInvalid
		}
		switch p.Mode {
		case "", "auto", "copy", "encode":
		default:
			return jobs.ErrInvalid
		}
		for _, s := range p.Segments {
			if s.AssetID == "" || s.StartMS < 0 || s.EndMS < 0 || s.StartMS > 7*24*60*60*1000 || s.EndMS > 7*24*60*60*1000 || (s.EndMS > 0 && s.EndMS <= s.StartMS) {
				return jobs.ErrInvalid
			}
			if _, err := m.Library.Store.Asset(ctx, s.AssetID); err != nil {
				return err
			}
		}
		return nil
	default:
		return jobs.ErrInvalid
	}
}

func (m MediaJobs) Handlers() map[string]jobs.Handler {
	return map[string]jobs.Handler{"media_probe": m.probe, "media_export": m.export, "media_download": m.download, "media_hls_download": m.download}
}
func (m MediaJobs) probe(ctx context.Context, j jobs.Job, progress func(int) error) jobs.Outcome {
	var p probePayload
	if err := strictJSON(j.Payload, &p); err != nil {
		return fail(err)
	}
	release, err := m.Library.Acquire(ctx)
	if err != nil {
		return fail(err)
	}
	defer release()
	if err := m.Library.VerifyIntegrity(ctx, p.AssetID); err != nil {
		return fail(err)
	}
	path, err := m.Library.LocalPath(ctx, p.AssetID)
	if err != nil {
		return fail(err)
	}
	info, err := m.Engine.Probe(ctx, path)
	if err != nil {
		return fail(err)
	}
	info.Path = ""
	result, err := json.Marshal(info)
	if err != nil {
		return fail(err)
	}
	return jobs.Outcome{State: jobs.Succeeded, Result: result}
}
func (m MediaJobs) export(ctx context.Context, j jobs.Job, progress func(int) error) jobs.Outcome {
	var p exportPayload
	if err := strictJSON(j.Payload, &p); err != nil {
		return fail(err)
	}
	return m.exportMedia(ctx, j, p, nil, progress)
}

func (m MediaJobs) Overlay(ctx context.Context, j jobs.Job, progress func(int) error) jobs.Outcome {
	var p overlayPayload
	if err := strictJSON(j.Payload, &p); err != nil {
		return fail(err)
	}
	if err := m.validateOverlay(ctx, p); err != nil {
		return fail(err)
	}
	return m.exportMedia(ctx, j, exportPayload{Segments: []segmentPayload{{AssetID: p.AssetID}}, Mode: "encode", Name: p.Name}, &p, progress)
}

func (m MediaJobs) exportMedia(ctx context.Context, j jobs.Job, p exportPayload, overlay *overlayPayload, progress func(int) error) jobs.Outcome {
	settings, err := m.Library.Store.Resources(ctx)
	if err != nil {
		return fail(err)
	}
	release, err := m.Library.Acquire(ctx)
	if err != nil {
		return fail(err)
	}
	defer release()
	var total uint64
	segments := make([]media.Segment, 0, len(p.Segments))
	verified := make(map[string]string, len(p.Segments))
	for _, s := range p.Segments {
		a, err := m.Library.Store.Asset(ctx, s.AssetID)
		if err != nil {
			return fail(err)
		}
		if uint64(a.Bytes) > ^uint64(0)-total {
			return fail(jobs.ErrInvalid)
		}
		total += uint64(a.Bytes)
		path, ok := verified[s.AssetID]
		if !ok {
			// The same immutable original may be used by multiple timeline clips.
			// Verify it once per export rather than rehashing the entire VOD per clip.
			if err := m.Library.VerifyIntegrity(ctx, s.AssetID); err != nil {
				return fail(err)
			}
			path, err = m.Library.LocalPath(ctx, s.AssetID)
			if err != nil {
				return fail(err)
			}
			verified[s.AssetID] = path
		}
		segments = append(segments, media.Segment{Input: path, Start: time.Duration(s.StartMS) * time.Millisecond, End: time.Duration(s.EndMS) * time.Millisecond})
	}
	free, err := m.Library.FreeBytes()
	if err != nil {
		return fail(err)
	}
	reserve := uint64(m.Library.Reserve)
	if free < reserve || total > free-reserve {
		return jobs.Outcome{State: jobs.WaitingSpace, Message: "Not enough free disk space for export and reserve."}
	}
	if err = progress(5); err != nil {
		return fail(err)
	}
	// Watch the actual filesystem reserve while an encoder runs. This is a
	// guard, not a hard byte quota; encoding may expand the source media.
	exportCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := make(chan struct{})
	done := make(chan bool, 1)
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				done <- false
				return
			case <-exportCtx.Done():
				done <- false
				return
			case <-t.C:
				free, e := m.Library.FreeBytes()
				if e != nil || free < reserve {
					cancel()
					done <- true
					return
				}
			}
		}
	}()
	mode := media.Mode(p.Mode)
	if mode == "" {
		mode = media.ModeAuto
	}
	maxOutput := int64(min(free-reserve, uint64(math.MaxInt64)))
	var overlayWriter func(context.Context, io.Writer) error
	var stats chatrender.Stats
	if overlay != nil {
		// Budget the ASS file separately from the final media.
		maxOutput -= min(maxOutput/8, int64(256<<20))
		if maxOutput <= 0 {
			close(stop)
			<-done
			return jobs.Outcome{State: jobs.WaitingSpace, Message: "Insufficient space for chat render."}
		}
		overlayWriter = func(c context.Context, w io.Writer) error {
			info, e := m.Engine.Probe(c, segments[0].Input)
			if e != nil {
				return e
			}
			v, ok := info.Video()
			if !ok || info.DurationSeconds <= 0 || info.DurationSeconds > 99*3600 {
				return jobs.ErrInvalid
			}
			t := chatrender.DefaultTemplate(v.Width, v.Height)
			if overlay.Template != nil {
				t = *overlay.Template
			}
			if t.CanvasWidth != v.Width || t.CanvasHeight != v.Height || t.Validate() != nil {
				return errors.New("chat template must match source video dimensions")
			}
			end := overlay.Start.Add(time.Duration(info.DurationSeconds * float64(time.Second)))
			if overlay.End.Before(end) {
				end = overlay.End
			}
			stats, e = chatrender.Render(c, w, m.Chat, overlay.Channel, overlay.Start, end, t)
			return e
		}
	}
	updates := make(chan media.Progress, 8)
	progressDone := make(chan struct{})
	go func() {
		defer close(progressDone)
		last := 5
		for u := range updates {
			p := 5 + int(90*u.Fraction)
			if p > 95 {
				p = 95
			}
			if p >= last+5 {
				if progress(p) != nil {
					cancel()
				}
				last = p
			}
		}
	}()
	report, err := m.Engine.Export(exportCtx, media.ExportRequest{Segments: segments, Output: filepath.Join(m.Library.Path, j.ID+".mp4"), Mode: mode, MaxOutputBytes: maxOutput, Progress: updates, Overlay: overlayWriter, Threads: settings.Plan().Threads})
	close(updates)
	<-progressDone
	close(stop)
	low := <-done
	if err != nil {
		if low || errors.Is(err, media.ErrOutputLimit) {
			return jobs.Outcome{State: jobs.WaitingSpace, Message: "Export stopped at disk reserve."}
		}
		return fail(err)
	}
	// Once a file has been published, an interrupted registration must be
	// reconciled by a human rather than generating another output.
	name := strings.TrimSpace(p.Name)
	if name == "" {
		name = "Export " + j.ID[:8] + ".mp4"
	} else if !strings.HasSuffix(strings.ToLower(name), ".mp4") {
		name += ".mp4"
	}
	a, err := m.Library.RegisterExport(ctx, j.ID, name)
	if err != nil {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Export file published but metadata registration failed; inspect the job output."}
	}
	for i := range report.Inputs {
		report.Inputs[i].Path = ""
	}
	report.Output.Path = ""
	resultMap := map[string]any{"asset": a, "quality": report}
	if overlay != nil {
		resultMap["chat"] = stats
		resultMap["coverage_complete"] = false
	}
	result, err := json.Marshal(resultMap)
	if err != nil {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Export registered but report serialization failed."}
	}
	return jobs.Outcome{State: jobs.Succeeded, Result: result}
}
func fail(err error) jobs.Outcome {
	if errors.Is(err, context.Canceled) {
		return jobs.Outcome{State: jobs.Canceled, Message: "Operation canceled."}
	}
	return jobs.Outcome{State: jobs.Failed, Message: fmt.Sprint(err)}
}
