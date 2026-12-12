package core

import (
	"net/http"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func (s *Server) getWorkflowProfile(w http.ResponseWriter, r *http.Request) {
	c, err := s.Store.RegisteredKickChannelByID(r.Context(), r.PathValue("id"))
	if err != nil {
		s.failure(w, err)
		return
	}
	p, err := s.Store.WorkflowProfile(r.Context(), c.Slug)
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 200, p)
}

// Saving a policy is not authorization to perform a provider write. The
// operator must still authorize each supplied source, and the upload handler
// independently revalidates credentials, ownership, media and visibility.
func (s *Server) setWorkflowProfile(w http.ResponseWriter, r *http.Request) {
	c, err := s.Store.RegisteredKickChannelByID(r.Context(), r.PathValue("id"))
	if err != nil {
		s.failure(w, err)
		return
	}
	var p jobs.WorkflowProfile
	if readJSON(w, r, &p) != nil || p.Revision < 0 || !p.ValidQualityPreference() {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	if p.Mode == "private_upload" {
		if !localID.MatchString(p.AccountID) || p.MadeForKids == nil || (p.ThumbnailAssetID != "" && !localID.MatchString(p.ThumbnailAssetID)) || s.YouTube == nil {
			s.failure(w, jobs.ErrInvalid)
			return
		}
		p.TitleTemplate = strings.TrimSpace(p.TitleTemplate)
		if _, err = workflowTitle(jobs.WorkflowSpec{Channel: c.Slug, SourceTitle: "Example", Start: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), TitleTemplate: p.TitleTemplate}); err != nil {
			s.failure(w, err)
			return
		}
		release, e := s.YouTube.acquire(p.AccountID)
		if e != nil {
			s.failure(w, e)
			return
		}
		defer release()
		if _, err = s.Store.YouTubeAccount(r.Context(), p.AccountID); err != nil {
			s.failure(w, err)
			return
		}
		if _, err = s.YouTube.thumbnail(r.Context(), p.ThumbnailAssetID); err != nil {
			s.failure(w, err)
			return
		}
	}
	updated, err := s.Store.SetWorkflowProfile(r.Context(), c.Slug, p)
	if err != nil {
		s.failure(w, err)
		return
	}
	if s.Bus != nil {
		s.Bus.Publish(jobs.Event{Type: "refresh"})
	}
	jsonResponse(w, 200, updated)
}
