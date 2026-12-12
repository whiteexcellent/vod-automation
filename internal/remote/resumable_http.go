package remote

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	ResumableArtifactPrefix = ProtocolPrefix + "resumable/"
	resumableBegin          = "resumable/begin"
	resumableAppend         = "resumable/append"
	resumableSeal           = "resumable/seal"
	resumableSealTimeout    = 2 * time.Minute
)

// Handler is an explicitly mounted, TLS-only data plane. The original
// Coordinator.Handler does not dispatch these routes. Mount this handler on
// ResumableArtifactPrefix only when v2 is enabled by trusted local config.
func (r *ResumableArtifacts) Handler() http.Handler {
	slots := make(chan struct{}, 4)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if req.TLS == nil || req.TLS.Version < tls.VersionTLS12 {
			writeError(w, http.StatusForbidden, "tls_required")
			return
		}
		if req.URL.RawQuery != "" || req.URL.ForceQuery || req.URL.RawPath != "" || req.URL.EscapedPath() != req.URL.Path {
			writeError(w, http.StatusBadRequest, "invalid")
			return
		}
		path := req.URL.Path
		if path != ProtocolPrefix+resumableBegin && path != ProtocolPrefix+resumableAppend && path != ProtocolPrefix+resumableSeal && path != ProtocolPrefix+resumableRecover && path != ProtocolPrefix+resumableFinishReconcile {
			writeError(w, http.StatusNotFound, "not_found")
			return
		}
		if req.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		if (path == ProtocolPrefix+resumableBegin || path == ProtocolPrefix+resumableAppend ||
			path == ProtocolPrefix+resumableSeal || path == ProtocolPrefix+resumableRecover) && r.s.transferAdmissionDenied(req.Context()) {
			writeStoreError(w, ErrConflict)
			return
		}
		values := req.Header.Values("Authorization")
		if len(values) != 1 || !strings.HasPrefix(values[0], "Bearer ") || !validToken(strings.TrimPrefix(values[0], "Bearer ")) {
			writeStoreError(w, ErrUnauthorized)
			return
		}
		bearer := strings.TrimPrefix(values[0], "Bearer ")
		ct, params, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
		expected := "application/json"
		limit := int64(maxBody)
		if path == ProtocolPrefix+resumableAppend {
			expected = "application/octet-stream"
			limit = ResumableChunkBytes
		}
		if err != nil || ct != expected || len(params) != 0 || len(req.Header.Values("Content-Type")) != 1 || len(req.Header.Values("Content-Encoding")) != 0 {
			writeError(w, http.StatusUnsupportedMediaType, "invalid_content_type")
			return
		}
		if req.ContentLength > limit {
			writeError(w, http.StatusRequestEntityTooLarge, "too_large")
			return
		}
		// Binary chunks require a single exact length, not HTTP chunked
		// encoding. This prevents ambiguous partial/trailing chunk bodies.
		if path == ProtocolPrefix+resumableAppend && (req.ContentLength <= 0 || len(req.TransferEncoding) != 0) {
			writeError(w, http.StatusBadRequest, "invalid")
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			writeStoreError(w, ErrUnavailable)
			return
		}
		timeout := requestTimeout
		if path == ProtocolPrefix+resumableSeal || path == ProtocolPrefix+resumableRecover || path == ProtocolPrefix+resumableFinishReconcile {
			timeout = resumableSealTimeout
		}
		ctx, cancel := context.WithTimeout(req.Context(), timeout)
		defer cancel()
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Now().Add(requestTimeout))
		defer rc.SetReadDeadline(time.Time{})
		_ = rc.SetWriteDeadline(time.Now().Add(timeout + requestTimeout))
		defer rc.SetWriteDeadline(time.Time{})
		body := http.MaxBytesReader(w, req.Body, limit)
		defer body.Close()
		raw, err := io.ReadAll(body)
		if err != nil || int64(len(raw)) > limit || (path == ProtocolPrefix+resumableAppend && int64(len(raw)) != req.ContentLength) {
			writeError(w, http.StatusBadRequest, "invalid")
			return
		}
		var out any
		switch path {
		case ProtocolPrefix + resumableBegin:
			var in ArtifactBeginRequest
			if err = decodeArtifact(raw, &in, "job_id", "fence", "payload_sha256", "size", "sha256"); err == nil {
				out, err = r.Begin(ctx, bearer, in)
			}
		case ProtocolPrefix + resumableAppend:
			in, e := decodeResumableAppend(req.Header, raw)
			err = e
			if err == nil {
				out, err = r.Append(ctx, bearer, in)
			}
		case ProtocolPrefix + resumableSeal:
			var in ArtifactLease
			if err = decodeArtifact(raw, &in, "job_id", "fence", "payload_sha256"); err == nil {
				out, err = r.Seal(ctx, bearer, in)
			}
		case ProtocolPrefix + resumableRecover:
			var in ResumableRecoveryRequest
			if err = decodeArtifact(raw, &in, "job_id", "scope", "device_id", "payload_sha256", "sha256", "size", "local_source_verified"); err == nil {
				out, err = r.Recover(ctx, bearer, in)
			}
		case ProtocolPrefix + resumableFinishReconcile:
			var in ResumableFinishReconcileRequest
			if err = decodeArtifact(raw, &in, "payload_sha256", "lease_fingerprint_sha256", "proof"); err == nil {
				out, err = r.ReconcileFinished(ctx, bearer, in)
			}
		}
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	})
}

const (
	resumableJobHeader     = "X-Remote-Job"
	resumableFenceHeader   = "X-Remote-Fence"
	resumablePayloadHeader = "X-Remote-Payload-SHA256"
	resumableOffsetHeader  = "X-Remote-Offset"
	resumableHashHeader    = "X-Remote-Chunk-SHA256"
)

func decodeResumableAppend(h http.Header, data []byte) (ResumableArtifactAppendRequest, error) {
	for _, k := range []string{resumableJobHeader, resumableFenceHeader, resumablePayloadHeader, resumableOffsetHeader, resumableHashHeader} {
		if len(h.Values(k)) != 1 {
			return ResumableArtifactAppendRequest{}, ErrInvalid
		}
	}
	raw := h.Get(resumableOffsetHeader)
	off, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || strconv.FormatInt(off, 10) != raw {
		return ResumableArtifactAppendRequest{}, ErrInvalid
	}
	return ResumableArtifactAppendRequest{ArtifactLease: ArtifactLease{JobID: h.Get(resumableJobHeader), Fence: h.Get(resumableFenceHeader), PayloadSHA256: h.Get(resumablePayloadHeader)}, Offset: off, SHA256: h.Get(resumableHashHeader), Data: data}, nil
}

func (c *Client) BeginResumableArtifact(ctx context.Context, bearer string, req ArtifactBeginRequest) (ResumableArtifactStatus, error) {
	if !validToken(bearer) {
		return ResumableArtifactStatus{}, ErrUnauthorized
	}
	if !validArtifactLease(req.ArtifactLease) || req.Size <= 0 || req.Size > MaxResumableFileBytes || !artifactSHA.MatchString(req.SHA256) {
		return ResumableArtifactStatus{}, ErrInvalid
	}
	var out ResumableArtifactStatus
	if _, err := c.call(ctx, resumableBegin, bearer, req, &out, false); err != nil {
		return ResumableArtifactStatus{}, err
	}
	if !validResumableStatus(out) || out.JobID != req.JobID || out.Size != req.Size || out.SHA256 != req.SHA256 {
		return ResumableArtifactStatus{}, ErrUnavailable
	}
	return out, nil
}

func (c *Client) AppendResumableArtifact(ctx context.Context, bearer string, in ResumableArtifactAppendRequest) (ResumableArtifactStatus, error) {
	if !validToken(bearer) {
		return ResumableArtifactStatus{}, ErrUnauthorized
	}
	if !validArtifactLease(in.ArtifactLease) || in.Offset < 0 || in.Offset >= MaxResumableFileBytes ||
		in.Offset%ResumableChunkBytes != 0 || len(in.Data) == 0 || len(in.Data) > ResumableChunkBytes ||
		!artifactSHA.MatchString(in.SHA256) || resumableDigest(in.Data) != in.SHA256 {
		return ResumableArtifactStatus{}, ErrInvalid
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.origin+ProtocolPrefix+resumableAppend, bytes.NewReader(in.Data))
	if err != nil {
		return ResumableArtifactStatus{}, ErrInvalid
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set(resumableJobHeader, in.JobID)
	req.Header.Set(resumableFenceHeader, in.Fence)
	req.Header.Set(resumablePayloadHeader, in.PayloadSHA256)
	req.Header.Set(resumableOffsetHeader, strconv.FormatInt(in.Offset, 10))
	req.Header.Set(resumableHashHeader, in.SHA256)
	res, err := c.http.Do(req)
	if err != nil {
		return ResumableArtifactStatus{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		switch res.StatusCode {
		case http.StatusBadRequest, http.StatusUnsupportedMediaType, http.StatusRequestEntityTooLarge:
			return ResumableArtifactStatus{}, ErrInvalid
		case http.StatusForbidden, http.StatusUnauthorized:
			return ResumableArtifactStatus{}, ErrUnauthorized
		case http.StatusConflict:
			return ResumableArtifactStatus{}, ErrConflict
		case http.StatusNotFound:
			return ResumableArtifactStatus{}, ErrNotFound
		case http.StatusServiceUnavailable:
			raw, e := io.ReadAll(io.LimitReader(res.Body, 1025))
			var x struct {
				Error string `json:"error"`
			}
			if e == nil && len(raw) <= 1024 && decode(raw, &x, "error") == nil && x.Error == "clock_rollback" {
				return ResumableArtifactStatus{}, ErrClock
			}
		}
		return ResumableArtifactStatus{}, fmt.Errorf("%w: HTTP %d", ErrUnavailable, res.StatusCode)
	}
	ct, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || ct != "application/json" || len(res.Header.Values("Content-Encoding")) != 0 || res.ContentLength > maxBody {
		return ResumableArtifactStatus{}, ErrUnavailable
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil || len(raw) > maxBody || validateJSON(raw, nil) != nil {
		return ResumableArtifactStatus{}, ErrUnavailable
	}
	var out ResumableArtifactStatus
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err = d.Decode(&out); err != nil || !validResumableStatus(out) || out.JobID != in.JobID ||
		int64(len(in.Data)) != resumableLength(out.Size, in.Offset) || out.Received < in.Offset+int64(len(in.Data)) {
		return ResumableArtifactStatus{}, ErrUnavailable
	}
	return out, nil
}

func (c *Client) resumableVerificationClient() (*Client, func(), error) {
	// Only verification control requests need a longer deadline. Preserve
	// the configured origin, trust roots, TLS, redirect and dial constraints.
	tr, ok := c.http.Transport.(*http.Transport)
	if !ok {
		return nil, nil, ErrUnavailable
	}
	transport := tr.Clone()
	transport.ResponseHeaderTimeout = resumableSealTimeout + requestTimeout
	hc := *c.http
	hc.Transport = transport
	hc.Timeout = resumableSealTimeout + 2*requestTimeout
	return &Client{origin: c.origin, http: &hc}, transport.CloseIdleConnections, nil
}

func (c *Client) SealResumableArtifact(ctx context.Context, bearer string, l ArtifactLease) (ResumableArtifactStatus, error) {
	if !validToken(bearer) {
		return ResumableArtifactStatus{}, ErrUnauthorized
	}
	if !validArtifactLease(l) {
		return ResumableArtifactStatus{}, ErrInvalid
	}
	clone, close, err := c.resumableVerificationClient()
	if err != nil {
		return ResumableArtifactStatus{}, err
	}
	defer close()
	var out ResumableArtifactStatus
	if _, err := clone.call(ctx, resumableSeal, bearer, l, &out, false); err != nil {
		return ResumableArtifactStatus{}, err
	}
	if !validResumableStatus(out) || out.JobID != l.JobID || !out.Sealed {
		return ResumableArtifactStatus{}, ErrUnavailable
	}
	return out, nil
}

func sameResumableManifest(a, b ResumableArtifactStatus) bool {
	return a.JobID == b.JobID && a.Scope == b.Scope && a.DeviceID == b.DeviceID && a.Size == b.Size && a.SHA256 == b.SHA256
}

// UploadResumableArtifact is the explicit resume entry point. Source must
// remain immutable, have exactly manifest.Size bytes, and be the authorized
// source whose SHA256 is manifest.SHA256. Existing acknowledged prefix bytes
// are read locally and checked against the receiver's durable proof, never
// retransmitted. No ambiguous HTTP error is automatically retried; the caller
// may explicitly invoke again with the same manifest and still-live fence.
// On error the returned status is only the last verified acknowledgement,
// which may be behind the durable receiver.
func (c *Client) UploadResumableArtifact(ctx context.Context, bearer string, manifest ArtifactBeginRequest, source io.ReaderAt) (ResumableArtifactStatus, error) {
	if !validToken(bearer) {
		return ResumableArtifactStatus{}, ErrUnauthorized
	}
	if source == nil || !validArtifactLease(manifest.ArtifactLease) || manifest.Size <= 0 || manifest.Size > MaxResumableFileBytes || !artifactSHA.MatchString(manifest.SHA256) {
		return ResumableArtifactStatus{}, ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return ResumableArtifactStatus{}, err
	}
	var extra [1]byte
	if n, e := source.ReadAt(extra[:], manifest.Size); n != 0 || e != io.EOF {
		return ResumableArtifactStatus{}, ErrInvalid
	}
	a, err := c.BeginResumableArtifact(ctx, bearer, manifest)
	if err != nil {
		return ResumableArtifactStatus{}, err
	}
	initial := a
	buf := make([]byte, ResumableChunkBytes)
	h := sha256.New()
	prefix := emptyPrefixProof
	for off := int64(0); off < a.Size; {
		if err = ctx.Err(); err != nil {
			return a, err
		}
		n := resumableLength(a.Size, off)
		part := buf[:int(n)]
		if read, e := source.ReadAt(part, off); e != nil || read != len(part) {
			return a, ErrConflict
		}
		_, _ = h.Write(part)
		digest := resumableDigest(part)
		prefix = nextPrefixProof(prefix, off, n, digest)
		if off < initial.Received {
			if off+n == initial.Received && prefix != initial.PrefixProof {
				return ResumableArtifactStatus{}, ErrConflict
			}
		} else {
			next, e := c.AppendResumableArtifact(ctx, bearer, ResumableArtifactAppendRequest{ArtifactLease: manifest.ArtifactLease, Offset: off, SHA256: digest, Data: part})
			if e != nil {
				return a, e
			}
			if !sameResumableManifest(a, next) || next.Received != off+n || next.PrefixProof != prefix || next.Sealed {
				return a, ErrUnavailable
			}
			a = next
		}
		off += n
	}
	if hex.EncodeToString(h.Sum(nil)) != manifest.SHA256 || a.Received != a.Size || a.PrefixProof != prefix {
		return a, ErrConflict
	}
	sealed, err := c.SealResumableArtifact(ctx, bearer, manifest.ArtifactLease)
	if err != nil {
		return a, err
	}
	if !sameResumableManifest(a, sealed) || sealed.Received != a.Size || sealed.PrefixProof != prefix {
		return a, ErrUnavailable
	}
	return sealed, nil
}
