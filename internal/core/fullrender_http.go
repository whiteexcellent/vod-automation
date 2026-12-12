package core

import (
	"errors"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"net/http"
)

// Bounded public summary; paths, raw lease tokens and complete receipts are
// never sent to the browser.
func (s *Server) fullRenderCheckpoint(w http.ResponseWriter, r *http.Request) {
	j, e := s.Store.Get(r.Context(), r.PathValue("id"))
	if e != nil {
		s.failure(w, e)
		return
	}
	if j.Kind != FullRenderKind {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	cp, e := s.Store.GetRenderCheckpoint(r.Context(), j.ID)
	if errors.Is(e, jobs.ErrNotFound) {
		jsonResponse(w, 200, map[string]any{"job_id": j.ID, "state": j.State, "initialized": false})
		return
	}
	if e != nil {
		s.failure(w, e)
		return
	}
	var bytes int64
	var through int64
	for _, r := range cp.Sections {
		bytes += r.Bytes
		through = r.EndMS
	}
	jsonResponse(w, 200, map[string]any{"job_id": j.ID, "state": j.State, "initialized": true, "plan_sha256": cp.PlanSHA256, "completed_sections": len(cp.Sections), "section_count": cp.SectionCount, "through_ms": through, "duration_ms": cp.EndMS, "staged_bytes": bytes, "final_proof": cp.Final != nil})
}
