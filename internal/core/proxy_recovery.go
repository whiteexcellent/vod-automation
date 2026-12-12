package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

// The canonical pin includes legacy manually chosen ranges as well as planned
// source-pinned ranges. A later lease cannot substitute another source asset
// or silently change the profile, requested range, or durable job payload.
func proxyRecoveryPin(j jobs.Job, source jobs.Asset) (json.RawMessage, error) {
	sum := sha256.Sum256(j.Payload)
	return json.Marshal(map[string]any{
		"version": 1, "job_id": j.ID, "payload_sha256": hex.EncodeToString(sum[:]),
		"source_id": source.ID, "source_sha256": source.SHA256, "source_bytes": source.Bytes,
		"source_filename": source.Filename, "source_name": source.Name,
		"source_created_ms": source.CreatedAt.UnixMilli(), "profile_version": ProxyProfileVersion,
	})
}

func proxyRecoveryResult(p proxyPayload, source, asset jobs.Asset, report media.ProxyReport) proxyJobResult {
	return proxyJobResult{
		Asset: asset, SourceAssetID: source.ID, SourceSHA256: source.SHA256,
		Height: p.Height, StartMS: report.StartMS, EndMS: report.EndMS, Quality: report,
		ProfileVersion: ProxyProfileVersion, RequestedStartMS: p.StartMS, RequestedEndMS: p.EndMS,
	}
}

// Resume is the explicit same-job recovery entry point. A verified complete
// output receipt may be reconciled without FFmpeg or new file publication.
// Only a provably pre-encoder space wait may be queued again; a missing or
// incomplete receipt after encoding never licenses a fresh render.
func (m ProxyJobs) Resume(ctx context.Context, snapshot jobs.Job) (jobs.Job, error) {
	if ctx == nil || m.Library == nil || m.Library.Store == nil || m.Library.Root == nil ||
		!validProxyID(snapshot.ID) || snapshot.Kind != "media_proxy" ||
		(snapshot.State != jobs.NeedsReview && snapshot.State != jobs.WaitingSpace) ||
		snapshot.CancelRequested || snapshot.LeaseToken != "" || len(snapshot.Result) != 0 || snapshot.Attempts < 1 {
		return jobs.Job{}, jobs.ErrConflict
	}
	ctx, cancel := context.WithTimeout(ctx, media.MaxProxyDuration)
	defer cancel()
	release, err := m.Library.Acquire(ctx)
	if err != nil {
		return jobs.Job{}, err
	}
	defer release()

	// Reject a stale operator snapshot before hashing potentially large assets.
	current, err := m.Library.Store.Get(ctx, snapshot.ID)
	if err != nil {
		return jobs.Job{}, err
	}
	if current.State != snapshot.State || current.Attempts != snapshot.Attempts ||
		current.CancelRequested || current.LeaseToken != "" || !current.UpdatedAt.Equal(snapshot.UpdatedAt) ||
		!bytes.Equal(current.Payload, snapshot.Payload) || len(current.Result) != 0 {
		return jobs.Job{}, jobs.ErrConflict
	}
	storedPin, receipt, err := m.Library.Store.ProxyStage(ctx, snapshot.ID)
	if err != nil && !errors.Is(err, jobs.ErrNotFound) {
		return jobs.Job{}, err
	}
	if len(receipt) == 0 && snapshot.State != jobs.WaitingSpace {
		return jobs.Job{}, jobs.ErrConflict
	}
	p, source, err := m.parse(ctx, snapshot.Payload)
	if err != nil || source.ID == snapshot.ID {
		return jobs.Job{}, jobs.ErrConflict
	}
	if err = m.verifyExactProxyAsset(ctx, source); err != nil {
		return jobs.Job{}, err
	}
	pin, err := proxyRecoveryPin(snapshot, source)
	if err != nil {
		return jobs.Job{}, err
	}
	if len(storedPin) != 0 && !bytes.Equal(pin, storedPin) {
		return jobs.Job{}, jobs.ErrConflict
	}
	if len(receipt) == 0 {
		// The Store additionally requires the exact prepared phase (or the
		// first legacy space wait), and consumes that proof atomically.
		if err = m.ensureFresh(ctx, snapshot); err != nil {
			return jobs.Job{}, jobs.ErrConflict
		}
		if err = m.checkProxySourceRole(ctx, source); err != nil {
			return jobs.Job{}, err
		}
		return m.Library.Store.ResumeProxyFresh(ctx, snapshot, pin)
	}

	// Unverified encoder staging is never used. A published output is only
	// admissible with the sealed report and no leftover staging workspace.
	if _, err = m.Library.Root.Lstat(media.ProxyWorkspaceName(snapshot.ID + ".mp4")); !errors.Is(err, os.ErrNotExist) {
		return jobs.Job{}, jobs.ErrConflict
	}
	var report media.ProxyReport
	if !uniqueCleanupJSON(receipt) || strictJSON(receipt, &report) != nil ||
		report.Input.SizeBytes != source.Bytes || report.StartMS != p.StartMS ||
		(p.EndMS != 0 && report.EndMS != p.EndMS) {
		return jobs.Job{}, jobs.ErrConflict
	}
	a, err := m.verifyProxyOutput(ctx, snapshot.ID, report)
	if err != nil {
		return jobs.Job{}, err
	}
	result := proxyRecoveryResult(p, source, a, report)
	if !validProxyQuality(p, result, a) {
		return jobs.Job{}, jobs.ErrConflict
	}
	// The engine's duration tolerance is not coverage proof. Recovery adopts
	// only a complete audited range, not a partially playable derivative.
	lo, hi, complete := proxyPlaybackBounds(result)
	if !complete || lo != 0 || hi != result.EndMS-result.StartMS {
		return jobs.Job{}, jobs.ErrConflict
	}
	if registered, e := m.Library.Store.Asset(ctx, snapshot.ID); e == nil {
		a.CreatedAt = registered.CreatedAt
		if !sameProxyAsset(a, registered) {
			return jobs.Job{}, jobs.ErrConflict
		}
		result.Asset = registered
	} else if !errors.Is(e, jobs.ErrNotFound) {
		return jobs.Job{}, e
	}

	// Recheck exact source and output after all proof construction. The media
	// lock serializes app-owned catalog/file operations; the Store transaction
	// separately fences the operator snapshot, asset identity, and receipt.
	if err = m.verifyExactProxyAsset(ctx, source); err != nil {
		return jobs.Job{}, err
	}
	if _, err = m.verifyProxyOutput(ctx, snapshot.ID, report); err != nil {
		return jobs.Job{}, err
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return jobs.Job{}, err
	}
	if err = m.checkProxySourceRole(ctx, source); err != nil {
		return jobs.Job{}, err
	}
	return m.Library.Store.ReconcileProxyStage(ctx, snapshot, pin, receipt, a, raw)
}
