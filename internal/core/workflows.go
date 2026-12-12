package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"
	_ "time/tzdata"
	"unicode"
	"unicode/utf8"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

var sourceIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)
var sourceChannelPattern = regexp.MustCompile(`^[a-z0-9_][a-z0-9_-]{0,24}$`)

type workflowInput struct {
	jobs.WorkflowSpec
	Authorized        bool            `json:"authorized"`
	CandidateID       json.RawMessage `json:"candidate_id,omitempty"`
	CandidateRevision json.RawMessage `json:"candidate_revision,omitempty"`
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
	for i := range items {
		s.checkWorkflowEditReviewStream(r.Context(), &items[i])
	}
	jsonResponse(w, 200, map[string]any{"items": items, "next_cursor": next})
}
func (s *Server) createWorkflow(w http.ResponseWriter, r *http.Request) {
	var in workflowInput
	if readJSON(w, r, &in) != nil || !in.Authorized {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	if (len(in.CandidateID) == 0) != (len(in.CandidateRevision) == 0) {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	var candidate *jobs.WorkflowCandidateRef
	if len(in.CandidateID) != 0 {
		candidate = &jobs.WorkflowCandidateRef{}
		if json.Unmarshal(in.CandidateID, &candidate.ID) != nil || json.Unmarshal(in.CandidateRevision, &candidate.Revision) != nil || candidate.ID == "" || candidate.Revision < 1 {
			s.failure(w, jobs.ErrInvalid)
			return
		}
		// Explicit candidate authorization is scoped to this running Core
		// and data identity. Legacy manual workflow clients remain valid.
		if !waveformRequestScope(r) || s.InstanceID == "" || r.Header.Get("X-VOD-Instance-ID") != s.InstanceID {
			s.failure(w, jobs.ErrConflict)
			return
		}
		dataID, err := s.Store.DataID(r.Context())
		if err != nil {
			s.failure(w, err)
			return
		}
		if r.Header.Get("X-VOD-Data-ID") != dataID {
			s.failure(w, jobs.ErrConflict)
			return
		}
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
	if p.LocalAssetID != "" {
		if !localID.MatchString(p.LocalAssetID) || p.URL != "" || p.HLS || p.QualityHeight != 0 {
			s.failure(w, jobs.ErrInvalid)
			return
		}
		kind = "media_verify_import"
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
	if p.ArchiveCopy && (p.ProfileRevision < 1 || p.AccountID != "") {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	if p.PostArchive != "" && (p.PostArchive != jobs.PostArchiveEditReview || !p.ArchiveCopy || p.StreamBroadcasterID == "") {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	// Idempotency is resolved before mutable capability/provider checks. An
	// exact retry returns the original workflow even if services are offline.
	var existing jobs.Workflow
	var lookupErr error
	if candidate != nil {
		existing, lookupErr = s.Store.WorkflowCandidateReplay(r.Context(), *candidate, p)
	} else {
		existing, lookupErr = s.Store.WorkflowBySource(r.Context(), p.Channel, p.SourceID)
	}
	if lookupErr == nil {
		oldSpec, _ := json.Marshal(existing.Spec)
		newSpec, _ := json.Marshal(p)
		if !bytes.Equal(oldSpec, newSpec) {
			s.failure(w, jobs.ErrConflict)
			return
		}
		if p.PostArchive != "" {
			existing, err = s.Store.Workflow(r.Context(), existing.ID)
			if err != nil {
				s.failure(w, err)
				return
			}
			s.checkWorkflowEditReviewStream(r.Context(), &existing)
		}
		jsonResponse(w, http.StatusOK, existing)
		return
	}
	if !errors.Is(lookupErr, jobs.ErrNotFound) {
		s.failure(w, lookupErr)
		return
	}
	if p.LocalAssetID != "" {
		a, e := importedWorkflowSource(r.Context(), s.Store, p.LocalAssetID)
		if e != nil {
			s.failure(w, e)
			return
		}
		if a.Name != p.Name || !strings.HasPrefix(assets.MediaType(a.Name), "video/") {
			s.failure(w, jobs.ErrInvalid)
			return
		}
	} else if validate(downloadPayload{URL: p.URL, Name: p.Name, QualityHeight: p.QualityHeight}) != nil {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	if !s.Capabilities[kind].Available {
		jsonResponse(w, 422, map[string]string{"error": "Requested download mode is unavailable"})
		return
	}
	if p.ArchiveCopy && !s.Capabilities[jobs.ChannelArchiveKind].Available {
		jsonResponse(w, 422, map[string]string{"error": "Requested physical channel archive is unavailable"})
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
	if p.StreamBroadcasterID != "" {
		if err = verifyWorkflowStream(r.Context(), s.Store, s.Chat, p); err != nil {
			s.failure(w, err)
			return
		}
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
	// Account/capability checks above may take time. Recheck the exact
	// signed interval immediately before the local workflow transaction.
	if err = verifyWorkflowStream(r.Context(), s.Store, s.Chat, p); err != nil {
		s.failure(w, err)
		return
	}
	var out jobs.Workflow
	var created bool
	if candidate != nil {
		out, created, err = s.Store.CreateWorkflowFromCandidate(r.Context(), p, *candidate)
	} else {
		out, created, err = s.Store.CreateWorkflow(r.Context(), p)
	}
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

// Signed stream evidence authenticates the interval, not the operator's media
// URL or file. No discovery or provider request is made here.
func verifyWorkflowStream(ctx context.Context, store *jobs.Store, archive *chat.Store, p jobs.WorkflowSpec) error {
	if p.StreamBroadcasterID == "" {
		return nil
	}
	if archive == nil {
		return jobs.ErrConflict
	}
	c, err := store.RegisteredChannel(ctx, "kick", p.Channel)
	if err != nil {
		return err
	}
	if c.BroadcasterID != p.StreamBroadcasterID {
		return jobs.ErrConflict
	}
	_, err = archive.MatchCompletedStream(ctx, p.Channel, p.StreamBroadcasterID, p.Start, p.End)
	return chatError(err)
}

type workflowEffectGuardKey struct{}
type workflowEffectGuard struct {
	jobID string
	check func(context.Context) error
}

// CheckWorkflowEffect rechecks a local workflow's current signed association
// at an effect boundary. A standalone job has no associated guard. The
// databases and provider remain separate systems: this is not an atomic lock.
func CheckWorkflowEffect(ctx context.Context) error {
	if guard, ok := ctx.Value(workflowEffectGuardKey{}).(workflowEffectGuard); ok {
		return guard.check(ctx)
	}
	return nil
}

func verifyWorkflowAssociation(ctx context.Context, store *jobs.Store, archive *chat.Store, w jobs.Workflow) (*jobs.WorkflowCandidate, error) {
	if w.Canceled || w.Error != "" {
		return nil, jobs.ErrConflict
	}
	if w.ChannelID != "" || w.Spec.StreamBroadcasterID != "" {
		registered, err := store.RegisteredKickChannelByID(ctx, w.ChannelID)
		if err != nil || registered.Slug != w.Spec.Channel ||
			(w.Spec.StreamBroadcasterID != "" && registered.BroadcasterID != w.Spec.StreamBroadcasterID) {
			return nil, jobs.ErrConflict
		}
	}
	candidate, err := store.WorkflowCandidateForWorkflow(ctx, w)
	if err != nil && !errors.Is(err, jobs.ErrNotFound) {
		return nil, err
	}
	if e := verifyWorkflowStream(ctx, store, archive, w.Spec); e != nil {
		return nil, jobs.ErrConflict
	}
	if err == nil {
		return &candidate, nil
	}
	return nil, nil
}

// The authorized source and private upload policy must still describe this
// exact child. A signed interval alone does not authorize a different URL,
// asset, account, or upload privacy.
func verifyWorkflowJobPayload(w jobs.Workflow, j jobs.Job) error {
	if w.ChannelID != j.ChannelID || j.CancelRequested {
		return jobs.ErrConflict
	}
	spec := w.Spec
	var expected map[string]any
	switch j.ID {
	case w.DownloadJobID:
		kind := "media_download"
		expected = map[string]any{"url": spec.URL, "name": spec.Name}
		if spec.HLS {
			kind = "media_hls_download"
		}
		if spec.QualityHeight != 0 {
			expected["quality_height"] = spec.QualityHeight
		}
		if spec.LocalAssetID != "" {
			kind = "media_verify_import"
			expected = map[string]any{"asset_id": spec.LocalAssetID}
		}
		if j.Kind != kind || len(j.DependsOn) != 0 {
			return jobs.ErrConflict
		}
	case w.UploadJobID:
		if j.Kind != "youtube_upload" || spec.AccountID == "" || spec.MadeForKids == nil ||
			spec.ArchiveCopy || spec.PostArchive != "" || len(j.DependsOn) != 1 || j.DependsOn[0] != w.DownloadJobID {
			return jobs.ErrConflict
		}
		assetID := w.DownloadJobID
		if spec.LocalAssetID != "" {
			assetID = spec.LocalAssetID
		}
		expected = map[string]any{"account_id": spec.AccountID, "asset_id": assetID, "title": spec.UploadTitle, "thumbnail_asset_id": spec.ThumbnailAssetID, "made_for_kids": *spec.MadeForKids, "privacy": "private"}
	case w.ArchiveJobID:
		p, err := jobs.ParseChannelArchivePayload(j.Payload)
		if err != nil || j.Kind != jobs.ChannelArchiveKind || !spec.ArchiveCopy ||
			p.ChannelID != w.ChannelID || p.SourceJobID != w.DownloadJobID || p.Name != spec.Name ||
			len(j.DependsOn) != 1 || j.DependsOn[0] != w.DownloadJobID {
			return jobs.ErrConflict
		}
		return nil
	default:
		return jobs.ErrConflict
	}
	raw, err := json.Marshal(expected)
	if err != nil || !bytes.Equal(raw, j.Payload) {
		return jobs.ErrConflict
	}
	return nil
}

// VerifyWorkflowJob is a read-only preflight for existing local review/resume
// paths. Unassociated standalone jobs retain their existing authorization.
func VerifyWorkflowJob(ctx context.Context, store *jobs.Store, archive *chat.Store, j jobs.Job) error {
	_, err := workflowEffectContext(ctx, store, archive, j)
	return err
}

// Pin the association across a multi-step execution/review. Separate jobs
// and chat databases cannot provide a cross-database atomic provider lock.
func workflowEffectContext(ctx context.Context, store *jobs.Store, archive *chat.Store, j jobs.Job) (context.Context, error) {
	if guard, ok := ctx.Value(workflowEffectGuardKey{}).(workflowEffectGuard); ok {
		if guard.jobID != j.ID {
			return ctx, jobs.ErrConflict
		}
		return ctx, guard.check(ctx)
	}
	w, err := store.WorkflowByJob(ctx, j.ID)
	if errors.Is(err, jobs.ErrNotFound) {
		return ctx, nil
	}
	if err != nil {
		return ctx, err
	}
	if err = verifyWorkflowJobPayload(w, j); err != nil {
		return ctx, err
	}
	candidate, err := verifyWorkflowAssociation(ctx, store, archive, w)
	if err != nil {
		return ctx, err
	}
	initial, err := json.Marshal(w.Spec)
	if err != nil {
		return ctx, jobs.ErrConflict
	}
	return context.WithValue(ctx, workflowEffectGuardKey{}, workflowEffectGuard{jobID: j.ID, check: func(effectCtx context.Context) error {
		current, err := store.WorkflowByJob(effectCtx, j.ID)
		if err != nil || current.ID != w.ID || current.ChannelID != w.ChannelID {
			return jobs.ErrConflict
		}
		raw, err := json.Marshal(current.Spec)
		if err != nil || !bytes.Equal(raw, initial) {
			return jobs.ErrConflict
		}
		job, err := store.Get(effectCtx, j.ID)
		if err != nil || job.Kind != j.Kind || job.ChannelID != j.ChannelID || !bytes.Equal(job.Payload, j.Payload) ||
			verifyWorkflowJobPayload(current, job) != nil {
			return jobs.ErrConflict
		}
		now, err := verifyWorkflowAssociation(effectCtx, store, archive, current)
		if err != nil || (candidate == nil) != (now == nil) ||
			(candidate != nil && (now.ID != candidate.ID || now.Revision != candidate.Revision || now.WorkflowID != candidate.WorkflowID)) {
			return jobs.ErrConflict
		}
		return nil
	}}), nil
}

// A later conflicting signed event must not trigger a new external effect.
// Recheck before the handler and carry a guard for each effect boundary.
func GuardWorkflowStream(store *jobs.Store, archive *chat.Store, next jobs.Handler) jobs.Handler {
	return func(ctx context.Context, j jobs.Job, progress func(int) error) jobs.Outcome {
		guarded, err := workflowEffectContext(ctx, store, archive, j)
		if err != nil {
			return jobs.Outcome{State: jobs.NeedsReview, Result: j.Result, Message: "Signed stream association is no longer verified; inspect before continuing."}
		}
		return next(guarded, j, progress)
	}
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
