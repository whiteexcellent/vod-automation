package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/composition"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

type CompositionJobs struct {
	Library         *assets.Library
	FFmpeg, FFprobe string
	Caps            composition.Capabilities
}
type compositionPayload struct {
	Document json.RawMessage `json:"document"`
	Name     string          `json:"name,omitempty"`
}

func (c CompositionJobs) parse(ctx context.Context, raw json.RawMessage) (compositionPayload, composition.Document, error) {
	var p compositionPayload
	var doc composition.Document
	if strictJSON(raw, &p) != nil || len(p.Name) > 180 {
		return p, doc, jobs.ErrInvalid
	}
	d, err := composition.Decode(bytes.NewReader(p.Document))
	if err != nil {
		return p, doc, jobs.ErrInvalid
	}
	check := func(id, prefix string) error {
		a, e := finalMediaAsset(ctx, c.Library.Store, id)
		if e != nil {
			return e
		}
		if !strings.HasPrefix(assets.MediaType(a.Name), prefix) {
			return jobs.ErrInvalid
		}
		return nil
	}
	clips := d.TimelineClips()
	if len(clips) > 1 && !c.Caps.MultiClip {
		return p, doc, jobs.ErrInvalid
	}
	checked := make(map[string]bool)
	for _, clip := range clips {
		if checked[clip.AssetID] {
			continue
		}
		if err = check(clip.AssetID, "video/"); err != nil {
			return p, doc, err
		}
		checked[clip.AssetID] = true
	}
	for _, l := range d.Layers {
		if l.Kind == "text" && !c.Caps.Text {
			return p, doc, jobs.ErrInvalid
		}
		if l.Kind == "image" {
			if !c.Caps.Image {
				return p, doc, jobs.ErrInvalid
			}
			if err = check(l.AssetID, "image/"); err != nil {
				return p, doc, err
			}
		}
	}
	if d.Soundtrack != nil {
		if !c.Caps.Soundtrack || !c.Caps.AAC {
			return p, doc, jobs.ErrInvalid
		}
		if err = check(d.Soundtrack.AssetID, "audio/"); err != nil {
			return p, doc, err
		}
	}
	return p, d, nil
}
func (c CompositionJobs) Validate(ctx context.Context, r jobs.Request) error {
	_, _, err := c.parse(ctx, r.Payload)
	return err
}
func (c CompositionJobs) Render(ctx context.Context, j jobs.Job, progress func(int) error) jobs.Outcome {
	p, d, err := c.parse(ctx, j.Payload)
	if err != nil {
		return fail(err)
	}
	settings, err := c.Library.Store.Resources(ctx)
	if err != nil {
		return fail(err)
	}
	release, err := c.Library.Acquire(ctx)
	if err != nil {
		return fail(err)
	}
	defer release()
	free, err := c.Library.FreeBytes()
	if err != nil {
		return fail(err)
	}
	reserve := uint64(c.Library.Reserve)
	if free <= reserve || free-reserve < 1<<20 {
		return jobs.Outcome{State: jobs.WaitingSpace, Message: "Insufficient render space."}
	}
	limit := int64(min(free-reserve, uint64(c.Library.MaxBytes), uint64(128<<30)))
	renderCtx, cancel := context.WithCancel(ctx)
	defer cancel()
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
				if progress(v) != nil {
					cancel()
				}
				last = v
			}
		}
	}()
	stop := make(chan struct{})
	diskDone := make(chan bool, 1)
	go func() {
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				diskDone <- false
				return
			case <-renderCtx.Done():
				diskDone <- false
				return
			case <-ticker.C:
				free, e := c.Library.FreeBytes()
				if e != nil || free < reserve {
					cancel()
					diskDone <- true
					return
				}
			}
		}
	}()
	engine, err := composition.New(composition.Config{FFmpeg: c.FFmpeg, FFprobe: c.FFprobe, Threads: min(4, settings.Plan().Threads), MaxOutputBytes: limit, Progress: updates})
	var report composition.Report
	if err == nil {
		report, err = engine.Render(renderCtx, d, func(ctx context.Context, id string) (string, error) {
			if _, e := finalMediaAsset(ctx, c.Library.Store, id); e != nil {
				return "", e
			}
			if e := c.Library.VerifyIntegrity(ctx, id); e != nil {
				return "", e
			}
			return c.Library.LocalPath(ctx, id)
		}, filepath.Join(c.Library.Path, j.ID+".mp4"))
	}
	close(updates)
	<-progressDone
	close(stop)
	low := <-diskDone
	if err != nil {
		if low || errors.Is(err, composition.ErrOutputLimit) && limit < int64(c.Library.MaxBytes) {
			return jobs.Outcome{State: jobs.WaitingSpace, Message: "Composition reached storage reserve or output limit."}
		}
		return fail(err)
	}
	name := strings.TrimSpace(p.Name)
	if name == "" {
		name = "Composition " + j.ID[:8] + ".mp4"
	} else if !strings.HasSuffix(strings.ToLower(name), ".mp4") {
		name += ".mp4"
	}
	asset, err := c.Library.RegisterRenderedForJob(ctx, j, name, "")
	if err != nil {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Composition published but registration failed; inspect the output."}
	}
	for i := range report.Inputs {
		report.Inputs[i].Info.Path = ""
	}
	report.Output.Path = ""
	result, err := json.Marshal(map[string]any{"asset": asset, "quality": report})
	if err != nil {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Composition registered but report failed."}
	}
	return jobs.Outcome{State: jobs.Succeeded, Result: result}
}
