package core

import (
	"bytes"
	"context"
	"errors"

	"github.com/whiteexcellent/vod-automation/internal/download"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

// Recheck the exact review/waiting snapshot after acquiring the local media
// slot and after long-running verification. Store.ResumeDownload independently
// fences the same snapshot in its write transaction.
func checkDownloadSnapshot(ctx context.Context, store *jobs.Store, snapshot jobs.Job) error {
	current, err := store.Get(ctx, snapshot.ID)
	if err != nil {
		return err
	}
	if current.Kind != snapshot.Kind || current.State != snapshot.State || current.Attempts != snapshot.Attempts ||
		!current.UpdatedAt.Equal(snapshot.UpdatedAt) || !current.CreatedAt.Equal(snapshot.CreatedAt) ||
		current.PayloadSHA256 != snapshot.PayloadSHA256 || !bytes.Equal(current.Payload, snapshot.Payload) || !bytes.Equal(current.Result, snapshot.Result) || current.ChannelID != snapshot.ChannelID ||
		current.CancelRequested || current.LeaseToken != "" || current.DownloadResumeRequired != snapshot.DownloadResumeRequired {
		return jobs.ErrConflict
	}
	return nil
}

// A manual resume is permission to continue this exact durable job, never
// permission to start a new transfer after an uncertain external effect.
func (s *Server) resumeDownload(ctx context.Context, j jobs.Job) (jobs.Job, error) {
	if s.Library == nil || s.Store == nil || j.CancelRequested || j.LeaseToken != "" || (j.Kind != "media_download" && j.Kind != "media_hls_download") || (j.State != jobs.NeedsReview && j.State != jobs.WaitingSpace) {
		return jobs.Job{}, jobs.ErrConflict
	}
	guarded, err := workflowEffectContext(ctx, s.Store, s.Chat, j)
	if err != nil {
		return jobs.Job{}, err
	}
	ctx = guarded
	var p downloadPayload
	hls := j.Kind == "media_hls_download"
	validate := validateDownload
	if hls {
		validate = validateHLSDownload
	}
	if strictJSON(j.Payload, &p) != nil || validate(p) != nil {
		return jobs.Job{}, jobs.ErrInvalid
	}
	req, err := downloadRequestForJob(s.Library, j, p, 0)
	if err != nil {
		return jobs.Job{}, err
	}
	release, err := s.Library.Acquire(ctx)
	if err != nil {
		return jobs.Job{}, err
	}
	if err = checkDownloadSnapshot(ctx, s.Store, j); err != nil {
		release()
		return jobs.Job{}, err
	}
	_, assetErr := s.Store.Asset(ctx, j.ID)
	if assetErr != nil && !errors.Is(assetErr, jobs.ErrNotFound) {
		release()
		return jobs.Job{}, assetErr
	}
	// A registered output always takes precedence over transfer recovery.
	proof, proofErr := download.InspectCheckpoint(ctx, req, hls)
	if assetErr == nil || (proofErr == nil && proof.State == download.CheckpointPublished) {
		release()
		if j.State != jobs.NeedsReview || s.ReconcileDownload == nil {
			return jobs.Job{}, jobs.ErrConflict
		}
		if e := CheckWorkflowEffect(ctx); e != nil {
			return jobs.Job{}, e
		}
		result, e := s.ReconcileDownload(ctx, j)
		if e != nil {
			return jobs.Job{}, e
		}
		if e = checkDownloadSnapshot(ctx, s.Store, j); e != nil {
			return jobs.Job{}, e
		}
		if e = CheckWorkflowEffect(ctx); e != nil {
			return jobs.Job{}, e
		}
		updated, e := s.Store.ReconcileDownloadedAssetChecked(ctx, j, result)
		if e != nil {
			return jobs.Job{}, e
		}
		// Only the committed job result permits cleanup. A crash before this
		// transition must retain the HLS receipt and exact publication proof.
		_ = (MediaJobs{Library: s.Library}).CleanupCompletedDownload(ctx, updated.ID)
		return updated, nil
	}
	defer release()
	if proofErr != nil {
		return jobs.Job{}, jobs.ErrConflict
	}
	if err = req.CheckSpace(ctx, 1); err != nil {
		return jobs.Job{}, jobs.ErrConflict
	}
	if err = CheckWorkflowEffect(ctx); err != nil {
		return jobs.Job{}, err
	}
	if proof.State == download.CheckpointReady || (proof.State == download.CheckpointPartial && proof.CommittedBytes > 0) {
		return s.Store.ResumeDownload(ctx, j, jobs.DownloadResumeCheckpoint)
	}
	if proof.State == download.CheckpointAbsent && j.State == jobs.WaitingSpace && !j.DownloadResumeRequired {
		return s.Store.ResumeDownload(ctx, j, jobs.DownloadResumeFresh)
	}
	return jobs.Job{}, jobs.ErrConflict
}
