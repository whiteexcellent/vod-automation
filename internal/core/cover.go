package core

import (
	"context"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/cover"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

const CoverPersistenceCapability = "cover_persistence"

// registerCover belongs inside the existing loopback/admin middleware.
// No external provider calls, external paths or job execution are involved.
func (s *Server) registerCover(mux *http.ServeMux) {
	if s.Capabilities == nil {
		s.Capabilities = map[string]Capability{}
	}
	available := s.Store != nil && s.Library != nil && s.Library.Root != nil && s.Library.Store == s.Store && s.InstanceID != ""
	capability := Capability{Available: available}
	if !available {
		capability.Reason = "Local cover persistence is unavailable"
	}
	s.Capabilities[CoverPersistenceCapability] = capability
	mux.HandleFunc("GET /api/v1/covers", s.listCoverDrafts)
	mux.HandleFunc("POST /api/v1/covers", s.writeCoverDraft)
	mux.HandleFunc("GET /api/v1/covers/{id}", s.getCoverDraft)
	mux.HandleFunc("PUT /api/v1/covers/{id}", s.writeCoverDraft)
	mux.HandleFunc("POST /api/v1/covers/{id}/export", s.publishCover)
	mux.HandleFunc("GET /api/v1/covers/exports/{id}", s.getCoverExport)
	mux.HandleFunc("GET /api/v1/covers/media/{id}/content", s.serveCoverInput)
}

func (s *Server) coverScope(ctx context.Context, w http.ResponseWriter, dataID, instanceID string) bool {
	if !s.Capabilities[CoverPersistenceCapability].Available || s.Store == nil || s.Library == nil {
		jsonResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "Local cover persistence unavailable"})
		return false
	}
	if !cover.Hex(dataID, 16) || instanceID == "" || len(instanceID) > 128 {
		s.failure(w, jobs.ErrInvalid)
		return false
	}
	current, err := s.Store.DataID(ctx)
	if err != nil {
		s.failure(w, err)
		return false
	}
	if current != dataID || instanceID != s.InstanceID {
		s.failure(w, jobs.ErrConflict)
		return false
	}
	return true
}
func (s *Server) coverHeaders(w http.ResponseWriter, r *http.Request) bool {
	return s.coverScope(r.Context(), w, r.Header.Get("X-VOD-Data-ID"), r.Header.Get("X-VOD-Instance-ID"))
}

func coverBody(w http.ResponseWriter, r *http.Request, limit int) ([]byte, error) {
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || kind != "application/json" || r.ContentLength > int64(limit) {
		return nil, jobs.ErrInvalid
	}
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Now().Add(15 * time.Second))
	defer controller.SetReadDeadline(time.Time{})
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, int64(limit)))
	if err != nil {
		return nil, jobs.ErrInvalid
	}
	return raw, nil
}

func (s *Server) listCoverDrafts(w http.ResponseWriter, r *http.Request) {
	if !s.coverHeaders(w, r) {
		return
	}
	cursor, limit, err := pagination(r, 10, 20)
	if err != nil {
		s.failure(w, err)
		return
	}
	items, next, err := s.Store.CoverDrafts(r.Context(), cursor, limit)
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 200, map[string]any{"items": items, "next_cursor": next})
}
func (s *Server) getCoverDraft(w http.ResponseWriter, r *http.Request) {
	if !s.coverHeaders(w, r) {
		return
	}
	out, err := s.Store.CoverDraft(r.Context(), r.PathValue("id"))
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 200, out)
}
func (s *Server) writeCoverDraft(w http.ResponseWriter, r *http.Request) {
	if !s.coverHeaders(w, r) {
		return
	}
	raw, err := coverBody(w, r, cover.RecordLimit)
	if err != nil {
		s.failure(w, err)
		return
	}
	in, err := cover.DecodeDraftWrite(raw)
	if err != nil || (r.Method == "POST" && in.ExpectedRevision != 0) ||
		(r.Method == "PUT" && (in.ID != r.PathValue("id") || in.ExpectedRevision < 1)) {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	out, err := s.Store.WriteCoverDraft(r.Context(), in)
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 200, out)
}
func (s *Server) publishCover(w http.ResponseWriter, r *http.Request) {
	if !s.coverHeaders(w, r) {
		return
	}
	raw, err := coverBody(w, r, cover.ExportRequestLimit)
	if err != nil {
		s.failure(w, err)
		return
	}
	in, err := cover.DecodeExportWrite(raw)
	if err != nil {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	out, err := s.Library.PublishCover(ctx, r.PathValue("id"), in)
	if err != nil {
		s.failure(w, err)
		return
	}
	if s.Bus != nil {
		s.Bus.Publish(jobs.Event{Type: "refresh"})
	}
	jsonResponse(w, 200, out)
}
func (s *Server) getCoverExport(w http.ResponseWriter, r *http.Request) {
	if !s.coverHeaders(w, r) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	out, err := s.Library.ReadCoverPublication(ctx, r.PathValue("id"))
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 200, out)
}

// HTMLVideoElement range requests cannot set identity headers. Fence the
// entire URL against the exact catalog asset and local Core instance.
func (s *Server) serveCoverInput(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	keys := []string{"data_id", "instance_id", "sha256", "bytes"}
	ok := err == nil && len(q) == len(keys)
	for _, k := range keys {
		ok = ok && len(q[k]) == 1 && q.Get(k) != ""
	}
	size, sizeErr := strconv.ParseInt(q.Get("bytes"), 10, 64)
	id := r.PathValue("id")
	if !ok || sizeErr != nil || size < 1 || strconv.FormatInt(size, 10) != q.Get("bytes") ||
		!cover.Hex(id, 16) || !cover.Hex(q.Get("sha256"), 32) {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	if !s.coverScope(r.Context(), w, q.Get("data_id"), q.Get("instance_id")) {
		return
	}
	current, err := s.Store.CatalogAsset(r.Context(), id)
	if err != nil {
		s.failure(w, err)
		return
	}
	if current.Role == "review" || current.Bytes != size || current.SHA256 != q.Get("sha256") {
		s.failure(w, jobs.ErrConflict)
		return
	}
	a, f, err := s.Library.OpenAsset(r.Context(), id)
	if err != nil {
		s.failure(w, err)
		return
	}
	defer f.Close()
	if a.ID != id || a.Bytes != current.Bytes || a.SHA256 != current.SHA256 || a.Filename != current.Filename {
		s.failure(w, jobs.ErrConflict)
		return
	}
	w.Header().Set("Content-Type", assets.MediaType(a.Filename))
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	http.ServeContent(w, r, a.Name, a.CreatedAt, f)
}
