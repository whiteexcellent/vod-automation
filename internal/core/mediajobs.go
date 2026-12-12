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
	Segments        []segmentPayload      `json:"segments"`
	Mode            string                `json:"mode"`
	Name            string                `json:"name"`
	HardwareEncoder media.HardwareEncoder `json:"hardware_encoder,omitempty"`
}

type exportSourceProof struct {
	AssetID string `json:"asset_id"`
	SHA256  string `json:"sha256"`
	Bytes   int64  `json:"bytes"`
}

func validateExportPayloadShape(p exportPayload) error {
	if len(p.Segments) < 1 || len(p.Segments) > 32 || len(p.Name) > 180 {
		return jobs.ErrInvalid
	}
	switch p.Mode {
	case "", "auto", "copy", "encode":
	default:
		return jobs.ErrInvalid
	}
	if media.ValidateExportEncoder(media.Mode(p.Mode), p.HardwareEncoder) != nil {
		return jobs.ErrInvalid
	}
	for _, s := range p.Segments {
		if s.AssetID == "" || s.StartMS < 0 || s.EndMS < 0 || s.StartMS > 7*24*60*60*1000 ||
			s.EndMS > 7*24*60*60*1000 || (s.EndMS > 0 && s.EndMS <= s.StartMS) {
			return jobs.ErrInvalid
		}
	}
	return nil
}

func verifyExportSourceCatalog(ctx context.Context, library *assets.Library, sources []exportSourceProof) error {
	for _, source := range sources {
		current, err := finalMediaAsset(ctx, library.Store, source.AssetID)
		if err != nil {
			return err
		}
		if current.SHA256 != source.SHA256 || current.Bytes != source.Bytes {
			return media.ErrExportSourceChanged
		}
	}
	return nil
}

// verifyExportSources re-hashes the actual source files after rendering and
// rechecks their catalog roles and identities before the output is registered.
// This closes the interval in which a source could change during a long render.
func verifyExportSources(ctx context.Context, library *assets.Library, sources []exportSourceProof) error {
	if library == nil || library.Store == nil {
		return errors.New("export source library unavailable")
	}
	for _, source := range sources {
		if err := library.VerifyIntegrity(ctx, source.AssetID); err != nil {
			return fmt.Errorf("export source integrity recheck failed: %w", err)
		}
		current, err := finalMediaAsset(ctx, library.Store, source.AssetID)
		if err != nil {
			return fmt.Errorf("export source role recheck failed: %w", err)
		}
		if current.SHA256 != source.SHA256 || current.Bytes != source.Bytes {
			return errors.New("export source catalog identity changed")
		}
	}
	return nil
}

type overlayPayload struct {
	AssetID  string               `json:"asset_id"`
	Channel  string               `json:"channel"`
	Start    time.Time            `json:"start"`
	End      time.Time            `json:"end"`
	Template *chatrender.Template `json:"template,omitempty"`
	Name     string               `json:"name,omitempty"`
}

// Final media operations may use an original or an explicitly selected,
// completed export. Editing proxies, disposable previews and unsettled
// producer outputs must never be promoted to final media by their filename.
func finalMediaAsset(ctx context.Context, store *jobs.Store, id string) (jobs.Asset, error) {
	a, err := store.CatalogAsset(ctx, id)
	if err != nil {
		return jobs.Asset{}, err
	}
	if a.Role != "source" && a.Role != "render" {
		return jobs.Asset{}, jobs.ErrInvalid
	}
	return a.Asset, nil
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
	_, err := finalMediaAsset(ctx, m.Library.Store, p.AssetID)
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
	case "media_probe", "media_verify_import":
		var p probePayload
		if err := strictJSON(r.Payload, &p); err != nil || p.AssetID == "" {
			return jobs.ErrInvalid
		}
		if r.Kind == "media_verify_import" {
			_, err := importedWorkflowSource(ctx, m.Library.Store, p.AssetID)
			return err
		}
		_, err := m.Library.Store.Asset(ctx, p.AssetID)
		return err
	case "media_export":
		var p exportPayload
		if err := strictJSON(r.Payload, &p); err != nil || validateExportPayloadShape(p) != nil {
			return jobs.ErrInvalid
		}
		for _, s := range p.Segments {
			if _, err := finalMediaAsset(ctx, m.Library.Store, s.AssetID); err != nil {
				return err
			}
		}
		return nil
	default:
		return jobs.ErrInvalid
	}
}

func (m MediaJobs) Handlers() map[string]jobs.Handler {
	return map[string]jobs.Handler{"media_probe": m.probe, "media_verify_import": m.verifyImportedVideo, "media_export": m.export, "media_download": m.download, "media_hls_download": m.download}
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
	if err := validateExportPayloadShape(p); err != nil {
		return fail(jobs.ErrInvalid)
	}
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
	verifiedPins := make(map[string]media.ExportSourcePin, len(p.Segments))
	segmentPins := make([]media.ExportSourcePin, 0, len(p.Segments))
	sources := make([]exportSourceProof, 0, len(p.Segments))
	for _, s := range p.Segments {
		a, err := finalMediaAsset(ctx, m.Library.Store, s.AssetID)
		if err != nil {
			return fail(err)
		}
		if a.Bytes <= 0 || uint64(a.Bytes) > ^uint64(0)-total {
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
			verifiedPins[s.AssetID] = media.ExportSourcePin{SHA256: a.SHA256, Bytes: a.Bytes}
			sources = append(sources, exportSourceProof{AssetID: a.ID, SHA256: a.SHA256, Bytes: a.Bytes})
		} else if pin := verifiedPins[s.AssetID]; pin.SHA256 != a.SHA256 || pin.Bytes != a.Bytes {
			return fail(media.ErrExportSourceChanged)
		}
		segmentPins = append(segmentPins, verifiedPins[s.AssetID])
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
	done := make(chan error, 1)
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				done <- nil
				return
			case <-exportCtx.Done():
				done <- nil
				return
			case <-t.C:
				free, e := m.Library.FreeBytes()
				if e != nil {
					cancel()
					done <- errors.New("export disk reserve could not be verified")
					return
				}
				if free < reserve {
					cancel()
					done <- media.ErrOutputLimit
					return
				}
			}
		}
	}()
	mode := media.Mode(p.Mode)
	if mode == "" {
		mode = media.ModeAuto
	}
	maxOutput := int64(min(free-reserve, uint64(math.MaxInt64), uint64(m.Library.MaxBytes)))
	if maxOutput <= 0 {
		close(stop)
		<-done
		return jobs.Outcome{State: jobs.WaitingSpace, Message: "No export output budget remains after reserve."}
	}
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
	checkEffect := func(c context.Context) error {
		if err := m.Library.Store.CheckLeaseChecked(c, j); err != nil {
			if errors.Is(err, jobs.ErrCancelRequested) {
				return context.Canceled
			}
			return err
		}
		if err := verifyExportSourceCatalog(c, m.Library, sources); err != nil {
			return err
		}
		nowFree, err := m.Library.FreeBytes()
		if err != nil {
			return errors.New("export disk reserve could not be verified")
		}
		if nowFree < reserve {
			return media.ErrOutputLimit
		}
		return nil
	}
	report, err := m.Engine.Export(exportCtx, media.ExportRequest{Segments: segments, Output: filepath.Join(m.Library.Path, j.ID+".mp4"), Mode: mode, HardwareEncoder: p.HardwareEncoder,
		MaxOutputBytes: maxOutput, Progress: updates, Overlay: overlayWriter, Threads: settings.Plan().Threads, VerifiedSources: segmentPins, CheckEffect: checkEffect})
	close(updates)
	<-progressDone
	close(stop)
	guardErr := <-done
	if err != nil || guardErr != nil {
		return mediaExportFailure(report, sources, err, guardErr)
	}
	// Once a file has been published, an interrupted registration must be
	// reconciled by a human rather than generating another output.
	name := strings.TrimSpace(p.Name)
	if name == "" {
		name = "Export " + j.ID[:8] + ".mp4"
	} else if !strings.HasSuffix(strings.ToLower(name), ".mp4") {
		name += ".mp4"
	}
	// Recheck the catalog pins after the render, including final-media roles.
	// A changed source must not register a derived artifact as current.
	if e := verifyExportSources(ctx, m.Library, sources); e != nil {
		return mediaExportReview(report, sources, "Export file published but source integrity or identity could not be reverified; inspect the job output.")
	}
	if e := checkEffect(ctx); e != nil {
		return mediaExportReview(report, sources, "Export file published but resource, source or job ownership could not be reverified.")
	}
	if len(report.OutputSHA256) != 64 {
		return mediaExportReview(report, sources, "Export file published without a verified output digest; inspect the job output.")
	}
	for i := range report.Inputs {
		report.Inputs[i].Path = ""
	}
	report.Output.Path = ""
	resultMap := map[string]any{"quality": report, "sources": sources}
	if overlay != nil {
		resultMap["chat"] = stats
		resultMap["coverage_complete"] = false
	}
	// A result exceeding the store's 1 MiB ceiling would otherwise leave a
	// registered artifact and an uncommittable job result. Preflight the
	// receipt before registration with room for the bounded asset metadata.
	if raw, e := json.Marshal(resultMap); e != nil || len(raw) > 960<<10 {
		return mediaExportReview(report, sources, "Export file published but report exceeds the registration receipt budget.")
	}
	a, err := m.Library.RegisterRenderedForJob(ctx, j, name, report.OutputSHA256)
	if err != nil {
		return mediaExportReview(report, sources, "Export file published but metadata registration failed; inspect the job output.")
	}
	if err := m.Library.Store.CheckLeaseChecked(ctx, j); err != nil {
		return mediaExportReview(report, sources, "Export registered but job ownership could not be reverified; inspect the job output.")
	}
	resultMap["asset"] = a
	result, err := json.Marshal(resultMap)
	if err != nil || len(result) > 1<<20 {
		return mediaExportReview(report, sources, "Export registered but report serialization failed.")
	}
	return jobs.Outcome{State: jobs.Succeeded, Result: result}
}

// Failure receipts use the existing report shape without an asset, published
// output digest or raw tool/path/provider diagnostics. Keep blocking evidence
// first and bound the result well below the job store's 1 MiB limit.
func mediaExportFailureReceipt(report media.Report, sources []exportSourceProof, detail string) json.RawMessage {
	q := media.QualityReport{Status: media.QualityUnknown, Blocking: true, MetadataOnly: true, Checks: []media.QualityCheck{}}
	if report.Quality != nil {
		q = *report.Quality
		q.Checks = make([]media.QualityCheck, 0, min(len(report.Quality.Checks)+1, 257))
		for _, blocking := range []bool{true, false} {
			for _, c := range report.Quality.Checks {
				if c.Blocking != blocking || len(q.Checks) >= 256 {
					continue
				}
				c.Field = safeExportDiagnosticValue(c.Field)
				c.Expected = safeExportDiagnosticValue(c.Expected)
				c.Actual = safeExportDiagnosticValue(c.Actual)
				c.Detail = safeExportDiagnosticValue(c.Detail)
				q.Checks = append(q.Checks, c)
			}
		}
		if len(report.Quality.Checks) > 256 {
			q.Checks = append(q.Checks, media.QualityCheck{Field: "evidence.receiptBudget", Status: media.QualityUnknown, Detail: "additional quality checks omitted from bounded failure receipt"})
		}
	}
	if q.Status != media.QualityRegression {
		q.Status = media.QualityUnknown
	}
	q.Blocking = true
	q.Checks = append(q.Checks, media.QualityCheck{Field: "evidence.exportCompletion", Status: media.QualityUnknown, Detail: detail, Blocking: true})
	// No output or input media path, private staging hash, raw error,
	// fallback diagnostic or arbitrary media metadata survives here.
	safe := media.Report{
		Mode: report.Mode, Reason: safeExportDiagnosticValue(report.Reason), AudioMode: report.AudioMode,
		Reencoded: report.Reencoded, Threads: report.Threads, Inputs: []media.MediaInfo{}, Output: media.MediaInfo{Streams: []media.Stream{}},
		RequestedEncoder: safeExportDiagnosticValue(report.RequestedEncoder), UsedEncoder: safeExportDiagnosticValue(report.UsedEncoder),
		HardwareProbe: report.HardwareProbe, FallbackReason: safeExportDiagnosticValue(report.FallbackReason), Quality: &q,
	}
	if qualityFiniteExportDuration(report.ExpectedDurationSeconds) {
		safe.ExpectedDurationSeconds = report.ExpectedDurationSeconds
	}
	for _, param := range report.EncoderParameters {
		if len(safe.EncoderParameters) >= 32 {
			break
		}
		safe.EncoderParameters = append(safe.EncoderParameters, safeExportDiagnosticValue(param))
	}
	data, err := json.Marshal(map[string]any{"quality": safe, "sources": sources})
	if err != nil || len(data) > 256<<10 {
		// The fallback is fixed and still conveys the absence of success.
		return json.RawMessage(`{"quality":{"mode":"","reason":"","reencoded":false,"inputs":[],"output":{"path":"","format":"","durationSeconds":0,"sizeBytes":0,"streams":[]},"quality":{"status":"unknown","blocking":true,"metadataOnly":true,"packetPtsVerified":false,"checks":[{"field":"evidence.exportCompletion","status":"unknown","detail":"Failure receipt could not be serialized","blocking":true}]}}}`)
	}
	return data
}

func qualityFiniteExportDuration(v float64) bool {
	return v >= 0 && !math.IsNaN(v) && !math.IsInf(v, 0)
}

func safeExportDiagnosticValue(v string) string {
	if len(v) > 240 || strings.ContainsAny(v, "\r\n\t\\") || strings.Contains(v, "://") || strings.HasPrefix(v, "/") {
		return "[redacted]"
	}
	for _, c := range v {
		if c < 32 || c == 127 {
			return "[redacted]"
		}
	}
	return v
}

func mediaExportReview(report media.Report, sources []exportSourceProof, message string) jobs.Outcome {
	return jobs.Outcome{State: jobs.NeedsReview, Message: message, Result: mediaExportFailureReceipt(report, sources, "published artifact requires reconciliation; no success receipt")}
}

func mediaExportFailure(report media.Report, sources []exportSourceProof, err, guardErr error) jobs.Outcome {
	state, message, detail := jobs.Failed, "Export failed before publication.", "export did not complete publication"
	switch {
	case report.Output.Path != "" || errors.Is(err, media.ErrExportCleanup) || errors.Is(err, media.ErrExportDestinationExists):
		return mediaExportReview(report, sources, "Export output or staging state requires reconciliation; inspect the job output.")
	case errors.Is(err, media.ErrOutputLimit) || errors.Is(guardErr, media.ErrOutputLimit):
		state, message, detail = jobs.WaitingSpace, "Export stopped at disk reserve or output limit.", "disk or output ceiling reached"
	case guardErr != nil:
		message, detail = "Export disk reserve could not be verified.", "resource verification unavailable"
	case errors.Is(err, context.Canceled) || errors.Is(err, jobs.ErrCancelRequested):
		state, message, detail = jobs.Canceled, "Operation canceled.", "export canceled"
	case errors.Is(err, media.ErrExportQuality):
		message, detail = "Export quality verification rejected the staged output.", "quality gate blocked publication"
	case errors.Is(err, media.ErrExportSourceChanged):
		message, detail = "Export source identity or digest changed.", "source identity verification failed"
	}
	return jobs.Outcome{State: state, Message: message, Result: mediaExportFailureReceipt(report, sources, detail)}
}
func fail(err error) jobs.Outcome {
	if errors.Is(err, context.Canceled) {
		return jobs.Outcome{State: jobs.Canceled, Message: "Operation canceled."}
	}
	return jobs.Outcome{State: jobs.Failed, Message: fmt.Sprint(err)}
}
