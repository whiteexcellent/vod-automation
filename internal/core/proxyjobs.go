package core

import (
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
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

type ProxyJobs struct {
	Library *assets.Library
	Engine  *media.Service
	// Logical proxy-cache quota, independent of the original media reserve.
	// Zero selects DefaultProxyQuotaBytes. Never exposed as a job parameter.
	QuotaBytes int64
}

type proxyPayload struct {
	AssetID string `json:"asset_id"`
	Height  int    `json:"height"`
	StartMS int64  `json:"start_ms,omitempty"`
	EndMS   int64  `json:"end_ms,omitempty"`
	// Planned segments pin the source identity through durable job creation
	// and execution. Legacy manually selected ranges remain supported.
	SourceSHA256   string `json:"source_sha256,omitempty"`
	SourceBytes    int64  `json:"source_bytes,omitempty"`
	RangeVersion   string `json:"range_version,omitempty"`
	ProfileVersion string `json:"profile_version,omitempty"`
}

type proxyJobResult struct {
	Asset            jobs.Asset        `json:"asset"`
	SourceAssetID    string            `json:"source_asset_id"`
	SourceSHA256     string            `json:"source_sha256"`
	Height           int               `json:"height"`
	StartMS          int64             `json:"start_ms"`
	EndMS            int64             `json:"end_ms"`
	Quality          media.ProxyReport `json:"quality"`
	ProfileVersion   string            `json:"profile_version,omitempty"`
	RequestedStartMS int64             `json:"requested_start_ms"`
	RequestedEndMS   int64             `json:"requested_end_ms"`
	Reused           bool              `json:"reused"`
	ReusedFromJobID  string            `json:"reused_from_job_id,omitempty"`
}

func (m ProxyJobs) parse(ctx context.Context, raw json.RawMessage) (proxyPayload, jobs.Asset, error) {
	var p proxyPayload
	if m.Library == nil || m.Library.Store == nil || !uniqueCleanupJSON(raw) || strictJSON(raw, &p) != nil || !validProxyID(p.AssetID) ||
		(p.Height != 360 && p.Height != 540) || p.StartMS < 0 || p.EndMS < 0 ||
		p.StartMS > media.MaxProxyOffset.Milliseconds() || p.EndMS > media.MaxProxyOffset.Milliseconds() ||
		(p.EndMS != 0 && (p.EndMS-p.StartMS < 100 || p.EndMS-p.StartMS > media.MaxProxyDuration.Milliseconds())) {
		return p, jobs.Asset{}, jobs.ErrInvalid
	}
	// A completed render can be explicitly edited as a new input. A proxy
	// or preview must never become the source of another editing proxy.
	a, err := finalMediaAsset(ctx, m.Library.Store, p.AssetID)
	if err != nil {
		return p, a, err
	}
	if !strings.HasPrefix(assets.MediaType(a.Name), "video/") {
		return p, a, jobs.ErrInvalid
	}
	if !validProxySourcePin(p, a) {
		return p, a, jobs.ErrConflict
	}
	return p, a, nil
}

func (m ProxyJobs) checkProxySourceRole(ctx context.Context, source jobs.Asset) error {
	current, err := finalMediaAsset(ctx, m.Library.Store, source.ID)
	if err != nil {
		return err
	}
	if !sameProxyAsset(current, source) {
		return jobs.ErrConflict
	}
	return nil
}

func validProxyID(id string) bool {
	if len(id) != 32 || id != strings.ToLower(id) {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func (m ProxyJobs) Validate(ctx context.Context, r jobs.Request) error {
	if r.Kind != "media_proxy" {
		return jobs.ErrInvalid
	}
	_, _, err := m.parse(ctx, r.Payload)
	return err
}

func proxyReview(message string) jobs.Outcome {
	return jobs.Outcome{State: jobs.NeedsReview, Message: message}
}

func proxySpace() jobs.Outcome {
	return jobs.Outcome{State: jobs.WaitingSpace, Message: "Not enough disk space for preview and the configured reserve."}
}

// Check the durable identity, not merely the previous attempt counter. A stale
// output/staging directory or registered asset can never be replaced or replayed.
func (m ProxyJobs) ensureFresh(ctx context.Context, j jobs.Job) error {
	if len(j.Result) != 0 {
		return media.ErrProxyEvidence
	}
	if _, err := m.Library.Store.Asset(ctx, j.ID); err == nil {
		return media.ErrProxyEvidence
	} else if !errors.Is(err, jobs.ErrNotFound) {
		return err
	}
	for _, name := range []string{j.ID + ".mp4", media.ProxyWorkspaceName(j.ID + ".mp4")} {
		if _, err := m.Library.Root.Lstat(name); err == nil {
			return media.ErrProxyEvidence
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (m ProxyJobs) Render(ctx context.Context, j jobs.Job, progress func(int) error) jobs.Outcome {
	if j.Kind != "media_proxy" || !validProxyID(j.ID) || m.Library == nil {
		return fail(jobs.ErrInvalid)
	}
	// Bound the complete job, including acquisition, source hashing and
	// registration, independently of the queue's generic default timeout.
	ctx, cancelJob := context.WithTimeout(ctx, media.MaxProxyDuration)
	defer cancelJob()
	release, err := m.Library.Acquire(ctx)
	if err != nil {
		return fail(err)
	}
	defer release()
	if err = m.Library.Store.CheckLeaseChecked(ctx, j); err != nil {
		if errors.Is(err, jobs.ErrCancelRequested) {
			return jobs.Outcome{State: jobs.Canceled, Message: "Preview canceled."}
		}
		return fail(err)
	}
	if err = m.ensureFresh(ctx, j); err != nil {
		return proxyReview("Preview already has, or could have, prior artifacts; inspect them before creating another.")
	}
	p, source, err := m.parse(ctx, j.Payload)
	if err != nil {
		return fail(err)
	}
	if p.AssetID == j.ID {
		return fail(jobs.ErrInvalid)
	}
	if err = m.verifyExactProxyAsset(ctx, source); err != nil {
		return fail(err)
	}
	pin, err := proxyRecoveryPin(j, source)
	if err != nil {
		return fail(err)
	}
	// Persist the original source even for a pre-encoder space wait. A later
	// claim must consume an explicit same-job authorization for this exact pin.
	if err = m.Library.Store.PrepareProxyStage(ctx, j.ID, j.LeaseToken, pin); err != nil {
		if errors.Is(err, jobs.ErrCancelRequested) {
			return jobs.Outcome{State: jobs.Canceled, Message: "Preview canceled."}
		}
		return proxyReview("Preview stage cannot be safely started; inspect the existing recovery evidence.")
	}
	input, err := m.Library.LocalPath(ctx, p.AssetID)
	if err != nil {
		return fail(err)
	}
	// The persistent catalog is derived from committed producer jobs, not
	// filenames, mutable timestamps, or process-local state. A hit creates no
	// duplicate asset or media file and works even when the proxy quota is full.
	catalog, err := m.scanProxyCatalog(ctx)
	if err != nil {
		return fail(err)
	}
	if reused, e := m.findProxy(ctx, catalog, p, source); e != nil {
		return fail(e)
	} else if reused != nil {
		if e = progress(5); e != nil {
			if errors.Is(e, jobs.ErrCancelRequested) {
				return jobs.Outcome{State: jobs.Canceled, Message: "Preview canceled."}
			}
			return fail(e)
		}
		// Recheck both immutable assets after the progress boundary and the
		// producer's committed identity before returning a reused result.
		if e = m.confirmProxyReuse(ctx, *reused, source); e != nil {
			return fail(e)
		}
		if e = m.checkProxySourceRole(ctx, source); e != nil {
			return fail(e)
		}
		if e = m.Library.Store.CheckLeaseChecked(ctx, j); e != nil {
			if errors.Is(e, jobs.ErrCancelRequested) {
				return jobs.Outcome{State: jobs.Canceled, Message: "Preview canceled."}
			}
			return fail(e)
		}
		result, e := json.Marshal(reused.result)
		if e != nil {
			return fail(e)
		}
		return jobs.Outcome{State: jobs.Succeeded, Result: result}
	}
	if !catalog.complete {
		return proxyReview("Preview quota accounting is incomplete; inspect storage before creating another derivative.")
	}
	quotaRemaining := m.proxyQuota() - catalog.accounted
	if quotaRemaining <= 0 {
		return jobs.Outcome{State: jobs.WaitingSpace, Message: "Preview cache quota reached; inspect the read-only storage preview."}
	}
	free, err := m.Library.FreeBytes()
	if err != nil {
		return fail(err)
	}
	reserve := uint64(m.Library.Reserve)
	// Leave a small safety margin for muxer buffering and metadata writes.
	const headroom = uint64(1 << 20)
	if free <= reserve || free-reserve <= headroom {
		return proxySpace()
	}
	fixedLimit := min(media.MaxProxyOutputBytes, m.Library.MaxBytes)
	limit := min(quotaRemaining, int64(min(uint64(fixedLimit), free-reserve-headroom)))
	if limit <= 0 {
		return proxySpace()
	}
	settings, err := m.Library.Store.Resources(ctx)
	if err != nil {
		return fail(err)
	}
	if m.Engine == nil {
		return fail(errors.New("preview engine unavailable"))
	}
	if p.RangeVersion != "" {
		info, e := m.Engine.Probe(ctx, input)
		if e != nil {
			return fail(e)
		}
		if info.SizeBytes != source.Bytes || !validPlannedProxyRange(p, info) {
			return fail(jobs.ErrConflict)
		}
	}
	if err := progress(5); err != nil {
		if errors.Is(err, jobs.ErrCancelRequested) {
			return jobs.Outcome{State: jobs.Canceled, Message: "Preview canceled."}
		}
		return fail(err)
	}
	// Consume the prepared stage immediately before starting the renderer.
	// No other lease can turn an interrupted encoder into a fresh attempt.
	if err = m.checkProxySourceRole(ctx, source); err != nil {
		return fail(err)
	}
	if err = m.Library.Store.BeginProxyStage(ctx, j.ID, j.LeaseToken, pin); err != nil {
		if errors.Is(err, jobs.ErrCancelRequested) {
			return jobs.Outcome{State: jobs.Canceled, Message: "Preview canceled."}
		}
		return proxyReview("Preview encoder stage could not be safely authorized.")
	}
	renderCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stop := make(chan struct{})
	diskDone := make(chan struct{})
	go func() {
		defer close(diskDone)
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-renderCtx.Done():
				return
			case <-ticker.C:
				free, e := m.Library.FreeBytes()
				if e != nil {
					cancel(e)
					return
				}
				if free <= reserve {
					cancel(assets.ErrSpace)
					return
				}
			}
		}
	}()
	updates := make(chan media.Progress, 8)
	progressDone := make(chan struct{})
	go func() {
		defer close(progressDone)
		last := 5
		for u := range updates {
			next := min(95, 5+int(90*u.Fraction))
			if next >= last+5 {
				if e := progress(next); e != nil {
					cancel(e)
					return
				}
				last = next
			}
		}
	}()
	report, err := m.Engine.Proxy(renderCtx, media.ProxyRequest{
		Input: input, Output: filepath.Join(m.Library.Path, j.ID+".mp4"),
		Height: p.Height, Start: time.Duration(p.StartMS) * time.Millisecond, End: time.Duration(p.EndMS) * time.Millisecond,
		MaxOutputBytes: limit, Threads: min(4, settings.Plan().Threads), Progress: updates,
		BeforePublish: func(c context.Context) error {
			// Detect an unexpected source substitution even if it retained
			// the original size. The original is never opened for writing.
			if e := m.verifyExactProxyAsset(c, source); e != nil {
				return e
			}
			if e := m.checkProxySourceRole(c, source); e != nil {
				return e
			}
			free, e := m.Library.FreeBytes()
			if e != nil {
				return e
			}
			if free <= reserve {
				return assets.ErrSpace
			}
			return m.Library.Store.CheckLeaseChecked(c, j)
		},
	})
	close(updates)
	<-progressDone
	close(stop)
	<-diskDone
	if err != nil {
		// Cancellation, stale ownership and storage pressure may occur
		// during encoding. Only an absent final and staging path is safe.
		// Cancellation also cancels the normal SQL context. Use a short,
		// read-only independent check so a cleaned-up cancel is distinguishable
		// from a possible publication.
		checkCtx, checkCancel := context.WithTimeout(context.Background(), 2*time.Second)
		freshErr := m.ensureFresh(checkCtx, j)
		checkCancel()
		if errors.Is(err, media.ErrProxyEvidence) || freshErr != nil {
			return proxyReview("Preview publication or cleanup is uncertain; inspect the existing output.")
		}
		if errors.Is(err, assets.ErrSpace) || errors.Is(context.Cause(renderCtx), assets.ErrSpace) ||
			(errors.Is(err, media.ErrOutputLimit) && limit < fixedLimit) {
			return proxyReview("Preview encoder stopped for space after starting. No verified complete receipt exists; inspect the interrupted attempt.")
		}
		if errors.Is(err, jobs.ErrCancelRequested) || errors.Is(context.Cause(renderCtx), jobs.ErrCancelRequested) {
			return jobs.Outcome{State: jobs.Canceled, Message: "Preview canceled."}
		}
		return fail(err)
	}
	// Publication is now an effect. Cancellation or any registration
	// uncertainty must leave the result available for explicit review.
	if p.RangeVersion != "" && (!validPlannedProxyRange(p, report.Input) || report.StartMS != p.StartMS || report.EndMS != p.EndMS) {
		return proxyReview("Published preview does not match the planned source range; inspect the output.")
	}
	report.Input.Path = ""
	report.Output.Path = ""
	// Only a successfully verified/published report can be sealed. A crash
	// before this durable write remains review; a crash after it can reconcile
	// the same exact output, without another encoder launch.
	if _, err = m.verifyProxyOutput(ctx, j.ID, report); err != nil {
		return proxyReview("Published preview bytes changed before recovery receipt verification.")
	}
	if err = m.checkProxySourceRole(ctx, source); err != nil {
		return proxyReview("Published preview source is no longer eligible; inspect the retained output.")
	}
	receipt, err := json.Marshal(report)
	if err != nil || m.Library.Store.SealProxyStage(ctx, j.ID, j.LeaseToken, pin, receipt) != nil {
		return proxyReview("Preview published but its lease-bound recovery receipt could not be sealed.")
	}
	asset, err := m.register(ctx, j, report)
	if err != nil {
		return proxyReview("Preview file published but lease-bound asset registration failed; inspect the output.")
	}
	result, err := json.Marshal(proxyRecoveryResult(p, source, asset, report))
	if err != nil {
		return proxyReview("Preview registered but result serialization failed.")
	}
	return jobs.Outcome{State: jobs.Succeeded, Result: result}
}

func (m ProxyJobs) register(ctx context.Context, j jobs.Job, report media.ProxyReport) (jobs.Asset, error) {
	if err := m.Library.Store.CheckLeaseChecked(ctx, j); err != nil {
		return jobs.Asset{}, err
	}
	a, err := m.verifyProxyOutput(ctx, j.ID, report)
	if err != nil {
		return jobs.Asset{}, err
	}
	// Atomic database-side lease, original payload, cancellation, kind and source fence.
	return m.Library.Store.AddAssetForJobChecked(ctx, j, a)
}

// verifyProxyOutput never creates or registers an artifact. It is also used by
// explicit recovery to inspect an unregistered final with a sealed receipt.
func (m ProxyJobs) verifyProxyOutput(ctx context.Context, id string, report media.ProxyReport) (jobs.Asset, error) {
	if !validProxyID(id) || !validProxySHA(report.OutputSHA256) || report.Output.SizeBytes <= 0 ||
		report.Output.SizeBytes > min(media.MaxProxyOutputBytes, m.Library.MaxBytes) {
		return jobs.Asset{}, jobs.ErrInvalid
	}
	name := id + ".mp4"
	f, err := m.Library.Root.Open(name)
	if err != nil {
		return jobs.Asset{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return jobs.Asset{}, err
	}
	entry, err := m.Library.Root.Lstat(name)
	if err != nil || !st.Mode().IsRegular() || !entry.Mode().IsRegular() ||
		!os.SameFile(st, entry) || st.Size() != report.Output.SizeBytes {
		return jobs.Asset{}, jobs.ErrConflict
	}
	h := sha256.New()
	n, err := io.CopyBuffer(h, &proxyHashReader{ctx, io.LimitReader(f, report.Output.SizeBytes+1)}, make([]byte, 64<<10))
	if err != nil {
		return jobs.Asset{}, err
	}
	digest := hex.EncodeToString(h.Sum(nil))
	after, err := f.Stat()
	if err != nil {
		return jobs.Asset{}, err
	}
	entry, err = m.Library.Root.Lstat(name)
	if err != nil || !entry.Mode().IsRegular() || !os.SameFile(st, entry) ||
		!os.SameFile(st, after) || after.Size() != st.Size() ||
		!after.ModTime().Equal(st.ModTime()) || !entry.ModTime().Equal(st.ModTime()) ||
		n != report.Output.SizeBytes || entry.Size() != n || digest != report.OutputSHA256 {
		return jobs.Asset{}, jobs.ErrConflict
	}
	if err = ctx.Err(); err != nil {
		return jobs.Asset{}, err
	}
	return jobs.Asset{ID: id, Name: "Preview " + id[:8] + ".mp4", Filename: name, Bytes: n, SHA256: digest}, nil
}

type proxyHashReader struct {
	ctx context.Context
	r   io.Reader
}

func (r *proxyHashReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(b)
}
