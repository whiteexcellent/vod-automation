package core

import (
	"context"
	"net/http"
	"time"
)

// Logical staging accounting includes incomplete and unrecognized files
// inside canonical workspaces; it never follows symlinks, removes files or
// estimates reclaimable physical disk blocks from hardlinks.
type renderStoragePreview struct {
	LogicalBytes         int64  `json:"logical_bytes"`
	QuotaBytes           int64  `json:"quota_bytes"`
	AvailableBytes       int64  `json:"available_bytes"`
	FreeBytes            uint64 `json:"free_bytes"`
	ReserveBytes         int64  `json:"reserve_bytes"`
	ScratchHeadroomBytes int64  `json:"scratch_headroom_bytes"`
	ReadOnly             bool   `json:"read_only"`
	AccountingComplete   bool   `json:"accounting_complete"`
}

func (s *Server) renderStorage(w http.ResponseWriter, r *http.Request) {
	if s.Library == nil {
		jsonResponse(w, 503, map[string]string{"error": "Media library unavailable"})
		return
	}
	// Never queue an inventory scan behind an hours-long active writer.
	acquire, cancel := context.WithTimeout(r.Context(), 100*time.Millisecond)
	release, e := s.Library.Acquire(acquire)
	cancel()
	if e != nil {
		jsonResponse(w, 409, map[string]string{"error": "Media library is busy"})
		return
	}
	defer release()
	ctx, stop := context.WithTimeout(r.Context(), 10*time.Second)
	defer stop()
	used, e := fullRenderStagingUsage(ctx, s.Library)
	if e != nil {
		jsonResponse(w, 409, map[string]string{"error": "Render workspace accounting incomplete; retained evidence protected"})
		return
	}
	free, e := s.Library.FreeBytes()
	if e != nil {
		jsonResponse(w, 503, map[string]string{"error": "Free space unavailable"})
		return
	}
	jsonResponse(w, 200, renderStoragePreview{LogicalBytes: used, QuotaBytes: fullRenderStagingQuota, AvailableBytes: max(0, fullRenderStagingQuota-used), FreeBytes: free, ReserveBytes: s.Library.Reserve, ScratchHeadroomBytes: fullRenderScratchHeadroom, ReadOnly: true, AccountingComplete: true})
}
