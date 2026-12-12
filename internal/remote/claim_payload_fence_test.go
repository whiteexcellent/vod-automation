package remote

import (
	"context"
	"encoding/json"
	"testing"
)

func TestClaimQuarantinesChangedQueuedPayloadBeforeReturningLease(t *testing.T) {
	ctx := context.Background()
	s, _, _, _ := resumableFixture(t, 2<<20)
	job, err := s.Enqueue(ctx, "studio", "media_probe", "claim-payload-drift", json.RawMessage("{\"asset_id\":\"original\"}"))
	if err != nil {
		t.Fatal(err)
	}
	original, err := s.Get(ctx, job.ID)
	if err != nil || original.PayloadSHA256 == "" {
		t.Fatalf("original=%+v err=%v", original, err)
	}
	changed := json.RawMessage("{\"asset_id\":\"changed\"}")
	if _, err = s.db.ExecContext(ctx, "UPDATE remote_jobs SET payload=?,updated_ms=updated_ms+1 WHERE id=?", []byte(changed), job.ID); err != nil {
		t.Fatal(err)
	}
	cred := enrolled(t, s, "studio")
	lease, err := s.Claim(ctx, cred.Bearer, ClaimRequest{AttemptID: token(t)})
	if err != nil || lease != nil {
		t.Fatalf("changed queued payload was leased: lease=%+v err=%v", lease, err)
	}
	current, err := s.Get(ctx, job.ID)
	if err != nil || current.State != StateNeedsReview || current.Reason != "payload_changed" ||
		current.OwnerID != "" || current.LeaseUntilMS != 0 || len(current.Result) != 0 {
		t.Fatalf("changed queued job not durably quarantined: %+v err=%v", current, err)
	}
	var pinned string
	if err = s.db.QueryRowContext(ctx, "SELECT payload_sha256 FROM remote_payload_identity WHERE job_id=?", job.ID).Scan(&pinned); err != nil || pinned != original.PayloadSHA256 {
		t.Fatalf("original enqueue pin was not preserved: pin=%q err=%v", pinned, err)
	}
}

func TestClaimQuarantinesMalformedQueuedPayloadBeforeReturningLease(t *testing.T) {
	ctx := context.Background()
	s, _, _, _ := resumableFixture(t, 2<<20)
	job, err := s.Enqueue(ctx, "studio", "media_probe", "claim-malformed-payload", json.RawMessage("{\"asset_id\":\"original\"}"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE remote_jobs SET payload=?,updated_ms=updated_ms+1 WHERE id=?", []byte("not-json"), job.ID); err != nil {
		t.Fatal(err)
	}
	cred := enrolled(t, s, "studio")
	lease, err := s.Claim(ctx, cred.Bearer, ClaimRequest{AttemptID: token(t)})
	if err != nil || lease != nil {
		t.Fatalf("malformed payload was leased: lease=%+v err=%v", lease, err)
	}
	var state, reason string
	var payload []byte
	if err = s.db.QueryRowContext(ctx, "SELECT state,reason,payload FROM remote_jobs WHERE id=?", job.ID).Scan(&state, &reason, &payload); err != nil {
		t.Fatal(err)
	}
	if state != string(StateNeedsReview) || reason != "payload_changed" || string(payload) != "not-json" {
		t.Fatalf("malformed payload was not preserved for review: state=%s reason=%s payload=%q", state, reason, payload)
	}
}
