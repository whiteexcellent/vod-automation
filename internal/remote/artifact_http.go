package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
)

const (
	artifactBeginRoute  = "artifact/begin"
	artifactAppendRoute = "artifact/append"
	artifactSealRoute   = "artifact/seal"
	artifactReadRoute   = "artifact/read"
)

func isArtifactRoute(path string) bool {
	switch path {
	case ProtocolPrefix + artifactBeginRoute, ProtocolPrefix + artifactAppendRoute, ProtocolPrefix + artifactSealRoute, ProtocolPrefix + artifactReadRoute:
		return true
	}
	return false
}

// Unlike optional metadata fields, all transfer fields are required; missing
// or null offsets must not silently become offset zero.
func decodeArtifact(raw []byte, dst any, keys ...string) error {
	if err := decode(raw, dst, keys...); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || len(fields) != len(keys) {
		return ErrInvalid
	}
	for _, key := range keys {
		v, ok := fields[key]
		v = bytes.TrimSpace(v)
		if !ok || len(v) == 0 || bytes.Equal(v, []byte("null")) || (key == "data" && v[0] != '"') {
			return ErrInvalid
		}
	}
	return nil
}

func (s *Coordinator) handleArtifact(ctx context.Context, w http.ResponseWriter, path, bearer string, raw []byte) {
	var out any
	var err error
	switch path {
	case ProtocolPrefix + artifactBeginRoute:
		var req ArtifactBeginRequest
		if err = decodeArtifact(raw, &req, "job_id", "fence", "payload_sha256", "size", "sha256"); err == nil {
			out, err = s.BeginArtifact(ctx, bearer, req)
		}
	case ProtocolPrefix + artifactAppendRoute:
		var req ArtifactAppendRequest
		if err = decodeArtifact(raw, &req, "job_id", "fence", "payload_sha256", "offset", "data"); err == nil {
			out, err = s.AppendArtifact(ctx, bearer, req)
		}
	case ProtocolPrefix + artifactSealRoute:
		var req ArtifactLease
		if err = decodeArtifact(raw, &req, "job_id", "fence", "payload_sha256"); err == nil {
			out, err = s.SealArtifact(ctx, bearer, req)
		}
	case ProtocolPrefix + artifactReadRoute:
		var req ArtifactReadRequest
		if err = decodeArtifact(raw, &req, "job_id", "fence", "payload_sha256", "offset"); err == nil {
			out, err = s.ReadArtifactChunk(ctx, bearer, req)
		}
	default:
		err = ErrNotFound
	}
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (c *Client) artifactCall(ctx context.Context, path, bearer string, l ArtifactLease, in any, out any) error {
	if !validToken(bearer) {
		return ErrUnauthorized
	}
	if !validArtifactLease(l) {
		return ErrInvalid
	}
	_, err := c.call(ctx, path, bearer, in, out, false)
	return err
}

func (c *Client) BeginArtifact(ctx context.Context, bearer string, req ArtifactBeginRequest) (ArtifactStatus, error) {
	var out ArtifactStatus
	if req.Size <= 0 || req.Size > MaxArtifactBytes || !artifactSHA.MatchString(req.SHA256) {
		return out, ErrInvalid
	}
	if err := c.artifactCall(ctx, artifactBeginRoute, bearer, req.ArtifactLease, req, &out); err != nil {
		return ArtifactStatus{}, err
	}
	if !validArtifactStatus(out) || out.JobID != req.JobID || out.Size != req.Size || out.SHA256 != req.SHA256 {
		return ArtifactStatus{}, ErrUnavailable
	}
	return out, nil
}

func (c *Client) AppendArtifact(ctx context.Context, bearer string, req ArtifactAppendRequest) (ArtifactStatus, error) {
	var out ArtifactStatus
	if req.Offset < 0 || req.Offset >= MaxArtifactBytes || req.Offset%ArtifactChunkBytes != 0 || len(req.Data) == 0 || len(req.Data) > ArtifactChunkBytes {
		return out, ErrInvalid
	}
	if err := c.artifactCall(ctx, artifactAppendRoute, bearer, req.ArtifactLease, req, &out); err != nil {
		return ArtifactStatus{}, err
	}
	if !validArtifactStatus(out) || out.JobID != req.JobID || int64(len(req.Data)) != chunkLength(out.Size, req.Offset) || out.Received < req.Offset+int64(len(req.Data)) {
		return ArtifactStatus{}, ErrUnavailable
	}
	return out, nil
}

func (c *Client) SealArtifact(ctx context.Context, bearer string, req ArtifactLease) (ArtifactStatus, error) {
	var out ArtifactStatus
	if err := c.artifactCall(ctx, artifactSealRoute, bearer, req, req, &out); err != nil {
		return ArtifactStatus{}, err
	}
	if !validArtifactStatus(out) || out.JobID != req.JobID || !out.Sealed {
		return ArtifactStatus{}, ErrUnavailable
	}
	return out, nil
}

func (c *Client) ReadArtifactChunk(ctx context.Context, bearer string, req ArtifactReadRequest) (ArtifactChunk, error) {
	var out ArtifactChunk
	if req.Offset < 0 || req.Offset >= MaxArtifactBytes || req.Offset%ArtifactChunkBytes != 0 {
		return out, ErrInvalid
	}
	if err := c.artifactCall(ctx, artifactReadRoute, bearer, req.ArtifactLease, req, &out); err != nil {
		return ArtifactChunk{}, err
	}
	if !validArtifactStatus(out.Status) || out.Status.JobID != req.JobID || !out.Status.Sealed || out.Offset != req.Offset || len(out.Data) == 0 || int64(len(out.Data)) != chunkLength(out.Status.Size, out.Offset) {
		return ArtifactChunk{}, ErrUnavailable
	}
	return out, nil
}
