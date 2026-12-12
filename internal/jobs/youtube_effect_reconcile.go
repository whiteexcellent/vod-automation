package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"
)

// ReconcileYouTubeEffect commits positive evidence from a trusted Core
// reconciliation of the exact account and immutable job. It never queues
// provider writes. The read occurred outside SQLite; a changed snapshot,
// canceled job, active lease or canceled workflow cannot consume that proof.
func (s *Store) ReconcileYouTubeEffect(ctx context.Context, snapshot Job, account YouTubeAccount, result json.RawMessage) (Job, error) {
	if !youtubeEffectReviewable(snapshot) || !validYouTubeEffectProof(snapshot, account, result) {
		return Job{}, ErrConflict
	}
	raw, err := canonicalObject(result)
	if err != nil {
		return Job{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, err
	}
	defer tx.Rollback()
	if err = fenceStoreWrite(ctx, tx); err != nil {
		return Job{}, err
	}
	current, err := scanJob(tx.QueryRowContext(ctx, "SELECT "+columns+" FROM jobs WHERE id=?", snapshot.ID))
	if err != nil {
		return Job{}, err
	}
	if !youtubeEffectReviewable(current) || current.Kind != snapshot.Kind ||
		current.Attempts != snapshot.Attempts || current.Progress != snapshot.Progress ||
		current.Error != snapshot.Error || !current.UpdatedAt.Equal(snapshot.UpdatedAt) ||
		!current.CreatedAt.Equal(snapshot.CreatedAt) || !bytes.Equal(current.Payload, snapshot.Payload) ||
		!bytes.Equal(current.Result, snapshot.Result) || current.ChannelID != snapshot.ChannelID ||
		current.Priority != snapshot.Priority || !sameEffectTime(current.NotBefore, snapshot.NotBefore) ||
		!sameEffectTime(current.RetryNotBefore, snapshot.RetryNotBefore) ||
		!slices.Equal(current.DependsOn, snapshot.DependsOn) {
		return Job{}, ErrConflict
	}
	// Account deletion/recreation or identity changes must not consume an
	// observation made against a different account record.
	a, err := scanAccount(tx.QueryRowContext(ctx, "SELECT id,label,channel_id,created_ms FROM youtube_accounts WHERE id=?", account.ID))
	if errors.Is(err, ErrNotFound) {
		return Job{}, ErrConflict
	}
	if err != nil {
		return Job{}, err
	}
	if a.ChannelID != account.ChannelID || !a.CreatedAt.Equal(account.CreatedAt) {
		return Job{}, ErrConflict
	}
	j, err := scanJob(tx.QueryRowContext(ctx, `UPDATE jobs SET state='succeeded',progress=100,result=?,error='',lease_token='',lease_until_ms=0,
		updated_ms=MAX(updated_ms+1,CAST(unixepoch('subsec')*1000 AS INTEGER))
		WHERE id=? AND kind=? AND state='needs_review' AND attempts=? AND cancel_requested=0
		AND lease_token='' AND lease_until_ms=0 AND NOT `+dependencyUnreadySQL+`
		AND NOT EXISTS(SELECT 1 FROM workflows WHERE canceled=1 AND (download_job_id=jobs.id OR upload_job_id=jobs.id))
		RETURNING `+columns, raw, current.ID, current.Kind, current.Attempts))
	if errors.Is(err, ErrNotFound) {
		return Job{}, ErrConflict
	}
	if err != nil {
		return Job{}, err
	}
	if err = tx.Commit(); err != nil {
		return Job{}, err
	}
	return j, nil
}

func sameEffectTime(a, b *time.Time) bool {
	return a == nil && b == nil || a != nil && b != nil && a.Equal(*b)
}

func youtubeEffectReviewable(j Job) bool {
	return (j.Kind == "youtube_metadata" || j.Kind == "youtube_playlist_add") &&
		j.State == NeedsReview && !j.CancelRequested && j.LeaseToken == "" &&
		j.Attempts > 0 && j.DependencyStatus == DependenciesReady
}

type youtubeEffectVideo struct {
	ID      string `json:"id"`
	Snippet struct {
		ChannelID   string   `json:"channelId"`
		Title       string   `json:"title"`
		Description string   `json:"description"`
		CategoryID  string   `json:"categoryId"`
		Tags        []string `json:"tags"`
	} `json:"snippet"`
}

func validYouTubeEffectProof(j Job, account YouTubeAccount, result json.RawMessage) bool {
	if len(result) == 0 || len(result) > 1<<20 || account.ID == "" || account.ChannelID == "" {
		return false
	}
	var payload struct {
		AccountID   string    `json:"account_id"`
		VideoID     string    `json:"video_id"`
		PlaylistID  string    `json:"playlist_id"`
		Title       *string   `json:"title"`
		Description *string   `json:"description"`
		CategoryID  *string   `json:"category_id"`
		Tags        *[]string `json:"tags"`
	}
	var proof struct {
		Reconciled     bool               `json:"reconciled"`
		Proof          string             `json:"proof"`
		AccountID      string             `json:"account_id"`
		ChannelID      string             `json:"channel_id"`
		Video          youtubeEffectVideo `json:"video"`
		VideoID        string             `json:"video_id"`
		PlaylistID     string             `json:"playlist_id"`
		AlreadyPresent bool               `json:"already_present"`
	}
	if json.Unmarshal(j.Payload, &payload) != nil || json.Unmarshal(result, &proof) != nil ||
		payload.AccountID != account.ID || payload.VideoID == "" || !proof.Reconciled || proof.Proof != "current_provider_state" ||
		proof.AccountID != account.ID || proof.ChannelID != account.ChannelID {
		return false
	}
	if j.Kind == "youtube_metadata" {
		v := proof.Video
		if v.ID != payload.VideoID || v.Snippet.ChannelID != account.ChannelID ||
			(payload.Title == nil && payload.Description == nil && payload.CategoryID == nil && payload.Tags == nil) ||
			(payload.Title != nil && v.Snippet.Title != *payload.Title) ||
			(payload.Description != nil && v.Snippet.Description != *payload.Description) ||
			(payload.CategoryID != nil && v.Snippet.CategoryID != *payload.CategoryID) ||
			(payload.Tags != nil && !slices.Equal(v.Snippet.Tags, *payload.Tags)) {
			return false
		}
		// Do not erase evidence of a contradictory prior target/channel,
		// even if the requested video currently has the desired fields.
		if len(j.Result) > 0 {
			var prior struct {
				Video youtubeEffectVideo `json:"video"`
			}
			if json.Unmarshal(j.Result, &prior) != nil || prior.Video.ID != payload.VideoID ||
				(prior.Video.Snippet.ChannelID != "" && prior.Video.Snippet.ChannelID != account.ChannelID) {
				return false
			}
		}
		return true
	}
	if j.Kind == "youtube_playlist_add" {
		if payload.PlaylistID == "" || proof.PlaylistID != payload.PlaylistID || proof.VideoID != payload.VideoID || !proof.AlreadyPresent {
			return false
		}
		if len(j.Result) != 0 {
			var prior struct {
				PlaylistID string `json:"playlist_id"`
				VideoID    string `json:"video_id"`
			}
			if json.Unmarshal(j.Result, &prior) != nil || prior.PlaylistID != payload.PlaylistID || prior.VideoID != payload.VideoID {
				return false
			}
		}
		return true
	}
	return false
}
