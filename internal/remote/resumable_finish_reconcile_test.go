package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestResumableFinishReconcileExactAuthenticatedProof(t *testing.T) {
	ctx := context.Background()
	s, r, _, cfg := resumableFixture(t, 8<<20)
	c, _ := resumableTLS(t, s, r, nil)
	cred := enrolled(t, s, "studio")
	data := bytes.Repeat([]byte("fixture"), 1000)
	l, req := recoveryClaim(t, r, c, cred, "finish-reconcile", data)
	lease := ArtifactLease{JobID: l.Job.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256}
	proof, err := c.UploadResumableArtifact(ctx, cred.Bearer, beginRequest(lease, data), bytes.NewReader(data))
	if err != nil || !proof.Sealed {
		t.Fatalf("seal: %v", err)
	}
	q := ResumableFinishReconcileRequest{PayloadSHA256: req.PayloadSHA256, LeaseFingerprintSHA256: digest([]byte(l.Fence)), Proof: proof}
	_, err = c.ReconcileResumableFinish(ctx, cred.Bearer, q)
	expectErr(t, err, ErrConflict) // a seal alone is not a committed Finish
	result, err := json.Marshal(ResumableJobResult{DeviceID: cred.Device.ID, LocalResult: proof, Location: "coordinator_sealed", State: StateSucceeded, PayloadSHA256: l.Job.PayloadSHA256})
	if err != nil {
		t.Fatal(err)
	}
	finished, err := c.Finish(ctx, cred.Bearer, FinishRequest{JobID: l.Job.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256, State: StateSucceeded, Result: result})
	if err != nil || finished.State != StateSucceeded {
		t.Fatalf("finish: %v", err)
	}
	got, err := c.ReconcileResumableFinish(ctx, cred.Bearer, q)
	if err != nil || got.ID != finished.ID || got.UpdatedMS != finished.UpdatedMS || !bytes.Equal(got.Result, finished.Result) {
		t.Fatalf("exact terminal receipt: %+v %v", got, err)
	}
	other := enrolled(t, s, "studio")
	_, err = c.ReconcileResumableFinish(ctx, other.Bearer, q)
	expectErr(t, err, ErrConflict)
	bad := q
	bad.LeaseFingerprintSHA256 = digest([]byte("stale fence"))
	_, err = c.ReconcileResumableFinish(ctx, cred.Bearer, bad)
	expectErr(t, err, ErrConflict)
	bad = q
	bad.PayloadSHA256 = digest([]byte("different source"))
	_, err = c.ReconcileResumableFinish(ctx, cred.Bearer, bad)
	expectErr(t, err, ErrConflict)
	bad = q
	bad.Proof.PrefixProof = digest([]byte("different prefix"))
	_, err = c.ReconcileResumableFinish(ctx, cred.Bearer, bad)
	expectErr(t, err, ErrConflict)
	bad = q
	bad.Proof.DeviceID = other.Device.ID
	_, err = c.ReconcileResumableFinish(ctx, other.Bearer, bad)
	expectErr(t, err, ErrConflict)
	// A terminal row and receipt ledger are not enough when retained bytes
	// are corrupted. Reconciliation must rehash the actual sealed stage.
	data[len(data)-1] ^= 1
	if err = os.WriteFile(filepath.Join(cfg.Directory, resumableStage(l.Job.ID)), data, 0600); err != nil {
		t.Fatal(err)
	}
	_, err = c.ReconcileResumableFinish(ctx, cred.Bearer, q)
	expectErr(t, err, ErrConflict)
	if err = s.Revoke(ctx, cred.Device.ID); err != nil {
		t.Fatal(err)
	}
	_, err = c.ReconcileResumableFinish(ctx, cred.Bearer, q)
	expectErr(t, err, ErrUnauthorized)
	current, err := s.Get(ctx, l.Job.ID)
	if err != nil || current.State != StateSucceeded || current.UpdatedMS != finished.UpdatedMS || !bytes.Equal(current.Result, finished.Result) {
		t.Fatalf("terminal job changed during reconciliation: %+v %v", current, err)
	}
}
