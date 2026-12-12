package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/download"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/remote"
)

const (
	agentRecoveryVersion        = 1
	agentRecoveryLimit          = 64 << 10
	agentRecoveryDir            = "remote-agent-spool"
	agentDownloaderReceiptLimit = 8 << 20
	AgentRecoveryCapability     = "remote_agent_recovery_v1"
)

type agentRecoveryPhase string

const (
	agentRecoveryDownloading  agentRecoveryPhase = "downloading"
	agentRecoveryDownloaded   agentRecoveryPhase = "downloaded"
	agentRecoveryTransferring agentRecoveryPhase = "transferring"
	agentRecoverySealed       agentRecoveryPhase = "sealed"
	agentRecoveryFinished     agentRecoveryPhase = "finished"
)

// agentRecoveryRecord is local operational evidence only. It deliberately
// contains neither a bearer nor a raw lease fence nor the source URL. The
// source request is represented by a canonical SHA-256 identity.
type agentRecoveryRecord struct {
	Version                 int                             `json:"version"`
	Revision                uint64                          `json:"revision"`
	JobID                   string                          `json:"job_id"`
	Scope                   string                          `json:"scope"`
	DeviceID                string                          `json:"device_id"`
	Kind                    string                          `json:"kind"`
	DataID                  string                          `json:"data_id"`
	PayloadSHA256           string                          `json:"payload_sha256"`
	SourceIdentitySHA256    string                          `json:"source_identity_sha256"`
	DownloaderBindingSHA256 string                          `json:"downloader_binding_sha256"`
	DownloaderReceiptSHA256 string                          `json:"downloader_receipt_sha256,omitempty"`
	MaxBytes                int64                           `json:"max_bytes"`
	SourceSHA256            string                          `json:"source_sha256,omitempty"`
	SourceBytes             int64                           `json:"source_bytes,omitempty"`
	SpoolFilename           string                          `json:"spool_filename"`
	SpoolSHA256             string                          `json:"spool_sha256,omitempty"`
	SpoolBytes              int64                           `json:"spool_bytes,omitempty"`
	DownloaderResult        download.Result                 `json:"downloader_result,omitempty"`
	DownloaderHLS           download.HLSResult              `json:"downloader_hls,omitempty"`
	Phase                   agentRecoveryPhase              `json:"phase"`
	LeaseGeneration         uint64                          `json:"lease_generation"`
	LeaseFingerprintSHA256  string                          `json:"lease_fingerprint_sha256"`
	LeaseUpdatedMS          int64                           `json:"lease_updated_ms"`
	CoordinatorSealedProof  *remote.ResumableArtifactStatus `json:"coordinator_sealed_proof,omitempty"`
	UpdatedMS               int64                           `json:"updated_ms"`
}

func agentRecoveryDigest(value string) bool {
	if len(value) != 64 || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func validAgentOpaqueID(value string) bool {
	if len(value) != 43 {
		return false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return err == nil && len(decoded) == 32
}

func agentRecoveryLeaseFingerprint(fence string) string {
	sum := sha256.Sum256([]byte(fence))
	return hex.EncodeToString(sum[:])
}

func agentRecoverySourceIdentity(kind string, p remoteDownloadPayload) (string, error) {
	// URL may contain a signed query. It participates in identity but is never
	// serialized to the local checkpoint.
	raw, err := json.Marshal(struct {
		Kind           string `json:"kind"`
		URL            string `json:"url"`
		Name           string `json:"name"`
		MaxBytes       int64  `json:"max_bytes"`
		QualityHeight  int    `json:"quality_height"`
		BytesPerSecond int64  `json:"bytes_per_second"`
		Authorized     bool   `json:"authorized"`
		Resumable      bool   `json:"resumable"`
	}{kind, p.URL, p.Name, p.ResumableMaxBytes, p.QualityHeight, p.BytesPerSecond, p.Authorized, p.Resumable})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func agentRecoveryFilename(job remote.Job) string {
	return "." + remoteAssetID(job) + ".agent-recovery.json"
}

func agentRecoveryLockFilename(job remote.Job) string {
	return "." + remoteAssetID(job) + ".agent-recovery.lock"
}

func agentRecoveryTempFilename(job remote.Job) string {
	return "." + remoteAssetID(job) + ".agent-recovery.tmp"
}

func agentDownloaderReceiptFilename(job remote.Job) string {
	return ".vod-" + remoteAssetID(job) + ".checkpoint.json"
}

func agentDownloaderReceiptName(spoolFilename string) string {
	id := strings.TrimSuffix(spoolFilename, filepath.Ext(spoolFilename))
	return ".vod-" + id + ".checkpoint.json"
}

func agentDownloaderBinding(req download.Request, hls bool) (string, error) {
	destination, err := filepath.Abs(req.Destination)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(struct {
		ID, Destination, URL string
		HLS, AllowQuery      bool
		MaxBytes             int64
		QualityHeight        int
	}{req.CheckpointID, destination, req.URL, hls, req.AllowQuery, req.MaxBytes, req.QualityHeight})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func agentDownloadRequest(lib *assets.Library, job remote.Job, p remoteDownloadPayload) (download.Request, error) {
	if lib == nil || lib.Path == "" || p.ResumableMaxBytes <= 0 || lib.MaxBytes <= 0 {
		return download.Request{}, jobs.ErrInvalid
	}
	filename, err := agentSpoolFilename(job, p)
	if err != nil {
		return download.Request{}, err
	}
	return download.Request{
		URL: p.URL, Destination: filepath.Join(lib.Path, agentRecoveryDir, filename),
		MaxBytes: min(lib.MaxBytes, p.ResumableMaxBytes), QualityHeight: p.QualityHeight,
		CheckpointID: remoteAssetID(job),
	}, nil
}

func agentSpoolFilename(job remote.Job, p remoteDownloadPayload) (string, error) {
	ext := strings.ToLower(filepath.Ext(p.Name))
	if filepath.Base(p.Name) != p.Name || ext == "" || assets.MediaType("media"+ext) == "application/octet-stream" {
		return "", jobs.ErrInvalid
	}
	return remoteAssetID(job) + ext, nil
}

func validAgentRecoveryRecord(r agentRecoveryRecord) bool {
	if r.Version != agentRecoveryVersion || r.Revision == 0 ||
		!validAgentOpaqueID(r.JobID) || !localID.MatchString(r.DataID) ||
		!agentRecoveryDigest(r.PayloadSHA256) || !agentRecoveryDigest(r.SourceIdentitySHA256) ||
		!agentRecoveryDigest(r.DownloaderBindingSHA256) ||
		!validAgentOpaqueID(r.DeviceID) || !validAgentScope(r.Scope) ||
		r.MaxBytes <= 0 || r.MaxBytes > remote.MaxResumableFileBytes ||
		(r.Kind != "media_download" && r.Kind != "media_hls_download") ||
		len(r.SpoolFilename) < 35 || !validProxyID(r.SpoolFilename[:32]) ||
		filepath.Base(r.SpoolFilename) != r.SpoolFilename ||
		!agentRecoveryDigest(r.LeaseFingerprintSHA256) || r.LeaseGeneration == 0 ||
		r.LeaseUpdatedMS <= 0 || r.UpdatedMS <= 0 {
		return false
	}
	ext := strings.ToLower(filepath.Ext(r.SpoolFilename))
	if ext != ".mp4" && ext != ".mkv" && ext != ".mov" && ext != ".webm" && ext != ".ts" {
		return false
	}
	if r.SpoolFilename != remoteAssetID(remote.Job{ID: r.JobID, Scope: r.Scope})+ext ||
		r.SourceBytes > r.MaxBytes || r.SpoolBytes > r.MaxBytes {
		return false
	}
	switch r.Phase {
	case agentRecoveryDownloading:
		return r.SourceBytes == 0 && r.SourceSHA256 == "" && r.SpoolBytes == 0 &&
			r.SpoolSHA256 == "" && r.DownloaderReceiptSHA256 == "" &&
			r.DownloaderResult == (download.Result{}) &&
			r.CoordinatorSealedProof == nil
	case agentRecoveryDownloaded, agentRecoveryTransferring:
		return r.SourceBytes > 0 && r.SourceBytes == r.SpoolBytes &&
			agentRecoveryDigest(r.SourceSHA256) && r.SourceSHA256 == r.SpoolSHA256 &&
			agentRecoveryDigest(r.DownloaderReceiptSHA256) &&
			r.DownloaderResult.Bytes == r.SpoolBytes && r.DownloaderResult.SHA256 == r.SpoolSHA256 &&
			r.CoordinatorSealedProof == nil
	case agentRecoverySealed, agentRecoveryFinished:
		p := r.CoordinatorSealedProof
		return r.SourceBytes > 0 && r.SourceBytes == r.SpoolBytes &&
			agentRecoveryDigest(r.SourceSHA256) && r.SourceSHA256 == r.SpoolSHA256 &&
			agentRecoveryDigest(r.DownloaderReceiptSHA256) &&
			r.DownloaderResult.Bytes == r.SpoolBytes && r.DownloaderResult.SHA256 == r.SpoolSHA256 &&
			p != nil && p.JobID == r.JobID && p.Scope == r.Scope && p.DeviceID == r.DeviceID &&
			p.Sealed && p.Size == r.SpoolBytes && p.Received == r.SpoolBytes &&
			p.SHA256 == r.SpoolSHA256 && agentRecoveryDigest(p.PrefixProof)
	default:
		return false
	}
}

func validAgentScope(scope string) bool {
	if len(scope) == 0 || len(scope) > 64 ||
		!(scope[0] >= 'a' && scope[0] <= 'z' || scope[0] >= 'A' && scope[0] <= 'Z' || scope[0] >= '0' && scope[0] <= '9') {
		return false
	}
	for _, c := range scope {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' ||
			c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

func expectedAgentRecoveryIdentity(ctx context.Context, lib *assets.Library, job remote.Job) (string, string, string, string, string, error) {
	if lib == nil || lib.Store == nil || !validAgentOpaqueID(job.ID) ||
		!validAgentOpaqueID(job.OwnerID) || !validAgentScope(job.Scope) ||
		(job.Kind != "media_download" && job.Kind != "media_hls_download") {
		return "", "", "", "", "", jobs.ErrInvalid
	}
	var p remoteDownloadPayload
	if strictJSON(job.Payload, &p) != nil || !p.Authorized || !p.Resumable {
		return "", "", "", "", "", jobs.ErrConflict
	}
	if _, err := remotePayload(job.Kind, job.Payload); err != nil {
		return "", "", "", "", "", jobs.ErrConflict
	}
	dataID, err := lib.Store.DataID(ctx)
	if err != nil {
		return "", "", "", "", "", err
	}
	payloadSHA, err := remote.ResumablePayloadSHA256(job.Payload)
	if err != nil {
		return "", "", "", "", "", err
	}
	source, err := agentRecoverySourceIdentity(job.Kind, p)
	if err != nil {
		return "", "", "", "", "", err
	}
	filename, err := agentSpoolFilename(job, p)
	if err != nil {
		return "", "", "", "", "", err
	}
	req, err := agentDownloadRequest(lib, job, p)
	if err != nil {
		return "", "", "", "", "", err
	}
	binding, err := agentDownloaderBinding(req, job.Kind == "media_hls_download")
	if err != nil {
		return "", "", "", "", "", err
	}
	return dataID, payloadSHA, source, binding, filename, nil
}

func decodeAgentRecovery(raw []byte) (agentRecoveryRecord, error) {
	var r agentRecoveryRecord
	if len(raw) == 0 || len(raw) > agentRecoveryLimit || !uniqueCleanupJSON(raw) ||
		strictJSON(raw, &r) != nil || !validAgentRecoveryRecord(r) {
		return r, jobs.ErrConflict
	}
	canonical, err := json.Marshal(r)
	if err != nil || !bytes.Equal(canonical, raw) {
		return agentRecoveryRecord{}, jobs.ErrConflict
	}
	return r, nil
}

func agentRecoveryDirectory(lib *assets.Library) (string, error) {
	if lib == nil || lib.Root == nil || lib.Path == "" {
		return "", jobs.ErrInvalid
	}
	if err := lib.Root.Mkdir(agentRecoveryDir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	st, err := lib.Root.Lstat(agentRecoveryDir)
	if err != nil || !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
		return "", jobs.ErrConflict
	}
	dir := filepath.Join(lib.Path, agentRecoveryDir)
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil || !strings.EqualFold(filepath.Clean(resolved), filepath.Clean(dir)) {
		return "", jobs.ErrConflict
	}
	return dir, nil
}

func readAgentRecoveryFile(root *os.Root, name string) (agentRecoveryRecord, error) {
	var zero agentRecoveryRecord
	st, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return zero, jobs.ErrNotFound
	}
	if err != nil || !st.Mode().IsRegular() || st.Size() <= 0 || st.Size() > agentRecoveryLimit {
		return zero, jobs.ErrConflict
	}
	f, err := root.Open(name)
	if err != nil {
		return zero, jobs.ErrConflict
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(st, opened) || opened.Size() != st.Size() || !agentRecoverySingleLink(f) {
		return zero, jobs.ErrConflict
	}
	raw, err := io.ReadAll(io.LimitReader(f, agentRecoveryLimit+1))
	if err != nil || int64(len(raw)) != st.Size() || len(raw) > agentRecoveryLimit {
		return zero, jobs.ErrConflict
	}
	after, err := root.Lstat(name)
	if err != nil || !after.Mode().IsRegular() || !os.SameFile(opened, after) || after.Size() != opened.Size() || !after.ModTime().Equal(opened.ModTime()) {
		return zero, jobs.ErrConflict
	}
	return decodeAgentRecovery(raw)
}

func withAgentRecoveryLock(dir, lockName string, fn func(*os.Root) error) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	lock, err := root.OpenFile(lockName, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	st, err := root.Lstat(lockName)
	opened, statErr := lock.Stat()
	if err != nil || statErr != nil || !st.Mode().IsRegular() || !os.SameFile(st, opened) || !agentRecoverySingleLink(lock) {
		return jobs.ErrConflict
	}
	if err = lockAgentRecovery(lock); err != nil {
		return jobs.ErrConflict
	}
	defer unlockAgentRecovery(lock)
	return fn(root)
}

func loadAgentRecovery(ctx context.Context, lib *assets.Library, job remote.Job) (agentRecoveryRecord, error) {
	var zero agentRecoveryRecord
	if ctx == nil || !validAgentOpaqueID(job.ID) {
		return zero, jobs.ErrInvalid
	}
	dir, err := agentRecoveryDirectory(lib)
	if err != nil {
		return zero, err
	}
	dataID, payloadSHA, source, binding, filename, err := expectedAgentRecoveryIdentity(ctx, lib, job)
	if err != nil {
		return zero, err
	}
	var out agentRecoveryRecord
	err = withAgentRecoveryLock(dir, agentRecoveryLockFilename(job), func(root *os.Root) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		r, e := readAgentRecoveryFile(root, agentRecoveryFilename(job))
		if e != nil {
			return e
		}
		if r.JobID != job.ID || r.Scope != job.Scope || r.DeviceID != job.OwnerID ||
			r.Kind != job.Kind || r.DataID != dataID || r.PayloadSHA256 != payloadSHA ||
			r.SourceIdentitySHA256 != source || r.DownloaderBindingSHA256 != binding ||
			r.SpoolFilename != filename {
			return jobs.ErrConflict
		}
		out = r
		return nil
	})
	return out, err
}

func loadAgentRecoveryByID(ctx context.Context, lib *assets.Library, jobID, scope, deviceID string) (agentRecoveryRecord, error) {
	var zero agentRecoveryRecord
	if ctx == nil || !validAgentOpaqueID(jobID) || !validAgentScope(scope) || !validAgentOpaqueID(deviceID) {
		return zero, jobs.ErrInvalid
	}
	dir, err := agentRecoveryDirectory(lib)
	if err != nil {
		return zero, err
	}
	job := remote.Job{ID: jobID, Scope: scope, OwnerID: deviceID}
	var out agentRecoveryRecord
	err = withAgentRecoveryLock(dir, agentRecoveryLockFilename(job), func(root *os.Root) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		r, e := readAgentRecoveryFile(root, agentRecoveryFilename(job))
		if e != nil {
			return e
		}
		dataID, e := lib.Store.DataID(ctx)
		if e != nil {
			return e
		}
		if r.JobID != jobID || r.Scope != scope || r.DeviceID != deviceID || r.DataID != dataID {
			return jobs.ErrConflict
		}
		out = r
		return nil
	})
	return out, err
}

type agentDownloaderReceipt struct {
	Version      int                `json:"version"`
	Binding      string             `json:"binding"`
	Committed    int64              `json:"committed"`
	PrefixSHA256 string             `json:"prefix_sha256"`
	Direct       json.RawMessage    `json:"direct,omitempty"`
	Manifest     string             `json:"manifest,omitempty"`
	SegmentCount int                `json:"segment_count,omitempty"`
	Segments     []json.RawMessage  `json:"segments,omitempty"`
	Complete     bool               `json:"complete,omitempty"`
	Result       download.Result    `json:"result"`
	HLS          download.HLSResult `json:"hls"`
}

func readAgentDownloaderReceipt(ctx context.Context, dir string, r agentRecoveryRecord) (download.Result, download.HLSResult, string, error) {
	var zeroResult download.Result
	var zeroHLS download.HLSResult
	name := agentDownloaderReceiptName(r.SpoolFilename)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return zeroResult, zeroHLS, "", err
	}
	defer root.Close()
	st, err := root.Lstat(name)
	if err != nil || !st.Mode().IsRegular() || st.Size() <= 0 || st.Size() > agentDownloaderReceiptLimit {
		return zeroResult, zeroHLS, "", jobs.ErrConflict
	}
	f, err := root.Open(name)
	if err != nil {
		return zeroResult, zeroHLS, "", jobs.ErrConflict
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(st, opened) || opened.Size() != st.Size() {
		return zeroResult, zeroHLS, "", jobs.ErrConflict
	}
	raw, err := io.ReadAll(io.LimitReader(f, agentDownloaderReceiptLimit+1))
	if err != nil || int64(len(raw)) != st.Size() || len(raw) > agentDownloaderReceiptLimit ||
		!uniqueCleanupJSON(raw) {
		return zeroResult, zeroHLS, "", jobs.ErrConflict
	}
	after, err := root.Lstat(name)
	if err != nil || !after.Mode().IsRegular() || !os.SameFile(st, after) ||
		after.Size() != st.Size() || !after.ModTime().Equal(st.ModTime()) {
		return zeroResult, zeroHLS, "", jobs.ErrConflict
	}
	var receipt agentDownloaderReceipt
	if strictJSON(raw, &receipt) != nil || receipt.Version != 1 ||
		receipt.Binding != r.DownloaderBindingSHA256 || !receipt.Complete ||
		receipt.Committed <= 0 || receipt.Committed > r.MaxBytes ||
		receipt.Result.Bytes != receipt.Committed ||
		!agentRecoveryDigest(receipt.Result.SHA256) ||
		receipt.PrefixSHA256 != receipt.Result.SHA256 ||
		receipt.Result.ContentType == "" || len(receipt.Result.ContentType) > 256 {
		return zeroResult, zeroHLS, "", jobs.ErrConflict
	}
	sum := sha256.Sum256(raw)
	return receipt.Result, receipt.HLS, hex.EncodeToString(sum[:]), ctx.Err()
}

func inspectAgentRecoverySource(ctx context.Context, lib *assets.Library, r agentRecoveryRecord) (download.Result, download.HLSResult, string, string, bool, bool, error) {
	dir, err := agentRecoveryDirectory(lib)
	if err != nil {
		return download.Result{}, download.HLSResult{}, "", "", false, false, err
	}
	got, hls, receiptSHA, err := readAgentDownloaderReceipt(ctx, dir, r)
	if err != nil {
		if r.Phase == agentRecoverySealed && validAgentSealedProof(r) {
			return r.DownloaderResult, r.DownloaderHLS, r.DownloaderReceiptSHA256, "", true, false, nil
		}
		return download.Result{}, download.HLSResult{}, "", "", false, false, err
	}
	if r.Phase != agentRecoveryDownloading &&
		(receiptSHA != r.DownloaderReceiptSHA256 || got != r.DownloaderResult || hls != r.DownloaderHLS) {
		if r.Phase == agentRecoverySealed && validAgentSealedProof(r) {
			return r.DownloaderResult, r.DownloaderHLS, r.DownloaderReceiptSHA256, "", true, false, nil
		}
		return download.Result{}, download.HLSResult{}, "", "", false, false, jobs.ErrConflict
	}
	if r.Phase != agentRecoveryDownloading &&
		(got.Bytes != r.SpoolBytes || got.SHA256 != r.SpoolSHA256 ||
			r.SourceBytes != r.SpoolBytes || r.SourceSHA256 != r.SpoolSHA256) {
		return download.Result{}, download.HLSResult{}, "", "", false, false, jobs.ErrConflict
	}
	n, digest, prefix, err := hashAgentSpoolProof(ctx, dir, r.SpoolFilename, r.MaxBytes, true)
	if err != nil || n != got.Bytes || digest != got.SHA256 {
		if r.Phase == agentRecoverySealed && validAgentSealedProof(r) {
			return r.DownloaderResult, r.DownloaderHLS, r.DownloaderReceiptSHA256, "", true, false, nil
		}
		return download.Result{}, download.HLSResult{}, "", "", false, false, jobs.ErrConflict
	}
	if r.Phase == agentRecoverySealed && validAgentSealedProof(r) && r.CoordinatorSealedProof.PrefixProof != prefix {
		return download.Result{}, download.HLSResult{}, "", "", false, false, jobs.ErrConflict
	}
	return got, hls, receiptSHA, prefix, true, true, nil
}

func verifyAgentRecoveryLocalSource(ctx context.Context, lib *assets.Library, r agentRecoveryRecord) (bool, bool, error) {
	_, _, _, _, source, spool, err := inspectAgentRecoverySource(ctx, lib, r)
	return source, spool, err
}

/*
func oldVerifyAgentRecoveryLocalSource(ctx context.Context, lib *assets.Library, r agentRecoveryRecord) (bool, bool, error) {
	dir, err := agentRecoveryDirectory(lib)
	if err != nil {
		return false, false, err
	}
	if r.Phase == agentRecoverySealed && validAgentSealedProof(r) {
		// The coordinator will independently rehash and rebind this sealed
		// proof. The local spool is optional after the exact seal is durable.
			if _, _, e := hashAgentSpool(ctx, dir, r.SpoolFilename, r.SpoolBytes); e != nil {
			return true, false, nil
		}
	}
	n, digest, err := hashAgentSpool(ctx, dir, r.SpoolFilename, r.SpoolBytes)
	if err != nil || n != r.SpoolBytes || digest != r.SpoolSHA256 ||
		r.SourceBytes != r.SpoolBytes || r.SourceSHA256 != r.SpoolSHA256 {
		if r.Phase == agentRecoverySealed && r.CoordinatorSealedProof != nil &&
			r.CoordinatorSealedProof.Sealed && r.CoordinatorSealedProof.JobID == r.JobID &&
			r.CoordinatorSealedProof.Scope == r.Scope && r.CoordinatorSealedProof.DeviceID == r.DeviceID &&
			r.CoordinatorSealedProof.Size == r.SpoolBytes && r.CoordinatorSealedProof.Received == r.SpoolBytes &&
			r.CoordinatorSealedProof.SHA256 == r.SpoolSHA256 {
			return true, false, nil
		}
		return false, false, jobs.ErrConflict
	}
	receiptName := ".vod-" + strings.TrimSuffix(r.SpoolFilename, filepath.Ext(r.SpoolFilename)) + ".checkpoint.json"
	receiptBytes, receiptSHA, err := hashAgentSpool(ctx, dir, receiptName, agentDownloaderReceiptLimit)
	if err != nil || receiptBytes <= 0 || receiptSHA != r.DownloaderReceiptSHA256 {
		if r.Phase == agentRecoverySealed && validAgentSealedProof(r) {
			return true, false, nil
		}
		return false, false, jobs.ErrConflict
	}
	return true, true, nil
}
*/

type AgentRecoveryStatus struct {
	JobID             string `json:"job_id"`
	Phase             string `json:"phase"`
	RecoveryAvailable bool   `json:"recovery_available"`
	SourceVerified    bool   `json:"source_verified"`
	SpoolVerified     bool   `json:"spool_verified"`
	CoordinatorProof  bool   `json:"coordinator_proof"`
	Reason            string `json:"reason,omitempty"`
}

// RecoveryStatuses is a read-only, bounded local inventory. It never contacts
// the coordinator, probes the source URL, starts a download, or resumes a job.
func (a *Agent) RecoveryStatuses(ctx context.Context) ([]AgentRecoveryStatus, error) {
	if a == nil || a.ResumableLibrary == nil || a.ResumableLibrary.Store == nil {
		return nil, jobs.ErrConflict
	}
	dir, err := agentRecoveryDirectory(a.ResumableLibrary)
	if err != nil {
		return nil, err
	}
	directory, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer directory.Close()
	entries, err := directory.ReadDir(1025)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(entries) > 1024 {
		return nil, jobs.ErrConflict
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	out := make([]AgentRecoveryStatus, 0, min(len(entries), 128))
	dataID, err := a.ResumableLibrary.Store.DataID(ctx)
	if err != nil {
		return nil, err
	}
	scanned := 0
	for _, entry := range entries {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		if !strings.HasPrefix(entry.Name(), ".") || !strings.HasSuffix(entry.Name(), ".agent-recovery.json") {
			continue
		}
		scanned++
		if scanned > 128 {
			return nil, jobs.ErrConflict
		}
		r, e := readAgentRecoveryFile(root, entry.Name())
		if e != nil {
			out = append(out, AgentRecoveryStatus{Phase: "needs_review", Reason: "local_checkpoint_invalid"})
			continue
		}
		if r.Scope != a.Credentials.Device.Scope || r.DeviceID != a.Credentials.Device.ID {
			continue
		}
		if dataID != r.DataID || entry.Name() != agentRecoveryFilename(remote.Job{ID: r.JobID, Scope: r.Scope}) {
			out = append(out, AgentRecoveryStatus{JobID: r.JobID, Phase: "needs_review", Reason: "local_identity_mismatch"})
			continue
		}
		// A terminal record cannot be recovered. Do not rehash large
		// completed spools on each manual inspection, or represent their
		// historical proof as a current verification of local bytes.
		if r.Phase == agentRecoveryFinished {
			out = append(out, AgentRecoveryStatus{JobID: r.JobID, Phase: string(r.Phase), CoordinatorProof: r.CoordinatorSealedProof != nil, Reason: "already_finished"})
			continue
		}
		got, hls, receiptSHA, prefix, verified, spool, e := inspectAgentRecoverySource(ctx, a.ResumableLibrary, r)
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		status := AgentRecoveryStatus{
			JobID: r.JobID, Phase: string(r.Phase), SourceVerified: verified,
			SpoolVerified: spool, CoordinatorProof: r.CoordinatorSealedProof != nil,
		}
		switch {
		case e != nil || !verified || (!spool && !validAgentSealedProof(r)):
			status.Phase = "needs_review"
			status.Reason = "local_source_receipt_unverified"
		case r.Phase == agentRecoveryDownloading:
			status.RecoveryAvailable = true
			status.Reason = "published_receipt_pending_recovery"
		default:
			status.RecoveryAvailable = true
		}
		if status.RecoveryAvailable {
			job := remote.Job{ID: r.JobID, Scope: r.Scope, OwnerID: r.DeviceID}
			latest, readErr := readAgentRecoveryFile(root, entry.Name())
			_, _, pendingErr := inspectAgentPending(root, job, r, got, hls, receiptSHA, prefix, spool)
			if readErr != nil || !sameAgentRecoveryWrite(latest, r) || pendingErr != nil {
				status.RecoveryAvailable = false
				status.Phase = "needs_review"
				status.Reason = "local_checkpoint_invalid"
			}
		}
		out = append(out, status)
	}
	return out, nil
}

// saveAgentRecovery uses a cross-process file lock, a strict revision CAS,
// write+fsync, atomic replacement and directory sync. A leftover temp is
// promoted only when its canonical contents match this exact intended write
// and lease fingerprint; otherwise recovery fails closed.
func saveAgentRecovery(ctx context.Context, lib *assets.Library, job remote.Job, next agentRecoveryRecord, expectedRevision uint64) (agentRecoveryRecord, error) {
	return saveAgentRecoveryWithFault(ctx, lib, job, next, expectedRevision, nil)
}

func saveAgentRecoveryWithFault(ctx context.Context, lib *assets.Library, job remote.Job, next agentRecoveryRecord, expectedRevision uint64, fault func(string) error) (agentRecoveryRecord, error) {
	var zero agentRecoveryRecord
	if ctx == nil || !validAgentOpaqueID(job.ID) || next.JobID != job.ID || next.Scope != job.Scope ||
		next.DeviceID != job.OwnerID || next.Kind != job.Kind {
		return zero, jobs.ErrInvalid
	}
	dir, err := agentRecoveryDirectory(lib)
	if err != nil {
		return zero, err
	}
	dataID, payloadSHA, source, binding, filename, err := expectedAgentRecoveryIdentity(ctx, lib, job)
	if err != nil {
		return zero, err
	}
	if next.DataID != dataID || next.PayloadSHA256 != payloadSHA ||
		next.SourceIdentitySHA256 != source || next.DownloaderBindingSHA256 != binding ||
		next.SpoolFilename != filename {
		return zero, jobs.ErrConflict
	}
	var out agentRecoveryRecord
	err = withAgentRecoveryLock(dir, agentRecoveryLockFilename(job), func(root *os.Root) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		current, readErr := readAgentRecoveryFile(root, agentRecoveryFilename(job))
		if readErr != nil && !errors.Is(readErr, jobs.ErrNotFound) {
			return readErr
		}
		if expectedRevision == 0 {
			if readErr == nil {
				return jobs.ErrConflict
			}
		} else {
			if readErr != nil || current.Revision != expectedRevision ||
				current.JobID != next.JobID || current.Scope != next.Scope ||
				current.DeviceID != next.DeviceID || current.Kind != next.Kind ||
				current.DataID != next.DataID || current.PayloadSHA256 != next.PayloadSHA256 ||
				current.SourceIdentitySHA256 != next.SourceIdentitySHA256 ||
				current.DownloaderBindingSHA256 != next.DownloaderBindingSHA256 ||
				current.SpoolFilename != next.SpoolFilename || current.MaxBytes != next.MaxBytes {
				return jobs.ErrConflict
			}
			if current.LeaseFingerprintSHA256 == next.LeaseFingerprintSHA256 {
				if current.LeaseGeneration != next.LeaseGeneration || current.LeaseUpdatedMS != next.LeaseUpdatedMS {
					return jobs.ErrConflict
				}
			} else if next.LeaseGeneration != current.LeaseGeneration+1 || next.LeaseUpdatedMS <= current.LeaseUpdatedMS {
				return jobs.ErrConflict
			}
			if agentRecoveryPhaseOrder(next.Phase) < agentRecoveryPhaseOrder(current.Phase) {
				return jobs.ErrConflict
			}
			if current.Phase != agentRecoveryDownloading &&
				(current.SourceBytes != next.SourceBytes || current.SourceSHA256 != next.SourceSHA256 ||
					current.SpoolBytes != next.SpoolBytes || current.SpoolSHA256 != next.SpoolSHA256 ||
					current.DownloaderResult != next.DownloaderResult || current.DownloaderHLS != next.DownloaderHLS ||
					current.DownloaderReceiptSHA256 != next.DownloaderReceiptSHA256) {
				return jobs.ErrConflict
			}
			if current.CoordinatorSealedProof != nil &&
				(next.CoordinatorSealedProof == nil || *current.CoordinatorSealedProof != *next.CoordinatorSealedProof) {
				return jobs.ErrConflict
			}
		}
		next.Revision = expectedRevision + 1
		next.UpdatedMS = time.Now().UnixMilli()
		if !validAgentRecoveryRecord(next) {
			return jobs.ErrInvalid
		}
		raw, e := json.Marshal(next)
		if e != nil || len(raw) > agentRecoveryLimit {
			return jobs.ErrInvalid
		}
		temp := agentRecoveryTempFilename(job)
		if st, e := root.Lstat(temp); e == nil {
			if !st.Mode().IsRegular() || st.Size() <= 0 || st.Size() > agentRecoveryLimit {
				return jobs.ErrConflict
			}
			pending, e := readAgentRecoveryFile(root, temp)
			if e != nil || !sameAgentRecoveryWrite(pending, next) {
				return jobs.ErrConflict
			}
			if e = syncAgentPending(root, temp, pending); e != nil {
				return e
			}
			if e = ctx.Err(); e != nil {
				return e
			}
			if e = replaceAgentRecovery(root, dir, temp, agentRecoveryFilename(job)); e != nil {
				return e
			}
			if e = syncAgentRecoveryDir(root); e != nil {
				return e
			}
			out = pending
			return nil
		} else if !errors.Is(e, os.ErrNotExist) {
			return e
		}
		if fault != nil {
			if e = fault("before_write"); e != nil {
				return e
			}
		}
		f, e := root.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			return e
		}
		if n, writeErr := f.Write(raw); writeErr != nil {
			e = writeErr
		} else if n != len(raw) {
			e = io.ErrShortWrite
		}
		if e == nil {
			e = f.Sync()
		}
		e = errors.Join(e, f.Close())
		if e != nil {
			return e
		}
		if e = ctx.Err(); e != nil {
			return e
		}
		pending, e := readAgentRecoveryFile(root, temp)
		if e != nil || !sameAgentRecoveryWrite(pending, next) {
			return jobs.ErrConflict
		}
		if fault != nil {
			if e = fault("before_replace"); e != nil {
				return e
			}
		}
		if e = syncAgentPending(root, temp, pending); e != nil {
			return e
		}
		if e = ctx.Err(); e != nil {
			return e
		}
		if e = replaceAgentRecovery(root, dir, temp, agentRecoveryFilename(job)); e != nil {
			return e
		}
		if fault != nil {
			if e = fault("after_replace"); e != nil {
				return e
			}
		}
		if e = syncAgentRecoveryDir(root); e != nil {
			return e
		}
		out = next
		return nil
	})
	return out, err
}

func sameAgentRecoveryWrite(a, b agentRecoveryRecord) bool {
	a.UpdatedMS = b.UpdatedMS
	left, e1 := json.Marshal(a)
	right, e2 := json.Marshal(b)
	return e1 == nil && e2 == nil && bytes.Equal(left, right)
}

// A valid seal has already committed remotely. A failed local save can leave
// exactly the previous transferring record, the sealed successor, or its
// fsynced temporary file. Only those exact writes, with independently verified
// original source and spool bytes, qualify for non-terminal uncertainty.
func reconcileAgentSealSaveFailure(ctx context.Context, lib *assets.Library, job remote.Job, previous, next agentRecoveryRecord) bool {
	if ctx.Err() != nil || previous.Phase != agentRecoveryTransferring || next.Phase != agentRecoverySealed || !validAgentSealedProof(next) {
		return false
	}
	expected := previous
	expected.Phase = agentRecoverySealed
	expected.CoordinatorSealedProof = next.CoordinatorSealedProof
	if !sameAgentRecoveryWrite(expected, next) {
		return false
	}
	current, err := loadAgentRecovery(ctx, lib, job)
	if err != nil {
		return false
	}
	expected.Revision++
	if !sameAgentRecoveryWrite(current, previous) && !sameAgentRecoveryWrite(current, expected) {
		return false
	}
	source, spool, err := verifyAgentRecoveryLocalSource(ctx, lib, previous)
	if err != nil || !source || !spool {
		return false
	}
	_, exact, _ := settleAgentPendingSeal(ctx, lib, job, current, next.CoordinatorSealedProof)
	// Even a persistent filesystem failure after proving the exact pending
	// write must not terminalize the job. Explicit recovery retries the local
	// promotion before making any coordinator request.
	return exact && ctx.Err() == nil
}

// Resolve a complete pending seal write under the journal lock. The caller
// must first verify the previous transferring record's source and spool.
// exact indicates that the current record and any pending write are proven;
// an I/O error during promotion does not invalidate that evidence.
func settleAgentPendingSeal(ctx context.Context, lib *assets.Library, job remote.Job, current agentRecoveryRecord, proof *remote.ResumableArtifactStatus) (agentRecoveryRecord, bool, error) {
	dir, err := agentRecoveryDirectory(lib)
	if err != nil {
		return agentRecoveryRecord{}, false, err
	}
	out := current
	exact := false
	err = withAgentRecoveryLock(dir, agentRecoveryLockFilename(job), func(root *os.Root) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		latest, e := readAgentRecoveryFile(root, agentRecoveryFilename(job))
		if e != nil || !sameAgentRecoveryWrite(latest, current) {
			return jobs.ErrConflict
		}
		pending, e := readAgentRecoveryFile(root, agentRecoveryTempFilename(job))
		if errors.Is(e, jobs.ErrNotFound) {
			exact = true
			return nil
		}
		if e != nil || current.Phase != agentRecoveryTransferring || pending.Phase != agentRecoverySealed || !validAgentSealedProof(pending) {
			return jobs.ErrConflict
		}
		expected := current
		expected.Phase = agentRecoverySealed
		expected.Revision++
		expected.CoordinatorSealedProof = pending.CoordinatorSealedProof
		if !sameAgentRecoveryWrite(pending, expected) || (proof != nil && *pending.CoordinatorSealedProof != *proof) {
			return jobs.ErrConflict
		}
		// The temp may be left by an unsuccessful sync, so sync its exact
		// contents again before promotion. A later explicit recovery can
		// retry if the filesystem is still unavailable.
		exact = true
		name := agentRecoveryTempFilename(job)
		if e = syncAgentPending(root, name, pending); e != nil {
			if errors.Is(e, jobs.ErrConflict) {
				exact = false
			}
			return e
		}
		if e = ctx.Err(); e != nil {
			return e
		}
		if e = replaceAgentRecovery(root, dir, name, agentRecoveryFilename(job)); e != nil {
			return e
		}
		out = pending
		return syncAgentRecoveryDir(root)
	})
	return out, exact, err
}

func agentRecoveryPhaseOrder(p agentRecoveryPhase) int {
	switch p {
	case agentRecoveryDownloading:
		return 1
	case agentRecoveryDownloaded:
		return 2
	case agentRecoveryTransferring:
		return 3
	case agentRecoverySealed:
		return 4
	case agentRecoveryFinished:
		return 5
	default:
		return 0
	}
}

func newAgentRecoveryRecord(ctx context.Context, lib *assets.Library, lease remote.Lease, p remoteDownloadPayload, req download.Request, hls bool) (agentRecoveryRecord, error) {
	var zero agentRecoveryRecord
	if ctx == nil || lib == nil || !validAgentOpaqueID(lease.Job.ID) ||
		!validAgentOpaqueID(lease.Job.OwnerID) || !validAgentOpaqueID(lease.Fence) ||
		lease.Job.OwnerID == "" || lease.Job.Scope == "" {
		return zero, jobs.ErrInvalid
	}
	dataID, err := lib.Store.DataID(ctx)
	if err != nil {
		return zero, err
	}
	source, err := agentRecoverySourceIdentity(lease.Job.Kind, p)
	if err != nil {
		return zero, err
	}
	filename, err := agentSpoolFilename(lease.Job, p)
	if err != nil {
		return zero, err
	}
	payloadSHA, err := remote.ResumablePayloadSHA256(lease.Job.Payload)
	if err != nil {
		return zero, err
	}
	binding, err := agentDownloaderBinding(req, hls)
	if err != nil {
		return zero, err
	}
	return agentRecoveryRecord{
		Version: agentRecoveryVersion, JobID: lease.Job.ID, Scope: lease.Job.Scope,
		DeviceID: lease.Job.OwnerID, Kind: lease.Job.Kind, DataID: dataID, PayloadSHA256: payloadSHA,
		SourceIdentitySHA256: source, DownloaderBindingSHA256: binding,
		MaxBytes: req.MaxBytes, SpoolFilename: filename,
		Phase: agentRecoveryDownloading, LeaseGeneration: 1,
		LeaseFingerprintSHA256: agentRecoveryLeaseFingerprint(lease.Fence),
		LeaseUpdatedMS:         lease.Job.UpdatedMS,
	}, nil
}

func hashAgentSpool(ctx context.Context, dir, filename string, limit int64) (int64, string, error) {
	n, digest, _, err := hashAgentSpoolProof(ctx, dir, filename, limit, false)
	return n, digest, err
}

func hashAgentSpoolProof(ctx context.Context, dir, filename string, limit int64, withPrefix bool) (int64, string, string, error) {
	if ctx == nil || filename == "" || filepath.Base(filename) != filename || limit <= 0 {
		return 0, "", "", jobs.ErrInvalid
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0, "", "", err
	}
	defer root.Close()
	st, err := root.Lstat(filename)
	if err != nil || !st.Mode().IsRegular() || st.Size() <= 0 || st.Size() > limit {
		return 0, "", "", jobs.ErrConflict
	}
	f, err := root.Open(filename)
	if err != nil {
		return 0, "", "", jobs.ErrConflict
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(st, opened) || opened.Size() != st.Size() {
		return 0, "", "", jobs.ErrConflict
	}
	var n int64
	var digest, prefix string
	if withPrefix {
		digest, prefix, err = remote.ResumableSourceDigests(ctx, f, opened.Size())
		if err != nil {
			return 0, "", "", err
		}
		n = opened.Size()
	} else {
		h := sha256.New()
		buf := make([]byte, 64<<10)
		for n < st.Size() {
			if err := ctx.Err(); err != nil {
				return 0, "", "", err
			}
			count, e := f.Read(buf[:int(min(int64(len(buf)), st.Size()-n))])
			if count <= 0 || e != nil {
				return 0, "", "", jobs.ErrConflict
			}
			_, _ = h.Write(buf[:count])
			n += int64(count)
		}
		digest = hex.EncodeToString(h.Sum(nil))
	}
	if n != st.Size() || n > limit {
		return 0, "", "", jobs.ErrConflict
	}
	after, err := root.Lstat(filename)
	if err != nil || !after.Mode().IsRegular() || !os.SameFile(opened, after) ||
		after.Size() != n || !after.ModTime().Equal(opened.ModTime()) {
		return 0, "", "", jobs.ErrConflict
	}
	return n, digest, prefix, ctx.Err()
}

func verifyAgentDownloaderReceipt(ctx context.Context, req download.Request, hls bool, record agentRecoveryRecord) error {
	proof, err := download.InspectCheckpoint(ctx, req, hls)
	if err != nil || proof.State != download.CheckpointPublished ||
		proof.Result.Bytes != record.SpoolBytes || proof.Result.SHA256 != record.SpoolSHA256 ||
		proof.Result.Bytes != record.SourceBytes || proof.Result.SHA256 != record.SourceSHA256 ||
		proof.Result != record.DownloaderResult || proof.HLS != record.DownloaderHLS {
		return jobs.ErrConflict
	}
	return nil
}

type remoteResumableRecoveryTransport interface {
	RecoverResumableArtifact(context.Context, string, remote.ResumableRecoveryRequest) (remote.ResumableRecoveryResponse, error)
}

type remoteResumableFinishReconcileTransport interface {
	ReconcileResumableFinish(context.Context, string, remote.ResumableFinishReconcileRequest) (remote.Job, error)
}

func validAgentSealedProof(r agentRecoveryRecord) bool {
	p := r.CoordinatorSealedProof
	return p != nil && p.Sealed && p.JobID == r.JobID && p.Scope == r.Scope &&
		p.DeviceID == r.DeviceID && p.Size == r.SpoolBytes && p.Received == r.SpoolBytes &&
		p.SHA256 == r.SpoolSHA256 && agentRecoveryDigest(p.PrefixProof)
}

// Maintain the recovered fence for long transfers just as for an ordinary
// claim. The conservative deadline is independent of the coordinator's wall
// clock. A failed heartbeat, revocation, cancellation or lost lease cancels
// all local work and prevents a subsequent Finish on this fence.
func (a *Agent) recoveredLeaseContext(parent context.Context, l remote.Lease, started time.Time) (context.Context, func(), error) {
	deadline := started.Add(l.Job.LeaseDuration() - time.Second)
	if !time.Now().Before(deadline) {
		return nil, nil, remote.ErrConflict
	}
	ctx, cancel := context.WithCancel(parent)
	timer := time.AfterFunc(time.Until(deadline), cancel)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer timer.Stop()
		tick := time.NewTicker(3 * time.Second)
		defer tick.Stop()
		lastUpdatedMS := l.Job.UpdatedMS
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				start := time.Now()
				hb, stop := context.WithDeadline(ctx, deadline)
				renewed, err := a.Client.Heartbeat(hb, a.Credentials.Bearer, remote.HeartbeatRequest{JobID: l.Job.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256})
				stop()
				next := start.Add(renewed.LeaseDuration() - time.Second)
				if err != nil || !validRemoteLeaseRenewal(l.Job, renewed, lastUpdatedMS) ||
					ctx.Err() != nil || !time.Now().Before(next) || !timer.Stop() {
					cancel()
					return
				}
				deadline = next
				lastUpdatedMS = renewed.UpdatedMS
				timer.Reset(time.Until(deadline))
				a.markContact(l.Job.ID)
			}
		}
	}()
	return ctx, func() { cancel(); <-done }, nil
}

func (a *Agent) StartRecovery(jobID string) error {
	if a == nil || !validAgentOpaqueID(jobID) || a.ResumableLibrary == nil || a.ResumableProbe == nil {
		return jobs.ErrInvalid
	}
	if a.transferAdmissionDenied(context.Background()) {
		return jobs.ErrConflict
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.runContext == nil || a.runContext.Err() != nil || a.claiming ||
		a.recoveryJobID != "" || a.status.State == "revoked" || a.status.State == "paused" {
		return jobs.ErrConflict
	}
	a.recoveryJobID = jobID
	a.status.DeviceID = a.Credentials.Device.ID
	a.status.Scope = a.Credentials.Device.Scope
	a.status.State = "recovery_requested"
	a.status.JobID = jobID
	a.status.Progress = 0
	return nil
}

// RecoverResumableJob is explicit, one-shot, and same-device. It never fetches
// the source. A published downloader receipt or an exact sealed coordinator
// proof must already be durable before the coordinator rotates the old fence.
func (a *Agent) RecoverResumableJob(ctx context.Context, jobID string) (remote.Job, error) {
	if a == nil || ctx == nil || !validAgentOpaqueID(jobID) || a.ResumableLibrary == nil ||
		a.ResumableLibrary.Store == nil || a.ResumableProbe == nil {
		return remote.Job{}, jobs.ErrInvalid
	}
	if a.transferAdmissionDenied(ctx) {
		return remote.Job{}, jobs.ErrConflict
	}
	client, ok := a.Client.(remoteResumableRecoveryTransport)
	if !ok {
		return remote.Job{}, jobs.ErrConflict
	}
	upload, ok := a.Client.(remoteResumableTransport)
	if !ok {
		return remote.Job{}, jobs.ErrConflict
	}
	release, err := a.ResumableLibrary.Acquire(ctx)
	if err != nil {
		return remote.Job{}, err
	}
	defer release()
	r, err := loadAgentRecoveryByID(ctx, a.ResumableLibrary, jobID, a.Credentials.Device.Scope, a.Credentials.Device.ID)
	if err != nil {
		return remote.Job{}, err
	}
	if r.Phase == agentRecoveryFinished || !agentRecoveryDigest(r.PayloadSHA256) {
		return remote.Job{}, jobs.ErrConflict
	}
	downloaded, downloadedHLS, receiptSHA, prefix, sourceVerified, spoolVerified, err := inspectAgentRecoverySource(ctx, a.ResumableLibrary, r)
	if err != nil || !sourceVerified || (!spoolVerified && !validAgentSealedProof(r)) {
		return remote.Job{}, jobs.ErrConflict
	}
	// A crash may interrupt any completed-source journal CAS, including
	// the write of an already rotated coordinator fence. Resolve its exact
	// local successor before making another coordinator request.
	r, terminalPending, err := settleAgentPendingRecovery(ctx, a.ResumableLibrary, r, downloaded, downloadedHLS, receiptSHA, prefix, spoolVerified)
	if err != nil {
		return remote.Job{}, err
	}
	sourceBytes, sourceSHA := downloaded.Bytes, downloaded.SHA256
	if sourceBytes <= 0 || sourceBytes > r.MaxBytes || !agentRecoveryDigest(sourceSHA) {
		return remote.Job{}, jobs.ErrConflict
	}
	a.set("recovery_authorizing", jobID, 5, false)
	// A lost successful Finish response can be reconciled without acquiring
	// another lease or replaying Finish. Only the exact durable local seal and
	// original fence fingerprint may match the authenticated terminal result.
	if r.Phase == agentRecoverySealed && validAgentSealedProof(r) {
		if terminal, ok := a.Client.(remoteResumableFinishReconcileTransport); ok {
			q := remote.ResumableFinishReconcileRequest{PayloadSHA256: r.PayloadSHA256, LeaseFingerprintSHA256: r.LeaseFingerprintSHA256, Proof: *r.CoordinatorSealedProof}
			finished, e := terminal.ReconcileResumableFinish(ctx, a.Credentials.Bearer, q)
			if e == nil {
				var result remote.ResumableJobResult
				payloadSHA, payloadErr := remote.ResumablePayloadSHA256(finished.Payload)
				if finished.ID != r.JobID || finished.Scope != r.Scope || finished.OwnerID != r.DeviceID || finished.Kind != r.Kind || finished.State != remote.StateSucceeded || finished.Reason != "" ||
					payloadErr != nil || payloadSHA != r.PayloadSHA256 || finished.PayloadSHA256 != r.PayloadSHA256 || strictJSON(finished.Result, &result) != nil || result.DeviceID != r.DeviceID || result.PayloadSHA256 != r.PayloadSHA256 || result.State != remote.StateSucceeded || result.Location != "coordinator_sealed" || result.LocalResult != q.Proof {
					return remote.Job{}, jobs.ErrConflict
				}
				r.Phase = agentRecoveryFinished
				receiptCtx, receiptStop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer receiptStop()
				if _, e = saveAgentRecovery(receiptCtx, a.ResumableLibrary, finished, r, r.Revision); e != nil {
					a.set("finished_receipt_pending", jobID, 100, true)
					return finished, e
				}
				a.set("idle", "", 100, true)
				return finished, nil
			}
			// An uncommitted Finish has no successful terminal proof. The
			// ordinary expired-lease recovery still independently fences it.
			if !errors.Is(e, remote.ErrConflict) && !errors.Is(e, remote.ErrNotFound) {
				if errors.Is(e, remote.ErrUnauthorized) {
					a.set("revoked", jobID, 0, false)
				} else {
					a.set("recovery_uncertain", jobID, 0, false)
				}
				return remote.Job{}, e
			}
		}
	}
	if terminalPending {
		// A pending finished write cannot establish a terminal result itself.
		// Do not rotate the fence or send Finish if reconciliation did not
		// confirm that exact terminal result.
		return remote.Job{}, jobs.ErrConflict
	}
	request := remote.ResumableRecoveryRequest{
		JobID: r.JobID, Scope: r.Scope, DeviceID: r.DeviceID,
		PayloadSHA256: r.PayloadSHA256, SHA256: sourceSHA,
		Size: sourceBytes, LocalSourceVerified: true,
	}
	// This call is intentionally never retried. A lost response may have
	// rotated the coordinator lease; a second attempt must wait for expiry.
	started := time.Now()
	recovered, err := client.RecoverResumableArtifact(ctx, a.Credentials.Bearer, request)
	if err != nil {
		if errors.Is(err, remote.ErrUnauthorized) {
			a.set("revoked", jobID, 0, false)
		} else {
			a.set("recovery_uncertain", jobID, 0, false)
		}
		return remote.Job{}, err
	}
	l := recovered.Lease
	payloadSHA, payloadErr := remote.ResumablePayloadSHA256(l.Job.Payload)
	if l.Job.ID != r.JobID || l.Job.Scope != r.Scope || l.Job.OwnerID != r.DeviceID ||
		l.Job.Kind != r.Kind || l.Job.State != remote.StateLeased ||
		l.Job.Reason != "" || !validAgentOpaqueID(l.Fence) ||
		payloadErr != nil || payloadSHA != r.PayloadSHA256 || l.Job.PayloadSHA256 != r.PayloadSHA256 {
		a.set("recovery_review", jobID, 0, false)
		return remote.Job{}, jobs.ErrConflict
	}
	var payload remoteDownloadPayload
	if strictJSON(l.Job.Payload, &payload) != nil {
		return remote.Job{}, jobs.ErrConflict
	}
	sourceIdentity, err := agentRecoverySourceIdentity(l.Job.Kind, payload)
	if err != nil || sourceIdentity != r.SourceIdentitySHA256 ||
		agentRecoveryLeaseFingerprint(l.Fence) == r.LeaseFingerprintSHA256 ||
		l.Job.UpdatedMS <= r.LeaseUpdatedMS {
		a.set("recovery_review", jobID, 0, false)
		return remote.Job{}, jobs.ErrConflict
	}
	proof := recovered.Artifact
	if proof.JobID != r.JobID || proof.Scope != r.Scope || proof.DeviceID != r.DeviceID ||
		proof.Size != sourceBytes || proof.SHA256 != sourceSHA ||
		proof.Received < 0 || proof.Received > proof.Size {
		return remote.Job{}, jobs.ErrConflict
	}
	// A newly reported seal must agree with the independently hashed local
	// prefix before it can become durable journal evidence.
	if proof.Sealed && spoolVerified && proof.PrefixProof != prefix {
		a.set("recovery_review", jobID, 0, false)
		return remote.Job{}, jobs.ErrConflict
	}
	if r.Phase == agentRecoverySealed && (!validAgentSealedProof(r) || proof != *r.CoordinatorSealedProof || !proof.Sealed) {
		return remote.Job{}, jobs.ErrConflict
	}
	live, stop, err := a.recoveredLeaseContext(ctx, l, started)
	if err != nil {
		return remote.Job{}, err
	}
	defer stop()
	ctx = live
	// Verify the downloader's complete canonical receipt using the now
	// authenticated source request, before any further transfer.
	if spoolVerified && !proof.Sealed {
		req, e := agentDownloadRequest(a.ResumableLibrary, l.Job, payload)
		if e != nil {
			return remote.Job{}, e
		}
		verifiedRecord := r
		verifiedRecord.SpoolBytes, verifiedRecord.SourceBytes = sourceBytes, sourceBytes
		verifiedRecord.SpoolSHA256, verifiedRecord.SourceSHA256 = sourceSHA, sourceSHA
		verifiedRecord.DownloaderResult, verifiedRecord.DownloaderHLS = downloaded, downloadedHLS
		if e = verifyAgentDownloaderReceipt(ctx, req, l.Job.Kind == "media_hls_download", verifiedRecord); e != nil {
			return remote.Job{}, e
		}
	}
	next := r
	if r.Phase == agentRecoveryDownloading {
		next.SourceBytes, next.SpoolBytes = sourceBytes, sourceBytes
		next.SourceSHA256, next.SpoolSHA256 = sourceSHA, sourceSHA
		next.DownloaderResult, next.DownloaderHLS = downloaded, downloadedHLS
		next.DownloaderReceiptSHA256 = receiptSHA
	}
	next.LeaseGeneration++
	next.LeaseFingerprintSHA256 = agentRecoveryLeaseFingerprint(l.Fence)
	next.LeaseUpdatedMS = l.Job.UpdatedMS
	if proof.Sealed {
		if proof.Received != proof.Size {
			return remote.Job{}, jobs.ErrConflict
		}
		next.Phase = agentRecoverySealed
		next.CoordinatorSealedProof = &proof
	} else {
		if r.Phase == agentRecoverySealed || !spoolVerified {
			return remote.Job{}, jobs.ErrConflict
		}
		next.Phase = agentRecoveryTransferring
		next.CoordinatorSealedProof = nil
	}
	saved, err := saveAgentRecovery(ctx, a.ResumableLibrary, l.Job, next, r.Revision)
	if err != nil {
		return remote.Job{}, err
	}
	if !proof.Sealed {
		dir, e := agentRecoveryDirectory(a.ResumableLibrary)
		if e != nil {
			return remote.Job{}, e
		}
		root, e := os.OpenRoot(dir)
		if e != nil {
			return remote.Job{}, e
		}
		defer root.Close()
		st, e := root.Lstat(saved.SpoolFilename)
		if e != nil || !st.Mode().IsRegular() || st.Size() != saved.SpoolBytes {
			return remote.Job{}, jobs.ErrConflict
		}
		f, e := root.Open(saved.SpoolFilename)
		if e != nil {
			return remote.Job{}, jobs.ErrConflict
		}
		defer f.Close()
		opened, e := f.Stat()
		if e != nil || !os.SameFile(st, opened) || opened.Size() != saved.SpoolBytes {
			return remote.Job{}, jobs.ErrConflict
		}
		info, e := a.ResumableProbe(ctx, filepath.Join(dir, saved.SpoolFilename))
		if e != nil || !validDownloadedMedia(info, saved.SpoolBytes) ||
			(l.Job.Kind == "media_hls_download" && !verifiedHLSQuality(info, saved.DownloaderHLS)) {
			return remote.Job{}, jobs.ErrConflict
		}
		a.set("recovery_transferring", jobID, 55, false)
		proof, err = upload.UploadResumableArtifact(ctx, a.Credentials.Bearer,
			remote.ArtifactBeginRequest{ArtifactLease: remote.ArtifactLease{JobID: l.Job.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256}, Size: saved.SpoolBytes, SHA256: saved.SpoolSHA256}, f)
		if err != nil || !proof.Sealed || proof.JobID != l.Job.ID || proof.Scope != l.Job.Scope ||
			proof.DeviceID != l.Job.OwnerID || proof.Size != saved.SpoolBytes ||
			proof.Received != saved.SpoolBytes || proof.SHA256 != saved.SpoolSHA256 || proof.PrefixProof != prefix {
			a.set("recovery_uncertain", jobID, 0, false)
			return remote.Job{}, remote.ErrUnavailable
		}
		saved.Phase = agentRecoverySealed
		saved.CoordinatorSealedProof = &proof
		saved, err = saveAgentRecovery(ctx, a.ResumableLibrary, l.Job, saved, saved.Revision)
		if err != nil {
			return remote.Job{}, err
		}
	}
	result, err := json.Marshal(remote.ResumableJobResult{
		DeviceID: a.Credentials.Device.ID, LocalResult: proof,
		Location: "coordinator_sealed", State: remote.StateSucceeded, PayloadSHA256: l.Job.PayloadSHA256,
	})
	if err != nil {
		return remote.Job{}, err
	}
	a.set("recovery_finishing", jobID, 95, false)
	finished, err := a.Client.Finish(ctx, a.Credentials.Bearer, remote.FinishRequest{
		JobID: l.Job.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256, State: remote.StateSucceeded, Result: result,
	})
	if err != nil {
		a.set("finish_uncertain", jobID, 0, false)
		return remote.Job{}, err
	}
	if !validRemoteLeaseFinish(l.Job, finished, remote.StateSucceeded, result, l.Job.UpdatedMS) {
		a.set("finish_uncertain", jobID, 0, false)
		return remote.Job{}, jobs.ErrConflict
	}
	stop()
	saved.Phase = agentRecoveryFinished
	saved.CoordinatorSealedProof = &proof
	receiptCtx, receiptStop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer receiptStop()
	if _, err = saveAgentRecovery(receiptCtx, a.ResumableLibrary, l.Job, saved, saved.Revision); err != nil {
		a.set("finished_receipt_pending", jobID, 100, true)
		return finished, err
	}
	a.set("idle", "", 100, true)
	return finished, nil
}

func (a *Agent) markAgentRecoveryFinished(ctx context.Context, lease remote.Lease, result json.RawMessage) error {
	if a == nil || a.ResumableLibrary == nil || lease.Job.ID == "" || len(result) == 0 {
		return jobs.ErrInvalid
	}
	var proof remote.ResumableArtifactStatus
	if strictJSON(result, &proof) != nil {
		return jobs.ErrConflict
	}
	r, err := loadAgentRecovery(ctx, a.ResumableLibrary, lease.Job)
	if err != nil {
		return err
	}
	if r.Phase != agentRecoverySealed || !validAgentSealedProof(r) ||
		proof != *r.CoordinatorSealedProof ||
		agentRecoveryLeaseFingerprint(lease.Fence) != r.LeaseFingerprintSHA256 {
		return jobs.ErrConflict
	}
	r.Phase = agentRecoveryFinished
	_, err = saveAgentRecovery(ctx, a.ResumableLibrary, lease.Job, r, r.Revision)
	return err
}
