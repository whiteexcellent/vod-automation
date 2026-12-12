package core

import (
	"net/http"

	"github.com/whiteexcellent/vod-automation/internal/download"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func (s *Server) hlsQualities(w http.ResponseWriter, r *http.Request) {
	if !s.Capabilities["media_hls_download"].Available {
		jsonResponse(w, http.StatusUnprocessableEntity, map[string]string{"error": "HLS downloads unavailable"})
		return
	}
	var request struct {
		URL        string `json:"url"`
		Authorized bool   `json:"authorized"`
	}
	if readJSON(w, r, &request) != nil || !request.Authorized || download.ValidateHLSURL(request.URL) != nil {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	// This manifest inspection has no job lease. It must not bypass active
	// local payload accounting or a configured fail-closed transfer policy.
	if err := s.Store.CheckUnaccountedTransfer(r.Context()); err != nil {
		s.failure(w, jobs.ErrConflict)
		return
	}
	qualities, err := download.InspectHLS(r.Context(), request.URL)
	if err != nil {
		jsonResponse(w, http.StatusUnprocessableEntity, map[string]string{"error": "Could not inspect the authorized HLS playlist"})
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"variants": qualities})
}
