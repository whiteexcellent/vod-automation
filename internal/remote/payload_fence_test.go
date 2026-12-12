package remote

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestResumablePayloadPinRejectsStaleLeaseAndChangedDigest(t *testing.T) {
	ctx := context.Background()
	s, r, _, _ := resumableFixture(t, 2<<20)
	limit := int64(1 << 20)
	payload := json.RawMessage(`{"url":"https://example.com/source.mp4","name":"source.mp4","resumable":true,"resumable_max_bytes":1048576}`)
	job, err := r.EnqueueAuthorized(ctx, "studio", "media_download", "payload-pin-stale", payload, limit)
	if err != nil {
		t.Fatal(err)
	}
	cred := enrolled(t, s, "studio")
	lease, err := s.Claim(ctx, cred.Bearer, ClaimRequest{AttemptID: token(t), Resumable: true})
	if err != nil || lease == nil || lease.Job.ID != job.ID || lease.Job.PayloadSHA256 == "" {
		t.Fatalf("claim=%+v err=%v", lease, err)
	}
	changed := json.RawMessage(`{"url":"https://example.com/other.mp4","name":"source.mp4","resumable":true,"resumable_max_bytes":1048576}`)
	if _, err = s.db.ExecContext(ctx, "UPDATE remote_jobs SET payload=? WHERE id=?", []byte(changed), job.ID); err != nil {
		t.Fatal(err)
	}
	changedDigest, err := ResumablePayloadSHA256(changed)
	if err != nil {
		t.Fatal(err)
	}
	for _, payloadDigest := range []string{lease.Job.PayloadSHA256, changedDigest} {
		artifactLease := ArtifactLease{JobID: job.ID, Fence: lease.Fence, PayloadSHA256: payloadDigest}
		if _, err = r.Begin(ctx, cred.Bearer, ArtifactBeginRequest{ArtifactLease: artifactLease, Size: 1, SHA256: digest([]byte("x"))}); !errors.Is(err, ErrConflict) {
			t.Fatalf("begin accepted payload digest %s: %v", payloadDigest, err)
		}
		if _, err = s.Heartbeat(ctx, cred.Bearer, HeartbeatRequest{JobID: job.ID, Fence: lease.Fence, PayloadSHA256: payloadDigest}); !errors.Is(err, ErrConflict) {
			t.Fatalf("heartbeat accepted payload digest %s: %v", payloadDigest, err)
		}
		if _, err = s.Finish(ctx, cred.Bearer, FinishRequest{JobID: job.ID, Fence: lease.Fence, PayloadSHA256: payloadDigest, State: StateNeedsReview, Result: json.RawMessage(`{"reason":"stale"}`)}); !errors.Is(err, ErrConflict) {
			t.Fatalf("finish accepted payload digest %s: %v", payloadDigest, err)
		}
	}
	current, err := s.Get(ctx, job.ID)
	if err != nil || current.State != StateLeased || current.PayloadSHA256 != changedDigest || len(current.Result) != 0 {
		t.Fatalf("stale requests mutated job: %+v err=%v", current, err)
	}
}

func TestGenericRemoteJobPayloadPinFencesHeartbeatAndFinish(t *testing.T) {
	ctx := context.Background()
	s, _, _, _ := resumableFixture(t, 2<<20)
	job, err := s.Enqueue(ctx, "studio", "media_probe", "payload-pin-generic", []byte(`{"asset_id":"original"}`))
	if err != nil {
		t.Fatal(err)
	}
	cred := enrolled(t, s, "studio")
	lease, err := s.Claim(ctx, cred.Bearer, ClaimRequest{AttemptID: token(t)})
	if err != nil || lease == nil || lease.Job.ID != job.ID {
		t.Fatalf("claim=%+v err=%v", lease, err)
	}
	changed := json.RawMessage(`{"asset_id":"changed"}`)
	if _, err = s.db.ExecContext(ctx, "UPDATE remote_jobs SET payload=? WHERE id=?", []byte(changed), job.ID); err != nil {
		t.Fatal(err)
	}
	changedDigest, err := ResumablePayloadSHA256(changed)
	if err != nil {
		t.Fatal(err)
	}
	for _, payloadDigest := range []string{lease.Job.PayloadSHA256, changedDigest} {
		if _, err = s.Heartbeat(ctx, cred.Bearer, HeartbeatRequest{JobID: job.ID, Fence: lease.Fence, PayloadSHA256: payloadDigest}); !errors.Is(err, ErrConflict) {
			t.Fatalf("heartbeat accepted digest %s: %v", payloadDigest, err)
		}
		if _, err = s.Finish(ctx, cred.Bearer, FinishRequest{JobID: job.ID, Fence: lease.Fence, PayloadSHA256: payloadDigest, State: StateSucceeded, Result: json.RawMessage(`{"done":true}`)}); !errors.Is(err, ErrConflict) {
			t.Fatalf("finish accepted digest %s: %v", payloadDigest, err)
		}
	}
	current, err := s.Get(ctx, job.ID)
	if err != nil || current.State != StateLeased || len(current.Result) != 0 {
		t.Fatalf("generic stale payload changed job: %+v err=%v", current, err)
	}
}

func TestResumablePublishedJobKeepsPayloadPinAcrossReplayAndReconcile(t *testing.T) {
	ctx := context.Background()
	s, r, _, _ := resumableFixture(t, 2<<20)
	limit := int64(1 << 20)
	payload := json.RawMessage(`{"url":"https://example.com/source.mp4","name":"source.mp4","resumable":true,"resumable_max_bytes":1048576}`)
	job, err := r.EnqueueAuthorized(ctx, "studio", "media_download", "payload-pin-published", payload, limit)
	if err != nil {
		t.Fatal(err)
	}
	cred := enrolled(t, s, "studio")
	lease, err := s.Claim(ctx, cred.Bearer, ClaimRequest{AttemptID: token(t), Resumable: true})
	if err != nil || lease == nil || lease.Job.ID != job.ID {
		t.Fatalf("claim=%+v err=%v", lease, err)
	}
	artifactLease := ArtifactLease{JobID: job.ID, Fence: lease.Fence, PayloadSHA256: lease.Job.PayloadSHA256}
	data := []byte("sealed artifact bytes")
	manifest := beginRequest(artifactLease, data)
	if _, err = r.Begin(ctx, cred.Bearer, manifest); err != nil {
		t.Fatal(err)
	}
	if _, err = r.Append(ctx, cred.Bearer, resumableAppendFixture(artifactLease, 0, data)); err != nil {
		t.Fatal(err)
	}
	proof, err := r.Seal(ctx, cred.Bearer, artifactLease)
	if err != nil || !proof.Sealed {
		t.Fatalf("seal=%+v err=%v", proof, err)
	}
	result, err := json.Marshal(ResumableJobResult{DeviceID: cred.Device.ID, LocalResult: proof, Location: "coordinator_sealed", State: StateSucceeded, PayloadSHA256: lease.Job.PayloadSHA256})
	if err != nil {
		t.Fatal(err)
	}
	finish := FinishRequest{JobID: job.ID, Fence: lease.Fence, PayloadSHA256: lease.Job.PayloadSHA256, State: StateSucceeded, Result: result}
	if finished, e := s.Finish(ctx, cred.Bearer, finish); e != nil || finished.State != StateSucceeded {
		t.Fatalf("finish=%+v err=%v", finished, e)
	}
	if replay, e := s.Finish(ctx, cred.Bearer, finish); e != nil || replay.State != StateSucceeded {
		t.Fatalf("same-job replay=%+v err=%v", replay, e)
	}
	q := ResumableFinishReconcileRequest{
		PayloadSHA256: lease.Job.PayloadSHA256, LeaseFingerprintSHA256: hex.EncodeToString(hashToken(lease.Fence)), Proof: proof,
	}
	changed := json.RawMessage(`{"url":"https://example.com/replaced.mp4","name":"source.mp4","resumable":true,"resumable_max_bytes":1048576}`)
	if _, err = s.db.ExecContext(ctx, "UPDATE remote_jobs SET payload=?,updated_ms=updated_ms+1 WHERE id=?", []byte(changed), job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = r.PublishedStatus(ctx, "studio", job.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("published status accepted changed payload: %v", err)
	}
	if _, err = r.ReconcileFinished(ctx, cred.Bearer, q); !errors.Is(err, ErrConflict) {
		t.Fatalf("finish reconciliation accepted changed payload: %v", err)
	}
	if _, err = r.PublishAsset(ctx, "studio", job.ID, t.TempDir(), strings.Repeat("a", 32)+".mp4"); !errors.Is(err, ErrConflict) {
		t.Fatalf("publish accepted changed payload: %v", err)
	}
	if _, err = s.Finish(ctx, cred.Bearer, finish); !errors.Is(err, ErrConflict) {
		t.Fatalf("finish replay accepted changed payload: %v", err)
	}
	current, err := s.Get(ctx, job.ID)
	if err != nil || current.State != StateSucceeded || current.PayloadSHA256 == lease.Job.PayloadSHA256 || string(current.Result) != string(result) {
		t.Fatalf("published result not preserved: %+v err=%v", current, err)
	}
}

func TestLegacySealedJobRemainsReadOnlyWhenPayloadPinIsMissing(t *testing.T) {
	ctx := context.Background()
	s, r, _, _ := resumableFixture(t, 2<<20)
	limit := int64(1 << 20)
	payload := json.RawMessage(`{"url":"https://example.com/legacy.mp4","name":"legacy.mp4","resumable":true,"resumable_max_bytes":1048576}`)
	job, err := r.EnqueueAuthorized(ctx, "studio", "media_download", "payload-pin-legacy-read", payload, limit)
	if err != nil {
		t.Fatal(err)
	}
	cred := enrolled(t, s, "studio")
	lease, err := s.Claim(ctx, cred.Bearer, ClaimRequest{AttemptID: token(t), Resumable: true})
	if err != nil || lease == nil || lease.Job.ID != job.ID {
		t.Fatalf("claim=%+v err=%v", lease, err)
	}
	artifactLease := ArtifactLease{JobID: job.ID, Fence: lease.Fence, PayloadSHA256: lease.Job.PayloadSHA256}
	data := []byte("legacy sealed artifact")
	if _, err = r.Begin(ctx, cred.Bearer, beginRequest(artifactLease, data)); err != nil {
		t.Fatal(err)
	}
	if _, err = r.Append(ctx, cred.Bearer, resumableAppendFixture(artifactLease, 0, data)); err != nil {
		t.Fatal(err)
	}
	proof, err := r.Seal(ctx, cred.Bearer, artifactLease)
	if err != nil {
		t.Fatal(err)
	}
	result, err := json.Marshal(ResumableJobResult{DeviceID: cred.Device.ID, LocalResult: proof, Location: "coordinator_sealed", State: StateSucceeded, PayloadSHA256: lease.Job.PayloadSHA256})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Finish(ctx, cred.Bearer, FinishRequest{JobID: job.ID, Fence: lease.Fence, PayloadSHA256: lease.Job.PayloadSHA256, State: StateSucceeded, Result: result}); err != nil {
		t.Fatal(err)
	}
	var legacy map[string]any
	if err = json.Unmarshal(result, &legacy); err != nil {
		t.Fatal(err)
	}
	delete(legacy, "payload_sha256")
	legacyResult, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE remote_jobs SET result=? WHERE id=?", []byte(legacyResult), job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, "DELETE FROM remote_payload_identity WHERE job_id=?", job.ID); err != nil {
		t.Fatal(err)
	}
	if status, err := r.PublishedStatus(ctx, "studio", job.ID); err != nil || !status.Sealed {
		t.Fatalf("legacy read-only status=%+v err=%v", status, err)
	}
	if _, err = r.PublishAsset(ctx, "studio", job.ID, t.TempDir(), strings.Repeat("b", 32)+".mp4"); !errors.Is(err, ErrConflict) {
		t.Fatalf("legacy job unexpectedly became publishable: %v", err)
	}
}

func TestPayloadPinMigrationOnlyPinsPreMigrationQueuedJobs(t *testing.T) {
	ctx := context.Background()
	s, _, _, _ := resumableFixture(t, 2<<20)
	cred := enrolled(t, s, "studio")
	legacy, err := s.Enqueue(ctx, "studio", "media_probe", "payload-pin-old-queued", []byte(`{"asset_id":"old"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, "DELETE FROM remote_payload_identity WHERE job_id=?", legacy.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE remote_jobs SET created_ms=(SELECT CAST(value AS INTEGER)-1 FROM remote_payload_identity_meta WHERE key='payload_identity_migration_ms') WHERE id=?", legacy.ID); err != nil {
		t.Fatal(err)
	}
	claimed, err := s.Claim(ctx, cred.Bearer, ClaimRequest{AttemptID: token(t)})
	if err != nil || claimed == nil || claimed.Job.ID != legacy.ID {
		t.Fatalf("pre-migration queued job was not safely pinned: %+v err=%v", claimed, err)
	}
	var pins int
	if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM remote_payload_identity WHERE job_id=?", legacy.ID).Scan(&pins); err != nil || pins != 1 {
		t.Fatalf("legacy claim pin count=%d err=%v", pins, err)
	}
	if _, err = s.Finish(ctx, cred.Bearer, FinishRequest{JobID: legacy.ID, Fence: claimed.Fence, PayloadSHA256: claimed.Job.PayloadSHA256, State: StateSucceeded, Result: []byte("{\"ok\":true}")}); err != nil {
		t.Fatalf("legacy metadata job finish failed: %v", err)
	}
	newJob, err := s.Enqueue(ctx, "studio", "media_probe", "payload-pin-new-missing", []byte(`{"asset_id":"new"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, "DELETE FROM remote_payload_identity WHERE job_id=?", newJob.ID); err != nil {
		t.Fatal(err)
	}
	if next, e := s.Claim(ctx, cred.Bearer, ClaimRequest{AttemptID: token(t)}); e != nil || next != nil {
		t.Fatalf("new job with missing pin was claimed: %+v err=%v", next, e)
	}
	current, err := s.Get(ctx, newJob.ID)
	if err != nil || current.State != StateNeedsReview || current.Reason != "payload_changed" {
		t.Fatalf("new missing-pin job was not preserved for review: %+v err=%v", current, err)
	}
}
