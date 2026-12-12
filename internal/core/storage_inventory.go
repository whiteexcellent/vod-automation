package core

import (
	"context"
	"errors"
	"net/http"

	"github.com/whiteexcellent/vod-automation/internal/assets"
)

func (s *Server) storageInventory(w http.ResponseWriter, r *http.Request) {
	if s.Library == nil {
		jsonResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "Media library unavailable"})
		return
	}
	report, err := s.Library.Inventory(r.Context())
	switch {
	case errors.Is(err, assets.ErrBusy):
		jsonResponse(w, http.StatusConflict, map[string]string{"error": "Media library is busy"})
	case errors.Is(err, assets.ErrInventoryLimit):
		jsonResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "Media inventory exceeds scan limit"})
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		jsonResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "Media inventory scan interrupted"})
	case err != nil:
		// Filesystem and database errors can contain private paths or names.
		// Do not publish incomplete totals or forward the raw error to logs.
		jsonResponse(w, http.StatusInternalServerError, map[string]string{"error": "Media inventory unavailable"})
	default:
		jsonResponse(w, http.StatusOK, report)
	}
}
