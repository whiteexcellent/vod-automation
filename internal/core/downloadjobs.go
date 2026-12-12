package core

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/download"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
	"github.com/whiteexcellent/vod-automation/internal/resource"
	"github.com/whiteexcellent/vod-automation/internal/transferbudget"
)

type downloadPayload struct {
	URL            string `json:"url"`
	Name           string `json:"name"`
	BytesPerSecond int64  `json:"bytes_per_second,omitempty"`
	QualityHeight  int    `json:"quality_height,omitempty"`
}

func validateDownload(p downloadPayload) error {
	if p.QualityHeight != 0 {
		return jobs.ErrInvalid
	}
	if len(p.Name) > 180 || p.Name != filepath.Base(strings.ReplaceAll(p.Name, "\\", "/")) || p.BytesPerSecond < 0 || p.BytesPerSecond > 1<<30 {
		return jobs.ErrInvalid
	}
	switch strings.ToLower(filepath.Ext(p.Name)) {
	case ".mp4", ".mkv", ".mov", ".webm", ".ts":
	default:
		return jobs.ErrInvalid
	}
	if download.ValidateURL(p.URL, false) != nil {
		return jobs.ErrInvalid
	}
	return nil
}
func validateHLSDownload(p downloadPayload) error {
	if p.QualityHeight < 0 || p.QualityHeight > 16384 {
		return jobs.ErrInvalid
	}
	if len(p.Name) > 180 || p.Name != filepath.Base(strings.ReplaceAll(p.Name, "\\", "/")) || !strings.EqualFold(filepath.Ext(p.Name), ".ts") || p.BytesPerSecond < 0 || p.BytesPerSecond > 1<<30 || download.ValidateHLSURL(p.URL) != nil {
		return jobs.ErrInvalid
	}
	return nil
}

// The hard asset cap is immutable across transfer attempts. Free disk space
// is checked separately before each write; shrinking the cap on restart would
// change the checkpoint identity and could discard a valid partial transfer.
func downloadRequestForJob(l *assets.Library, j jobs.Job, p downloadPayload, rate int64) (download.Request, error) {
	if l == nil || !localID.MatchString(j.ID) {
		return download.Request{}, jobs.ErrInvalid
	}
	return download.Request{URL: p.URL, Destination: filepath.Join(l.Path, j.ID+strings.ToLower(filepath.Ext(p.Name))), MaxBytes: l.MaxBytes, BytesPerSecond: rate, QualityHeight: p.QualityHeight, CheckpointID: j.ID, RequireCheckpoint: j.DownloadResumeRequired, CheckSpace: downloadSpaceCheck(l.Reserve, l.FreeBytes)}, nil
}

func downloadSpaceCheck(reserve int64, free func() (uint64, error)) func(context.Context, int64) error {
	return func(ctx context.Context, n int64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if reserve < 0 || n < 0 || free == nil {
			return download.ErrIO
		}
		available, err := free()
		if err != nil {
			return download.ErrIO
		}
		if available <= uint64(reserve) || uint64(n) > available-uint64(reserve) {
			return download.ErrSpace
		}
		return nil
	}
}

func downloadFailure(ctx context.Context, request download.Request, hls bool, cause error) jobs.Outcome {
	// Local inspection never makes another provider request. Preserve a final,
	// corrupt or unprovable partial rather than authorizing a fresh transfer.
	// The job store has no budget-wait state. Never mislabel a policy denial
	// or ambiguous settlement as disk space or an ordinary transient retry.
	if transferbudget.IsBlocked(cause) {
		message := "Download payload accounting is uncertain; reconcile durable reservations and retained artifacts before resuming."
		if !errors.Is(cause, transferbudget.ErrUncertain) && !errors.Is(cause, download.ErrCheckpoint) {
			if errors.Is(cause, transferbudget.ErrExpired) {
				message = "Download payload grant expired; re-evaluate policy and lease before resuming."
			} else if errors.Is(cause, transferbudget.ErrDenied) {
				message = "Download payload budget denied; review transfer policy and any retained checkpoint before resuming."
			}
		}
		return jobs.Outcome{State: jobs.NeedsReview, Message: message, RequireCheckpoint: true}
	}
	if ctx.Err() != nil {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Download interrupted; inspect retained checkpoint before resuming.", RequireCheckpoint: true}
	}
	if errors.Is(cause, download.ErrDestination) || errors.Is(cause, download.ErrCheckpoint) || errors.Is(cause, download.ErrSourceChanged) {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Download identity or publication evidence requires review.", RequireCheckpoint: true}
	}
	proof, err := download.InspectCheckpoint(ctx, request, hls)
	if err != nil || proof.State == download.CheckpointPublished || (proof.State == download.CheckpointPartial && proof.CommittedBytes == 0) || (request.RequireCheckpoint && proof.State == download.CheckpointAbsent) {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Download artifacts require reconciliation before any retry.", RequireCheckpoint: true}
	}
	retained := proof.State == download.CheckpointReady || (proof.State == download.CheckpointPartial && proof.CommittedBytes > 0)
	if errors.Is(cause, download.ErrSpace) {
		return jobs.Outcome{State: jobs.WaitingSpace, Message: "Download stopped at disk reserve; any verified partial was retained.", RequireCheckpoint: retained}
	}
	if delay, retryable := download.RetryDelay(cause); retryable {
		return jobs.Outcome{State: jobs.Failed, Message: "Temporary download failure before publication.", Retry: &jobs.RetryDirective{After: delay, RequireCheckpoint: retained}}
	}
	if retained {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Partial transfer retained; permanent or unclassified failure requires review.", RequireCheckpoint: true}
	}
	return fail(cause)
}

func verifiedHLSQuality(info media.MediaInfo, variant download.HLSResult) bool {
	v, ok := info.Video()
	if !ok || !validDownloadedMedia(info, variant.Bytes) || variant.ContentType != "video/mp2t" ||
		variant.Segments < 1 || variant.Segments > 20000 || variant.DurationMS < int64(variant.Segments) || variant.DurationMS > 7*24*60*60*1000 ||
		variant.DurationMS > int64(variant.Segments)*24*60*60*1000 || variant.Bytes%188 != 0 || variant.Bytes/188 < int64(variant.Segments) ||
		variant.Width < 0 || variant.Width > 16384 || variant.Height < 0 || variant.Height > 16384 ||
		(variant.Width == 0) != (variant.Height == 0) || !finiteNumber(variant.FPS) || variant.FPS < 0 || variant.FPS > 1000 ||
		math.Abs(variant.FPS*1000-math.Round(variant.FPS*1000)) > 1e-6 || variant.Bandwidth < 0 || variant.Bandwidth > 1<<62 ||
		variant.Bandwidth == 0 && (variant.Width != 0 || variant.FPS != 0) ||
		(info.Format != "" && info.Format != "mpegts") {
		return false
	}
	duration := float64(variant.DurationMS) / 1000
	// The container can include a long audio stream even when video ends early.
	// Compare each independently observed stream duration, when available. Cap
	// the tolerance so a long VOD cannot conceal a large timing discrepancy.
	tolerance := max(1.0, min(2.0, duration*0.01))
	if math.Abs(info.DurationSeconds-duration) > tolerance ||
		(v.DurationSeconds > 0 && math.Abs(v.DurationSeconds-duration) > tolerance) ||
		(variant.Width != 0 && (variant.Width != v.Width || variant.Height != v.Height)) {
		return false
	}
	if variant.FPS != 0 {
		// r_frame_rate is a nominal/guessed rate, not proof of the observed
		// average. An unknown average must not be promoted to a verified FPS.
		fps, valid := downloadedRate(v.AverageFrameRate)
		if !valid || fps <= 0 || math.Abs(fps-variant.FPS) > max(0.1, variant.FPS*0.002) {
			return false
		}
	}
	if a, hasAudio := info.Audio(); hasAudio {
		if a.DurationSeconds > 0 && math.Abs(a.DurationSeconds-duration) > tolerance {
			return false
		}
		if timing := info.AudioVideoTiming(); timing != nil &&
			(math.Abs(timing.StartOffsetSeconds) > 1.0 || timing.EndOffsetSeconds != nil && math.Abs(*timing.EndOffsetSeconds) > 1.0) {
			return false
		}
	}
	return true
}
func hlsQualityReport(variant download.HLSResult) map[string]any {
	return map[string]any{"segments": variant.Segments, "duration_ms": variant.DurationMS, "advertised_width": variant.Width, "advertised_height": variant.Height, "advertised_fps": variant.FPS, "advertised_bandwidth": variant.Bandwidth}
}

func downloadLeaseDenied() jobs.Outcome {
	return jobs.Outcome{State: jobs.NeedsReview, Message: "Download job ownership or cancellation changed; reconcile retained artifacts before resuming.", RequireCheckpoint: true}
}

func downloadWorkflowDenied(started bool) jobs.Outcome {
	message := "Workflow association changed before the download effect; no new transfer or publication authorized."
	if started {
		message = "Workflow association changed during download; retained artifacts require review before any new transfer or publication."
	}
	return jobs.Outcome{State: jobs.NeedsReview, Message: message, RequireCheckpoint: true}
}

func validDownloadedMedia(info media.MediaInfo, size int64) bool {
	v, ok := info.Video()
	if !ok || info.SizeBytes != size || size <= 0 || !finiteNumber(info.DurationSeconds) || info.DurationSeconds <= 0 ||
		v.Width < 1 || v.Width > 16384 || v.Height < 1 || v.Height > 16384 {
		return false
	}
	for _, stream := range info.Streams {
		if !finiteNumber(stream.DurationSeconds) || stream.DurationSeconds < 0 ||
			stream.StartSeconds != nil && !finiteNumber(*stream.StartSeconds) || !finiteNumber(stream.RotationDegrees) {
			return false
		}
		if stream.Type == "video" && !stream.AttachedPicture {
			if stream.Width < 1 || stream.Width > 16384 || stream.Height < 1 || stream.Height > 16384 || stream.FrameCount < 0 {
				return false
			}
			if _, valid := downloadedRate(stream.AverageFrameRate); !valid {
				return false
			}
			if _, valid := downloadedRate(stream.FrameRate); !valid {
				return false
			}
		}
		if stream.Type == "audio" && (stream.SampleRate < 0 || stream.Channels < 0) {
			return false
		}
	}
	return true
}

func finiteNumber(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

// FFprobe emits a rational rate or an unknown marker. Keep the distinction
// between absent evidence and malformed evidence; do not let a nominal rate
// hide a malformed average or invent a positive value for 0/0.
func downloadedRate(raw string) (float64, bool) {
	if raw == "" || raw == "N/A" || raw == "0/0" {
		return 0, true
	}
	numerator, denominator, rational := strings.Cut(raw, "/")
	if !rational {
		return 0, false
	}
	decimal := func(s string) (uint64, bool) {
		if s == "" || strings.Trim(s, "0123456789") != "" {
			return 0, false
		}
		v, err := strconv.ParseUint(s, 10, 32)
		return v, err == nil
	}
	n, nOK := decimal(numerator)
	d, dOK := decimal(denominator)
	if !nOK || !dOK || d == 0 {
		return 0, false
	}
	rate := float64(n) / float64(d)
	// A VFR stream's nominal base rate may be much higher than its average.
	// Preserve that probe metadata; only a declared HLS FPS has a 1000 cap.
	return rate, finiteNumber(rate)
}

func (m MediaJobs) download(ctx context.Context, j jobs.Job, progress func(int) error) jobs.Outcome {
	return m.runDownload(ctx, j, progress, m.Engine.Probe)
}

// The only injected function is the local media probe, just as in the
// reconciler. Transfer, checkpoint inspection and publication always use the
// production downloader and its fixed HTTPS transport.
func (m MediaJobs) runDownload(ctx context.Context, j jobs.Job, progress func(int) error, probe func(context.Context, string) (media.MediaInfo, error)) jobs.Outcome {
	return m.runDownloadWithAccounting(ctx, j, progress, probe, jobs.LocalDownloadBudgetOptedIn(ctx, j))
}

// downloadAccountingHooks is a local download seam, not a global coverage
// assertion. Only a trusted runtime caller may opt in after independently
// establishing activation authority. Schema/coverage metadata alone is not
// permission to resume accounting after restore or to enforce a global quota.
// The ordinary handler remains unarmed unless its exact Runner admission
// carries a separately authorized local-download opt-in.
func downloadAccountingHooks(ctx context.Context, store *jobs.Store, j jobs.Job, jobRate int64, optedIn bool) (*transferbudget.Hooks, error) {
	if store == nil || jobRate < 0 || jobRate > resource.MaxRate || (j.Kind != "media_download" && j.Kind != "media_hls_download") {
		return nil, jobs.ErrInvalid
	}
	if !resource.ValidRate(jobRate) {
		// Legacy download payloads permit rates below the durable ledger's
		// minimum. Use zero only for the unarmed authority lookup: the original
		// request rate remains intact, and a nonnil authority is still refused.
		// An opted-in transfer must have a rate the ledger can represent.
		if optedIn {
			return nil, jobs.ErrInvalid
		}
		jobRate = 0
	}
	if optedIn {
		// The scope, policy generation and lease are checked together in the
		// factory and again inside each durable reservation transaction.
		if jobs.LocalTransferBudgetOptedIn(ctx, j) {
			return store.NewLocalTransferBudgetHooks(ctx, j, resource.Download, jobRate)
		}
		return store.NewLocalDownloadBudgetHooks(ctx, j, jobRate)
	}
	hooks, err := store.NewResourceBudgetHooks(ctx, j, resource.Download, jobRate)
	if err != nil {
		return nil, err
	}
	if hooks != nil {
		return nil, jobs.ErrResourceBudgetInactive
	}
	if err = hooks.Validate(); err != nil {
		return nil, err
	}
	return hooks, nil
}

// runDownloadWithAccounting is not wired to API inputs, saved settings or
// a startup migration. The active path uses only real Store callbacks,
// never injected accounting assertions or a nil fallback.
func (m MediaJobs) runDownloadWithAccounting(ctx context.Context, j jobs.Job, progress func(int) error, probe func(context.Context, string) (media.MediaInfo, error), optedIn bool) jobs.Outcome {
	var p downloadPayload
	hls := j.Kind == "media_hls_download"
	validate := validateDownload
	if hls {
		validate = validateHLSDownload
	}
	if strictJSON(j.Payload, &p) != nil || validate(p) != nil {
		return fail(jobs.ErrInvalid)
	}
	if m.Library == nil || m.Library.Store == nil || progress == nil || probe == nil || (j.Kind != "media_download" && j.Kind != "media_hls_download") {
		return fail(jobs.ErrInvalid)
	}
	store := m.Library.Store
	remoteGuard := remoteExecutionGuardFromContext(ctx)
	if remoteGuard != nil && !remoteGuard.Matches(j) {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Remote download identity did not match its active lease."}
	}
	checkLease := func(c context.Context) error {
		if remoteGuard != nil {
			return remoteGuard.Check(c)
		}
		return store.CheckLeaseChecked(c, j)
	}
	if err := checkLease(ctx); err != nil {
		return downloadLeaseDenied()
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
	if err = checkLease(ctx); err != nil {
		return downloadLeaseDenied()
	}
	// A prior registration is durable evidence, regardless of whether a
	// checkpoint still exists. Never begin another transfer for that job.
	if _, assetErr := store.Asset(ctx, j.ID); assetErr == nil {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Download already has a registered asset; reconcile it before any transfer.", RequireCheckpoint: true}
	} else if !errors.Is(assetErr, jobs.ErrNotFound) {
		return downloadLeaseDenied()
	}
	request, err := downloadRequestForJob(m.Library, j, p, resource.Limit(settings.DownloadBytesPerSecond, p.BytesPerSecond))
	if err != nil {
		return fail(err)
	}
	if remoteGuard == nil {
		request.Accounting, err = downloadAccountingHooks(ctx, store, j, p.BytesPerSecond, optedIn)
		if err != nil {
			if errors.Is(err, jobs.ErrLeaseLost) || errors.Is(err, jobs.ErrCancelRequested) || ctx.Err() != nil {
				return downloadLeaseDenied()
			}
			return jobs.Outcome{State: jobs.NeedsReview, Message: "Download transfer accounting is not authorized or its durable state requires review; no transfer started.", RequireCheckpoint: true}
		}
	}
	if err = request.CheckSpace(ctx, 1); err != nil {
		return downloadFailure(ctx, request, hls, err)
	}
	space := request.CheckSpace
	var leaseErr error
	var effectErr error
	var admissionErr error
	requestStarted := false
	checkEffect := func(effectCtx context.Context, forceLeaseCheck bool) error {
		var err error
		if remoteGuard != nil && forceLeaseCheck {
			err = remoteGuard.CheckFresh(effectCtx)
		} else {
			err = checkLease(effectCtx)
		}
		if err != nil {
			leaseErr = err
			return err
		}
		if err := CheckWorkflowEffect(effectCtx); err != nil {
			effectErr = err
			return err
		}
		if remoteGuard != nil {
			if err := remoteGuard.CheckAdmission(effectCtx); err != nil {
				admissionErr = err
				return err
			}
		}
		return nil
	}
	request.BeforeRequest = func(effectCtx context.Context) error {
		if err := checkEffect(effectCtx, false); err != nil {
			return err
		}
		if remoteGuard == nil {
			if err := store.CheckRunnerTransferAdmission(effectCtx, j); err != nil {
				admissionErr = err
				return err
			}
		}
		requestStarted = true
		return nil
	}
	request.BeforePublish = func(effectCtx context.Context) error { return checkEffect(effectCtx, true) }
	request.CheckSpace = func(writeCtx context.Context, n int64) error {
		if err := space(writeCtx, n); err != nil {
			return err
		}
		// Zero-byte callbacks occur before checkpoint/part creation and before
		// no-replace final publication. Check the durable lease at those effect
		// boundaries rather than polling SQLite for every 64 KiB media buffer.
		// Detached checkpoint flushes may still preserve already written bytes.
		if n == 0 {
			if err := checkEffect(writeCtx, false); err != nil {
				return context.Canceled
			}
		}
		return nil
	}
	ext := strings.ToLower(filepath.Ext(p.Name))
	dest := request.Destination
	if err = progress(5); err != nil {
		return downloadLeaseDenied()
	}
	if err = checkLease(ctx); err != nil {
		return downloadLeaseDenied()
	}
	if err = CheckWorkflowEffect(ctx); err != nil {
		return downloadWorkflowDenied(false)
	}
	var got download.Result
	var variant download.HLSResult
	if hls {
		variant, err = download.DownloadHLS(ctx, request)
		got = variant.Result
	} else {
		got, err = download.Download(ctx, request)
	}
	if err != nil {
		if leaseErr != nil {
			return downloadLeaseDenied()
		}
		if admissionErr != nil {
			return downloadFailure(ctx, request, hls, transferbudget.ErrDenied)
		}
		if effectErr != nil || errors.Is(err, download.ErrEffectDenied) {
			return downloadWorkflowDenied(requestStarted)
		}
		return downloadFailure(ctx, request, hls, err)
	}
	if err = checkLease(ctx); err != nil {
		return downloadLeaseDenied()
	}
	// A complete HTTP response is not proof of a playable VOD.
	info, err := probe(ctx, dest)
	if err != nil || !validDownloadedMedia(info, got.Bytes) {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Downloaded file did not pass media verification; not registered.", RequireCheckpoint: true}
	}
	if hls {
		if !verifiedHLSQuality(info, variant) {
			return jobs.Outcome{State: jobs.NeedsReview, Message: "HLS output did not match declared duration or variant quality; not registered.", RequireCheckpoint: true}
		}
	}
	info.Path = ""
	if _, err = json.Marshal(info); err != nil {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Downloaded media report is invalid; not registered.", RequireCheckpoint: true}
	}
	if err = checkLease(ctx); err != nil {
		return downloadLeaseDenied()
	}
	if err = CheckWorkflowEffect(ctx); err != nil {
		return downloadWorkflowDenied(true)
	}
	var a jobs.Asset
	if remoteGuard != nil {
		a, err = m.Library.RegisterGeneratedForRemoteJob(ctx, j.ID, p.Name, ext, got.SHA256, func(c context.Context) error {
			if err := remoteGuard.CheckFresh(c); err != nil {
				return err
			}
			if err := remoteGuard.CheckAdmission(c); err != nil {
				return err
			}
			return CheckWorkflowEffect(c)
		})
	} else {
		a, err = m.Library.RegisterGeneratedForJob(ctx, j, p.Name, ext, got.SHA256, CheckWorkflowEffect)
	}
	if err != nil {
		if errors.Is(err, jobs.ErrLeaseLost) || errors.Is(err, jobs.ErrCancelRequested) || ctx.Err() != nil {
			return downloadLeaseDenied()
		}
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Downloaded file exists but could not be registered.", RequireCheckpoint: true}
	}
	if err = checkLease(ctx); err != nil {
		return downloadLeaseDenied()
	}
	if err = CheckWorkflowEffect(ctx); err != nil {
		return downloadWorkflowDenied(true)
	}
	result := map[string]any{"asset": a, "source": info, "reencoded": false, "content_type": got.ContentType}
	if hls {
		result["hls"] = hlsQualityReport(variant)
	}
	data, err := json.Marshal(result)
	if err != nil {
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Registered download report could not be serialized; reconcile locally.", RequireCheckpoint: true}
	}
	// The Runner has not yet committed the job result under its lease. Keep
	// the complete receipt (including advertised HLS quality) across that gap.
	// Cleanup is allowed only after the fenced success commit.
	return jobs.Outcome{State: jobs.Succeeded, Result: data}
}
