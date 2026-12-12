package core

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

type workflowEditReviewLinkInput struct {
	Revision        int64  `json:"revision"`
	ProjectID       string `json:"project_id"`
	ProjectRevision int64  `json:"project_revision"`
	Confirmed       bool   `json:"confirmed"`
}

func (s *Server) checkWorkflowEditReviewStream(ctx context.Context, w *jobs.Workflow) {
	if w.EditReview == nil || w.EditReview.State != "awaiting_edit" {
		return
	}
	j, err := s.Store.Get(ctx, w.ArchiveJobID)
	if err != nil || VerifyWorkflowJob(ctx, s.Store, s.Chat, j) != nil {
		w.EditReview.State = "needs_review"
		w.EditReview.Revision = 0
	}
}

// Read only: never recreate a missing archive path while verifying a link.
func openExistingWorkflowArchiveDir(parent *os.Root, name string) (*os.Root, error) {
	before, err := parent.Lstat(name)
	if err != nil || !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
		return nil, jobs.ErrConflict
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		return nil, jobs.ErrConflict
	}
	f, err := root.Open(".")
	if err != nil {
		root.Close()
		return nil, jobs.ErrConflict
	}
	defer f.Close()
	after, err := f.Stat()
	if err != nil || !os.SameFile(before, after) || !channelArchiveSafeHandle(f, true) {
		root.Close()
		return nil, jobs.ErrConflict
	}
	return root, nil
}

func (s *Server) linkWorkflowEditReview(w http.ResponseWriter, r *http.Request) {
	// Both identities are mandatory for this new mutation, including an
	// exact historical retry. The loopback middleware also fences mismatches.
	if !waveformRequestScope(r) {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	actualData, err := s.Store.DataID(ctx)
	if err != nil {
		s.failure(w, err)
		return
	}
	if actualData != r.Header.Get("X-VOD-Data-ID") || s.InstanceID == "" || s.InstanceID != r.Header.Get("X-VOD-Instance-ID") {
		s.failure(w, jobs.ErrConflict)
		return
	}
	var raw json.RawMessage
	var in workflowEditReviewLinkInput
	if readJSON(w, r, &raw) != nil || !uniqueCleanupJSON(raw) || strictJSON(raw, &in) != nil ||
		!in.Confirmed || in.Revision != 1 || in.ProjectRevision < 1 || !localID.MatchString(in.ProjectID) || !localID.MatchString(r.PathValue("id")) {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	workflow, proof, err := s.Store.WorkflowEditReviewSnapshot(ctx, r.PathValue("id"))
	if err != nil {
		s.failure(w, err)
		return
	}
	stage := workflow.EditReview
	if stage != nil && stage.State == "linked" {
		// Exact retries report the historical link, even after project changes.
		if stage.ProjectID != in.ProjectID || stage.ProjectRevision != in.ProjectRevision {
			s.failure(w, jobs.ErrConflict)
			return
		}
		jsonResponse(w, 200, workflow)
		return
	}
	if stage == nil || stage.State != "awaiting_edit" || stage.Revision != in.Revision ||
		s.Library == nil || s.Library.Root == nil || s.Library.Store != s.Store ||
		!s.Capabilities["vod_workflows"].Available {
		s.failure(w, jobs.ErrConflict)
		return
	}
	archiveJob, err := s.Store.Get(ctx, workflow.ArchiveJobID)
	if err != nil {
		s.failure(w, jobs.ErrConflict)
		return
	}
	ctx, err = workflowEffectContext(ctx, s.Store, s.Chat, archiveJob)
	if err != nil {
		s.failure(w, err)
		return
	}
	project, err := s.Store.Project(ctx, in.ProjectID)
	if err != nil {
		s.failure(w, err)
		return
	}
	if project.Revision != in.ProjectRevision || validateVersionedProject(project.Document) != nil {
		s.failure(w, jobs.ErrConflict)
		return
	}
	var p multitrackProject
	if strictJSON(project.Document, &p) != nil || p.Kind != multitrackLongProjectKind {
		s.failure(w, jobs.ErrConflict)
		return
	}
	// A chat mapping may select only a subrange of this signed broadcast.
	if p.Chat != nil && (p.Chat.Channel != workflow.Spec.Channel ||
		p.Chat.Mapping.ArchiveStart.Before(workflow.Spec.Start) ||
		p.Chat.Mapping.ArchiveEnd.After(workflow.Spec.End)) {
		s.failure(w, jobs.ErrConflict)
		return
	}
	release, err := s.Library.Acquire(ctx)
	if err != nil {
		s.failure(w, err)
		return
	}
	defer release()
	if proof.Source.Asset.Bytes > s.Library.MaxBytes || s.Library.VerifyIntegrity(ctx, proof.Source.Asset.ID) != nil {
		s.failure(w, jobs.ErrConflict)
		return
	}
	archives, err := openExistingWorkflowArchiveDir(s.Library.Root, "channel-archives")
	if err != nil {
		s.failure(w, err)
		return
	}
	defer archives.Close()
	root, err := openExistingWorkflowArchiveDir(archives, proof.Payload.ChannelID)
	if err != nil {
		s.failure(w, err)
		return
	}
	defer root.Close()
	name, _, err := channelArchiveName(proof.Payload)
	if err != nil || verifyChannelArchiveFile(ctx, root, name, proof.Payload) != nil {
		s.failure(w, jobs.ErrConflict)
		return
	}
	// Recheck immediately before the DB CAS. Chat and jobs are separate DBs;
	// this is a local signed-evidence check, not an atomic cross-DB lock.
	if err = CheckWorkflowEffect(ctx); err != nil {
		s.failure(w, err)
		return
	}
	out, err := s.Store.LinkWorkflowEditReview(ctx, proof, project, in.Revision)
	if err != nil {
		s.failure(w, err)
		return
	}
	if s.Bus != nil {
		s.Bus.Publish(jobs.Event{Type: "refresh"})
	}
	jsonResponse(w, 200, out)
}
