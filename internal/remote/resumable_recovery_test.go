package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func recoveryClaim(t *testing.T, r *ResumableArtifacts, c *Client, cred Credentials, key string, data []byte) (Lease, ResumableRecoveryRequest) {
	t.Helper()
	ctx := context.Background()
	raw := json.RawMessage(`{"url":"https://example.com/a.mp4","name":"a.mp4","authorized":true,"resumable":true,"resumable_max_bytes":4194304}`)
	job, err := r.EnqueueAuthorized(ctx, cred.Device.Scope, "media_download", key, raw, 4<<20)
	if err != nil {
		t.Fatal(err)
	}
	l, err := c.Claim(ctx, cred.Bearer, ClaimRequest{AttemptID: token(t), Resumable: true})
	if err != nil || l == nil || l.Job.ID != job.ID {
		t.Fatalf("claim: %+v %v", l, err)
	}
	sha, err := ResumablePayloadSHA256(l.Job.Payload)
	if err != nil {
		t.Fatal(err)
	}
	q := ResumableRecoveryRequest{
		JobID: job.ID, Scope: cred.Device.Scope, DeviceID: cred.Device.ID,
		PayloadSHA256: sha, SHA256: digest(data), Size: int64(len(data)), LocalSourceVerified: true,
	}
	return *l, q
}

func TestResumableRecoveryTLSExpiredRestart(t *testing.T) {
	ctx := context.Background()
	s, r, db, cfg := resumableFixture(t, 16<<20)
	c, server := resumableTLS(t, s, r, nil)
	cred := enrolled(t, s, "studio")
	data := bytes.Repeat([]byte("source"), ResumableChunkBytes/2+11)
	l, q := recoveryClaim(t, r, c, cred, "restart-recovery", data)
	old := ArtifactLease{JobID: l.Job.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256}
	_, err := c.BeginResumableArtifact(ctx, cred.Bearer, beginRequest(old, data))
	if err != nil {
		t.Fatal(err)
	}
	prefix, err := c.AppendResumableArtifact(ctx, cred.Bearer, resumableAppendFixture(old, 0, data[:ResumableChunkBytes]))
	if err != nil || prefix.Received != ResumableChunkBytes {
		t.Fatalf("first chunk: %+v %v", prefix, err)
	}
	// An active fence cannot be silently replaced.
	_, err = c.RecoverResumableArtifact(ctx, cred.Bearer, q)
	expectErr(t, err, ErrConflict)
	// Model a crash after a partial write but before its receipt commit.
	stage := filepath.Join(cfg.Directory, resumableStage(q.JobID))
	f, err := os.OpenFile(stage, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write(data[ResumableChunkBytes : ResumableChunkBytes+19])
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Sync(); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	server.Close()
	c.CloseIdleConnections()
	if err = r.Close(); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(ctx, db, resumableCoordinatorConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	r2, err := OpenResumableArtifacts(ctx, s2, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	// Advance the reopened coordinator beyond the old lease without a
	// wall-clock wait. Its durable original job/receipts are real.
	clock := time.UnixMilli(l.Job.LeaseUntilMS + 1)
	s2.now = func() time.Time { return clock }
	var mu sync.Mutex
	var offsets []string
	c2, server2 := resumableTLS(t, s2, r2, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == ProtocolPrefix+resumableAppend {
				mu.Lock()
				offsets = append(offsets, req.Header.Get(resumableOffsetHeader))
				mu.Unlock()
			}
			next.ServeHTTP(w, req)
		})
	})
	defer server2.Close()
	// Expiry alone never requeues the job.
	if claimed, e := c2.Claim(ctx, cred.Bearer, ClaimRequest{AttemptID: token(t), Resumable: true}); e != nil || claimed != nil {
		t.Fatalf("expired job unexpectedly claimed: %+v %v", claimed, e)
	}
	other := enrolled(t, s2, "studio")
	_, err = c2.RecoverResumableArtifact(ctx, other.Bearer, q)
	expectErr(t, err, ErrConflict)
	wrong := q
	wrong.DeviceID = other.Device.ID
	_, err = c2.RecoverResumableArtifact(ctx, other.Bearer, wrong)
	expectErr(t, err, ErrConflict)
	wrong = q
	wrong.PayloadSHA256 = digest([]byte("different source"))
	_, err = c2.RecoverResumableArtifact(ctx, cred.Bearer, wrong)
	expectErr(t, err, ErrConflict)
	wrong = q
	wrong.SHA256 = digest([]byte("different manifest"))
	_, err = c2.RecoverResumableArtifact(ctx, cred.Bearer, wrong)
	expectErr(t, err, ErrConflict)
	wrong = q
	wrong.LocalSourceVerified = false
	_, err = c2.RecoverResumableArtifact(ctx, cred.Bearer, wrong)
	expectErr(t, err, ErrInvalid)
	recovered, err := c2.RecoverResumableArtifact(ctx, cred.Bearer, q)
	if err != nil || recovered.Artifact != prefix || recovered.Lease.Fence == l.Fence ||
		recovered.Lease.Job.ID != l.Job.ID || recovered.Lease.Job.State != StateLeased {
		t.Fatalf("recovery: %+v %v", recovered, err)
	}
	if st, e := os.Stat(stage); e != nil || st.Size() != ResumableChunkBytes+19 {
		t.Fatalf("recovery truncated uncertain tail: %v %v", st, e)
	}
	_, err = c2.RecoverResumableArtifact(ctx, cred.Bearer, q)
	expectErr(t, err, ErrConflict)
	_, err = c2.Heartbeat(ctx, cred.Bearer, HeartbeatRequest{JobID: q.JobID, Fence: old.Fence, PayloadSHA256: q.PayloadSHA256})
	expectErr(t, err, ErrConflict)
	_, err = c2.BeginResumableArtifact(ctx, cred.Bearer, beginRequest(old, data))
	expectErr(t, err, ErrConflict)
	_, err = c2.AppendResumableArtifact(ctx, cred.Bearer, resumableAppendFixture(old, ResumableChunkBytes, data[ResumableChunkBytes:2*ResumableChunkBytes]))
	expectErr(t, err, ErrConflict)
	_, err = c2.Finish(ctx, cred.Bearer, FinishRequest{JobID: q.JobID, Fence: old.Fence, PayloadSHA256: q.PayloadSHA256, State: StateFailed, Result: json.RawMessage(`{}`)})
	expectErr(t, err, ErrConflict)
	newLease := ArtifactLease{JobID: q.JobID, Fence: recovered.Lease.Fence, PayloadSHA256: recovered.Lease.Job.PayloadSHA256}
	sealed, err := c2.UploadResumableArtifact(ctx, cred.Bearer, beginRequest(newLease, data), bytes.NewReader(data))
	if err != nil || !sealed.Sealed || sealed.Received != q.Size {
		t.Fatalf("resume: %+v %v", sealed, err)
	}
	mu.Lock()
	gotOffsets := append([]string(nil), offsets...)
	mu.Unlock()
	// The first request is the explicitly rejected old-fence append.
	if len(gotOffsets) != 4 || gotOffsets[0] != "1048576" || gotOffsets[1] != "1048576" || gotOffsets[2] != "2097152" || gotOffsets[3] != "3145728" {
		t.Fatalf("unexpected transfer offsets: %v", gotOffsets)
	}
	// A completed but unacknowledged seal survives another lease expiry.
	clock = time.UnixMilli(recovered.Lease.Job.LeaseUntilMS + 1)
	again, err := c2.RecoverResumableArtifact(ctx, cred.Bearer, q)
	if err != nil || again.Artifact != sealed || again.Lease.Fence == newLease.Fence {
		t.Fatalf("sealed recovery: %+v %v", again, err)
	}
	finalLease := ArtifactLease{JobID: q.JobID, Fence: again.Lease.Fence, PayloadSHA256: again.Lease.Job.PayloadSHA256}
	proof, err := c2.SealResumableArtifact(ctx, cred.Bearer, finalLease)
	if err != nil || proof != sealed {
		t.Fatalf("sealed recheck: %+v %v", proof, err)
	}
	result, err := json.Marshal(ResumableJobResult{DeviceID: cred.Device.ID, LocalResult: proof, Location: "coordinator_sealed", State: StateSucceeded, PayloadSHA256: finalLease.PayloadSHA256})
	if err != nil {
		t.Fatal(err)
	}
	j, err := c2.Finish(ctx, cred.Bearer, FinishRequest{JobID: q.JobID, Fence: finalLease.Fence, PayloadSHA256: finalLease.PayloadSHA256, State: StateSucceeded, Result: result})
	if err != nil || j.State != StateSucceeded {
		t.Fatalf("finish: %+v %v", j, err)
	}
	dest := t.TempDir()
	published, err := r2.Publish(ctx, q.Scope, q.JobID, dest)
	if err != nil || published != proof {
		t.Fatalf("publish: %+v %v", published, err)
	}
	raw, err := os.ReadFile(filepath.Join(dest, q.JobID+".artifact"))
	if err != nil || !bytes.Equal(raw, data) {
		t.Fatalf("readback mismatch: %v", err)
	}
}

func TestResumableRecoveryRejectsUnsafeStates(t *testing.T) {
	ctx := context.Background()
	for _, scenario := range []string{"no-source-proof", "no-prefix", "cancel-expired", "cancel-active", "revoked", "unknown-review", "corrupt-prefix", "busy"} {
		t.Run(scenario, func(t *testing.T) {
			s, r, _, cfg := resumableFixture(t, 8<<20)
			advance := testClock(s)
			c, _ := resumableTLS(t, s, r, nil)
			cred := enrolled(t, s, "studio")
			data := bytes.Repeat([]byte{3}, ResumableChunkBytes+1)
			l, q := recoveryClaim(t, r, c, cred, "state-recovery", data)
			old := ArtifactLease{JobID: q.JobID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256}
			switch scenario {
			case "cancel-active":
				_, err := s.Cancel(ctx, q.JobID)
				if err != nil {
					t.Fatal(err)
				}
			case "unknown-review":
				_, err := c.Finish(ctx, cred.Bearer, FinishRequest{JobID: q.JobID, Fence: old.Fence, PayloadSHA256: q.PayloadSHA256, State: StateNeedsReview, Result: json.RawMessage(`{}`)})
				if err != nil {
					t.Fatal(err)
				}
			case "corrupt-prefix":
				_, err := c.BeginResumableArtifact(ctx, cred.Bearer, beginRequest(old, data))
				if err != nil {
					t.Fatal(err)
				}
				_, err = c.AppendResumableArtifact(ctx, cred.Bearer, resumableAppendFixture(old, 0, data[:ResumableChunkBytes]))
				if err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(filepath.Join(cfg.Directory, resumableStage(q.JobID)), bytes.Repeat([]byte{4}, ResumableChunkBytes), 0600); err != nil {
					t.Fatal(err)
				}
			}
			advance(2 * time.Minute)
			want := ErrConflict
			switch scenario {
			case "no-source-proof":
				q.LocalSourceVerified = false
				want = ErrInvalid
			case "cancel-expired":
				j, err := s.Cancel(ctx, q.JobID)
				if err != nil || j.Reason != "cancel_requested" {
					t.Fatalf("expiry cancel did not latch: %+v %v", j, err)
				}
			case "revoked":
				if err := s.Revoke(ctx, cred.Device.ID); err != nil {
					t.Fatal(err)
				}
				want = ErrUnauthorized
			case "busy":
				_, _ = recoveryClaim(t, r, c, cred, "busy", data)
			}
			out, err := c.RecoverResumableArtifact(ctx, cred.Bearer, q)
			if scenario == "no-prefix" {
				if err != nil || out.Artifact.Received != 0 || out.Artifact.SHA256 != q.SHA256 || out.Artifact.PrefixProof != emptyPrefixProof {
					t.Fatalf("explicit completed-source recovery: %+v %v", out, err)
				}
				return
			}
			expectErr(t, err, want)
			j, err := s.Get(ctx, q.JobID)
			if err != nil || j.State != StateNeedsReview {
				t.Fatalf("unsafe recovery changed job: %+v %v", j, err)
			}
		})
	}
}
