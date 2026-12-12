package core

import (
	"context"
	"net/http"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

// queueChannelArchive creates an explicit, per-channel copy request from a
// successful source job. The client supplies only the source job identity.
func (s *Server) queueChannelArchive(w http.ResponseWriter, r *http.Request) {
	if s.ChannelArchive == nil || !s.Capabilities[jobs.ChannelArchiveKind].Available {
		s.failure(w, jobs.ErrConflict)
		return
	}
	var request struct {
		SourceJobID string `json:"source_job_id"`
	}
	if err := readJSON(w, r, &request); err != nil || !localID.MatchString(request.SourceJobID) {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	job, created, err := s.ChannelArchive.Queue(ctx, r.PathValue("id"), request.SourceJobID)
	if err != nil {
		s.failure(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
		if s.Bus != nil {
			s.Bus.Publish(jobs.Event{Type: "job", ID: job.ID, State: job.State})
		}
	}
	jsonResponse(w, status, job)
}
