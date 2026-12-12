package core

import (
	"context"
	"encoding/json"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/youtube"
)

// ReconcileEffect is an explicit, read-only continuation for a metadata or
// playlist mutation in needs_review. It marks the same job successful only
// when the desired effect is presently observable on the exact owned target.
// Absence, provider failure, cancellation or stale evidence leaves it unchanged.
func (m *YouTubeManager) ReconcileEffect(ctx context.Context, snapshot jobs.Job) (jobs.Job, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	if (snapshot.Kind != "youtube_metadata" && snapshot.Kind != "youtube_playlist_add") ||
		snapshot.State != jobs.NeedsReview || snapshot.CancelRequested || snapshot.LeaseToken != "" ||
		snapshot.Attempts < 1 || snapshot.DependencyStatus != jobs.DependenciesReady {
		return jobs.Job{}, jobs.ErrConflict
	}
	if err := m.Validate(ctx, jobs.Request{Kind: snapshot.Kind, Payload: snapshot.Payload}); err != nil {
		return jobs.Job{}, jobs.ErrConflict
	}
	var accountID string
	var metadata videoEditPayload
	var playlist playlistPayload
	switch snapshot.Kind {
	case "youtube_metadata":
		if strictJSON(snapshot.Payload, &metadata) != nil {
			return jobs.Job{}, jobs.ErrConflict
		}
		accountID = metadata.AccountID
	case "youtube_playlist_add":
		if strictJSON(snapshot.Payload, &playlist) != nil {
			return jobs.Job{}, jobs.ErrConflict
		}
		accountID = playlist.AccountID
	}
	if !localID.MatchString(accountID) {
		return jobs.Job{}, jobs.ErrConflict
	}
	release, err := m.acquire(accountID)
	if err != nil {
		return jobs.Job{}, err
	}
	defer release()
	account, client, err := m.client(ctx, accountID)
	if err != nil {
		return jobs.Job{}, jobs.ErrConflict
	}
	result := map[string]any{"reconciled": true, "proof": "current_provider_state", "account_id": account.ID, "channel_id": account.ChannelID}
	switch snapshot.Kind {
	case "youtube_metadata":
		v, match, err := client.CheckMetadata(ctx, metadata.VideoID, youtube.MetadataPatch{Title: metadata.Title, Description: metadata.Description, Tags: metadata.Tags, CategoryID: metadata.CategoryID})
		if err != nil || !match || v.ID != metadata.VideoID || v.Snippet.ChannelID != account.ChannelID {
			return jobs.Job{}, jobs.ErrConflict
		}
		result["video"] = v
	case "youtube_playlist_add":
		match, err := client.CheckOwnedPlaylistItem(ctx, account.ChannelID, playlist.PlaylistID, playlist.VideoID)
		if err != nil || !match {
			return jobs.Job{}, jobs.ErrConflict
		}
		result["playlist_id"] = playlist.PlaylistID
		result["video_id"] = playlist.VideoID
		result["already_present"] = true
	}
	report, err := json.Marshal(result)
	if err != nil {
		return jobs.Job{}, jobs.ErrConflict
	}
	return m.store.ReconcileYouTubeEffect(ctx, snapshot, account, report)
}
