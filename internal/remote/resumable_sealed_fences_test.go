package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestResumableSealRechecksVerifiedStageAndLedger(t *testing.T) {
	for _, mode := range []string{"ledger", "stage", "replacement", "revoked", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			s, r, _, cfg := resumableFixture(t, 4<<20)
			c, _ := resumableTLS(t, s, r, nil)
			cred := enrolled(t, s, "studio")
			data := bytes.Repeat([]byte("sealed-fence"), 1000)
			l, _ := recoveryClaim(t, r, c, cred, "seal-"+mode, data)
			lease := ArtifactLease{JobID: l.Job.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256}
			if _, err := r.Begin(ctx, cred.Bearer, beginRequest(lease, data)); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Append(ctx, cred.Bearer, resumableAppendFixture(lease, 0, data)); err != nil {
				t.Fatal(err)
			}
			name := filepath.Join(cfg.Directory, resumableStage(l.Job.ID))
			if mode == "stage" {
				// Set an old timestamp before opening the verification handle;
				// the later write then changes it even on coarse filesystems.
				stamp := time.Now().Add(-time.Hour)
				if err := os.Chtimes(name, stamp, stamp); err != nil {
					t.Fatal(err)
				}
			}
			called := false
			var injected error
			_, err := r.seal(ctx, cred.Bearer, lease, func() {
				called = true
				switch mode {
				case "ledger":
					_, injected = s.db.ExecContext(ctx, "UPDATE resumable_artifact_receipts SET sha256=? WHERE job_id=?", digest([]byte("wrong receipt")), l.Job.ID)
				case "stage":
					changed := bytes.Clone(data)
					changed[0] ^= 1
					injected = os.WriteFile(name, changed, 0600)
				case "replacement":
					injected = os.Rename(name, name+".original")
					if injected == nil {
						// Even an identical replacement is not the verified file.
						injected = os.WriteFile(name, data, 0600)
					}
				case "revoked":
					injected = s.Revoke(ctx, cred.Device.ID)
				case "canceled":
					_, injected = s.Cancel(ctx, l.Job.ID)
				}
			})
			want := ErrConflict
			if mode == "revoked" {
				want = ErrUnauthorized
			}
			if !called || injected != nil || !errors.Is(err, want) {
				t.Fatalf("seal accepted changed proof or fault failed: called=%t injected=%v err=%v", called, injected, err)
			}
			var sealed int
			if e := s.db.QueryRowContext(ctx, "SELECT sealed FROM resumable_artifacts WHERE job_id=?", l.Job.ID).Scan(&sealed); e != nil || sealed != 0 {
				t.Fatalf("invalid proof committed: sealed=%d err=%v", sealed, e)
			}
		})
	}
}

func TestResumableLostSealACKAndTerminalProofFences(t *testing.T) {
	ctx := context.Background()
	s, r, _, _ := resumableFixture(t, 4<<20)
	var seals, appends atomic.Int32
	var dropped atomic.Bool
	c, _ := resumableTLS(t, s, r, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == ProtocolPrefix+resumableAppend {
				appends.Add(1)
			}
			if req.URL.Path == ProtocolPrefix+resumableSeal && seals.Add(1) == 1 {
				wr := httptest.NewRecorder()
				next.ServeHTTP(wr, req)
				if wr.Code != http.StatusOK {
					t.Errorf("seal did not commit: %d", wr.Code)
				}
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Errorf("drop seal ACK: %v", err)
					return
				}
				dropped.Store(true)
				_ = conn.Close()
				return
			}
			next.ServeHTTP(w, req)
		})
	})
	cred := enrolled(t, s, "studio")
	data := bytes.Repeat([]byte("seal ack fixture"), 1000)
	l, _ := recoveryClaim(t, r, c, cred, "lost-seal-ack", data)
	lease := ArtifactLease{JobID: l.Job.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256}
	manifest := beginRequest(lease, data)
	ack, err := c.UploadResumableArtifact(ctx, cred.Bearer, manifest, bytes.NewReader(data))
	if !errors.Is(err, ErrUnavailable) || !dropped.Load() || ack.Sealed || ack.Received != int64(len(data)) || seals.Load() != 1 || appends.Load() != 1 {
		t.Fatalf("expected one lost seal ACK: %+v err=%v seals=%d appends=%d", ack, err, seals.Load(), appends.Load())
	}
	var sealed int
	if err = s.db.QueryRowContext(ctx, "SELECT sealed FROM resumable_artifacts WHERE job_id=?", l.Job.ID).Scan(&sealed); err != nil || sealed != 1 {
		t.Fatalf("seal ACK fault did not commit: %d %v", sealed, err)
	}
	proof, err := c.UploadResumableArtifact(ctx, cred.Bearer, manifest, bytes.NewReader(data))
	if err != nil || !proof.Sealed || proof.PrefixProof != ack.PrefixProof || seals.Load() != 2 || appends.Load() != 1 {
		t.Fatalf("explicit seal reconciliation retransmitted bytes or failed: %+v %v", proof, err)
	}
	result, err := json.Marshal(ResumableJobResult{DeviceID: cred.Device.ID, LocalResult: proof, Location: "coordinator_sealed", State: StateSucceeded, PayloadSHA256: l.Job.PayloadSHA256})
	if err != nil {
		t.Fatal(err)
	}
	finish := FinishRequest{JobID: l.Job.ID, Fence: l.Fence, PayloadSHA256: l.Job.PayloadSHA256, State: StateSucceeded, Result: result}
	if _, err = s.db.ExecContext(ctx, "UPDATE resumable_artifact_receipts SET sha256=? WHERE job_id=?", digest([]byte("corrupt")), l.Job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = c.Finish(ctx, cred.Bearer, finish); !errors.Is(err, ErrConflict) {
		t.Fatalf("Finish accepted a corrupt receipt ledger: %v", err)
	}
	if current, e := s.Get(ctx, l.Job.ID); e != nil || current.State != StateLeased || len(current.Result) != 0 {
		t.Fatalf("invalid Finish mutated job: %+v %v", current, e)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE resumable_artifact_receipts SET sha256=? WHERE job_id=?", digest(data), l.Job.ID); err != nil {
		t.Fatal(err)
	}
	if current, e := c.Finish(ctx, cred.Bearer, finish); e != nil || current.State != StateSucceeded {
		t.Fatalf("exact Finish failed: %+v %v", current, e)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE remote_jobs SET result=? WHERE id=?", []byte(`{"fixture":true}`), l.Job.ID); err != nil {
		t.Fatal(err)
	}
	dest := t.TempDir()
	if _, err = r.Publish(ctx, l.Job.Scope, l.Job.ID, dest); !errors.Is(err, ErrConflict) {
		t.Fatalf("publication accepted mismatched terminal result: %v", err)
	}
	if entries, e := os.ReadDir(dest); e != nil || len(entries) != 0 {
		t.Fatalf("rejected publication left output: %v %v", entries, e)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE remote_jobs SET result=? WHERE id=?", result, l.Job.ID); err != nil {
		t.Fatal(err)
	}
	if got, e := r.Publish(ctx, l.Job.Scope, l.Job.ID, dest); e != nil || got != proof {
		t.Fatalf("exact publication failed: %+v %v", got, e)
	}
}
