package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/download"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

const (
	downloadCleanupPage        = 128
	downloadCleanupEntryLimit  = 100000
	downloadCleanupFileBudget  = int64(512 << 20)
	downloadCleanupSweepBudget = int64(2 << 30)
	downloadCleanupItemTimeout = 4 * time.Second
)

// DownloadCleanupReport is bounded aggregate accounting, never filesystem
// paths or provider URLs. Deferred receipts remain intact for later cleanup.
type DownloadCleanupReport struct {
	Scanned, Candidates, Cleaned, Skipped, Failed, Deferred int
	Truncated                                               bool
}

type committedHLSReport struct {
	Segments   *int     `json:"segments"`
	DurationMS *int64   `json:"duration_ms"`
	Width      *int     `json:"advertised_width"`
	Height     *int     `json:"advertised_height"`
	FPS        *float64 `json:"advertised_fps"`
	Bandwidth  *int64   `json:"advertised_bandwidth"`
}

func (h *committedHLSReport) matches(got download.HLSResult) bool {
	return h != nil && h.Segments != nil && *h.Segments == got.Segments &&
		h.DurationMS != nil && *h.DurationMS == got.DurationMS && h.Width != nil && *h.Width == got.Width &&
		h.Height != nil && *h.Height == got.Height && h.FPS != nil && *h.FPS == got.FPS && h.Bandwidth != nil && *h.Bandwidth == got.Bandwidth
}

type committedDownloadReport struct {
	Asset       jobs.Asset          `json:"asset"`
	Source      media.MediaInfo     `json:"source"`
	Reencoded   *bool               `json:"reencoded"`
	ContentType string              `json:"content_type"`
	HLS         *committedHLSReport `json:"hls,omitempty"`
	Reconciled  bool                `json:"reconciled,omitempty"`
}

type completedDownload struct {
	job    jobs.Job
	asset  jobs.Asset
	req    download.Request
	report committedDownloadReport
	hls    bool
}

// Cleanup consumes only unambiguous report JSON; unlike ordinary decoding,
// duplicate field names cannot silently replace an earlier identity field.
func uniqueCleanupJSON(data []byte) bool {
	if len(data) == 0 || len(data) > 1<<20 {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(data))
	var scan func(int) bool
	scan = func(depth int) bool {
		if depth > 32 {
			return false
		}
		tok, err := d.Token()
		if err != nil {
			return false
		}
		switch tok {
		case json.Delim('{'):
			seen := map[string]bool{}
			for d.More() {
				k, e := d.Token()
				name, ok := k.(string)
				name = strings.ToLower(name) // encoding/json also matches field names case-insensitively.
				if e != nil || !ok || seen[name] {
					return false
				}
				seen[name] = true
				if !scan(depth + 1) {
					return false
				}
			}
			end, e := d.Token()
			return e == nil && end == json.Delim('}')
		case json.Delim('['):
			for d.More() {
				if !scan(depth + 1) {
					return false
				}
			}
			end, e := d.Token()
			return e == nil && end == json.Delim(']')
		default:
			return true
		}
	}
	if !scan(0) {
		return false
	}
	_, err := d.Token()
	return errors.Is(err, io.EOF)
}

func sameCommittedAsset(a, b jobs.Asset) bool {
	return a.ID == b.ID && a.Name == b.Name && a.Filename == b.Filename && a.Bytes == b.Bytes && a.SHA256 == b.SHA256 && a.CreatedAt.Equal(b.CreatedAt)
}

// Lookup is deliberately cheap and performed before any hashing. A terminal
// success, matching registered asset, and a complete result are mandatory.
func (m MediaJobs) completedDownload(ctx context.Context, id string) (completedDownload, bool, error) {
	var zero completedDownload
	if m.Library == nil || m.Library.Root == nil || m.Library.Store == nil || !localID.MatchString(id) {
		return zero, false, jobs.ErrInvalid
	}
	j, err := m.Library.Store.Get(ctx, id)
	if errors.Is(err, jobs.ErrNotFound) {
		return zero, false, nil
	}
	if err != nil {
		return zero, false, err
	}
	hls := j.Kind == "media_hls_download"
	if !hls && j.Kind != "media_download" || j.State != jobs.Succeeded || j.CancelRequested {
		return zero, false, nil
	}
	if j.ID != id || j.Progress != 100 || j.LeaseToken != "" || j.Attempts < 1 {
		return zero, false, jobs.ErrConflict
	}
	var p downloadPayload
	validate := validateDownload
	if hls {
		validate = validateHLSDownload
	}
	if !uniqueCleanupJSON(j.Payload) || strictJSON(j.Payload, &p) != nil || validate(p) != nil {
		return zero, false, jobs.ErrConflict
	}
	req, err := downloadRequestForJob(m.Library, j, p, 0)
	if err != nil {
		return zero, false, err
	}
	// No sidecars: there is nothing to delete or re-hash on each startup.
	meta, metaErr := m.Library.Root.Lstat(".vod-" + id + ".checkpoint.json")
	_, partErr := m.Library.Root.Lstat(".vod-" + id + ".part")
	if errors.Is(metaErr, os.ErrNotExist) && errors.Is(partErr, os.ErrNotExist) {
		return zero, false, nil
	}
	if metaErr != nil || !meta.Mode().IsRegular() || partErr != nil && !errors.Is(partErr, os.ErrNotExist) {
		return zero, false, download.ErrCheckpoint
	}
	a, err := m.Library.Store.Asset(ctx, id)
	if err != nil {
		return zero, false, err
	}
	if a.ID != id || a.Name != p.Name || a.Filename != filepath.Base(req.Destination) || a.Bytes < 1 || a.Bytes > req.MaxBytes || len(a.SHA256) != 64 {
		return zero, false, jobs.ErrConflict
	}
	var report committedDownloadReport
	if !uniqueCleanupJSON(j.Result) || strictJSON(j.Result, &report) != nil {
		return zero, false, jobs.ErrConflict
	}
	// The result omits the local filename by design. Its remaining asset
	// fields must match the immutable row exactly (including creation time).
	resultAsset := report.Asset
	resultAsset.Filename = a.Filename
	if !sameCommittedAsset(a, resultAsset) || report.Reencoded == nil || *report.Reencoded || report.ContentType == "" || report.Source.Path != "" || !validDownloadedMedia(report.Source, a.Bytes) || hls != (report.HLS != nil) {
		return zero, false, jobs.ErrConflict
	}
	return completedDownload{job: j, asset: a, req: req, report: report, hls: hls}, true, nil
}

func (m MediaJobs) cleanupCompletedDownload(ctx context.Context, id string, hashBudget int64) (cleaned bool, attempted int64, deferred bool, err error) {
	return m.cleanupDownloadChecked(ctx, id, hashBudget, nil)
}

func (m MediaJobs) cleanupDownloadChecked(ctx context.Context, id string, hashBudget int64, guard func(jobs.Asset) error) (cleaned bool, attempted int64, deferred bool, err error) {
	if ctx == nil {
		return false, 0, false, jobs.ErrInvalid
	}
	if err = ctx.Err(); err != nil {
		return false, 0, false, err
	}
	c, eligible, err := m.completedDownload(ctx, id)
	if err != nil || !eligible {
		return false, 0, false, err
	}
	if c.asset.Bytes > hashBudget {
		return false, 0, true, nil
	}
	release, err := m.Library.Acquire(ctx)
	if err != nil {
		return false, 0, false, err
	}
	defer release()
	// The downloader hashes the final and validates the canonical receipt
	// under its OS job lock. Re-read durable identity inside that same lock.
	expected := download.Result{Bytes: c.asset.Bytes, SHA256: c.asset.SHA256, ContentType: c.report.ContentType}
	cleaned, err = download.CleanupCommittedCheckpoint(ctx, c.req, c.hls, expected, func(proof download.CheckpointInspection) error {
		if proof.State != download.CheckpointPublished || proof.Result.Bytes != c.asset.Bytes || proof.Result.SHA256 != c.asset.SHA256 || proof.Result.ContentType != c.report.ContentType {
			return download.ErrCheckpoint
		}
		if c.hls && (!c.report.HLS.matches(proof.HLS) || !verifiedHLSQuality(c.report.Source, proof.HLS)) {
			return download.ErrCheckpoint
		}
		latest, ok, e := m.completedDownload(ctx, id)
		if e != nil {
			return e
		}
		if !ok || latest.job.Attempts != c.job.Attempts || !latest.job.UpdatedAt.Equal(c.job.UpdatedAt) || !bytes.Equal(latest.job.Payload, c.job.Payload) || !bytes.Equal(latest.job.Result, c.job.Result) || !sameCommittedAsset(latest.asset, c.asset) {
			return jobs.ErrConflict
		}
		if guard != nil {
			return guard(latest.asset)
		}
		return nil
	})
	return cleaned, c.asset.Bytes, false, err
}

// CleanupCompletedDownload is suitable as the Runner's post-commit hook.
// It does not contact a provider, modify a job or remove its registered file.
// Non-download/non-success/canceled jobs and already-cleaned jobs are no-ops.
func (m MediaJobs) CleanupCompletedDownload(ctx context.Context, id string) error {
	_, _, _, err := m.cleanupCompletedDownload(ctx, id, math.MaxInt64)
	return err
}

// SweepCompletedDownloads performs bounded, streaming startup recovery. It
// visits only canonical receipt names, not the full job history, and never
// hashes clean, pending or canceled jobs. A separate size/time budget prevents
// a very large or slow file from consuming every startup cleanup opportunity.
func (m MediaJobs) SweepCompletedDownloads(ctx context.Context) (DownloadCleanupReport, error) {
	var report DownloadCleanupReport
	if ctx == nil || m.Library == nil || m.Library.Root == nil || m.Library.Store == nil {
		return report, jobs.ErrInvalid
	}
	dir, err := m.Library.Root.Open(".")
	if err != nil {
		return report, err
	}
	defer dir.Close()
	remaining := downloadCleanupSweepBudget
	for report.Scanned < downloadCleanupEntryLimit {
		if err = ctx.Err(); err != nil {
			report.Truncated = true
			return report, err
		}
		entries, readErr := dir.ReadDir(min(downloadCleanupPage, downloadCleanupEntryLimit-report.Scanned))
		for _, entry := range entries {
			if err = ctx.Err(); err != nil {
				report.Truncated = true
				return report, err
			}
			report.Scanned++
			name := entry.Name()
			if !strings.HasPrefix(name, ".vod-") || !strings.HasSuffix(name, ".checkpoint.json") {
				continue
			}
			id := strings.TrimSuffix(strings.TrimPrefix(name, ".vod-"), ".checkpoint.json")
			if !localID.MatchString(id) {
				continue
			}
			report.Candidates++
			itemCtx, cancel := context.WithTimeout(ctx, downloadCleanupItemTimeout)
			cleaned, attempted, deferred, e := m.cleanupCompletedDownload(itemCtx, id, min(remaining, downloadCleanupFileBudget))
			cancel()
			remaining = max(int64(0), remaining-attempted)
			switch {
			case cleaned:
				report.Cleaned++
			case deferred || errors.Is(e, context.DeadlineExceeded) || errors.Is(e, context.Canceled):
				report.Deferred++
			case e != nil:
				report.Failed++
			default:
				report.Skipped++
			}
		}
		if errors.Is(readErr, io.EOF) {
			return report, nil
		}
		if readErr != nil {
			return report, readErr
		}
		if len(entries) == 0 {
			report.Truncated = true
			return report, io.ErrNoProgress
		}
	}
	report.Truncated = true
	return report, nil
}
