package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/youtube"
)

var playlistID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

type playlistPayload struct {
	AccountID  string `json:"account_id"`
	PlaylistID string `json:"playlist_id"`
	VideoID    string `json:"video_id"`
}

func (m *YouTubeManager) validatePlaylist(ctx context.Context, r jobs.Request) error {
	var p playlistPayload
	if strictJSON(r.Payload, &p) != nil || !localID.MatchString(p.AccountID) || !playlistID.MatchString(p.PlaylistID) || !ytVideoID.MatchString(p.VideoID) {
		return jobs.ErrInvalid
	}
	_, e := m.store.YouTubeAccount(ctx, p.AccountID)
	return e
}
func (m *YouTubeManager) addPlaylist(ctx context.Context, j jobs.Job, progress func(int) error) jobs.Outcome {
	var p playlistPayload
	if strictJSON(j.Payload, &p) != nil {
		return fail(jobs.ErrInvalid)
	}
	if e := m.validatePlaylist(ctx, jobs.Request{Kind: j.Kind, Payload: j.Payload}); e != nil {
		return fail(e)
	}
	release, e := m.acquireJob(ctx, p.AccountID)
	if e != nil {
		return fail(e)
	}
	defer release()
	a, c, e := m.client(ctx, p.AccountID)
	if e != nil {
		return fail(e)
	}
	if e = progress(10); e != nil {
		if errors.Is(e, jobs.ErrCancelRequested) {
			return canceledBeforeEffect(e)
		}
		return fail(e)
	}
	guarded := youtube.WithMutationGuard(ctx, func(effectCtx context.Context) error { return m.beginEffect(effectCtx, j) })
	already, e := c.AddOwnedPlaylistItem(guarded, a.ChannelID, p.PlaylistID, p.VideoID)
	if e != nil {
		if errors.Is(e, jobs.ErrCancelRequested) {
			return canceledBeforeEffect(e)
		}
		return jobs.Outcome{State: jobs.NeedsReview, Message: "Playlist operation not confirmed; reconcile current membership before considering any further change."}
	}
	b, _ := json.Marshal(map[string]any{"playlist_id": p.PlaylistID, "video_id": p.VideoID, "already_present": already})
	return jobs.Outcome{State: jobs.Succeeded, Result: b}
}
func (s *Server) registerYouTubeManagement(mux *http.ServeMux) {
	if s.YouTube == nil {
		return
	}
	for _, kind := range []string{"videos", "playlists"} {
		mux.HandleFunc("GET /api/v1/youtube/accounts/{id}/"+kind, func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
			defer cancel()
			id := r.PathValue("id")
			if !localID.MatchString(id) {
				s.failure(w, jobs.ErrInvalid)
				return
			}
			release, e := s.YouTube.acquire(id)
			if e != nil {
				s.failure(w, e)
				return
			}
			defer release()
			a, c, e := s.YouTube.client(ctx, id)
			if e != nil {
				jsonResponse(w, 502, map[string]string{"error": "YouTube account verification failed."})
				return
			}
			var value any
			if kind == "videos" {
				value, e = c.OwnedVideos(ctx, a.ChannelID, r.URL.Query().Get("cursor"))
			} else {
				value, e = c.OwnedPlaylists(ctx, a.ChannelID, r.URL.Query().Get("cursor"))
			}
			if e != nil {
				jsonResponse(w, 502, map[string]string{"error": "YouTube listing unavailable; check account and quota."})
				return
			}
			jsonResponse(w, 200, value)
		})
	}
}
