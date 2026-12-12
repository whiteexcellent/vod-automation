package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/adminauth"
	"github.com/whiteexcellent/vod-automation/internal/diagnostics"
)

const (
	SupportReportPath     = "/api/v1/diagnostics/support-report"
	supportReportFreshFor = 5 * time.Minute
	supportReportTimeout  = 10 * time.Second
)

// SupportReportObservations is owned by the local server, not a request or
// browser. Its future producer must record only previously observed, typed
// statuses. It performs no probes, disk reads, DB queries or network I/O.
// A nil/zero store yields an entirely unknown health observation.
type SupportReportObservations struct {
	mu     sync.RWMutex
	health diagnostics.SupportHealth
	at     time.Time
}

// Observe copies an already obtained observation. The producer must mark
// mixed/uncertain observation ages unknown or stale. Never infer readiness
// from configuration, raw health JSON or provider credentials.
func (o *SupportReportObservations) Observe(health diagnostics.SupportHealth, observedAt time.Time) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.health, o.at = health, observedAt
}

func (o *SupportReportObservations) snapshot(now time.Time) diagnostics.SupportHealth {
	if o == nil {
		return diagnostics.SupportHealth{}
	}
	o.mu.RLock()
	h, at := o.health, o.at
	o.mu.RUnlock()
	if at.IsZero() || at.After(now) {
		return diagnostics.SupportHealth{}
	}
	if h.Freshness == diagnostics.SupportCurrent && now.Sub(at) > supportReportFreshFor {
		h.Freshness = diagnostics.SupportStale
	}
	return h
}

// SupportReportConfig is a trusted construction-time dependency contract.
// Authorize must recheck the authenticated local operator lease already
// bound to this request, including the outer gate's CSRF verification. It
// must not grant authority based on the submitted body, origin or loopback
// peer alone. In particular the legacy PC gate is NOT sufficient.
type SupportReportConfig struct {
	Origin       string
	Authorize    func(context.Context) error
	Log          *diagnostics.Log
	History      *diagnostics.History
	Health       *diagnostics.HealthStore
	Observations *SupportReportObservations
}

// AuthorizeSupportReportOperator adapts the existing authenticated gate's
// private request proof. RecheckAdminLease alone also permits legacy PC
// requests; those must never authorize a report. No startup gate is enabled
// by this helper. Native acceptance is required before registering the route.
func AuthorizeSupportReportOperator(ctx context.Context) error {
	if ctx == nil {
		return adminauth.ErrUnauthorized
	}
	proof, ok := ctx.Value(adminLeaseKey{}).(adminLeaseProof)
	if !ok || proof.gate == nil || proof.gate.state != adminGateAuthenticated {
		return adminauth.ErrUnauthorized
	}
	return RecheckAdminLease(ctx)
}

// BoundSupportReportAuthorizer pins the authenticated gate to a specific local
// installation. current must read the trusted active identity on every call.
type SupportReportIdentity struct{ InstanceID, DataID string }

func BoundSupportReportAuthorizer(gate *AdminGate, expected SupportReportIdentity, current func(context.Context) (SupportReportIdentity, error)) func(context.Context) error {
	return func(ctx context.Context) error {
		if expected.InstanceID == "" || expected.DataID == "" || current == nil || AuthorizeSupportReportOperator(ctx) != nil {
			return adminauth.ErrUnauthorized
		}
		proof := ctx.Value(adminLeaseKey{}).(adminLeaseProof)
		if proof.gate != gate {
			return adminauth.ErrUnauthorized
		}
		actual, err := current(ctx)
		if err != nil || actual != expected {
			return adminauth.ErrUnauthorized
		}
		return AuthorizeSupportReportOperator(ctx)
	}
}

type supportReportHandler struct {
	cfg        SupportReportConfig
	configured bool
	mu         sync.Mutex
}

// NewSupportReportHandler is deliberately an unregistered seam. Construct
// one handler per management server; mount only inside a reviewed authenticated
// local management gate with bounded headers and request/write deadlines.
// Never expose through a public shell, legacy PC gate, remote listener or proxy.
func NewSupportReportHandler(cfg SupportReportConfig) http.Handler {
	return &supportReportHandler{cfg: cfg, configured: cfg.Authorize != nil && adminauth.ValidateLocalOrigin(cfg.Origin) == nil}
}

func supportReportHeader(r *http.Request, name string) (string, bool, bool) {
	var value string
	present := false
	for key, values := range r.Header {
		if !strings.EqualFold(key, name) {
			continue
		}
		if present || len(values) != 1 {
			return "", false, false
		}
		value, present = values[0], true
	}
	return value, present, true
}

func supportReportJSON(r *http.Request) bool {
	if r.Body == nil || r.ContentLength > diagnostics.MaxSupportRequestBytes || r.ContentLength < -1 {
		return false
	}
	if _, present, valid := supportReportHeader(r, "Content-Encoding"); present || !valid {
		return false
	}
	contentType, present, valid := supportReportHeader(r, "Content-Type")
	if !present || !valid {
		return false
	}
	mediaType, params, err := mime.ParseMediaType(contentType)
	return err == nil && mediaType == "application/json" &&
		(len(params) == 0 || (len(params) == 1 && strings.EqualFold(params["charset"], "utf-8")))
}

func supportReportHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
}

func supportReportError(w http.ResponseWriter, status int, message string) {
	// Only closed, constant messages; never echo request data, paths, or errors.
	w.Header().Del("Content-Disposition")
	w.Header().Del("X-Report-Sha256")
	w.Header().Del("Content-Length")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, `{"error":"`+message+`"}`+"\n")
}

func (h *supportReportHandler) allowed(ctx context.Context) bool {
	return ctx.Err() == nil && h.cfg.Authorize(ctx) == nil && ctx.Err() == nil
}

func (h *supportReportHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	supportReportHeaders(w)
	if h == nil || !h.configured {
		supportReportError(w, http.StatusServiceUnavailable, "Support report unavailable")
		return
	}
	if r == nil || r.URL == nil || r.URL.Path != SupportReportPath || r.URL.RawPath != "" ||
		r.URL.RawQuery != "" || r.URL.ForceQuery || r.URL.Fragment != "" ||
		adminauth.CheckLocalBoundary(h.cfg.Origin, r) != nil {
		supportReportError(w, http.StatusForbidden, "Support report request rejected")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		supportReportError(w, http.StatusMethodNotAllowed, "Support report requires POST")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), supportReportTimeout)
	defer cancel()
	if !h.allowed(ctx) {
		supportReportError(w, http.StatusForbidden, "Local operator authorization required")
		return
	}
	if !supportReportJSON(r) {
		supportReportError(w, http.StatusBadRequest, "Invalid support report selection")
		return
	}
	if !h.mu.TryLock() {
		supportReportError(w, http.StatusTooManyRequests, "Support report busy")
		return
	}
	defer h.mu.Unlock()
	// A byte limit alone cannot bound a stalled network body or writer. Fail
	// closed on an unsupported writer; AdminGate exposes these controllers.
	ctrl := http.NewResponseController(w)
	deadline, _ := ctx.Deadline()
	if ctrl.SetReadDeadline(deadline) != nil || ctrl.SetWriteDeadline(deadline) != nil {
		supportReportError(w, http.StatusServiceUnavailable, "Support report unavailable")
		return
	}
	reader := http.MaxBytesReader(w, r.Body, diagnostics.MaxSupportRequestBytes)
	defer reader.Close()
	raw, err := io.ReadAll(reader)
	if err != nil {
		supportReportError(w, http.StatusBadRequest, "Invalid support report selection")
		return
	}
	selection, err := diagnostics.DecodeSupportRequest(raw)
	if errors.Is(err, diagnostics.ErrConsentRequired) {
		supportReportError(w, http.StatusBadRequest, "Explicit support report consent required")
		return
	}
	if err != nil {
		supportReportError(w, http.StatusBadRequest, "Invalid support report selection")
		return
	}
	if !h.allowed(ctx) {
		supportReportError(w, http.StatusForbidden, "Local operator authorization required")
		return
	}
	log := h.cfg.Log
	if selection.Diagnostics != (diagnostics.Selection{}) && h.cfg.History != nil {
		log, err = h.cfg.History.Restore(ctx)
		if err != nil {
			supportReportError(w, http.StatusServiceUnavailable, "Selected diagnostics unavailable")
			return
		}
	}
	if selection.Diagnostics != (diagnostics.Selection{}) && log == nil {
		supportReportError(w, http.StatusServiceUnavailable, "Selected diagnostics unavailable")
		return
	}
	var health diagnostics.SupportHealth
	if selection.IncludeHealth {
		now := time.Now()
		health = h.cfg.Observations.snapshot(now)
		if h.cfg.Health != nil {
			health = h.cfg.Health.SupportView(now, supportReportFreshFor)
		}
	}
	build := diagnostics.BuildSupportReport
	contentType, disposition := "application/zip", `attachment; filename="support-report.zip"`
	if r.Header.Get("Accept") == "application/json" {
		build = diagnostics.BuildSupportJSON
		contentType = "application/json"
		disposition = `attachment; filename="support-report.json"`
	}
	archive, err := build(ctx, log, selection, health)
	if err != nil || len(archive) == 0 || len(archive) > diagnostics.MaxSupportBundleBytes {
		supportReportError(w, http.StatusServiceUnavailable, "Support report unavailable")
		return
	}
	if !h.allowed(ctx) {
		supportReportError(w, http.StatusForbidden, "Local operator authorization required")
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", disposition)
	if contentType == "application/json" {
		sum := sha256.Sum256(archive)
		w.Header().Set("X-Report-Sha256", hex.EncodeToString(sum[:]))
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(archive)))
	// No native disk export, arbitrary names, uploads or persistence here.
	// A revoked/failed write leaves an incomplete response, never a retry.
	// The authenticated gate independently rechecks each response chunk.
	for offset := 0; offset < len(archive); {
		if !h.allowed(ctx) {
			if offset == 0 {
				supportReportError(w, http.StatusForbidden, "Local operator authorization required")
			}
			return
		}
		end := min(offset+(32<<10), len(archive))
		n, err := w.Write(archive[offset:end])
		if err != nil || n != end-offset {
			return
		}
		offset = end
	}
}
