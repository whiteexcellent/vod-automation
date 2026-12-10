package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/remote"
)

const Version = "0.3.2-dev"

type Capability struct {
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
}
type Server struct {
	Store             *jobs.Store
	Library           *assets.Library
	Chat              *chat.Store
	YouTube           *YouTubeManager
	Remote            *remote.Coordinator
	Agent             *Agent
	Bus               *jobs.Bus
	Mode              string
	InstanceID        string
	AllowedHosts      map[string]bool
	Capabilities      map[string]Capability
	ValidateJob       func(context.Context, jobs.Request) error
	ReconcileDownload DownloadReconciler
	Web               fs.FS
	Logger            *slog.Logger
	eventSlots        chan struct{}
}

func (s *Server) Handler() http.Handler {
	if s.Logger == nil {
		s.Logger = slog.Default()
	}
	s.eventSlots = make(chan struct{}, 16)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/health", s.health)
	mux.HandleFunc("GET /api/v1/jobs", s.listJobs)
	mux.HandleFunc("POST /api/v1/jobs", s.createJob)
	mux.HandleFunc("GET /api/v1/jobs/{id}", s.getJob)
	mux.HandleFunc("POST /api/v1/jobs/{id}/cancel", s.cancelJob)
	mux.HandleFunc("PUT /api/v1/jobs/{id}/schedule", s.setJobSchedule)
	mux.HandleFunc("POST /api/v1/jobs/{id}/resume", s.resumeJob)
	mux.HandleFunc("POST /api/v1/automation/pause", func(w http.ResponseWriter, r *http.Request) { s.pause(w, r, true) })
	mux.HandleFunc("POST /api/v1/automation/resume", func(w http.ResponseWriter, r *http.Request) { s.pause(w, r, false) })
	mux.HandleFunc("GET /api/v1/events", s.events)
	mux.HandleFunc("GET /api/v1/channels", s.listChannels)
	mux.HandleFunc("POST /api/v1/channels", s.createChannel)
	mux.HandleFunc("GET /api/v1/projects", s.listProjects)
	mux.HandleFunc("POST /api/v1/projects", s.createProject)
	mux.HandleFunc("GET /api/v1/projects/{id}", s.getProject)
	mux.HandleFunc("PUT /api/v1/projects/{id}", s.updateProject)
	mux.HandleFunc("GET /api/v1/assets", s.listAssets)
	mux.HandleFunc("POST /api/v1/assets", s.importAsset)
	mux.HandleFunc("GET /api/v1/assets/{id}/content", s.serveAsset)
	mux.HandleFunc("GET /api/v1/storage", s.storage)
	mux.HandleFunc("GET /api/v1/settings/resources", s.getResources)
	mux.HandleFunc("PUT /api/v1/settings/resources", s.putResources)
	mux.HandleFunc("POST /api/v1/settings/resources/profile/{profile}", s.changeResourceProfile)
	mux.HandleFunc("GET /api/v1/workflows", s.listWorkflows)
	mux.HandleFunc("POST /api/v1/workflows", s.createWorkflow)
	mux.HandleFunc("POST /api/v1/workflows/{id}/cancel", s.cancelWorkflow)
	if s.YouTube != nil {
		mux.HandleFunc("GET /api/v1/youtube/accounts", s.youtubeAccounts)
		mux.HandleFunc("POST /api/v1/youtube/accounts", s.createYouTubeAccount)
		mux.HandleFunc("DELETE /api/v1/youtube/accounts/{id}", s.deleteYouTubeAccount)
		mux.HandleFunc("POST /api/v1/youtube/accounts/{id}/authorize", s.authorizeYouTube)
		mux.HandleFunc("POST /api/v1/youtube/accounts/{id}/verify", s.verifyYouTube)
		mux.HandleFunc("GET /api/v1/youtube/accounts/{id}/status", s.youtubeStatus)
	}
	if s.Chat != nil {
		mux.HandleFunc("GET /api/v1/streams", s.streams)
		mux.HandleFunc("GET /api/v1/chat/messages", s.chatMessages)
		mux.HandleFunc("GET /api/v1/chat/coverage", s.chatCoverage)
		mux.HandleFunc("POST /api/v1/chat/import", s.chatImport)
		mux.HandleFunc("GET /api/v1/chat/export", s.chatExport)
	}
	s.registerRemote(mux)
	s.registerYouTubeManagement(mux)
	mux.HandleFunc("/", s.static)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The core binds only to loopback until a dedicated remote auth
		// boundary is configured. Reject DNS rebinding and foreign origins.
		if !s.AllowedHosts[strings.ToLower(r.Host)] {
			http.Error(w, "Unrecognized host", http.StatusForbidden)
			return
		}
		if host, _, err := net.SplitHostPort(r.RemoteAddr); err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
			http.Error(w, "Local connections only", http.StatusForbidden)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && origin != "http://"+strings.ToLower(r.Host) {
			http.Error(w, "Unrecognized origin", http.StatusForbidden)
			return
		}
		if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			http.Error(w, "Cross-site requests are not allowed", http.StatusForbidden)
			return
		}
		if id := r.Header.Get("X-VOD-Instance-ID"); id != "" && id != s.InstanceID {
			http.Error(w, "Core instance changed", http.StatusConflict)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' blob: data:; media-src 'self' blob:; style-src 'self' 'unsafe-inline'; script-src 'self'; object-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		mux.ServeHTTP(w, r)
	})
}
func jsonResponse(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
func (s *Server) failure(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	message := "Internal operation failed"
	switch {
	case errors.Is(err, jobs.ErrInvalid):
		status = http.StatusBadRequest
		message = "Invalid request"
	case errors.Is(err, jobs.ErrNotFound):
		status = http.StatusNotFound
		message = "Not found"
	case errors.Is(err, jobs.ErrConflict):
		status = http.StatusConflict
		message = "Conflicting change; refresh and try again"
	case errors.Is(err, assets.ErrSpace):
		status = http.StatusInsufficientStorage
		message = "Not enough free disk space"
	case errors.Is(err, assets.ErrBusy):
		status = http.StatusConflict
		message = "Another media operation is in progress"
	default:
		s.Logger.Error("request failed", "error", err)
	}
	jsonResponse(w, status, map[string]string{"error": message})
}
func strictJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return jobs.ErrInvalid
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return jobs.ErrInvalid
	}
	return nil
}
func readJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return jobs.ErrInvalid
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		return jobs.ErrInvalid
	}
	return strictJSON(body, dst)
}
func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	paused, err := s.Store.Paused(r.Context())
	if err != nil {
		s.failure(w, err)
		return
	}
	resources, err := s.Store.Resources(r.Context())
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 200, map[string]any{"status": "ok", "version": Version, "mode": s.Mode, "instance_id": s.InstanceID, "paused": paused, "capabilities": s.Capabilities, "resources": resources.Plan()})
}
func pagination(r *http.Request, def, max int) (string, int, error) {
	cursor := r.URL.Query().Get("cursor")
	limit := def
	if len(cursor) > 128 {
		return "", 0, jobs.ErrInvalid
	}
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > max {
			return "", 0, jobs.ErrInvalid
		}
		limit = n
	}
	return cursor, limit, nil
}
func (s *Server) listJobs(w http.ResponseWriter, r *http.Request) {
	cursor, limit, err := pagination(r, 50, 200)
	if err != nil {
		s.failure(w, err)
		return
	}
	items, next, err := s.Store.List(r.Context(), cursor, limit)
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 200, map[string]any{"items": items, "next_cursor": next})
}
func (s *Server) createJob(w http.ResponseWriter, r *http.Request) {
	var request jobs.Request
	if err := readJSON(w, r, &request); err != nil {
		s.failure(w, err)
		return
	}
	if strings.HasPrefix(request.Key, "workflow:") {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	// Unknown/disabled jobs must never silently enter a queue.
	if s.ValidateJob == nil || !s.Capabilities[request.Kind].Available {
		jsonResponse(w, http.StatusUnprocessableEntity, map[string]string{"error": "Job type is not available in this installation"})
		return
	}
	// Serialize account deletion with all new YouTube job creation. The
	// transaction-level deletion guard remains authoritative for queued jobs.
	if strings.HasPrefix(request.Kind, "youtube_") {
		if s.YouTube == nil {
			s.failure(w, jobs.ErrConflict)
			return
		}
		var account struct {
			ID string `json:"account_id"`
		}
		if json.Unmarshal(request.Payload, &account) != nil || !localID.MatchString(account.ID) {
			s.failure(w, jobs.ErrInvalid)
			return
		}
		release, err := s.YouTube.acquire(account.ID)
		if err != nil {
			s.failure(w, err)
			return
		}
		defer release()
	}
	if err := s.ValidateJob(r.Context(), request); err != nil {
		s.failure(w, err)
		return
	}
	j, created, err := s.Store.Create(r.Context(), request)
	if err != nil {
		s.failure(w, err)
		return
	}
	status := 200
	if created {
		status = 201
		s.Bus.Publish(jobs.Event{Type: "job", ID: j.ID, State: j.State})
	}
	jsonResponse(w, status, j)
}
func (s *Server) getJob(w http.ResponseWriter, r *http.Request) {
	j, err := s.Store.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 200, j)
}
func (s *Server) setJobSchedule(w http.ResponseWriter, r *http.Request) {
	type scheduleInput struct {
		Priority  *int       `json:"priority"`
		NotBefore *time.Time `json:"not_before"`
	}
	var input struct {
		scheduleInput
		Expected *scheduleInput `json:"expected"`
	}
	if err := readJSON(w, r, &input); err != nil || input.Priority == nil {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	var expected *jobs.Schedule
	if input.Expected != nil {
		if input.Expected.Priority == nil {
			s.failure(w, jobs.ErrInvalid)
			return
		}
		expected = &jobs.Schedule{Priority: *input.Expected.Priority, NotBefore: input.Expected.NotBefore}
	}
	j, err := s.Store.SetSchedule(r.Context(), r.PathValue("id"), jobs.Schedule{Priority: *input.Priority, NotBefore: input.NotBefore}, expected)
	if err != nil {
		s.failure(w, err)
		return
	}
	s.Bus.Publish(jobs.Event{Type: "job", ID: j.ID, State: j.State})
	jsonResponse(w, 200, j)
}

func (s *Server) cancelJob(w http.ResponseWriter, r *http.Request) {
	j, err := s.Store.Cancel(r.Context(), r.PathValue("id"))
	if err != nil {
		s.failure(w, err)
		return
	}
	s.Bus.Publish(jobs.Event{Type: "job", ID: j.ID, State: j.State})
	jsonResponse(w, 200, j)
}
func (s *Server) resumeJob(w http.ResponseWriter, r *http.Request) {
	j, err := s.Store.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		s.failure(w, err)
		return
	}
	if !s.Capabilities[j.Kind].Available {
		s.failure(w, jobs.ErrConflict)
		return
	}
	if j.Kind == "youtube_upload" && s.YouTube != nil {
		if err = s.YouTube.CanResume(r.Context(), j); err != nil {
			s.failure(w, err)
			return
		}
	} else if j.Kind == "media_download" || j.Kind == "media_hls_download" {
		if j.State == jobs.NeedsReview {
			if s.ReconcileDownload == nil {
				s.failure(w, jobs.ErrConflict)
				return
			}
			result, reconcileErr := s.ReconcileDownload(r.Context(), j)
			if reconcileErr != nil {
				if errors.Is(reconcileErr, ErrNoCompletedDownload) {
					jsonResponse(w, http.StatusConflict, map[string]string{"error": "No completed local file to reconcile; no new download was started."})
				} else {
					s.failure(w, reconcileErr)
				}
				return
			}
			j, err = s.Store.ReconcileDownloadedAsset(r.Context(), j.ID, result)
			if err != nil {
				s.failure(w, err)
				return
			}
			s.Bus.Publish(jobs.Event{Type: "job", ID: j.ID, State: j.State})
			jsonResponse(w, http.StatusOK, j)
			return
		}
		if j.State != jobs.WaitingSpace {
			s.failure(w, jobs.ErrConflict)
			return
		}
	} else if (j.Kind != "media_export" && j.Kind != "chat_overlay" && j.Kind != "composition_export") || j.State != jobs.WaitingSpace {
		s.failure(w, jobs.ErrConflict)
		return
	}
	j, err = s.Store.Requeue(r.Context(), j.ID, j.State)
	if err != nil {
		s.failure(w, err)
		return
	}
	s.Bus.Publish(jobs.Event{Type: "job", ID: j.ID, State: j.State})
	jsonResponse(w, 200, j)
}
func (s *Server) pause(w http.ResponseWriter, r *http.Request, paused bool) {
	if err := s.Store.SetPaused(r.Context(), paused); err != nil {
		s.failure(w, err)
		return
	}
	s.Bus.Publish(jobs.Event{Type: "automation"})
	jsonResponse(w, 200, map[string]bool{"paused": paused})
}
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	select {
	case s.eventSlots <- struct{}{}:
		defer func() { <-s.eventSlots }()
	default:
		http.Error(w, "Too many event clients", 429)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	controller := http.NewResponseController(w)
	send := func(e jobs.Event) error {
		_ = controller.SetWriteDeadline(time.Now().Add(10 * time.Second))
		data, err := json.Marshal(e)
		if err != nil {
			return err
		}
		if _, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e.Type, data); err != nil {
			return err
		}
		return controller.Flush()
	}
	events, unsubscribe := s.Bus.Subscribe()
	defer unsubscribe()
	if err := send(jobs.Event{Type: "refresh"}); err != nil {
		return
	}
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case e := <-events:
			if err := send(e); err != nil {
				return
			}
		case <-tick.C:
			if err := send(jobs.Event{Type: "refresh"}); err != nil {
				return
			}
		}
	}
}
func (s *Server) listChannels(w http.ResponseWriter, r *http.Request) {
	items, err := s.Store.Channels(r.Context())
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 200, map[string]any{"items": items})
}
func (s *Server) createChannel(w http.ResponseWriter, r *http.Request) {
	var p struct {
		Platform string `json:"platform"`
		Slug     string `json:"slug"`
	}
	if err := readJSON(w, r, &p); err != nil {
		s.failure(w, err)
		return
	}
	c, err := s.Store.CreateChannel(r.Context(), p.Platform, p.Slug)
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 201, c)
}

type projectInput struct {
	Name     string          `json:"name"`
	Document json.RawMessage `json:"document"`
	Revision int64           `json:"revision,omitempty"`
}

func (s *Server) listProjects(w http.ResponseWriter, r *http.Request) {
	cursor, limit, err := pagination(r, 20, 100)
	if err != nil {
		s.failure(w, err)
		return
	}
	items, next, err := s.Store.Projects(r.Context(), cursor, limit)
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 200, map[string]any{"items": items, "next_cursor": next})
}
func (s *Server) createProject(w http.ResponseWriter, r *http.Request) {
	var p projectInput
	if err := readJSON(w, r, &p); err != nil {
		s.failure(w, err)
		return
	}
	out, err := s.Store.CreateProject(r.Context(), p.Name, p.Document)
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 201, out)
}
func (s *Server) getProject(w http.ResponseWriter, r *http.Request) {
	p, err := s.Store.Project(r.Context(), r.PathValue("id"))
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 200, p)
}
func (s *Server) updateProject(w http.ResponseWriter, r *http.Request) {
	var p projectInput
	if err := readJSON(w, r, &p); err != nil {
		s.failure(w, err)
		return
	}
	out, err := s.Store.UpdateProject(r.Context(), r.PathValue("id"), p.Name, p.Document, p.Revision)
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 200, out)
}
func (s *Server) listAssets(w http.ResponseWriter, r *http.Request) {
	cursor, limit, err := pagination(r, 50, 200)
	if err != nil {
		s.failure(w, err)
		return
	}
	items, next, err := s.Store.Assets(r.Context(), cursor, limit)
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 200, map[string]any{"items": items, "next_cursor": next})
}
func (s *Server) importAsset(w http.ResponseWriter, r *http.Request) {
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || kind != "application/octet-stream" {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	if r.ContentLength < 1 || r.ContentLength > s.Library.MaxBytes {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	name := r.Header.Get("X-Filename")
	if name == "" {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	// Bound idle reads, while allowing large legitimate uploads.
	controller := http.NewResponseController(w)
	body := &deadlineReader{reader: http.MaxBytesReader(w, r.Body, s.Library.MaxBytes), controller: controller}
	a, err := s.Library.Import(r.Context(), name, r.ContentLength, body)
	_ = controller.SetReadDeadline(time.Time{})
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 201, a)
}

type deadlineReader struct {
	reader     io.Reader
	controller *http.ResponseController
}

func (d *deadlineReader) Read(p []byte) (int, error) {
	_ = d.controller.SetReadDeadline(time.Now().Add(60 * time.Second))
	return d.reader.Read(p)
}
func (s *Server) serveAsset(w http.ResponseWriter, r *http.Request) {
	a, file, err := s.Library.OpenAsset(r.Context(), r.PathValue("id"))
	if err != nil {
		s.failure(w, err)
		return
	}
	defer file.Close()
	w.Header().Set("Content-Type", assets.MediaType(a.Name))
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	// Range requests allow seeking without loading the original into RAM.
	http.ServeContent(w, r, a.Name, a.CreatedAt, file)
}
func (s *Server) storage(w http.ResponseWriter, r *http.Request) {
	free, err := s.Library.FreeBytes()
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 200, map[string]any{"free_bytes": free, "reserve_bytes": s.Library.Reserve, "max_import_bytes": s.Library.MaxBytes})
}
func (s *Server) static(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		jsonResponse(w, 404, map[string]string{"error": "Unknown endpoint"})
		return
	}
	if r.Method != "GET" && r.Method != "HEAD" {
		http.Error(w, "Method not allowed", 405)
		return
	}
	if s.Web == nil {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "VOD Automation Studio core is running. Build the Studio web assets to open the interface.")
		return
	}
	rel := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
	if rel == "" || rel == "." {
		rel = "index.html"
	}
	if !fs.ValidPath(rel) || strings.HasPrefix(rel, ".") || strings.Contains(rel, "/.") {
		http.NotFound(w, r)
		return
	}
	data, err := fs.Stat(s.Web, rel)
	if errors.Is(err, os.ErrNotExist) && !strings.Contains(path.Base(rel), ".") {
		rel = "index.html"
		data, err = fs.Stat(s.Web, rel)
	}
	if err != nil || !data.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	f, err := s.Web.Open(rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	if seeker, ok := f.(io.ReadSeeker); ok {
		http.ServeContent(w, r, rel, data.ModTime(), seeker)
		return
	}
	http.Error(w, "Static file is not seekable", 500)
}
