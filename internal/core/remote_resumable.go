package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/download"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/remote"
	"github.com/whiteexcellent/vod-automation/internal/resource"
)

type remoteDownloadPayload struct {
	downloadPayload
	Authorized        bool  `json:"authorized"`
	Resumable         bool  `json:"resumable,omitempty"`
	ResumableMaxBytes int64 `json:"resumable_max_bytes,omitempty"`
}

func isResumableRemoteJob(j remote.Job) bool {
	if j.Kind != "media_download" && j.Kind != "media_hls_download" {
		return false
	}
	var p remoteDownloadPayload
	return strictJSON(j.Payload, &p) == nil && p.Authorized && p.Resumable
}

// RemoteResumableHandler routes only the explicitly configured v2 data
// plane and the existing remote lifecycle; no loopback admin routes.
func RemoteResumableHandler(coordinator *remote.Coordinator, receiver *remote.ResumableArtifacts, admission ...func(context.Context) error) http.Handler {
	if coordinator != nil && len(admission) > 0 {
		coordinator.SetTransferAdmission(admission[0])
	}
	base := coordinator.Handler()
	if receiver == nil {
		return base
	}
	transfer := receiver.Handler()
	// Route directly, rather than allowing ServeMux to redirect or clean
	// malformed paths before the TLS handlers validate their exact URLs.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, remote.ResumableArtifactPrefix) {
			transfer.ServeHTTP(w, r)
			return
		}
		base.ServeHTTP(w, r)
	})
}

func (s *Server) enqueueRemote(ctx context.Context, scope, kind, key string, payload json.RawMessage, optIn bool) (remote.Job, error) {
	if kind == "media_download" || kind == "media_hls_download" {
		if s.Store == nil || s.Store.CheckUnaccountedTransfer(ctx) != nil {
			return remote.Job{}, jobs.ErrConflict
		}
	}
	if kind == "media_probe" {
		if optIn {
			return remote.Job{}, jobs.ErrInvalid
		}
		return s.Remote.Enqueue(ctx, scope, kind, key, payload)
	}
	var p remoteDownloadPayload
	if strictJSON(payload, &p) != nil || p.Resumable || p.ResumableMaxBytes != 0 {
		return remote.Job{}, jobs.ErrInvalid
	}
	if !optIn {
		return s.Remote.Enqueue(ctx, scope, kind, key, payload)
	}
	if s.RemoteResumable == nil || s.RemoteResumableProbe == nil || s.Library == nil || s.Library.MaxBytes <= 0 {
		return remote.Job{}, jobs.ErrConflict
	}
	p.Resumable = true
	p.ResumableMaxBytes = min(s.RemoteResumable.MaxFileBytes(), s.Library.MaxBytes)
	raw, err := json.Marshal(p)
	if err != nil {
		return remote.Job{}, jobs.ErrInvalid
	}
	return s.RemoteResumable.EnqueueAuthorized(ctx, scope, kind, key, raw, p.ResumableMaxBytes)
}

func (s *Server) registerRemoteResumable(mux *http.ServeMux) {
	if s.Remote != nil && s.RemoteResumable != nil && s.RemoteResumableProbe != nil && s.Library != nil {
		mux.HandleFunc("POST /api/v1/remote/jobs/{id}/publish", func(w http.ResponseWriter, r *http.Request) {
			var p struct{}
			if err := readJSON(w, r, &p); err != nil {
				s.failure(w, err)
				return
			}
			// This local operation may hash a multi-hour video multiple times.
			// Bound it while preserving cancellation and publication evidence.
			ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
			defer cancel()
			a, err := s.publishRemoteResumable(ctx, r.PathValue("id"))
			if err != nil {
				remoteFailure(s, w, err)
				return
			}
			jsonResponse(w, http.StatusOK, a)
		})
	}
	if s.Agent != nil && s.Agent.ResumableLibrary != nil && s.Agent.ResumableProbe != nil {
		mux.HandleFunc("POST /api/v1/remote/agent/{id}/resume-transfer", func(w http.ResponseWriter, r *http.Request) {
			var p struct{}
			if err := readJSON(w, r, &p); err != nil {
				s.failure(w, err)
				return
			}
			if err := s.Agent.RequestTransferResume(r.PathValue("id")); err != nil {
				s.failure(w, err)
				return
			}
			jsonResponse(w, http.StatusAccepted, map[string]bool{"resume_requested": true})
		})
	}
}

func remoteAssetID(j remote.Job) string {
	sum := sha256.Sum256([]byte("remote-resumable-v2:" + j.Scope + ":" + j.ID))
	return hex.EncodeToString(sum[:16])
}

func verifyRemotePublishedRevision(ctx context.Context, coordinator *remote.Coordinator, snapshot remote.Job) error {
	if coordinator == nil {
		return jobs.ErrConflict
	}
	current, err := coordinator.Get(ctx, snapshot.ID)
	if err != nil || current.UpdatedMS != snapshot.UpdatedMS ||
		!validRemoteLeaseFinish(snapshot, current, remote.StateSucceeded, snapshot.Result, snapshot.UpdatedMS) {
		return jobs.ErrConflict
	}
	return nil
}

// publishRemoteResumable is local, explicit and idempotent. A sealed
// receipt, terminal result and exact local file must agree. Never register
// incomplete bytes or adopt a different pre-existing asset.
func (s *Server) publishRemoteResumable(ctx context.Context, id string) (jobs.Asset, error) {
	if s.Remote == nil || s.RemoteResumable == nil || s.RemoteResumableProbe == nil || s.Library == nil || s.Library.Store == nil {
		return jobs.Asset{}, jobs.ErrConflict
	}
	j, err := s.Remote.Get(ctx, id)
	if err != nil {
		return jobs.Asset{}, err
	}
	var p remoteDownloadPayload
	var result remote.ResumableJobResult
	if !isResumableRemoteJob(j) || j.State != remote.StateSucceeded ||
		strictJSON(j.Payload, &p) != nil || strictJSON(j.Result, &result) != nil ||
		result.PayloadSHA256 != j.PayloadSHA256 ||
		result.DeviceID != j.OwnerID || result.Location != "coordinator_sealed" || result.State != remote.StateSucceeded {
		return jobs.Asset{}, jobs.ErrConflict
	}
	if _, err := remotePayload(j.Kind, j.Payload); err != nil {
		return jobs.Asset{}, jobs.ErrConflict
	}
	proof, err := s.RemoteResumable.PublishedStatus(ctx, j.Scope, j.ID)
	if err != nil {
		return jobs.Asset{}, err
	}
	if proof != result.LocalResult || proof.Size > s.Library.MaxBytes || proof.Size > p.ResumableMaxBytes || proof.DeviceID != j.OwnerID {
		return jobs.Asset{}, jobs.ErrConflict
	}
	ext := strings.ToLower(filepath.Ext(p.Name))
	assetID := remoteAssetID(j)
	filename := assetID + ext
	lib := s.Library
	release, err := lib.Acquire(ctx)
	if err != nil {
		return jobs.Asset{}, err
	}
	defer release()
	// If registration already committed, check all immutable fields and
	// rehash current bytes. Never replace the row or regenerate its output.
	if existing, e := lib.Store.Asset(ctx, assetID); e == nil {
		if existing.Name != p.Name || existing.Filename != filename || existing.Bytes != proof.Size || existing.SHA256 != proof.SHA256 {
			return jobs.Asset{}, jobs.ErrConflict
		}
		if e = lib.VerifyIntegrity(ctx, assetID); e != nil {
			return jobs.Asset{}, jobs.ErrConflict
		}
			if e = verifyRemotePublishedRevision(ctx, s.Remote, j); e != nil {
				return jobs.Asset{}, e
			}
		return existing, nil
	} else if !errors.Is(e, jobs.ErrNotFound) {
		return jobs.Asset{}, e
	}
	if _, e := lib.Root.Lstat(filename); errors.Is(e, os.ErrNotExist) {
		free, e := lib.FreeBytes()
		if e != nil {
			return jobs.Asset{}, e
		}
		if free < uint64(lib.Reserve) || uint64(proof.Size) > free-uint64(lib.Reserve) {
			return jobs.Asset{}, assets.ErrSpace
		}
	} else if e != nil {
		return jobs.Asset{}, e
	}
	got, err := s.RemoteResumable.PublishAsset(ctx, j.Scope, j.ID, lib.Path, filename)
	if err != nil {
		return jobs.Asset{}, err
	}
	if got != proof {
		return jobs.Asset{}, jobs.ErrConflict
	}
	current, err := s.Remote.Get(ctx, j.ID)
	if err != nil || current.UpdatedMS != j.UpdatedMS ||
		!validRemoteLeaseFinish(j, current, remote.StateSucceeded, j.Result, j.UpdatedMS) {
		return jobs.Asset{}, jobs.ErrConflict
	}
	// Probe uses the local media adapter with restrictive formats/protocols.
	info, err := s.RemoteResumableProbe(ctx, filepath.Join(lib.Path, filename))
	if err != nil || !validDownloadedMedia(info, proof.Size) {
		return jobs.Asset{}, jobs.ErrConflict
	}
	current, err = s.Remote.Get(ctx, j.ID)
	if err != nil || current.UpdatedMS != j.UpdatedMS ||
		!validRemoteLeaseFinish(j, current, remote.StateSucceeded, j.Result, j.UpdatedMS) {
		return jobs.Asset{}, jobs.ErrConflict
	}
	// Re-read and hash after media probing, before the metadata commit.
	a, err := lib.RegisterGenerated(ctx, assetID, p.Name, ext, proof.SHA256)
	if err != nil {
		return jobs.Asset{}, err
	}
	if a.Bytes != proof.Size || a.SHA256 != proof.SHA256 {
		return jobs.Asset{}, jobs.ErrConflict
	}
	if err = verifyRemotePublishedRevision(ctx, s.Remote, j); err != nil {
		return jobs.Asset{}, err
	}
	return a, nil
}

type remoteResumableTransport interface {
	UploadResumableArtifact(context.Context, string, remote.ArtifactBeginRequest, io.ReaderAt) (remote.ResumableArtifactStatus, error)
}

func (a *Agent) markContact(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.status.JobID == id {
		a.status.LastContactMS = time.Now().UnixMilli()
	}
}

// RequestTransferResume is a local approval for the currently waiting
// upload, not a new download or lease. It cannot resurrect a terminal job.
func (a *Agent) RequestTransferResume(id string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.status.State != "transfer_waiting_resume" || a.status.JobID != id || a.transferResume == nil {
		return jobs.ErrConflict
	}
	select {
	case a.transferResume <- struct{}{}:
		a.status.State = "transfer_resume_requested"
		return nil
	default:
		return jobs.ErrConflict
	}
}

func (a *Agent) awaitTransferResume(ctx context.Context, id string) bool {
	ch := make(chan struct{}, 1)
	a.mu.Lock()
	a.transferResume = ch
	a.status.State = "transfer_waiting_resume"
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.transferResume = nil
		a.mu.Unlock()
	}()
	wait := 2 * time.Minute
	if a.transferResumeWait > 0 && a.transferResumeWait < wait {
		wait = a.transferResumeWait
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return false
	case <-ch:
		return ctx.Err() == nil
	}
}

// transferResumable permits only two explicit repeats during the same live
// lease. The original ReaderAt, manifest and fence remain unchanged; prefix
// verification and server receipts are enforced by the v2 client.
func (a *Agent) transferResumable(ctx context.Context, l remote.Lease, size int64, digest string, source io.ReaderAt) (remote.ResumableArtifactStatus, error) {
	client, ok := a.Client.(remoteResumableTransport)
	if !ok || source == nil {
		return remote.ResumableArtifactStatus{}, remote.ErrInvalid
	}
	manifest := remote.ArtifactBeginRequest{ArtifactLease: remote.ArtifactLease{JobID: l.Job.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256}, Size: size, SHA256: digest}
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return remote.ResumableArtifactStatus{}, err
		}
		a.set("transferring", l.Job.ID, 75, false)
		proof, err := client.UploadResumableArtifact(ctx, a.Credentials.Bearer, manifest, source)
		if err == nil {
			if !proof.Sealed || proof.Size != size || proof.Received != size || proof.SHA256 != digest || proof.JobID != l.Job.ID || proof.Scope != l.Job.Scope || proof.DeviceID != l.Job.OwnerID {
				return remote.ResumableArtifactStatus{}, remote.ErrConflict
			}
			return proof, nil
		}
		if attempt == 2 || !errors.Is(err, remote.ErrUnavailable) || ctx.Err() != nil || !a.awaitTransferResume(ctx, l.Job.ID) {
			return remote.ResumableArtifactStatus{}, err
		}
	}
	return remote.ResumableArtifactStatus{}, remote.ErrUnavailable
}

type remoteDownloadFetcher func(context.Context, download.Request, bool) (download.Result, download.HLSResult, error)

// This private marker is emitted only by the resumable transfer path after
// its exact local publication and transfer checkpoint are durable. Ordinary
// NeedsReview outcomes, including provider, validation and integrity failures,
// must still be reported to the coordinator as terminal results.
type recoverableTransferUncertainty struct{}

type agentRemoteOutcome struct {
	jobs.Outcome
	transferUncertainty *recoverableTransferUncertainty
}

// The production path always uses the fixed, restricted HTTPS downloader.
func fetchRemoteDownload(ctx context.Context, req download.Request, hls bool) (download.Result, download.HLSResult, error) {
	if hls {
		v, err := download.DownloadHLS(ctx, req)
		return v.Result, v, err
	}
	got, err := download.Download(ctx, req)
	return got, download.HLSResult{}, err
}

// runResumableDownload uses a dedicated agent spool. The remote lease's
// heartbeat context, rather than a nonexistent local job lease, fences work.
// The spool is retained for review, including after ambiguous publication.
func (a *Agent) runResumableDownload(ctx context.Context, l remote.Lease, p remoteDownloadPayload, fetch remoteDownloadFetcher) (jobs.Outcome, *recoverableTransferUncertainty) {
	review := jobs.Outcome{State: jobs.NeedsReview, Message: "Remote download or transfer requires review; local evidence retained."}
	lib := a.ResumableLibrary
	if lib == nil || lib.Store == nil || a.ResumableProbe == nil || fetch == nil {
		return jobs.Outcome{State: jobs.Failed, Message: "Resumable agent is not enabled."}, nil
	}
	if _, ok := a.Client.(remoteResumableTransport); !ok {
		return jobs.Outcome{State: jobs.Failed, Message: "Resumable transport unavailable."}, nil
	}
	release, err := lib.Acquire(ctx)
	if err != nil {
		return review, nil
	}
	defer release()
	const spool = "remote-agent-spool"
	if err = lib.Root.Mkdir(spool, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return review, nil
	}
	entry, err := lib.Root.Lstat(spool)
	if err != nil || !entry.IsDir() || entry.Mode()&os.ModeSymlink != 0 {
		return review, nil
	}
	dir := filepath.Join(lib.Path, spool)
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil || !strings.EqualFold(filepath.Clean(resolved), filepath.Clean(dir)) {
		return review, nil
	}
	settings, err := lib.Store.Resources(ctx)
	if err != nil {
		return review, nil
	}
	id := remoteAssetID(l.Job)
	name := id + strings.ToLower(filepath.Ext(p.Name))
	dest := filepath.Join(dir, name)
	req := download.Request{URL: p.URL, Destination: dest, MaxBytes: min(lib.MaxBytes, p.ResumableMaxBytes), BytesPerSecond: resource.Limit(settings.DownloadBytesPerSecond, p.BytesPerSecond), QualityHeight: p.QualityHeight, CheckpointID: id, CheckSpace: downloadSpaceCheck(lib.Reserve, lib.FreeBytes)}
	if _, err = loadAgentRecovery(ctx, lib, l.Job); err == nil {
		return review, nil
	} else if !errors.Is(err, jobs.ErrNotFound) {
		return review, nil
	}
	// A missing agent record never grants permission to revive an orphan
	// downloader workspace. Only truly absent local evidence permits a
	// first source request; restart recovery has a separate explicit path.
	if existing, inspectErr := download.InspectCheckpoint(ctx, req, l.Job.Kind == "media_hls_download"); inspectErr != nil || existing.State != download.CheckpointAbsent {
		return review, nil
	}
	record, err := newAgentRecoveryRecord(ctx, lib, l, p, req, l.Job.Kind == "media_hls_download")
	if err != nil {
		return review, nil
	}
	record, err = saveAgentRecovery(ctx, lib, l.Job, record, 0)
	if err != nil {
		return review, nil
	}
	a.set("downloading", l.Job.ID, 5, false)
	got, variant, err := fetch(ctx, req, l.Job.Kind == "media_hls_download")
	if err != nil || ctx.Err() != nil || got.Bytes <= 0 || got.Bytes > req.MaxBytes {
		return review, nil
	}
	record.Phase = agentRecoveryDownloaded
	record.SourceBytes, record.SpoolBytes = got.Bytes, got.Bytes
	record.SourceSHA256, record.SpoolSHA256 = got.SHA256, got.SHA256
	record.DownloaderResult, record.DownloaderHLS = got, variant
	if err = verifyAgentDownloaderReceipt(ctx, req, l.Job.Kind == "media_hls_download", record); err != nil {
		return review, nil
	}
	spoolBytes, spoolSHA, err := hashAgentSpool(ctx, dir, name, req.MaxBytes)
	if err != nil || spoolBytes != got.Bytes || spoolSHA != got.SHA256 {
		return review, nil
	}
	receiptBytes, receiptSHA, err := hashAgentSpool(ctx, dir, agentDownloaderReceiptFilename(l.Job), agentDownloaderReceiptLimit)
	if err != nil || receiptBytes <= 0 {
		return review, nil
	}
	record.DownloaderReceiptSHA256 = receiptSHA
	record, err = saveAgentRecovery(ctx, lib, l.Job, record, record.Revision)
	if err != nil {
		return review, nil
	}
	info, err := a.ResumableProbe(ctx, dest)
	if err != nil || !validDownloadedMedia(info, got.Bytes) || (l.Job.Kind == "media_hls_download" && !verifiedHLSQuality(info, variant)) {
		return review, nil
	}
	// Open only the exact regular file published by the downloader.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return review, nil
	}
	defer root.Close()
	st, err := root.Lstat(name)
	if err != nil || !st.Mode().IsRegular() || st.Size() != got.Bytes {
		return review, nil
	}
	f, err := root.Open(name)
	if err != nil {
		return review, nil
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(st, opened) || opened.Size() != got.Bytes {
		return review, nil
	}
	record.Phase = agentRecoveryTransferring
	record, err = saveAgentRecovery(ctx, lib, l.Job, record, record.Revision)
	if err != nil {
		return review, nil
	}
	proof, err := a.transferResumable(ctx, l, got.Bytes, got.SHA256, f)
	if err != nil {
		if errors.Is(err, remote.ErrUnavailable) && ctx.Err() == nil {
			// The durable transferring record is the sole local authority.
			// A new fence will rehash the spool and acknowledged coordinator
			// prefix; do not turn an ambiguous response into a terminal result.
			current, loadErr := loadAgentRecovery(ctx, lib, l.Job)
			if loadErr == nil && current.Phase == agentRecoveryTransferring && sameAgentRecoveryWrite(current, record) {
				sourceVerified, spoolVerified, verifyErr := verifyAgentRecoveryLocalSource(ctx, lib, current)
				if verifyErr == nil && sourceVerified && spoolVerified {
					return review, &recoverableTransferUncertainty{}
				}
			}
		}
		return review, nil
	}
	if !proof.Sealed || proof.JobID != l.Job.ID || proof.Scope != l.Job.Scope ||
		proof.DeviceID != l.Job.OwnerID || proof.Size != got.Bytes ||
		proof.Received != got.Bytes || proof.SHA256 != got.SHA256 {
		return review, nil
	}
	sealed := record
	sealed.Phase = agentRecoverySealed
	sealed.CoordinatorSealedProof = &proof
	if _, err = saveAgentRecoveryWithFault(ctx, lib, l.Job, sealed, record.Revision, a.sealRecoveryWriteFault); err != nil {
		if reconcileAgentSealSaveFailure(ctx, lib, l.Job, record, sealed) {
			return review, &recoverableTransferUncertainty{}
		}
		return review, nil
	}
	data, err := json.Marshal(proof)
	if err != nil {
		return review, nil
	}
	return jobs.Outcome{State: jobs.Succeeded, Result: data}, nil
}
