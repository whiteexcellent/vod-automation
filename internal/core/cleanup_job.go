package core

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

const CleanupKind = "cleanup"

// The only permitted target is the canonical checkpoint pair for a
// registered successful download. No path, wildcard, age or directory input.
func (m MediaJobs) cleanupTarget(ctx context.Context, raw json.RawMessage) (exportSourceProof, error) {
	if !uniqueCleanupJSON(raw) {
		return exportSourceProof{}, jobs.ErrInvalid
	}
	p, err := m.verificationSource(ctx, raw)
	if err != nil {
		return p, err
	}
	j, err := m.Library.Store.Get(ctx, p.AssetID)
	if err != nil {
		return p, err
	}
	if (j.Kind != "media_download" && j.Kind != "media_hls_download") || j.State != jobs.Succeeded || j.CancelRequested || j.Progress != 100 {
		return p, jobs.ErrConflict
	}
	return p, nil
}

func (m MediaJobs) ValidateCleanup(ctx context.Context, r jobs.Request) error {
	if r.Kind != CleanupKind {
		return jobs.ErrInvalid
	}
	_, err := m.cleanupTarget(ctx, r.Payload)
	return err
}

func (m MediaJobs) Cleanup(ctx context.Context, j jobs.Job, _ func(int) error) jobs.Outcome {
	if j.Kind != CleanupKind || fmt.Sprintf("%x", sha256.Sum256(j.Payload)) != j.PayloadSHA256 {
		return fail(jobs.ErrInvalid)
	}
	p, err := m.cleanupTarget(ctx, j.Payload)
	if err != nil {
		return fail(jobs.ErrConflict)
	}
	guard := func(a jobs.Asset) error {
		if a.ID != p.AssetID || a.Bytes != p.Bytes || a.SHA256 != p.SHA256 {
			return jobs.ErrConflict
		}
		return m.Library.Store.CheckLeaseChecked(ctx, j)
	}
	if err = m.Library.Store.CheckLeaseChecked(ctx, j); err != nil {
		return fail(err)
	}
	cleaned, _, _, err := m.cleanupDownloadChecked(ctx, p.AssetID, math.MaxInt64, guard)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, jobs.ErrCancelRequested) {
			return fail(context.Canceled)
		}
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Download checkpoint cleanup could not be verified. Inspect the original job."}
	}
	result, _ := json.Marshal(struct {
		AssetID string `json:"asset_id"`
		Cleaned bool   `json:"cleaned"`
	}{p.AssetID, cleaned})
	return jobs.Outcome{State: jobs.Succeeded, Result: result}
}
