package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"
	_ "time/tzdata"
	"unicode"
	"unicode/utf8"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

var sourceIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)
var sourceChannelPattern = regexp.MustCompile(`^[a-z0-9_][a-z0-9_-]{0,24}$`)

type workflowInput struct {
	jobs.WorkflowSpec
	Authorized bool `json:"authorized"`
}

func workflowTitle(spec jobs.WorkflowSpec) (string, error) {
	template := spec.TitleTemplate
	if template == "" {
		template = "{source_title} | {date}"
	}
	if len(template) > 512 || !utf8.ValidString(template) {
		return "", jobs.ErrInvalid
	}
	rest := strings.NewReplacer("{source_title}", "", "{channel}", "", "{date}", "").Replace(template)
	if strings.ContainsAny(rest, "{}") {
		return "", jobs.ErrInvalid
	}
	loc, err := time.LoadLocation("Europe/Istanbul")
	if err != nil {
		return "", err
	}
	title := strings.TrimSpace(strings.NewReplacer("{source_title}", spec.SourceTitle, "{channel}", spec.Channel, "{date}", spec.Start.In(loc).Format("2006-01-02")).Replace(template))
	if !validTitle(title) || strings.IndexFunc(title, unicode.IsControl) >= 0 {
		return "", jobs.ErrInvalid
	}
	return title, nil
}

func (s *Server) listWorkflows(w http.ResponseWriter, r *http.Request) {
	cursor, limit, err := pagination(r, 30, 100)
	if err != nil {
		s.failure(w, err)
		return
	}
	items, next, err := s.Store.Workflows(r.Context(), cursor, limit)
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 200, map[string]any{"items": items, "next_cursor": next})
}
func (s *Server) createWorkflow(w http.ResponseWriter, r *http.Request) {
	var in workflowInput
	if readJSON(w, r, &in) != nil || !in.Authorized {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	p := in.WorkflowSpec
	var err error
	p.Channel = strings.ToLower(strings.TrimSpace(p.Channel))
	p.SourceID = strings.TrimSpace(p.SourceID)
	p.Start = p.Start.UTC()
	p.End = p.End.UTC()
	p.SourceTitle = strings.TrimSpace(p.SourceTitle)
	if !sourceChannelPattern.MatchString(p.Channel) || !sourceIDPattern.MatchString(p.SourceID) || p.SourceTitle == "" || len(p.SourceTitle) > 512 || !utf8.ValidString(p.SourceTitle) || strings.IndexFunc(p.SourceTitle, unicode.IsControl) >= 0 || p.Start.Year() < 2000 || p.End.Sub(p.Start) <= 0 || p.End.Sub(p.Start) > 7*24*time.Hour || p.End.After(time.Now().Add(2*time.Minute)) || p.UploadTitle != "" {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	kind := "media_download"
	validate := validateDownload
	if p.HLS {
		kind = "media_hls_download"
		validate = validateHLSDownload
	}
	if p.AccountID != "" {
		if !localID.MatchString(p.AccountID) || p.MadeForKids == nil || (p.ThumbnailAssetID != "" && !localID.MatchString(p.ThumbnailAssetID)) {
			s.failure(w, jobs.ErrInvalid)
			return
		}
		p.UploadTitle, err = workflowTitle(p)
		if err != nil {
			s.failure(w, err)
			return
		}
	} else if p.TitleTemplate != "" || p.ThumbnailAssetID != "" || p.MadeForKids != nil {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	// Idempotency is resolved before mutable capability/provider checks. An
	// exact retry returns the original workflow even if services are offline.
	existing, lookupErr := s.Store.WorkflowBySource(r.Context(), p.Channel, p.SourceID)
	if lookupErr == nil {
		oldSpec, _ := json.Marshal(existing.Spec)
		newSpec, _ := json.Marshal(p)
		if !bytes.Equal(oldSpec, newSpec) {
			s.failure(w, jobs.ErrConflict)
			return
		}
		jsonResponse(w, http.StatusOK, existing)
		return
	}
	if !errors.Is(lookupErr, jobs.ErrNotFound) {
		s.failure(w, lookupErr)
		return
	}
	if validate(downloadPayload{URL: p.URL, Name: p.Name}) != nil {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	if !s.Capabilities[kind].Available {
		jsonResponse(w, 422, map[string]string{"error": "Requested download mode is unavailable"})
		return
	}
	found, err := s.Store.ChannelExists(r.Context(), "kick", p.Channel)
	if err != nil {
		s.failure(w, err)
		return
	}
	if !found {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	if p.AccountID != "" {
		if s.YouTube == nil || !s.Capabilities["youtube_upload"].Available {
			s.failure(w, jobs.ErrInvalid)
			return
		}
		release, lockErr := s.YouTube.acquire(p.AccountID)
		if lockErr != nil {
			s.failure(w, lockErr)
			return
		}
		defer release()
		if _, err = s.Store.YouTubeAccount(r.Context(), p.AccountID); err != nil {
			s.failure(w, err)
			return
		}
		status, e := s.YouTube.Status(r.Context(), p.AccountID)
		if e != nil {
			s.failure(w, e)
			return
		}
		if status["status"] != "connected" {
			jsonResponse(w, 409, map[string]string{"error": "Connect and verify the selected YouTube account first"})
			return
		}
		if _, err = s.YouTube.thumbnail(r.Context(), p.ThumbnailAssetID); err != nil {
			s.failure(w, err)
			return
		}
	}
	out, created, err := s.Store.CreateWorkflow(r.Context(), p)
	if err != nil {
		s.failure(w, err)
		return
	}
	status := 200
	if created {
		status = 201
		s.Bus.Publish(jobs.Event{Type: "refresh"})
	}
	jsonResponse(w, status, out)
}
func (s *Server) cancelWorkflow(w http.ResponseWriter, r *http.Request) {
	out, err := s.Store.CancelWorkflow(r.Context(), r.PathValue("id"))
	if err != nil {
		s.failure(w, err)
		return
	}
	s.Bus.Publish(jobs.Event{Type: "refresh"})
	jsonResponse(w, 200, out)
}
