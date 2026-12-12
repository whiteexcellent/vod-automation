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
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/chat"
	"github.com/whiteexcellent/vod-automation/internal/diagnostics"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
	"github.com/whiteexcellent/vod-automation/internal/remote"
)

const Version = "0.3.2-dev"

type Capability struct {
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
}
type Server struct {
	Store                *jobs.Store
	Library              *assets.Library
	Chat                 *chat.Store
	YouTube              *YouTubeManager
	KickSubscriptions    *KickSubscriptionManager
	Remote               *remote.Coordinator
	RemoteResumable      *remote.ResumableArtifacts
	RemoteResumableProbe func(context.Context, string) (media.MediaInfo, error)
	Agent                *Agent
	Bus                  *jobs.Bus
	Mode                 string
	InstanceID           string
	AllowedHosts         map[string]bool
	Capabilities         map[string]Capability
	ValidateJob          func(context.Context, jobs.Request) error
	PlanProxyRanges      func(context.Context, ProxyRangeRequest) (ProxyRangePlan, error)
	ProxyJobs            *ProxyJobs
	ChannelArchive       *ChannelArchiveJobs
	FullRender           *MultitrackJobs
	ReconcileDownload    DownloadReconciler
	DiagnosticsHealth    *diagnostics.HealthStore
	DiagnosticsEnabled   bool
	SupportReport        http.Handler
	Web                  fs.FS
	Logger               *slog.Logger
	eventSlots           chan struct{}
}

func (s *Server) Handler() http.Handler {
	if s.Logger == nil {
		s.Logger = slog.Default()
	}
	s.eventSlots = make(chan struct{}, 16)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/health", s.health)
	if s.DiagnosticsEnabled && s.DiagnosticsHealth != nil {
		mux.HandleFunc("GET /api/v1/diagnostics/health", s.diagnosticsHealth)
	}
	if s.DiagnosticsEnabled && s.DiagnosticsHealth != nil && s.SupportReport != nil {
		mux.Handle("POST "+SupportReportPath, s.SupportReport)
	}
	mux.HandleFunc("GET /api/v1/jobs", s.listJobs)
	mux.HandleFunc("POST /api/v1/jobs", s.createJob)
	mux.HandleFunc("GET /api/v1/jobs/{id}", s.getJob)
	mux.HandleFunc("GET /api/v1/jobs/{id}/render-checkpoint", s.fullRenderCheckpoint)
	mux.HandleFunc("POST /api/v1/jobs/{id}/cancel", s.cancelJob)
	mux.HandleFunc("POST /api/v1/jobs/cancel-queued", s.cancelQueued)
	mux.HandleFunc("PUT /api/v1/jobs/{id}/schedule", s.setJobSchedule)
	mux.HandleFunc("POST /api/v1/jobs/{id}/resume", s.resumeJob)
	mux.HandleFunc("POST /api/v1/automation/pause", func(w http.ResponseWriter, r *http.Request) { s.pause(w, r, true) })
	mux.HandleFunc("POST /api/v1/automation/resume", func(w http.ResponseWriter, r *http.Request) { s.pause(w, r, false) })
	mux.HandleFunc("GET /api/v1/events", s.events)
	mux.HandleFunc("GET /api/v1/channels", s.listChannels)
	mux.HandleFunc("POST /api/v1/channels", s.createChannel)
	mux.HandleFunc("PUT /api/v1/channels/{id}/tracking", s.setChannelTracking)
	mux.HandleFunc("GET /api/v1/channels/{id}/queue", s.channelQueue)
	mux.HandleFunc("PUT /api/v1/channels/{id}/queue", s.setChannelQueue)
	mux.HandleFunc("GET /api/v1/channels/{id}/jobs", s.listChannelJobs)
	mux.HandleFunc("POST /api/v1/channels/{id}/archive", s.queueChannelArchive)
	mux.HandleFunc("GET /api/v1/channels/{id}/profile", s.getWorkflowProfile)
	mux.HandleFunc("PUT /api/v1/channels/{id}/profile", s.setWorkflowProfile)
	mux.HandleFunc("GET /api/v1/channels/{id}/subscriptions", s.kickSubscriptionPlan)
	mux.HandleFunc("POST /api/v1/channels/{id}/subscriptions", s.kickSubscriptionApply)
	mux.HandleFunc("GET /api/v1/projects", s.listProjects)
	mux.HandleFunc("POST /api/v1/projects", s.createProject)
	mux.HandleFunc("GET /api/v1/projects/{id}", s.getProject)
	mux.HandleFunc("PUT /api/v1/projects/{id}", s.updateProject)
	mux.HandleFunc("GET /api/v1/assets", s.listAssets)
	mux.HandleFunc("GET /api/v1/assets/{id}", s.getAsset)
	mux.HandleFunc("POST /api/v1/assets", s.importAsset)
	mux.HandleFunc("GET /api/v1/assets/{id}/content", s.serveAsset)
	mux.HandleFunc("GET /api/v1/storage", s.storage)
	mux.HandleFunc("GET /api/v1/storage/inventory", s.storageInventory)
	mux.HandleFunc("GET /api/v1/storage/proxies", s.proxyStorage)
	mux.HandleFunc("GET /api/v1/storage/render-workspaces", s.renderStorage)
	mux.HandleFunc("POST /api/v1/proxies/plan", s.proxyRangePlan)
	mux.HandleFunc("POST /api/v1/downloads/hls/qualities", s.hlsQualities)
	mux.HandleFunc("GET /api/v1/settings/resources", s.getResources)
	mux.HandleFunc("PUT /api/v1/settings/resources", s.putResources)
	mux.HandleFunc("POST /api/v1/settings/resources/profile/{profile}", s.changeResourceProfile)
	mux.HandleFunc("GET /api/v1/workflows", s.listWorkflows)
	mux.HandleFunc("POST /api/v1/workflows", s.createWorkflow)
	mux.HandleFunc("POST /api/v1/workflows/{id}/cancel", s.cancelWorkflow)
	mux.HandleFunc("POST /api/v1/workflows/{id}/edit-review/link", s.linkWorkflowEditReview)
	if s.YouTube != nil {
		mux.HandleFunc("GET /api/v1/youtube/accounts", s.youtubeAccounts)
		mux.HandleFunc("POST /api/v1/youtube/accounts", s.createYouTubeAccount)
		mux.HandleFunc("DELETE /api/v1/youtube/accounts/{id}", s.deleteYouTubeAccount)
		mux.HandleFunc("POST /api/v1/youtube/accounts/{id}/authorize", s.authorizeYouTube)
		mux.HandleFunc("POST /api/v1/youtube/accounts/{id}/verify", s.verifyYouTubeWithDiagnostics)
		mux.HandleFunc("GET /api/v1/youtube/accounts/{id}/status", s.youtubeStatus)
	}
	if s.Chat != nil {
		mux.HandleFunc("GET /api/v1/streams", s.streams)
		mux.HandleFunc("GET /api/v1/chat/messages", s.chatMessages)
		mux.HandleFunc("GET /api/v1/chat/coverage", s.chatCoverage)
		mux.HandleFunc("POST /api/v1/chat/import", s.chatImport)
		mux.HandleFunc("POST /api/v1/chat/import/queue/{nonce}", s.queueChatImport)
		mux.HandleFunc("GET /api/v1/chat/export", s.chatExport)
	}
	s.registerRemote(mux)
	s.registerYouTubeManagement(mux)
	s.registerCover(mux)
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
		if expected := r.Header.Get("X-VOD-Data-ID"); expected != "" {
			// Stale-write fence for local project operations, not authentication.
			actual, err := s.Store.DataID(r.Context())
			if err != nil {
				s.failure(w, err)
				return
			}
			if actual != expected {
				jsonResponse(w, http.StatusConflict, map[string]string{"error": "Core data directory changed; inspect the project before retrying."})
				return
			}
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
	case errors.Is(err, jobs.ErrNotFound), errors.Is(err, os.ErrNotExist):
		status = http.StatusNotFound
		message = "Not found"
	case errors.Is(err, jobs.ErrDuplicateTransfer):
		status = http.StatusConflict
		message = "Matching transfer already exists. Inspect the original job; a new key cannot repeat it."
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
		if s.Logger != nil {
			s.Logger.Error("request failed", "class", safeFailureClass(err))
		}
	}
	jsonResponse(w, status, map[string]string{"error": message})
}

// Errors may wrap provider bodies, paths, identifiers or credential-adjacent
// data. Diagnostics retain only a closed class; raw errors never reach logs.
func safeFailureClass(err error) string {
	switch {
	case err == nil:
		return "none"
	case errors.Is(err, jobs.ErrInvalid):
		return "invalid"
	case errors.Is(err, jobs.ErrNotFound), errors.Is(err, os.ErrNotExist):
		return "not_found"
	case errors.Is(err, jobs.ErrConflict), errors.Is(err, jobs.ErrDuplicateTransfer):
		return "conflict"
	case errors.Is(err, assets.ErrSpace):
		return "space"
	case errors.Is(err, assets.ErrBusy):
		return "busy"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	default:
		return "internal"
	}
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
	resources, err := s.Store.ResourceSnapshot(r.Context())
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 200, map[string]any{"status": "ok", "version": Version, "mode": s.Mode, "instance_id": s.InstanceID, "data_id": resources.DataID, "paused": paused, "capabilities": s.Capabilities, "resources": resources.Plan()})
}

// diagnosticsHealth exposes only the trusted in-process sampler snapshot.
// The route is registered by authenticated startup only and is still wrapped
// by the outer AdminGate. No client-supplied health, paths or provider state
// are accepted or inferred.
func (s *Server) diagnosticsHealth(w http.ResponseWriter, r *http.Request) {
	if s == nil || !s.DiagnosticsEnabled || s.DiagnosticsHealth == nil || r == nil || r.URL == nil ||
		r.URL.Path != "/api/v1/diagnostics/health" || r.URL.RawPath != "" ||
		r.URL.RawQuery != "" || r.URL.ForceQuery {
		http.NotFound(w, r)
		return
	}
	now := time.Now().UTC()
	w.Header().Set("Cache-Control", "no-store")
	jsonResponse(w, http.StatusOK, map[string]any{
		"observed_at": now.Format(time.RFC3339Nano),
		"samples":     s.DiagnosticsHealth.Snapshot(now, 2*time.Minute),
	})
}

type observedStatusWriter struct {
	http.ResponseWriter
	status int
}

func (w *observedStatusWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *observedStatusWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}

// verifyYouTubeWithDiagnostics records OAuth readiness only after the existing
// explicit verification handler has returned HTTP 200. Saved tokens and
// configured accounts alone never create a healthy observation.
func (s *Server) verifyYouTubeWithDiagnostics(w http.ResponseWriter, r *http.Request) {
	observed := &observedStatusWriter{ResponseWriter: w}
	s.verifyYouTube(observed, r)
	if observed.status == http.StatusOK && s.DiagnosticsEnabled && s.DiagnosticsHealth != nil {
		_ = s.DiagnosticsHealth.Observe(diagnostics.OAuthConnected, 1, time.Now(), true)
	}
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
	var raw json.RawMessage
	var request jobs.Request
	if err := readJSON(w, r, &raw); err != nil || strictJSON(raw, &request) != nil {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	if (request.Kind == VerifyMediaKind || request.Kind == CleanupKind) && (!waveformRequestScope(r) || r.Header.Get("X-VOD-Instance-ID") != s.InstanceID) {
		s.failure(w, jobs.ErrConflict)
		return
	}
	// Reserve a fresh nonce per explicit waveform analysis, rather than
	// caching by source/range across decoder versions. A retry of the
	// *same* uncertain HTTP submission retains its exact nonce and payload.
	if request.Kind == AudioWaveformKind {
		if !waveformRequestScope(r) {
			s.failure(w, jobs.ErrConflict)
			return
		}
		if err := normalizeWaveformCreate(raw, &request); err != nil {
			s.failure(w, err)
			return
		}
	} else if strings.HasPrefix(request.Key, waveformRunPrefix) {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	if strings.HasPrefix(request.Key, "workflow:") || request.Kind == "channel_archive" || strings.HasPrefix(request.Key, "channel-archive:") {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	// Unknown/disabled jobs must never silently enter a queue.
	if request.Kind == jobs.ChatImportKind {
		s.failure(w, jobs.ErrInvalid)
		return
	}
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
	if request.Kind == FullRenderKind {
		key, err := fullRenderJobKey(request.Payload)
		if err != nil {
			s.failure(w, err)
			return
		}
		request.Key = key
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

const waveformRunPrefix = "waveform-run:"

// Other job envelopes retain their legacy decoding rules. This new
// read-only job admits only an explicit, canonical, unscheduled request.
func normalizeWaveformCreate(raw json.RawMessage, request *jobs.Request) error {
	if len(raw) > 4096 || !uniqueCleanupJSON(raw) || request.Kind != AudioWaveformKind ||
		!strings.HasPrefix(request.Key, waveformRunPrefix) || !localID.MatchString(strings.TrimPrefix(request.Key, waveformRunPrefix)) {
		return jobs.ErrInvalid
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || len(fields) != 3 {
		return jobs.ErrInvalid
	}
	for _, key := range []string{"kind", "idempotency_key", "payload"} {
		if v, ok := fields[key]; !ok || bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return jobs.ErrInvalid
		}
	}
	p, err := decodeAudioWaveformPayload(request.Payload)
	if err != nil {
		return err
	}
	request.Payload, err = json.Marshal(p)
	return err
}

// Existing middleware already compares the supplied identities to the
// current Core. For new waveform mutations, neither header may be absent.
func waveformRequestScope(r *http.Request) bool {
	data, instance := r.Header.Values("X-VOD-Data-ID"), r.Header.Values("X-VOD-Instance-ID")
	return len(data) == 1 && localID.MatchString(data[0]) && len(instance) == 1 &&
		len(instance[0]) > 0 && len(instance[0]) <= 128 && !strings.ContainsAny(instance[0], "\r\n\x00")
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
	current, err := s.Store.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		s.failure(w, err)
		return
	}
	schedule := jobs.Schedule{Priority: *input.Priority, NotBefore: input.NotBefore}
	var j jobs.Job
	if current.Kind == AudioWaveformKind {
		if !waveformRequestScope(r) || r.Header.Get("X-VOD-Instance-ID") != s.InstanceID || expected == nil {
			s.failure(w, jobs.ErrConflict)
			return
		}
		j, err = s.Store.SetWaveformSchedule(r.Context(), current.ID, schedule, expected, r.Header.Get("X-VOD-Data-ID"))
	} else {
		j, err = s.Store.SetSchedule(r.Context(), current.ID, schedule, expected)
	}
	if err != nil {
		s.failure(w, err)
		return
	}
	s.Bus.Publish(jobs.Event{Type: "job", ID: j.ID, State: j.State})
	jsonResponse(w, 200, j)
}

func (s *Server) cancelQueued(w http.ResponseWriter, r *http.Request) {
	if !waveformRequestScope(r) || r.Header.Get("X-VOD-Instance-ID") != s.InstanceID {
		s.failure(w, jobs.ErrConflict)
		return
	}
	var body struct {
		Items []jobs.QueuedSelection `json:"items"`
	}
	if err := readJSON(w, r, &body); err != nil {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	for _, v := range body.Items {
		// Waveform jobs require their own source and range review.
		if !localID.MatchString(v.ID) || v.Kind == AudioWaveformKind {
			s.failure(w, jobs.ErrInvalid)
			return
		}
	}
	canceled, err := s.Store.CancelQueued(r.Context(), r.Header.Get("X-VOD-Data-ID"), body.Items)
	if err != nil {
		s.failure(w, err)
		return
	}
	ids := make([]string, 0, len(canceled))
	for _, j := range canceled {
		s.Bus.Publish(jobs.Event{Type: "job", ID: j.ID, State: j.State})
		ids = append(ids, j.ID)
	}
	jsonResponse(w, 200, map[string]any{"ids": ids})
}
func (s *Server) cancelJob(w http.ResponseWriter, r *http.Request) {
	// Waveform cancellation is an identity-fenced mutation even when
	// initiated from the general queue rather than the source panel.
	if !waveformRequestScope(r) {
		current, err := s.Store.Get(r.Context(), r.PathValue("id"))
		if err != nil {
			s.failure(w, err)
			return
		}
		if current.Kind == AudioWaveformKind {
			s.failure(w, jobs.ErrConflict)
			return
		}
	}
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
	guarded, err := workflowEffectContext(r.Context(), s.Store, s.Chat, j)
	if err != nil {
		s.failure(w, err)
		return
	}
	r = r.WithContext(guarded)
	if j.Kind == "youtube_upload" && s.YouTube != nil {
		if err = s.YouTube.CanResume(r.Context(), j); err != nil {
			s.failure(w, err)
			return
		}
	} else if s.YouTube != nil && (j.Kind == "youtube_metadata" || j.Kind == "youtube_playlist_add") {
		j, err = s.YouTube.ReconcileEffect(r.Context(), j)
		if err != nil {
			s.failure(w, err)
			return
		}
		s.Bus.Publish(jobs.Event{Type: "job", ID: j.ID, State: j.State})
		jsonResponse(w, http.StatusOK, j)
		return
	} else if j.Kind == "media_download" || j.Kind == "media_hls_download" {
		j, err = s.resumeDownload(r.Context(), j)
		if err != nil {
			s.failure(w, err)
			return
		}
		s.Bus.Publish(jobs.Event{Type: "job", ID: j.ID, State: j.State})
		jsonResponse(w, http.StatusOK, j)
		return
	} else if j.Kind == FullRenderKind && s.FullRender != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
		defer cancel()
		j, err = s.FullRender.ResumeFullRender(ctx, j)
		if err != nil {
			s.failure(w, err)
			return
		}
		if j.State == jobs.Succeeded {
			cleanupCtx, stop := context.WithTimeout(ctx, 5*time.Second)
			e := s.FullRender.CleanupFullRender(cleanupCtx, j.ID)
			stop()
			if e != nil {
				s.Logger.Warn("Full render reconciliation cleanup deferred")
			}
		}
		s.Bus.Publish(jobs.Event{Type: "job", ID: j.ID, State: j.State})
		jsonResponse(w, http.StatusOK, j)
		return
	} else if j.Kind == "channel_archive" {
		if s.ChannelArchive == nil {
			s.failure(w, jobs.ErrConflict)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
		defer cancel()
		j, err = s.ChannelArchive.Resume(ctx, j)
		if err != nil {
			s.failure(w, err)
			return
		}
		s.Bus.Publish(jobs.Event{Type: "job", ID: j.ID, State: j.State})
		jsonResponse(w, http.StatusOK, j)
		return
	} else if j.Kind == "media_proxy" {
		if s.ProxyJobs == nil {
			s.failure(w, jobs.ErrConflict)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
		defer cancel()
		j, err = s.ProxyJobs.Resume(ctx, j)
		if err != nil {
			s.failure(w, err)
			return
		}
		s.Bus.Publish(jobs.Event{Type: "job", ID: j.ID, State: j.State})
		jsonResponse(w, http.StatusOK, j)
		return
	} else if (j.Kind != "media_export" && j.Kind != "chat_overlay" && j.Kind != "composition_export" && j.Kind != "multitrack_export" && j.Kind != "multitrack_preview") || j.State != jobs.WaitingSpace {
		s.failure(w, jobs.ErrConflict)
		return
	}
	if err = CheckWorkflowEffect(r.Context()); err != nil {
		s.failure(w, err)
		return
	}
	j, err = s.Store.RequeueChecked(r.Context(), j)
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

func (s *Server) setChannelTracking(w http.ResponseWriter, r *http.Request) {
	var p struct {
		Enabled     *bool `json:"enabled"`
		CollectChat *bool `json:"collect_chat"`
	}
	if readJSON(w, r, &p) != nil || p.Enabled == nil || p.CollectChat == nil {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	c, err := s.Store.SetKickTracking(r.Context(), r.PathValue("id"), *p.Enabled, *p.CollectChat)
	if err != nil {
		s.failure(w, err)
		return
	}
	if s.Bus != nil {
		s.Bus.Publish(jobs.Event{Type: "refresh"})
	}
	jsonResponse(w, 200, c)
}

func (s *Server) channelQueue(w http.ResponseWriter, r *http.Request) {
	q, err := s.Store.ChannelQueue(r.Context(), r.PathValue("id"))
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 200, q)
}
func (s *Server) setChannelQueue(w http.ResponseWriter, r *http.Request) {
	var p struct {
		Paused *bool `json:"paused"`
	}
	if readJSON(w, r, &p) != nil || p.Paused == nil {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	q, err := s.Store.SetChannelQueuePaused(r.Context(), r.PathValue("id"), *p.Paused)
	if err != nil {
		s.failure(w, err)
		return
	}
	if s.Bus != nil {
		s.Bus.Publish(jobs.Event{Type: "refresh"})
	}
	jsonResponse(w, 200, q)
}
func (s *Server) listChannelJobs(w http.ResponseWriter, r *http.Request) {
	cursor, limit, err := pagination(r, 50, 200)
	if err != nil {
		s.failure(w, err)
		return
	}
	items, next, err := s.Store.ListChannelJobs(r.Context(), r.PathValue("id"), cursor, limit)
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 200, map[string]any{"items": items, "next_cursor": next})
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
	if err := validateVersionedProject(p.Document); err != nil {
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
	if err := validateVersionedProject(p.Document); err != nil {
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
	items, next, err := s.Store.CatalogAssets(r.Context(), cursor, limit)
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 200, map[string]any{"items": items, "next_cursor": next})
}
func (s *Server) getAsset(w http.ResponseWriter, r *http.Request) {
	if s.Library == nil {
		jsonResponse(w, 503, map[string]string{"error": "Local library unavailable"})
		return
	}
	a, err := s.Store.CatalogAsset(r.Context(), r.PathValue("id"))
	if err != nil {
		s.failure(w, err)
		return
	}
	// Current file identity must still exist. Hash proof belongs to jobs,
	// not an unbounded synchronous browser metadata request.
	opened, f, err := s.Library.OpenAsset(r.Context(), a.ID)
	if err != nil {
		s.failure(w, err)
		return
	}
	_ = f.Close()
	if opened.ID != a.ID || opened.Bytes != a.Bytes || opened.SHA256 != a.SHA256 || opened.Filename != a.Filename {
		s.failure(w, jobs.ErrConflict)
		return
	}
	jsonResponse(w, 200, a)
}
func (s *Server) importAsset(w http.ResponseWriter, r *http.Request) {
	if s.Library == nil {
		jsonResponse(w, 503, map[string]string{"error": "Local library unavailable"})
		return
	}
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
	if s.Library == nil {
		jsonResponse(w, 503, map[string]string{"error": "Local library unavailable"})
		return
	}
	a, file, err := s.Library.OpenAsset(r.Context(), r.PathValue("id"))
	if err != nil {
		s.failure(w, err)
		return
	}
	defer file.Close()
	// Native media range requests cannot carry custom headers. Require the
	// entire tuple whenever a proxy playback URL opts into identity fencing.
	if r.URL.RawQuery != "" {
		q, e := url.ParseQuery(r.URL.RawQuery)
		keys := []string{"data_id", "instance_id", "sha256", "bytes"}
		ok := e == nil && len(q) == len(keys)
		for _, key := range keys {
			ok = ok && len(q[key]) == 1 && q.Get(key) != ""
		}
		if !ok {
			s.failure(w, jobs.ErrConflict)
			return
		}
		data, e := s.Store.DataID(r.Context())
		size, se := strconv.ParseInt(q.Get("bytes"), 10, 64)
		if e != nil || se != nil || size <= 0 || strconv.FormatInt(size, 10) != q.Get("bytes") || data != q.Get("data_id") || s.InstanceID == "" || s.InstanceID != q.Get("instance_id") || a.SHA256 != q.Get("sha256") || a.Bytes != size {
			s.failure(w, jobs.ErrConflict)
			return
		}
		current, e := s.Store.CatalogAsset(r.Context(), a.ID)
		if e != nil || current.Role != "proxy" || current.SHA256 != a.SHA256 || current.Bytes != a.Bytes || current.Filename != a.Filename {
			s.failure(w, jobs.ErrConflict)
			return
		}
	}
	w.Header().Set("Content-Type", assets.MediaType(a.Name))
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	// Range requests allow seeking without loading the original into RAM.
	http.ServeContent(w, r, a.Name, a.CreatedAt, file)
}
func (s *Server) storage(w http.ResponseWriter, r *http.Request) {
	if s.Library == nil {
		jsonResponse(w, 503, map[string]string{"error": "Local library unavailable"})
		return
	}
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
