package core

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/download"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
	"github.com/whiteexcellent/vod-automation/internal/remote"
)

type remoteLeaseGuardTestClient struct {
	job       remote.Job
	calls     int
	mutatePin bool
	err       error
}

func (c *remoteLeaseGuardTestClient) Claim(context.Context, string, remote.ClaimRequest) (*remote.Lease, error) {
	return nil, nil
}

func (c *remoteLeaseGuardTestClient) Heartbeat(ctx context.Context, _ string, req remote.HeartbeatRequest) (remote.Job, error) {
	c.calls++
	if err := ctx.Err(); err != nil {
		return remote.Job{}, err
	}
	if c.err != nil {
		return remote.Job{}, c.err
	}
	if req.JobID != c.job.ID || req.PayloadSHA256 != c.job.PayloadSHA256 {
		return remote.Job{}, errors.New("test remote heartbeat identity mismatch")
	}
	c.job.UpdatedMS++
	c.job.LeaseUntilMS = c.job.UpdatedMS + 30_000
	if c.mutatePin {
		c.job.PayloadSHA256 = "0000000000000000000000000000000000000000000000000000000000000000"
	}
	return c.job, nil
}

func (c *remoteLeaseGuardTestClient) Finish(context.Context, string, remote.FinishRequest) (remote.Job, error) {
	return remote.Job{}, nil
}

type fakeRemoteExecutionGuard struct {
	jobID              string
	kind               string
	payloadHash        [32]byte
	checkCalls         int
	freshCalls         int
	admissionCalls     int
	checkErr           error
	freshErr           error
	admissionErr       error
	admissionDenyAfter int
}

func (g *fakeRemoteExecutionGuard) Matches(j jobs.Job) bool {
	return g != nil && j.ID == g.jobID && j.Kind == g.kind && sha256.Sum256(j.Payload) == g.payloadHash
}

func (g *fakeRemoteExecutionGuard) Check(context.Context) error {
	g.checkCalls++
	return g.checkErr
}

func (g *fakeRemoteExecutionGuard) CheckFresh(context.Context) error {
	g.freshCalls++
	if g.freshErr != nil {
		return g.freshErr
	}
	return g.checkErr
}

func (g *fakeRemoteExecutionGuard) CheckAdmission(context.Context) error {
	g.admissionCalls++
	if g.admissionDenyAfter > 0 {
		if g.admissionCalls >= g.admissionDenyAfter {
			return g.admissionErr
		}
		return nil
	}
	return g.admissionErr
}

func TestRemoteLeaseGuardRenewsExactLeaseAndCoalescesChecks(t *testing.T) {
	payload := json.RawMessage(`{"url":"https://example.invalid/clip.mp4","name":"clip.mp4"}`)
	now := time.Now().UnixMilli()
	digest, err := remote.ResumablePayloadSHA256(payload)
	if err != nil {
		t.Fatal(err)
	}
	job := remote.Job{
		ID: strings.Repeat("a", 43), Scope: "studio", OwnerID: strings.Repeat("c", 43), Kind: "media_download", Key: strings.Repeat("b", 43),
		Payload: payload, PayloadSHA256: digest, State: remote.StateLeased,
		CreatedMS: now - 1000, UpdatedMS: now, LeaseUntilMS: now + 30_000,
	}
	client := &remoteLeaseGuardTestClient{job: job}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	guard := &remoteLeaseGuard{
		client: client, bearer: strings.Repeat("e", 43), job: job, fence: strings.Repeat("d", 43), lastUpdatedMS: job.UpdatedMS,
		deadline: time.Now().Add(20 * time.Second), cancel: cancel,
		admissionCheck: func(context.Context) error { return jobs.ErrResourceBudgetInactive },
		syntheticJobID: "0123456789abcdef0123456789abcdef", syntheticKind: "media_download",
		syntheticHash: sha256.Sum256(payload),
	}

	if err := guard.Check(ctx); err != nil {
		t.Fatalf("first remote lease check failed: %v", err)
	}
	if err := guard.Check(ctx); err != nil {
		t.Fatalf("coalesced remote lease check failed: %v", err)
	}
	if client.calls != 1 {
		t.Fatalf("short-window checks were not coalesced: heartbeat calls=%d", client.calls)
	}
	if err := guard.CheckFresh(ctx); err != nil {
		t.Fatalf("forced pre-publication check failed: %v", err)
	}
	if client.calls != 2 || guard.LastUpdatedMS() != job.UpdatedMS+2 {
		t.Fatalf("forced heartbeat did not advance identity: calls=%d updated=%d", client.calls, guard.LastUpdatedMS())
	}
	if err := guard.CheckAdmission(ctx); !errors.Is(err, jobs.ErrResourceBudgetInactive) {
		t.Fatalf("unaccounted transfer admission was not rechecked: %v", err)
	}
	if !guard.Matches(jobs.Job{ID: guard.syntheticJobID, Kind: guard.syntheticKind, Payload: payload}) {
		t.Fatal("matching synthetic handler identity was rejected")
	}
	if guard.Matches(jobs.Job{ID: "ffffffffffffffffffffffffffffffff", Kind: guard.syntheticKind, Payload: payload}) {
		t.Fatal("guard accepted a different synthetic job ID")
	}
}

func TestRemoteLeaseGuardCancelsOnPayloadPinDrift(t *testing.T) {
	payload := json.RawMessage(`{"url":"https://example.invalid/clip.mp4","name":"clip.mp4"}`)
	now := time.Now().UnixMilli()
	digest, err := remote.ResumablePayloadSHA256(payload)
	if err != nil {
		t.Fatal(err)
	}
	job := remote.Job{
		ID: strings.Repeat("f", 43), Scope: "studio", OwnerID: strings.Repeat("c", 43), Kind: "media_download", Key: strings.Repeat("b", 43),
		Payload: payload, PayloadSHA256: digest, State: remote.StateLeased,
		CreatedMS: now - 1000, UpdatedMS: now, LeaseUntilMS: now + 30_000,
	}
	client := &remoteLeaseGuardTestClient{job: job, mutatePin: true}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	guard := &remoteLeaseGuard{client: client, bearer: strings.Repeat("e", 43), job: job, fence: strings.Repeat("d", 43), lastUpdatedMS: job.UpdatedMS, deadline: time.Now().Add(20 * time.Second), cancel: cancel}
	if err := guard.CheckFresh(ctx); !errors.Is(err, jobs.ErrLeaseLost) {
		t.Fatalf("payload pin drift was not fenced: %v", err)
	}
	if ctx.Err() == nil {
		t.Fatal("payload pin drift did not cancel the remote handler context")
	}
}

func TestRemoteAdmissionFailsClosedWhenUnconfigured(t *testing.T) {
	ctx := context.Background()
	guard := &remoteLeaseGuard{}
	if err := guard.CheckAdmission(ctx); !errors.Is(err, jobs.ErrResourceBudgetInactive) {
		t.Fatalf("missing remote admission authority did not fail closed: %v", err)
	}
	agent := &Agent{}
	if err := agent.remoteDownloadAdmissionCheck(ctx); !errors.Is(err, jobs.ErrResourceBudgetInactive) {
		t.Fatalf("non-resumable remote download without a local transfer policy was admitted: %v", err)
	}
	if agent.transferAdmissionDenied(ctx) {
		t.Fatal("the existing resumable admission preflight contract changed")
	}
}

func remoteDownloadFixture(t *testing.T, kind ...string) (*coreDownloadFixture, jobs.Job, *fakeRemoteExecutionGuard) {
	t.Helper()
	jobKind := "media_download"
	if len(kind) != 0 {
		jobKind = kind[0]
	}
	f := newCoreDownloadFixture(t, jobKind)
	f.job.ID = "0123456789abcdef0123456789abcdef"
	f.job.Kind = jobKind
	f.job.State = jobs.Running
	f.job.LeaseToken = ""
	f.job.Attempts = 1
	f.job.Payload, _ = json.Marshal(f.payload)
	guard := &fakeRemoteExecutionGuard{jobID: f.job.ID, kind: f.job.Kind, payloadHash: sha256.Sum256(f.job.Payload)}
	f.writeReceipt(t, download.CheckpointReady, false)
	return f, f.job, guard
}

func remoteDownloadProbe(_ context.Context, path string) (media.MediaInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return media.MediaInfo{}, err
	}
	duration, fps, frames, format := 1.0, "30/1", int64(30), "mp4"
	if strings.HasSuffix(strings.ToLower(path), ".ts") {
		duration, fps, frames, format = 12, "60/1", 720, "mpegts"
	}
	return media.MediaInfo{
		Format: format, SizeBytes: info.Size(), DurationSeconds: duration,
		Streams: []media.Stream{{Type: "video", Width: 1280, Height: 720, FrameCount: frames, AverageFrameRate: fps, FrameRate: fps, DurationSeconds: duration}},
	}, nil
}

func TestRemoteDownloadHandlerUsesCoordinatorLeaseForSyntheticJob(t *testing.T) {
	for _, kind := range []string{"media_download", "media_hls_download"} {
		t.Run(kind, func(t *testing.T) {
			f, j, guard := remoteDownloadFixture(t, kind)
			ctx := withRemoteExecutionGuard(context.Background(), guard)
			m := MediaJobs{Library: f.library}
			out := m.runDownloadWithAccounting(ctx, j, func(int) error { return nil }, remoteDownloadProbe, false)
			if out.State != jobs.Succeeded {
				t.Fatalf("remote download could not publish under its coordinator lease: %+v", out)
			}
			if guard.checkCalls == 0 || guard.freshCalls < 2 || guard.admissionCalls < 2 {
				t.Fatalf("remote lease/admission fences were not used at effect boundaries: %+v", guard)
			}
			if _, err := f.store.Asset(ctx, j.ID); err != nil {
				t.Fatalf("remote-generated asset was not registered without a local job row: %v", err)
			}
		})
	}
}

func TestRemoteDownloadHandlerRejectsWrongSyntheticIdentityAndAdmission(t *testing.T) {
	t.Run("identity mismatch", func(t *testing.T) {
		f, j, guard := remoteDownloadFixture(t)
		guard.jobID = "ffffffffffffffffffffffffffffffff"
		m := MediaJobs{Library: f.library}
		out := m.runDownloadWithAccounting(withRemoteExecutionGuard(context.Background(), guard), j, func(int) error { return nil }, remoteDownloadProbe, false)
		if out.State != jobs.NeedsReview || guard.checkCalls != 0 || guard.freshCalls != 0 {
			t.Fatalf("mismatched synthetic job was not rejected before effects: %+v guard=%+v", out, guard)
		}
	})
	t.Run("lease lost before publication", func(t *testing.T) {
		f, j, guard := remoteDownloadFixture(t)
		guard.freshErr = jobs.ErrLeaseLost
		m := MediaJobs{Library: f.library}
		out := m.runDownloadWithAccounting(withRemoteExecutionGuard(context.Background(), guard), j, func(int) error { return nil }, remoteDownloadProbe, false)
		if out.State != jobs.NeedsReview || guard.freshCalls == 0 {
			t.Fatalf("remote lease loss was not fenced before publication: %+v guard=%+v", out, guard)
		}
		if _, err := f.store.Asset(context.Background(), j.ID); err == nil {
			t.Fatal("remote asset was published after the coordinator lease was lost")
		}
	})
	t.Run("admission revoked before publication", func(t *testing.T) {
		f, j, guard := remoteDownloadFixture(t)
		guard.admissionErr = jobs.ErrResourceBudgetInactive
		guard.admissionDenyAfter = 2
		m := MediaJobs{Library: f.library}
		out := m.runDownloadWithAccounting(withRemoteExecutionGuard(context.Background(), guard), j, func(int) error { return nil }, remoteDownloadProbe, false)
		if out.State != jobs.NeedsReview || guard.freshCalls == 0 || guard.admissionCalls < 2 {
			t.Fatalf("remote admission loss was not fenced before publication: %+v guard=%+v", out, guard)
		}
		if _, err := f.store.Asset(context.Background(), j.ID); err == nil {
			t.Fatal("remote asset was published after admission was revoked")
		}
	})
}
