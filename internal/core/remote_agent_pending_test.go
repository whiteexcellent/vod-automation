package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
	"github.com/whiteexcellent/vod-automation/internal/remote"
)

// Use the actual coordinator and receiver with isolated SQLite and files.
// Only the transport is local; no browser, child process or media tool runs.
type pendingJournalTransport struct {
	*remote.Coordinator
	receiver                                        *remote.ResumableArtifacts
	recovers, reconciles, finishes, uploads, claims int
	corruptRecoveredPrefix                          bool
}

func (c *pendingJournalTransport) RecoverResumableArtifact(ctx context.Context, bearer string, q remote.ResumableRecoveryRequest) (remote.ResumableRecoveryResponse, error) {
	c.recovers++
	out, err := c.receiver.Recover(ctx, bearer, q)
	if err == nil && c.corruptRecoveredPrefix {
		out.Artifact.PrefixProof = out.Artifact.SHA256
	}
	return out, err
}

func (c *pendingJournalTransport) ReconcileResumableFinish(ctx context.Context, bearer string, q remote.ResumableFinishReconcileRequest) (remote.Job, error) {
	c.reconciles++
	return c.receiver.ReconcileFinished(ctx, bearer, q)
}

func (c *pendingJournalTransport) Finish(ctx context.Context, bearer string, q remote.FinishRequest) (remote.Job, error) {
	c.finishes++
	return c.Coordinator.Finish(ctx, bearer, q)
}

func (c *pendingJournalTransport) Claim(ctx context.Context, bearer string, q remote.ClaimRequest) (*remote.Lease, error) {
	c.claims++
	return nil, remote.ErrConflict
}

func (c *pendingJournalTransport) UploadResumableArtifact(context.Context, string, remote.ArtifactBeginRequest, io.ReaderAt) (remote.ResumableArtifactStatus, error) {
	c.uploads++
	return remote.ResumableArtifactStatus{}, remote.ErrConflict
}

func pendingJournalFixture(t *testing.T, ctx context.Context) (*Agent, *pendingJournalTransport, remote.Lease, agentRecoveryRecord, remote.ResumableArtifactStatus) {
	t.Helper()
	co, err := remote.Open(ctx, filepath.Join(t.TempDir(), "coordinator.sqlite"), remote.Config{AllowedKinds: RemoteKinds(), LeaseTTL: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = co.Close() })
	rec, err := remote.OpenResumableArtifacts(ctx, co, remote.ResumableArtifactConfig{Directory: t.TempDir(), MaxFileBytes: 8 << 20, MaxTotalBytes: 8 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rec.Close() })
	code, err := co.IssueEnrollment(ctx, "fixture", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	cred, err := co.Enroll(ctx, remote.EnrollmentRequest{Code: code, Label: "pending journal test"})
	if err != nil {
		t.Fatal(err)
	}
	p := remoteDownloadPayload{downloadPayload: downloadPayload{URL: "https://example.test/fixture.ts", Name: "fixture.ts"}, Authorized: true, Resumable: true, ResumableMaxBytes: 8 << 20}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	j, err := rec.EnqueueAuthorized(ctx, cred.Device.Scope, "media_download", "pending-journal", raw, p.ResumableMaxBytes)
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := remote.NewAttemptID()
	if err != nil {
		t.Fatal(err)
	}
	l, err := co.Claim(ctx, cred.Bearer, remote.ClaimRequest{AttemptID: attempt, Resumable: true})
	if err != nil || l == nil || l.Job.ID != j.ID {
		t.Fatal("claim failed", err)
	}
	lib := remoteLibraryFixture(t, ctx)
	current := agentRecoveryNewRecord(t, ctx, lib, *l, p)
	current, err = saveAgentRecovery(ctx, lib, l.Job, current, 0)
	if err != nil {
		t.Fatal(err)
	}
	req, err := agentDownloadRequest(lib, l.Job, p)
	if err != nil {
		t.Fatal(err)
	}
	data := agentProcessFixtureBytes()[:4096]
	got, hls, err := agentRecoveryPublishedFixture(ctx, req, data)
	if err != nil {
		t.Fatal(err)
	}
	_, _, receiptSHA, err := readAgentDownloaderReceipt(ctx, filepath.Dir(req.Destination), current)
	if err != nil {
		t.Fatal(err)
	}
	current.Phase = agentRecoveryTransferring
	current.SourceBytes, current.SpoolBytes = got.Bytes, got.Bytes
	current.SourceSHA256, current.SpoolSHA256 = got.SHA256, got.SHA256
	current.DownloaderResult, current.DownloaderHLS = got, hls
	current.DownloaderReceiptSHA256 = receiptSHA
	current, err = saveAgentRecovery(ctx, lib, l.Job, current, current.Revision)
	if err != nil {
		t.Fatal(err)
	}
	al := remote.ArtifactLease{JobID: l.Job.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256}
	if _, err = rec.Begin(ctx, cred.Bearer, remote.ArtifactBeginRequest{ArtifactLease: al, Size: got.Bytes, SHA256: got.SHA256}); err != nil {
		t.Fatal(err)
	}
	if _, err = rec.Append(ctx, cred.Bearer, remote.ResumableArtifactAppendRequest{ArtifactLease: al, Offset: 0, Data: data, SHA256: got.SHA256}); err != nil {
		t.Fatal(err)
	}
	proof, err := rec.Seal(ctx, cred.Bearer, al)
	if err != nil || !proof.Sealed {
		t.Fatal("seal failed", err)
	}
	client := &pendingJournalTransport{Coordinator: co, receiver: rec}
	a := &Agent{Client: client, Credentials: cred, ResumableLibrary: lib, ResumableProbe: func(context.Context, string) (media.MediaInfo, error) {
		return media.MediaInfo{}, errors.New("sealed recovery must not probe")
	}}
	return a, client, *l, current, proof
}

func injectPendingJournal(t *testing.T, ctx context.Context, lib *assets.Library, j remote.Job, next agentRecoveryRecord, revision uint64) {
	t.Helper()
	fault := errors.New("synthetic death before journal replacement")
	_, err := saveAgentRecoveryWithFault(ctx, lib, j, next, revision, func(stage string) error {
		if stage == "before_replace" {
			return fault
		}
		return nil
	})
	if !errors.Is(err, fault) {
		t.Fatalf("fault not injected: %v", err)
	}
}

func waitPendingLeaseExpiry(t *testing.T, ctx context.Context, l remote.Lease) {
	t.Helper()
	timer := time.NewTimer(time.Until(time.UnixMilli(l.Job.LeaseUntilMS)) + 100*time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func reopenPendingAgent(t *testing.T, ctx context.Context, previous *Agent) *Agent {
	t.Helper()
	lib := previous.ResumableLibrary
	path, maxBytes, reserve := lib.Path, lib.MaxBytes, lib.Reserve
	if err := lib.Close(); err != nil {
		t.Fatal(err)
	}
	if err := lib.Store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := jobs.Open(ctx, filepath.Join(filepath.Dir(path), "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	opened, err := assets.Open(path, store, reserve, maxBytes)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	return &Agent{Client: previous.Client, Credentials: previous.Credentials, ResumableLibrary: opened, ResumableProbe: previous.ResumableProbe}
}

func TestAgentPendingRotatedJournalReconcilesSameJob(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	a, client, original, current, proof := pendingJournalFixture(t, ctx)
	lib := a.ResumableLibrary
	waitPendingLeaseExpiry(t, ctx, original)
	q := remote.ResumableRecoveryRequest{JobID: current.JobID, Scope: current.Scope, DeviceID: current.DeviceID, PayloadSHA256: current.PayloadSHA256, SHA256: current.SpoolSHA256, Size: current.SpoolBytes, LocalSourceVerified: true}
	recovered, err := client.receiver.Recover(ctx, a.Credentials.Bearer, q)
	if err != nil || recovered.Artifact != proof {
		t.Fatalf("initial explicit recovery failed: %v", err)
	}
	next := current
	next.LeaseGeneration++
	next.LeaseFingerprintSHA256 = agentRecoveryLeaseFingerprint(recovered.Lease.Fence)
	next.LeaseUpdatedMS = recovered.Lease.Job.UpdatedMS
	next.Phase = agentRecoverySealed
	next.CoordinatorSealedProof = &proof
	injectPendingJournal(t, ctx, lib, recovered.Lease.Job, next, current.Revision)
	a = reopenPendingAgent(t, ctx, a)
	lib = a.ResumableLibrary
	dir, err := agentRecoveryDirectory(lib)
	if err != nil {
		t.Fatal(err)
	}
	temp := filepath.Join(dir, agentRecoveryTempFilename(original.Job))
	before, err := os.ReadFile(temp)
	if err != nil {
		t.Fatal(err)
	}
	status, err := a.RecoveryStatus(ctx, current.JobID)
	if err != nil || !status.RecoveryAvailable || status.Phase != string(agentRecoveryTransferring) {
		t.Fatalf("pending journal inspection: %+v %v", status, err)
	}
	if after, e := os.ReadFile(temp); e != nil || !bytes.Equal(before, after) {
		t.Fatal("read-only inspection mutated pending journal", e)
	}
	// The exact local CAS can complete, but the newly rotated live fence
	// cannot be replaced. No upload, claim or Finish may occur.
	if _, err = a.RecoverResumableJob(ctx, current.JobID); !errors.Is(err, remote.ErrConflict) {
		t.Fatalf("live recovered lease was replaced: %v", err)
	}
	durable, err := loadAgentRecovery(ctx, lib, recovered.Lease.Job)
	next.Revision++
	if err != nil || !sameAgentRecoveryWrite(durable, next) {
		t.Fatalf("rotated journal not reconciled: %+v %v", durable, err)
	}
	if _, err = os.Lstat(temp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("exact temp not promoted: %v", err)
	}
	if client.recovers != 1 || client.finishes != 0 || client.uploads != 0 || client.claims != 0 {
		t.Fatal("unexpected effect while lease active")
	}
	waitPendingLeaseExpiry(t, ctx, recovered.Lease)
	finished, err := a.RecoverResumableJob(ctx, current.JobID)
	if err != nil || finished.ID != current.JobID || finished.State != remote.StateSucceeded {
		t.Fatalf("explicit same-job recovery after expiry: %+v %v", finished, err)
	}
	durable, err = loadAgentRecovery(ctx, lib, finished)
	if err != nil || durable.Phase != agentRecoveryFinished || durable.LeaseGeneration != 3 || durable.LeaseFingerprintSHA256 == next.LeaseFingerprintSHA256 {
		t.Fatalf("final durable generation: %+v %v", durable, err)
	}
	if client.recovers != 2 || client.reconciles != 2 || client.finishes != 1 || client.uploads != 0 || client.claims != 0 {
		t.Fatalf("unexpected recovery effects: recover=%d reconcile=%d finish=%d upload=%d claim=%d", client.recovers, client.reconciles, client.finishes, client.uploads, client.claims)
	}
}

func TestAgentPendingFinishedNeedsAuthenticatedTerminalProof(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	a, client, lease, current, proof := pendingJournalFixture(t, ctx)
	lib := a.ResumableLibrary
	current.Phase = agentRecoverySealed
	current.CoordinatorSealedProof = &proof
	current, err := saveAgentRecovery(ctx, lib, lease.Job, current, current.Revision)
	if err != nil {
		t.Fatal(err)
	}
	next := current
	next.Phase = agentRecoveryFinished
	injectPendingJournal(t, ctx, lib, lease.Job, next, current.Revision)
	a = reopenPendingAgent(t, ctx, a)
	lib = a.ResumableLibrary
	dir, err := agentRecoveryDirectory(lib)
	if err != nil {
		t.Fatal(err)
	}
	temp := filepath.Join(dir, agentRecoveryTempFilename(lease.Job))
	before, err := os.ReadFile(temp)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.RecoverResumableJob(ctx, current.JobID); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("unconfirmed terminal temp accepted: %v", err)
	}
	if client.recovers != 0 || client.finishes != 0 || client.uploads != 0 || client.reconciles != 1 {
		t.Fatal("unconfirmed temp caused a remote effect")
	}
	if after, e := os.ReadFile(temp); e != nil || !bytes.Equal(before, after) {
		t.Fatal("unconfirmed temp not retained", e)
	}
	result, err := json.Marshal(remote.ResumableJobResult{DeviceID: current.DeviceID, LocalResult: proof, Location: "coordinator_sealed", State: remote.StateSucceeded, PayloadSHA256: lease.Job.PayloadSHA256})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = client.Coordinator.Finish(ctx, a.Credentials.Bearer, remote.FinishRequest{JobID: current.JobID, Fence: lease.Fence, PayloadSHA256: lease.Job.PayloadSHA256, State: remote.StateSucceeded, Result: result}); err != nil {
		t.Fatal(err)
	}
	finished, err := a.RecoverResumableJob(ctx, current.JobID)
	if err != nil || finished.State != remote.StateSucceeded {
		t.Fatalf("committed Finish reconciliation: %+v %v", finished, err)
	}
	durable, err := loadAgentRecovery(ctx, lib, finished)
	if err != nil || durable.Phase != agentRecoveryFinished || durable.Revision != current.Revision+1 || durable.LeaseFingerprintSHA256 != current.LeaseFingerprintSHA256 {
		t.Fatalf("wrong terminal journal: %+v %v", durable, err)
	}
	if client.recovers != 0 || client.finishes != 0 || client.uploads != 0 || client.claims != 0 || client.reconciles != 2 {
		t.Fatal("terminal recovery replayed an effect")
	}
	if _, err = os.Lstat(temp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("terminal temp not promoted: %v", err)
	}
}

func TestAgentPendingCorruptSuccessorPreserved(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	a, client, lease, current, proof := pendingJournalFixture(t, ctx)
	lib := a.ResumableLibrary
	next := current
	next.Phase = agentRecoverySealed
	next.CoordinatorSealedProof = &proof
	injectPendingJournal(t, ctx, lib, lease.Job, next, current.Revision)
	dir, err := agentRecoveryDirectory(lib)
	if err != nil {
		t.Fatal(err)
	}
	temp := filepath.Join(dir, agentRecoveryTempFilename(lease.Job))
	raw, err := os.ReadFile(temp)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"source", "prefix", "revision", "generation", "malformed"} {
		t.Run(mode, func(t *testing.T) {
			pending, err := decodeAgentRecovery(raw)
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "source":
				pending.SourceIdentitySHA256 = current.PayloadSHA256
			case "prefix":
				pending.CoordinatorSealedProof.PrefixProof = current.SpoolSHA256
			case "revision":
				pending.Revision++
			case "generation":
				pending.LeaseGeneration++
			}
			bad, err := json.Marshal(pending)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "malformed" {
				bad = []byte(`{"broken":true}`)
			}
			if bytes.Equal(raw, bad) {
				t.Fatal("tamper fixture did not change record")
			}
			if err = os.WriteFile(temp, bad, 0600); err != nil {
				t.Fatal(err)
			}
			status, err := a.RecoveryStatus(ctx, current.JobID)
			if err != nil || status.RecoveryAvailable || status.Phase != "needs_review" {
				t.Fatalf("exact inventory accepted tamper: %+v %v", status, err)
			}
			list, err := a.RecoveryStatuses(ctx)
			if err != nil || len(list) != 1 || list[0].RecoveryAvailable || list[0].Phase != "needs_review" {
				t.Fatalf("legacy inventory accepted tamper: %+v %v", list, err)
			}
			if _, err = a.RecoverResumableJob(ctx, current.JobID); !errors.Is(err, jobs.ErrConflict) {
				t.Fatalf("corrupt successor accepted: %v", err)
			}
			if client.recovers != 0 || client.reconciles != 0 || client.finishes != 0 || client.uploads != 0 || client.claims != 0 {
				t.Fatal("corrupt journal reached coordinator")
			}
			if after, e := os.ReadFile(temp); e != nil || !bytes.Equal(after, bad) {
				t.Fatal("corrupt temp not retained", e)
			}
			if durable, e := loadAgentRecovery(ctx, lib, lease.Job); e != nil || !sameAgentRecoveryWrite(durable, current) {
				t.Fatal("corrupt temp changed current journal", e)
			}
		})
	}
}

func TestAgentPendingRecoveryRejectsMismatchedSealedPrefix(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	a, client, lease, current, proof := pendingJournalFixture(t, ctx)
	if proof.PrefixProof == proof.SHA256 {
		t.Fatal("fixture requires a distinct prefix proof")
	}
	waitPendingLeaseExpiry(t, ctx, lease)
	client.corruptRecoveredPrefix = true
	if _, err := a.RecoverResumableJob(ctx, current.JobID); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("mismatched seal accepted: %v", err)
	}
	durable, err := loadAgentRecovery(ctx, a.ResumableLibrary, lease.Job)
	if err != nil || !sameAgentRecoveryWrite(durable, current) {
		t.Fatalf("unverified seal replaced journal: %+v %v", durable, err)
	}
	if client.recovers != 1 || client.finishes != 0 || client.uploads != 0 || client.claims != 0 {
		t.Fatal("unverified seal caused unexpected effects")
	}
	// The real coordinator rotated its lease. Only explicit recovery of the
	// same job after that lease expires can recover the authentic seal.
	rotated, err := client.Coordinator.Get(ctx, current.JobID)
	if err != nil || rotated.State != remote.StateLeased {
		t.Fatalf("coordinator lease: %+v %v", rotated, err)
	}
	waitPendingLeaseExpiry(t, ctx, remote.Lease{Job: rotated})
	client.corruptRecoveredPrefix = false
	finished, err := a.RecoverResumableJob(ctx, current.JobID)
	if err != nil || finished.ID != current.JobID || finished.State != remote.StateSucceeded {
		t.Fatalf("authentic same-job recovery: %+v %v", finished, err)
	}
	durable, err = loadAgentRecovery(ctx, a.ResumableLibrary, finished)
	if err != nil || durable.Phase != agentRecoveryFinished || durable.CoordinatorSealedProof == nil || *durable.CoordinatorSealedProof != proof {
		t.Fatalf("authentic seal not durable: %+v %v", durable, err)
	}
	if client.recovers != 2 || client.finishes != 1 || client.uploads != 0 || client.claims != 0 {
		t.Fatal("same-job recovery replayed an effect")
	}
}
