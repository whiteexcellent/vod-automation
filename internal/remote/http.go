package remote

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
)

const (
	ProtocolPrefix = "/remote/v1/"
	maxBody        = 128 << 10
	requestTimeout = 10 * time.Second
)

// Handler creates a bounded, TLS-only HTTP handler. It does not listen on
// any port. Mount once on a dedicated TLS server; never expose local admin
// methods on this listener. Configure the server's header and idle timeouts.
func (s *Coordinator) Handler() http.Handler {
	slots := make(chan struct{}, 32)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if r.TLS == nil || r.TLS.Version < tls.VersionTLS12 {
			writeError(w, http.StatusForbidden, "tls_required")
			return
		}
		if r.URL.RawQuery != "" || r.URL.ForceQuery || r.URL.RawPath != "" || r.URL.EscapedPath() != r.URL.Path {
			writeError(w, http.StatusBadRequest, "invalid")
			return
		}
		path := r.URL.Path
		artifact := s.artifacts != nil && isArtifactRoute(path)
		if !artifact && path != ProtocolPrefix+"enroll" && path != ProtocolPrefix+"claim" && path != ProtocolPrefix+"heartbeat" && path != ProtocolPrefix+"finish" {
			writeError(w, http.StatusNotFound, "not_found")
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		var bearer string
		if path == ProtocolPrefix+"enroll" {
			if len(r.Header.Values("Authorization")) != 0 {
				writeError(w, http.StatusBadRequest, "invalid")
				return
			}
		} else {
			values := r.Header.Values("Authorization")
			if len(values) != 1 || !strings.HasPrefix(values[0], "Bearer ") || !validToken(strings.TrimPrefix(values[0], "Bearer ")) {
				w.Header().Set("WWW-Authenticate", `Bearer realm="remote-agent"`)
				writeError(w, http.StatusUnauthorized, "unauthorized")
				return
			}
			bearer = strings.TrimPrefix(values[0], "Bearer ")
		}
		if artifact && s.transferAdmissionDenied(r.Context()) {
			writeStoreError(w, ErrConflict)
			return
		}
		ct, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || ct != "application/json" || (len(params) > 0 && (len(params) != 1 || !strings.EqualFold(params["charset"], "utf-8"))) ||
			len(r.Header.Values("Content-Type")) != 1 || len(r.Header.Values("Content-Encoding")) != 0 {
			writeError(w, http.StatusUnsupportedMediaType, "invalid_content_type")
			return
		}
		if r.ContentLength > maxBody {
			writeError(w, http.StatusRequestEntityTooLarge, "too_large")
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			writeError(w, http.StatusServiceUnavailable, "unavailable")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()
		// Real net/http servers support read/write deadlines. A wrapping
		// ResponseWriter should expose Unwrap or enforce equivalent deadlines.
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Now().Add(requestTimeout))
		defer rc.SetReadDeadline(time.Time{})
		_ = rc.SetWriteDeadline(time.Now().Add(2 * requestTimeout))
		defer rc.SetWriteDeadline(time.Time{})
		body := http.MaxBytesReader(w, r.Body, maxBody)
		defer body.Close()
		raw, err := io.ReadAll(body)
		if err != nil {
			var large *http.MaxBytesError
			if errors.As(err, &large) {
				writeError(w, http.StatusRequestEntityTooLarge, "too_large")
			} else {
				writeError(w, http.StatusBadRequest, "invalid")
			}
			return
		}
		if artifact {
			s.handleArtifact(ctx, w, path, bearer, raw)
			return
		}
		switch path {
		case ProtocolPrefix + "enroll":
			var req EnrollmentRequest
			if err = decode(raw, &req, "code", "label"); err != nil {
				writeStoreError(w, err)
				return
			}
			var out Credentials
			out, err = s.Enroll(ctx, req)
			if err == nil {
				writeJSON(w, http.StatusOK, out)
				return
			}
		case ProtocolPrefix + "claim":
			var req ClaimRequest
			if err = decode(raw, &req, "attempt_id", "resumable"); err != nil {
				writeStoreError(w, err)
				return
			}
			var out *Lease
			out, err = s.Claim(ctx, bearer, req)
			if err == nil {
				if out == nil {
					w.WriteHeader(http.StatusNoContent)
				} else {
					writeJSON(w, http.StatusOK, out)
				}
				return
			}
		case ProtocolPrefix + "heartbeat":
			var req HeartbeatRequest
			if err = decode(raw, &req, "job_id", "fence", "payload_sha256"); err != nil {
				writeStoreError(w, err)
				return
			}
			var out Job
			out, err = s.Heartbeat(ctx, bearer, req)
			if err == nil {
				writeJSON(w, http.StatusOK, out)
				return
			}
		case ProtocolPrefix + "finish":
			var req FinishRequest
			if err = decode(raw, &req, "job_id", "fence", "payload_sha256", "state", "result"); err != nil {
				writeStoreError(w, err)
				return
			}
			var out Job
			out, err = s.Finish(ctx, bearer, req)
			if err == nil {
				writeJSON(w, http.StatusOK, out)
				return
			}
		}
		writeStoreError(w, err)
	})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	// A failed/lost write does not roll back committed enrollment or claims.
	_ = enc.Encode(value)
}
func writeError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, struct {
		Error string `json:"error"`
	}{code})
}
func writeStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrInvalid):
		writeError(w, http.StatusBadRequest, "invalid")
	case errors.Is(err, ErrUnauthorized):
		w.Header().Set("WWW-Authenticate", `Bearer realm="remote-agent"`)
		writeError(w, http.StatusUnauthorized, "unauthorized")
	case errors.Is(err, ErrConflict):
		writeError(w, http.StatusConflict, "conflict")
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found")
	case errors.Is(err, ErrClock):
		writeError(w, http.StatusServiceUnavailable, "clock_rollback")
	default:
		writeError(w, http.StatusServiceUnavailable, "unavailable")
	}
}
