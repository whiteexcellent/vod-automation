package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/download"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/remote"
)

func agentRecoveryFixture(t *testing.T) (*assets.Library, remote.Job, remote.Lease, remoteDownloadPayload) {
	t.Helper()
	ctx := context.Background()
	lib := remoteLibraryFixture(t, ctx)
	payload := remoteDownloadPayload{
		downloadPayload: downloadPayload{URL: "https://cdn.example.test/source-secret/video.mp4", Name: "video.mp4", BytesPerSecond: 1024},
		Authorized:      true, Resumable: true, ResumableMaxBytes: 8 << 20,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	jobID := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	deviceID := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{2}, 32))
	fence := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{3}, 32))
	job := remote.Job{
		ID: jobID, Scope: "fixture",
		Kind: "media_download", Payload: raw, State: remote.StateLeased,
		OwnerID:   deviceID,
		CreatedMS: 1000, UpdatedMS: 2000, LeaseUntilMS: 60000,
	}
	lease := remote.Lease{Job: job, Fence: fence}
	return lib, job, lease, payload
}

func agentRecoveryNewRecord(t *testing.T, ctx context.Context, lib *assets.Library, lease remote.Lease, payload remoteDownloadPayload) agentRecoveryRecord {
	t.Helper()
	req, err := agentDownloadRequest(lib, lease.Job, payload)
	if err != nil {
		t.Fatal(err)
	}
	req.BytesPerSecond = 1024
	record, err := newAgentRecoveryRecord(ctx, lib, lease, payload, req, false)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

// Construct an isolated, canonical published downloader receipt. The actual
// production downloader inspector must accept it before the fixture returns.
// No source network request is performed in this synthetic test.
func agentRecoveryPublishedFixture(ctx context.Context, req download.Request, data []byte) (download.Result, download.HLSResult, error) {
	var zero download.Result
	var hls download.HLSResult
	binding, err := agentDownloaderBinding(req, false)
	if err != nil {
		return zero, hls, err
	}
	sum := sha256.Sum256(data)
	got := download.Result{Bytes: int64(len(data)), SHA256: hex.EncodeToString(sum[:]), ContentType: "video/mp2t"}
	uri, _ := json.Marshal([]string{req.URL})
	final := sha256.Sum256(uri)
	direct, err := json.Marshal(struct {
		Final       string `json:"final"`
		Expected    int64  `json:"expected"`
		ContentType string `json:"content_type"`
	}{hex.EncodeToString(final[:]), got.Bytes, got.ContentType})
	if err != nil {
		return zero, hls, err
	}
	receipt := agentDownloaderReceipt{
		Version: 1, Binding: binding, Committed: got.Bytes, PrefixSHA256: got.SHA256,
		Direct: direct, Complete: true, Result: got,
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		return zero, hls, err
	}
	dir := filepath.Dir(req.Destination)
	prefix := filepath.Join(dir, ".vod-"+req.CheckpointID)
	for name, contents := range map[string][]byte{
		req.Destination: data, prefix + ".checkpoint.json": raw, prefix + ".lock": {},
	} {
		f, e := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if e != nil {
			return zero, hls, e
		}
		_, e = f.Write(contents)
		e = errors.Join(e, f.Sync(), f.Close())
		if e != nil {
			return zero, hls, e
		}
	}
	verified, err := download.InspectCheckpoint(ctx, req, false)
	if err != nil || verified.State != download.CheckpointPublished || verified.Result != got {
		return zero, hls, errors.Join(err, errors.New("fixture publication receipt did not pass downloader verification"))
	}
	return got, hls, nil
}

func TestAgentRecoveryRecordPersistsOnlyHashedIdentityAndLease(t *testing.T) {
	ctx := context.Background()
	lib, job, lease, payload := agentRecoveryFixture(t)
	initial := agentRecoveryNewRecord(t, ctx, lib, lease, payload)
	saved, err := saveAgentRecovery(ctx, lib, job, initial, 0)
	if err != nil || saved.Revision != 1 || saved.Phase != agentRecoveryDownloading {
		t.Fatalf("save initial recovery record: %+v %v", saved, err)
	}
	loaded, err := loadAgentRecovery(ctx, lib, job)
	if err != nil || loaded != saved {
		t.Fatalf("reopen recovery record: %+v %v", loaded, err)
	}
	dir, err := agentRecoveryDirectory(lib)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, agentRecoveryFilename(job)))
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{lease.Fence, "source-secret", "Bearer ", "bearer"} {
		if bytes.Contains(raw, []byte(forbidden)) {
			t.Fatalf("secret material persisted in checkpoint: %q", forbidden)
		}
	}
	if !agentRecoveryDigest(saved.SourceIdentitySHA256) ||
		saved.SourceIdentitySHA256 == payload.URL ||
		saved.LeaseFingerprintSHA256 != agentRecoveryLeaseFingerprint(lease.Fence) {
		t.Fatalf("expected hashed source and lease identity: %+v", saved)
	}
}

func TestAgentRecoveryRecordRevisionLeaseAndSourceFences(t *testing.T) {
	ctx := context.Background()
	lib, job, lease, payload := agentRecoveryFixture(t)
	initial := agentRecoveryNewRecord(t, ctx, lib, lease, payload)
	var err error
	first, err := saveAgentRecovery(ctx, lib, job, initial, 0)
	if err != nil {
		t.Fatal(err)
	}
	spoolHash := strings.Repeat("a", 64)
	downloaded := first
	downloaded.Phase = agentRecoveryDownloaded
	downloaded.SourceBytes = 1234
	downloaded.SpoolBytes = 1234
	downloaded.SourceSHA256 = spoolHash
	downloaded.SpoolSHA256 = spoolHash
	downloaded.DownloaderReceiptSHA256 = strings.Repeat("c", 64)
	downloaded.DownloaderResult = download.Result{Bytes: 1234, ContentType: "video/mp4", SHA256: spoolHash}
	second, err := saveAgentRecovery(ctx, lib, job, downloaded, first.Revision)
	if err != nil || second.Revision != 2 {
		t.Fatalf("persist downloaded proof: %+v %v", second, err)
	}
	if _, err = saveAgentRecovery(ctx, lib, job, downloaded, first.Revision); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("stale revision overwrote recovery: %v", err)
	}

	newLease := lease
	newLease.Fence = "22222222222222222222222222222222"
	newLease.Job.UpdatedMS = 3000
	recovered := second
	recovered.LeaseGeneration++
	recovered.LeaseFingerprintSHA256 = agentRecoveryLeaseFingerprint(newLease.Fence)
	recovered.LeaseUpdatedMS = newLease.Job.UpdatedMS
	third, err := saveAgentRecovery(ctx, lib, newLease.Job, recovered, second.Revision)
	if err != nil || third.Revision != 3 || third.LeaseGeneration != 2 {
		t.Fatalf("new live lease generation not recorded: %+v %v", third, err)
	}
	stale := second
	stale.Phase = agentRecoveryTransferring
	if _, err = saveAgentRecovery(ctx, lib, newLease.Job, stale, third.Revision); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("stale lease overwrote new lease checkpoint: %v", err)
	}

	changed := newLease.Job
	var changedPayload remoteDownloadPayload
	if err = json.Unmarshal(changed.Payload, &changedPayload); err != nil {
		t.Fatal(err)
	}
	changedPayload.URL = "https://cdn.example.test/other.mp4"
	changed.Payload, _ = json.Marshal(changedPayload)
	if _, err = loadAgentRecovery(ctx, lib, changed); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("changed source adopted old spool: %v", err)
	}
}

func TestAgentRecoveryRecordAcceptsOnlyExactSealedProof(t *testing.T) {
	ctx := context.Background()
	lib, job, lease, payload := agentRecoveryFixture(t)
	initial := agentRecoveryNewRecord(t, ctx, lib, lease, payload)
	var err error
	initial.Phase = agentRecoveryDownloaded
	initial.SourceBytes = 1234
	initial.SpoolBytes = 1234
	initial.SourceSHA256 = strings.Repeat("a", 64)
	initial.SpoolSHA256 = initial.SourceSHA256
	initial.DownloaderReceiptSHA256 = strings.Repeat("c", 64)
	initial.DownloaderResult = download.Result{Bytes: 1234, ContentType: "video/mp4", SHA256: initial.SourceSHA256}
	saved, err := saveAgentRecovery(ctx, lib, job, initial, 0)
	if err != nil {
		t.Fatal(err)
	}
	proof := remote.ResumableArtifactStatus{
		JobID: job.ID, Scope: job.Scope, DeviceID: job.OwnerID,
		Size: saved.SpoolBytes, Received: saved.SpoolBytes, SHA256: saved.SpoolSHA256,
		PrefixProof: strings.Repeat("b", 64), Sealed: true,
	}
	sealed := saved
	sealed.Phase = agentRecoverySealed
	sealed.CoordinatorSealedProof = &proof
	sealed, err = saveAgentRecovery(ctx, lib, job, sealed, saved.Revision)
	if err != nil {
		t.Fatalf("exact sealed proof rejected: %v", err)
	}
	loaded, err := loadAgentRecovery(ctx, lib, job)
	if err != nil || loaded.Phase != agentRecoverySealed || loaded.CoordinatorSealedProof == nil || *loaded.CoordinatorSealedProof != proof {
		t.Fatalf("sealed proof not durable: %+v %v", loaded, err)
	}
	bad := loaded
	bad.Phase = agentRecoveryFinished
	bad.CoordinatorSealedProof = &remote.ResumableArtifactStatus{
		JobID: job.ID, Scope: "other-scope", DeviceID: job.OwnerID,
		Size: proof.Size, Received: proof.Received, SHA256: proof.SHA256,
		PrefixProof: proof.PrefixProof, Sealed: true,
	}
	if _, err = saveAgentRecovery(ctx, lib, job, bad, loaded.Revision); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("cross-scope sealed proof accepted: %v", err)
	}
}

func TestAgentRecoveryRecordRejectsTamperAndUnknownFields(t *testing.T) {
	ctx := context.Background()
	lib, job, lease, payload := agentRecoveryFixture(t)
	initial := agentRecoveryNewRecord(t, ctx, lib, lease, payload)
	var err error
	if _, err = saveAgentRecovery(ctx, lib, job, initial, 0); err != nil {
		t.Fatal(err)
	}
	dir, err := agentRecoveryDirectory(lib)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, agentRecoveryFilename(job))
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tampered := bytes.Replace(raw, []byte(initial.SourceIdentitySHA256), []byte(strings.Repeat("f", 64)), 1)
	if err = os.WriteFile(path, tampered, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = loadAgentRecovery(ctx, lib, job); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("tampered source identity accepted: %v", err)
	}
	if err = os.WriteFile(path, []byte(`{"version":1,"revision":1,"revision":2}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = loadAgentRecovery(ctx, lib, job); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("duplicate record field accepted: %v", err)
	}
}

func TestAgentRecoveryReopenedTLS(t *testing.T) {
	for _, mode := range []string{"partial", "sealed", "canceled", "revoked", "stale"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
			defer cancel()
			dir := t.TempDir()
			co, err := remote.Open(ctx, filepath.Join(dir, "remote.sqlite"), remote.Config{AllowedKinds: RemoteKinds(), LeaseTTL: 5 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			defer co.Close()
			rec, err := remote.OpenResumableArtifacts(ctx, co, remote.ResumableArtifactConfig{
				Directory: t.TempDir(), MaxFileBytes: 16 << 20, MaxTotalBytes: 32 << 20,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer rec.Close()
			var appends, zeroAppends, recoverRequests atomic.Int32
			next := RemoteResumableHandler(co, rec)
			tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == remote.ResumableArtifactPrefix+"append" {
					appends.Add(1)
					if r.Header.Get("X-Remote-Offset") == "0" {
						zeroAppends.Add(1)
					}
				}
				if r.URL.Path == remote.ResumableArtifactPrefix+"recover" {
					recoverRequests.Add(1)
				}
				next.ServeHTTP(w, r)
			}))
			defer tlsServer.Close()
			pool := x509.NewCertPool()
			pool.AddCert(tlsServer.Certificate())
			client, err := remote.NewClient(tlsServer.URL, pool)
			if err != nil {
				t.Fatal(err)
			}
			defer client.CloseIdleConnections()
			code, err := co.IssueEnrollment(ctx, "fixture", time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			cred, err := client.Enroll(ctx, remote.EnrollmentRequest{Code: code, Label: "Isolated recovery agent"})
			if err != nil {
				t.Fatal(err)
			}
			p := remoteDownloadPayload{downloadPayload: downloadPayload{URL: "https://example.com/fixture.ts", Name: "fixture.ts"}, Authorized: true, Resumable: true, ResumableMaxBytes: 16 << 20}
			payload, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			j, err := rec.EnqueueAuthorized(ctx, cred.Device.Scope, "media_download", "restart-fixture", payload, p.ResumableMaxBytes)
			if err != nil {
				t.Fatal(err)
			}
			attempt, err := remote.NewAttemptID()
			if err != nil {
				t.Fatal(err)
			}
			l, err := client.Claim(ctx, cred.Bearer, remote.ClaimRequest{AttemptID: attempt, Resumable: true})
			if err != nil || l == nil || l.Job.ID != j.ID {
				t.Fatalf("claim: %+v %v", l, err)
			}
			localDB := filepath.Join(dir, "agent.sqlite")
			localMedia := filepath.Join(dir, "agent-media")
			store, err := jobs.Open(ctx, localDB)
			if err != nil {
				t.Fatal(err)
			}
			lib, err := assets.Open(localMedia, store, 0, 16<<20)
			if err != nil {
				store.Close()
				t.Fatal(err)
			}
			data, probe := remoteFixtureMedia(t, ctx)
			req, err := agentDownloadRequest(lib, l.Job, p)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = agentRecoveryDirectory(lib); err != nil {
				t.Fatal(err)
			}
			initial, err := newAgentRecoveryRecord(ctx, lib, *l, p, req, false)
			if err != nil {
				t.Fatal(err)
			}
			saved, err := saveAgentRecovery(ctx, lib, l.Job, initial, 0)
			if err != nil {
				t.Fatal(err)
			}
			var fetches atomic.Int32
			fetches.Add(1)
			got, variant, err := agentRecoveryPublishedFixture(ctx, req, data)
			if err != nil {
				t.Fatal(err)
			}
			// The partial case models death after transfer began, and the stale
			// case models death after downloader publication but before the agent
			// persisted the manifest. No recovery may call the source again.
			if mode != "stale" {
				saved.Phase = agentRecoveryTransferring
				saved.SourceBytes, saved.SpoolBytes = got.Bytes, got.Bytes
				saved.SourceSHA256, saved.SpoolSHA256 = got.SHA256, got.SHA256
				saved.DownloaderResult, saved.DownloaderHLS = got, variant
				_, saved.DownloaderReceiptSHA256, err = hashAgentSpool(ctx, filepath.Dir(req.Destination), agentDownloaderReceiptFilename(l.Job), agentDownloaderReceiptLimit)
				if err != nil {
					t.Fatal(err)
				}
				saved, err = saveAgentRecovery(ctx, lib, l.Job, saved, saved.Revision)
				if err != nil {
					t.Fatal(err)
				}
			}
			artifactLease := remote.ArtifactLease{JobID: j.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256}
			manifest := remote.ArtifactBeginRequest{ArtifactLease: artifactLease, Size: got.Bytes, SHA256: got.SHA256}
			if mode == "sealed" {
				proof, e := client.UploadResumableArtifact(ctx, cred.Bearer, manifest, bytes.NewReader(data))
				if e != nil || !proof.Sealed {
					t.Fatalf("seal before simulated crash: %+v %v", proof, e)
				}
				saved.Phase = agentRecoverySealed
				saved.CoordinatorSealedProof = &proof
				saved, err = saveAgentRecovery(ctx, lib, l.Job, saved, saved.Revision)
				if err != nil {
					t.Fatal(err)
				}
				// Demonstrate that a sealed coordinator proof suffices even
				// after the local published source is absent.
				if err = os.Remove(req.Destination); err != nil {
					t.Fatal(err)
				}
			} else if mode != "stale" {
				if _, err = client.BeginResumableArtifact(ctx, cred.Bearer, manifest); err != nil {
					t.Fatal(err)
				}
				part := data[:remote.ResumableChunkBytes]
				sum := sha256.Sum256(part)
				if _, err = client.AppendResumableArtifact(ctx, cred.Bearer, remote.ResumableArtifactAppendRequest{ArtifactLease: artifactLease, Offset: 0, SHA256: hex.EncodeToString(sum[:]), Data: part}); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "stale" {
				// Change an on-disk byte after the valid publication receipt.
				tampered := append([]byte(nil), data...)
				tampered[len(tampered)-1] ^= 1
				if err = os.WriteFile(req.Destination, tampered, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err = lib.Close(); err != nil {
				t.Fatal(err)
			}
			if err = store.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := jobs.Open(ctx, localDB)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			opened, err := assets.Open(localMedia, reopened, 0, 16<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer opened.Close()
			a := &Agent{Client: client, Credentials: cred, ResumableLibrary: opened, ResumableProbe: probe}
			if mode == "stale" {
				if _, err = a.RecoverResumableJob(ctx, j.ID); !errors.Is(err, jobs.ErrConflict) || recoverRequests.Load() != 0 {
					t.Fatalf("stale local proof reached coordinator: %v calls=%d", err, recoverRequests.Load())
				}
				return
			}
			if _, err = a.RecoverResumableJob(ctx, j.ID); !errors.Is(err, remote.ErrConflict) {
				t.Fatalf("active lease replaced: %v", err)
			}
			if mode == "canceled" {
				if _, err = co.Cancel(ctx, j.ID); err != nil {
					t.Fatal(err)
				}
				if _, err = a.RecoverResumableJob(ctx, j.ID); !errors.Is(err, remote.ErrConflict) {
					t.Fatalf("canceled recovery: %v", err)
				}
				return
			}
			if mode == "revoked" {
				if err = co.Revoke(ctx, cred.Device.ID); err != nil {
					t.Fatal(err)
				}
				if _, err = a.RecoverResumableJob(ctx, j.ID); !errors.Is(err, remote.ErrUnauthorized) {
					t.Fatalf("revoked recovery: %v", err)
				}
				return
			}
			// Only explicit recovery after the original fence has expired.
			wait := time.NewTimer(time.Until(time.UnixMilli(l.Job.LeaseUntilMS)) + 150*time.Millisecond)
			defer wait.Stop()
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-wait.C:
			}
			confirmed, err := a.RecoverResumableJob(ctx, j.ID)
			if err != nil || confirmed.State != remote.StateSucceeded {
				t.Fatalf("restart recovery: %+v %v", confirmed, err)
			}
			durable, err := loadAgentRecoveryByID(ctx, opened, j.ID, cred.Device.Scope, cred.Device.ID)
			if err != nil || durable.Phase != agentRecoveryFinished || durable.LeaseGeneration != 2 ||
				durable.LeaseFingerprintSHA256 == agentRecoveryLeaseFingerprint(l.Fence) {
				t.Fatalf("new fence not durable: %+v %v", durable, err)
			}
			if fetches.Load() != 1 || zeroAppends.Load() != 1 ||
				appends.Load() != int32((len(data)+remote.ResumableChunkBytes-1)/remote.ResumableChunkBytes) {
				t.Fatalf("repeated source or acknowledged chunk: fetch=%d zero=%d chunks=%d", fetches.Load(), zeroAppends.Load(), appends.Load())
			}
			if _, err = client.Heartbeat(ctx, cred.Bearer, remote.HeartbeatRequest{JobID: j.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256}); !errors.Is(err, remote.ErrConflict) {
				t.Fatalf("old fence survived: %v", err)
			}
			before := recoverRequests.Load()
			if _, err = a.RecoverResumableJob(ctx, j.ID); !errors.Is(err, jobs.ErrConflict) || recoverRequests.Load() != before {
				t.Fatalf("finished job recovered twice: %v", err)
			}
			dest := t.TempDir()
			proof, err := rec.Publish(ctx, j.Scope, j.ID, dest)
			if err != nil || proof.SHA256 != got.SHA256 {
				t.Fatalf("publish: %+v %v", proof, err)
			}
			repeated, err := rec.Publish(ctx, j.Scope, j.ID, dest)
			if err != nil || repeated != proof {
				t.Fatalf("publication replay: %+v %v", repeated, err)
			}
			final, err := os.ReadFile(filepath.Join(dest, j.ID+".artifact"))
			if err != nil || !bytes.Equal(final, data) {
				t.Fatalf("published bytes changed: %v", err)
			}
		})
	}
}
