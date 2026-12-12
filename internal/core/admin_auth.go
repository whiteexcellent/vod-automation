package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/adminauth"
)

// AdminEnrollmentProof is supplied only by independently verified local
// startup policy. Missing flags, missing files and store errors are not
// evidence of never-enrollment.
type AdminEnrollmentProof string

const (
	EnrollmentUnknown  AdminEnrollmentProof = ""
	EnrollmentNever    AdminEnrollmentProof = "verified_never_enrolled"
	EnrollmentRequired AdminEnrollmentProof = "auth_required"
	// EnrollmentLegacyLocal is an explicit operator choice to retain the
	// historical unauthenticated PC loopback policy. It is not proof that an
	// installation has never been enrolled and must never be inferred.
	EnrollmentLegacyLocal AdminEnrollmentProof = "explicit_legacy_local"
	AdminLoginPath                             = "/api/v1/admin/session/login"
	AdminRotatePath                            = "/api/v1/admin/session/rotate"
	AdminRevokePath                            = "/api/v1/admin/session/revoke"
)

type AdminGateConfig struct {
	Mode           string
	Enrollment     AdminEnrollmentProof
	AuthConfigured bool
	Origin         string
	Manager        *adminauth.Manager
	// PublicShell must be a separate handler serving only reviewed static
	// application build files. Never pass a management mux here. All other
	// paths, including detailed health, require the normal management gate.
	PublicShell http.Handler
	PublicPaths []string
}

type adminGateState uint8

const (
	adminGateBlocked adminGateState = iota
	adminGateLegacy
	adminGateAuthenticated
)

type AdminGate struct {
	state   adminGateState
	origin  string
	manager *adminauth.Manager
	shell   http.Handler
	public  map[string]bool
}

// NewAdminGate is fail-closed even for a zero or inconsistent config. This
// helper does not prove native storage or startup policy itself and must
// never be activated using an unverified enrollment proof.
func NewAdminGate(c AdminGateConfig) *AdminGate {
	blocked := &AdminGate{}
	if adminauth.ValidateLocalOrigin(c.Origin) != nil {
		return blocked
	}
	switch c.Mode {
	case "pc", "server", "hybrid":
	default:
		return blocked
	}
	g := &AdminGate{origin: c.Origin, manager: c.Manager, shell: c.PublicShell, public: make(map[string]bool)}
	switch {
	case c.Enrollment == EnrollmentRequired && c.Manager != nil:
		g.state = adminGateAuthenticated
	case c.Enrollment == EnrollmentNever && c.Mode == "pc" && !c.AuthConfigured && c.Manager == nil:
		g.state = adminGateLegacy
	case c.Enrollment == EnrollmentLegacyLocal && c.Mode == "pc" && !c.AuthConfigured && c.Manager == nil:
		g.state = adminGateLegacy
	default:
		return blocked
	}
	if len(c.PublicPaths) > 256 || (c.PublicShell == nil) != (len(c.PublicPaths) == 0) {
		return blocked
	}
	for _, p := range c.PublicPaths {
		if !adminPublicPath(p) || g.public[p] {
			return blocked
		}
		g.public[p] = true
	}
	return g
}

func adminPublicPath(p string) bool {
	if p == "/" || p == "/index.html" || p == "/favicon.ico" {
		return true
	}
	// No dynamic prefix exception. The trusted build must enumerate each
	// exact single-component asset path, and the separate shell serves it.
	if !strings.HasPrefix(p, "/assets/") || len(p) > 256 {
		return false
	}
	name := strings.TrimPrefix(p, "/assets/")
	if name == "" || name != path.Base(name) || strings.HasPrefix(name, ".") {
		return false
	}
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	switch path.Ext(name) {
	case ".js", ".css", ".woff", ".woff2", ".png", ".svg", ".webp", ".ico":
		return true
	}
	return false
}

type adminLeaseKey struct{}
type adminLeaseProof struct {
	gate  *AdminGate
	lease adminauth.Lease
}

// RecheckAdminLease must be called immediately before sensitive durable
// effects by the eventual integration. It does not refresh idle lifetime,
// and cannot retroactively cancel an effect already committed.
func RecheckAdminLease(ctx context.Context) error {
	if ctx == nil {
		return adminauth.ErrUnavailable
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	proof, ok := ctx.Value(adminLeaseKey{}).(adminLeaseProof)
	if !ok || proof.gate == nil {
		return adminauth.ErrUnauthorized
	}
	switch proof.gate.state {
	case adminGateLegacy:
		return nil
	case adminGateAuthenticated:
		return proof.gate.manager.Recheck(proof.lease)
	default:
		return adminauth.ErrUnavailable
	}
}

// WrapManagement protects the entire local management router by default,
// including new/unknown routes, detailed health, remote device management,
// SSE, media Range, chat exports and GET/HEAD reads. It has no exemption for
// agent TLS, Kick webhook or OAuth callbacks: those independently reviewed
// listeners must remain separate, never be mounted behind a path bypass here.
func (g *AdminGate) WrapManagement(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g == nil || g.state == adminGateBlocked || next == nil {
			adminGateError(w, adminauth.ErrUnavailable)
			return
		}
		if r == nil || r.URL == nil || adminauth.CheckLocalBoundary(g.origin, r) != nil || !adminCanonicalPath(r.URL.Path, r.URL.RawPath) {
			adminGateError(w, adminauth.ErrBoundary)
			return
		}
		if g.public[r.URL.Path] && (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.URL.RawQuery == "" && !r.URL.ForceQuery {
			adminGateShellHeaders(w)
			g.shell.ServeHTTP(w, r)
			return
		}
		authPath := r.URL.Path == AdminLoginPath || r.URL.Path == AdminRotatePath || r.URL.Path == AdminRevokePath
		if g.state == adminGateLegacy {
			if authPath {
				adminGateError(w, adminauth.ErrUnavailable)
				return
			}
			ctx := context.WithValue(r.Context(), adminLeaseKey{}, adminLeaseProof{gate: g})
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		if authPath {
			g.sessionEndpoint(w, r)
			return
		}
		lease, err := g.manager.Authorize(r)
		if err != nil {
			adminGateError(w, err)
			return
		}
		ctx, cancel, err := g.manager.Watch(r.Context(), lease)
		if err != nil {
			adminGateError(w, err)
			return
		}
		defer cancel()
		ctx = context.WithValue(ctx, adminLeaseKey{}, adminLeaseProof{gate: g, lease: lease})
		if err = RecheckAdminLease(ctx); err != nil {
			adminGateError(w, err)
			return
		}
		ctrl := http.NewResponseController(w)
		if ctrl.SetWriteDeadline(time.Now().Add(10*time.Second)) != nil {
			adminGateError(w, adminauth.ErrUnavailable)
			return
		}
		r = r.WithContext(ctx)
		if r.Body != nil && r.Body != http.NoBody {
			if ctrl.SetReadDeadline(time.Now().Add(60*time.Second)) != nil {
				adminGateError(w, adminauth.ErrUnavailable)
				return
			}
			r.Body = &adminLeaseBody{body: r.Body, ctx: ctx, ctrl: ctrl}
		}
		// Keep authenticated bytes, including chunks written by ServeContent
		// and SSE flushes, behind the lease. The writer deliberately exposes
		// no ReaderFrom, Unwrap, Hijacker, or alternate streaming bypass.
		w.Header().Set("Cache-Control", "no-store")
		guard := &adminLeaseWriter{w: w, ctx: ctx, headers: w.Header().Clone()}
		next.ServeHTTP(guard, r)
		if !guard.started {
			guard.WriteHeader(http.StatusOK)
		}
	})
}

func adminGateShellHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' blob: data:; media-src 'self' blob:; style-src 'self' 'unsafe-inline'; script-src 'self'; object-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
}

func adminCanonicalPath(p, raw string) bool {
	if raw != "" || p == "" || !strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\\\x00\r\n") {
		return false
	}
	return path.Clean(p) == p
}

func adminGateHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Type", "application/json")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
}

func adminGateError(w http.ResponseWriter, err error) {
	status, message := http.StatusServiceUnavailable, "Admin authentication unavailable"
	switch {
	case errors.Is(err, adminauth.ErrUnauthorized), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		status, message = http.StatusUnauthorized, "Admin authentication required"
	case errors.Is(err, adminauth.ErrBoundary), errors.Is(err, adminauth.ErrCSRF):
		status, message = http.StatusForbidden, "Admin request rejected"
	case errors.Is(err, adminauth.ErrRateLimited), errors.Is(err, adminauth.ErrCapacity):
		status, message = http.StatusTooManyRequests, "Admin request limited"
		w.Header().Set("Retry-After", "60")
	}
	// Remove handler-selected representation headers if a pre-write lease
	// recheck fails. Never disclose input, verifier, credential or raw errors.
	for _, h := range []string{"Content-Length", "Content-Range", "Content-Encoding", "Content-Disposition", "Accept-Ranges", "ETag", "Last-Modified", "Location", "Trailer", "Set-Cookie"} {
		w.Header().Del(h)
	}
	adminGateHeaders(w)
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

func (g *AdminGate) sessionEndpoint(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.RawQuery != "" || r.URL.ForceQuery {
		adminGateError(w, adminauth.ErrBoundary)
		return
	}
	if r.URL.Path != AdminLoginPath {
		if r.ContentLength != 0 || len(r.TransferEncoding) != 0 || (r.Body != nil && r.Body != http.NoBody) {
			adminGateError(w, adminauth.ErrBoundary)
			return
		}
		for name := range r.Header {
			if strings.EqualFold(name, "Content-Encoding") {
				adminGateError(w, adminauth.ErrBoundary)
				return
			}
		}
	}
	ctrl := http.NewResponseController(w)
	// The actual management server must separately cap headers and establish
	// header deadlines. Login additionally requires a bounded body read, and
	// the one-time grant must not sit in an unbounded blocked response write.
	if ctrl.SetWriteDeadline(time.Now().Add(10*time.Second)) != nil {
		adminGateError(w, adminauth.ErrUnavailable)
		return
	}
	var grant adminauth.Grant
	var err error
	switch r.URL.Path {
	case AdminLoginPath:
		if ctrl.SetReadDeadline(time.Now().Add(10*time.Second)) != nil {
			adminGateError(w, adminauth.ErrUnavailable)
			return
		}
		grant, err = g.manager.LoginJSON(r)
	case AdminRotatePath:
		grant, err = g.manager.Rotate(r)
	case AdminRevokePath:
		// Revoke authenticates itself, including when normal API rate is
		// exhausted. Do not call Authorize before this endpoint.
		err = g.manager.Revoke(r)
		if err == nil {
			adminGateHeaders(w)
			w.WriteHeader(http.StatusNoContent)
			return
		}
	default:
		err = adminauth.ErrBoundary
	}
	if err != nil {
		adminGateError(w, err)
		return
	}
	adminGateHeaders(w)
	w.WriteHeader(http.StatusOK)
	// Reveal only in this no-store successful response; never serialize the
	// redacted Grant by accident or log either raw token.
	writeAdminGrant(w, grant)
}

// Studio validates canonical UTC timestamps. Convert only the response,
// preserving the manager's monotonic deadlines for server-side checks.
func writeAdminGrant(w http.ResponseWriter, grant adminauth.Grant) {
	_ = json.NewEncoder(w).Encode(struct {
		Session       string    `json:"session"`
		CSRF          string    `json:"csrf"`
		ExpiresAt     time.Time `json:"expires_at"`
		IdleExpiresAt time.Time `json:"idle_expires_at"`
	}{grant.Session.Reveal(), grant.CSRF.Reveal(), grant.ExpiresAt.UTC(), grant.IdleExpiresAt.UTC()})
}

type adminLeaseWriter struct {
	w               http.ResponseWriter
	ctx             context.Context
	headers         http.Header
	started, denied bool
}

type adminLeaseBody struct {
	body io.ReadCloser
	ctx  context.Context
	ctrl *http.ResponseController
}

func (b *adminLeaseBody) Read(p []byte) (int, error) {
	if err := RecheckAdminLease(b.ctx); err != nil {
		return 0, err
	}
	if err := b.ctrl.SetReadDeadline(time.Now().Add(60 * time.Second)); err != nil {
		return 0, err
	}
	return b.body.Read(p)
}
func (b *adminLeaseBody) Close() error { return b.body.Close() }

func (w *adminLeaseWriter) Header() http.Header { return w.headers }

// Do not publish handler headers until the lease check succeeds. Otherwise
// a revoked request could leak an arbitrary sensitive header even when all
// response bytes were denied. No post-commit trailer/Set-Cookie fallback.
func (w *adminLeaseWriter) commitHeaders() {
	if w.started {
		return
	}
	dst := w.w.Header()
	for k := range dst {
		delete(dst, k)
	}
	for k, v := range w.headers {
		dst[k] = append([]string(nil), v...)
	}
	dst.Set("Cache-Control", "no-store")
	dst.Del("Set-Cookie")
	dst.Del("Trailer")
	w.started = true
}
func (w *adminLeaseWriter) check() error {
	if w.denied {
		return adminauth.ErrUnauthorized
	}
	err := RecheckAdminLease(w.ctx)
	if err == nil {
		err = http.NewResponseController(w.w).SetWriteDeadline(time.Now().Add(10 * time.Second))
	}
	if err != nil {
		w.denied = true
		if !w.started {
			w.started = true
			adminGateError(w.w, err)
		}
	}
	return err
}
func (w *adminLeaseWriter) WriteHeader(status int) {
	if w.started || w.check() != nil {
		return
	}
	w.commitHeaders()
	w.w.WriteHeader(status)
}
func (w *adminLeaseWriter) Write(p []byte) (int, error) {
	const maxChunk = 64 << 10
	n := 0
	for len(p) > 0 {
		if err := w.check(); err != nil {
			return n, err
		}
		w.commitHeaders()
		chunk := min(len(p), maxChunk)
		wrote, err := w.w.Write(p[:chunk])
		n += wrote
		if err != nil {
			return n, err
		}
		if wrote != chunk {
			return n, io.ErrShortWrite
		}
		p = p[chunk:]
	}
	return n, nil
}
func (w *adminLeaseWriter) FlushError() error {
	if err := w.check(); err != nil {
		return err
	}
	w.commitHeaders()
	return http.NewResponseController(w.w).Flush()
}
func (w *adminLeaseWriter) Flush() { _ = w.FlushError() }
func (w *adminLeaseWriter) SetReadDeadline(t time.Time) error {
	limit := time.Now().Add(60 * time.Second)
	if t.IsZero() || t.After(limit) {
		t = limit
	}
	return http.NewResponseController(w.w).SetReadDeadline(t)
}
func (w *adminLeaseWriter) SetWriteDeadline(t time.Time) error {
	limit := time.Now().Add(10 * time.Second)
	if t.IsZero() || t.After(limit) {
		t = limit
	}
	return http.NewResponseController(w.w).SetWriteDeadline(t)
}
