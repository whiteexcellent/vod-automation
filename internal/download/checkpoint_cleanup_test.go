package download

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"
)

func TestCommittedCheckpointCleanupRequiresExactLockedProof(t *testing.T) {
	ctx := context.Background()
	data := fixture(9000)
	req := durableRequest(t, int64(len(data)), false)
	partialDirect(t, req, data)
	got, err := resumeDirect(t, req, data, 2048)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := checkpointPaths(req, false)
	checkPresent := func() {
		t.Helper()
		for _, p := range []string{s.part, s.metadata, s.lockPath} {
			if _, e := os.Stat(p); e != nil {
				t.Fatal("evidence removed", e)
			}
		}
	}
	wrong := got
	wrong.SHA256 = digestBytes([]byte("wrong"))
	deny := errors.New("durable success not authorized")
	cleaned, err := CleanupCommittedCheckpoint(ctx, req, false, wrong, func(CheckpointInspection) error {
		t.Fatal("wrong committed identity reached authorization")
		return nil
	})
	if cleaned || !errors.Is(err, ErrCheckpoint) {
		t.Fatalf("wrong expected identity %v %v", cleaned, err)
	}
	checkPresent()
	cleaned, err = CleanupCommittedCheckpoint(ctx, req, false, got, func(proof CheckpointInspection) error {
		if proof.Result != got || proof.State != CheckpointPublished {
			t.Fatal("bad proof", proof)
		}
		// The callback itself runs under the same cross-process job lock.
		if _, e := InspectCheckpoint(ctx, req, false); !errors.Is(e, ErrCheckpoint) {
			t.Fatalf("cleanup authorization not locked: %v", e)
		}
		return deny
	})
	if cleaned || !errors.Is(err, deny) {
		t.Fatalf("denied cleanup %v %v", cleaned, err)
	}
	checkPresent()
	// Simulate a process interruption after unlinking the part, but before
	// unlinking the receipt. The final+receipt must still suffice.
	if err = os.Remove(s.part); err != nil {
		t.Fatal(err)
	}
	cleaned, err = CleanupCommittedCheckpoint(ctx, req, false, got, func(proof CheckpointInspection) error {
		if proof.Result != got {
			t.Fatal("lost receipt")
		}
		return nil
	})
	if err != nil || !cleaned {
		t.Fatalf("partial cleanup recovery %v %v", cleaned, err)
	}
	if _, err = os.Stat(s.metadata); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("receipt retained", err)
	}
	if _, err = os.Stat(s.lockPath); err != nil {
		t.Fatal("lock removed", err)
	}
	cleaned, err = CleanupCommittedCheckpoint(ctx, req, false, got, func(CheckpointInspection) error { t.Fatal("already-cleaned final rehashed"); return nil })
	if err != nil || cleaned {
		t.Fatalf("non-idempotent cleanup %v %v", cleaned, err)
	}
	actual, err := os.ReadFile(req.Destination)
	if err != nil || !bytes.Equal(actual, data) {
		t.Fatal("final changed", err)
	}
}

func TestCommittedCheckpointCleanupRetainsChangedReceiptAndCancellation(t *testing.T) {
	for _, mode := range []string{"receipt changed", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			data := fixture(9000)
			req := durableRequest(t, int64(len(data)), false)
			partialDirect(t, req, data)
			got, err := resumeDirect(t, req, data, 2048)
			if err != nil {
				t.Fatal(err)
			}
			s, _ := checkpointPaths(req, false)
			cleaned, err := CleanupCommittedCheckpoint(ctx, req, false, got, func(CheckpointInspection) error {
				if mode == "canceled" {
					cancel()
					return nil
				}
				b, e := os.ReadFile(s.metadata)
				if e != nil {
					t.Fatal(e)
				}
				return os.WriteFile(s.metadata, append(b, ' '), 0600)
			})
			want := ErrCheckpoint
			if mode == "canceled" {
				want = context.Canceled
			}
			if cleaned || !errors.Is(err, want) {
				t.Fatalf("unsafe cleanup %v %v", cleaned, err)
			}
			for _, p := range []string{s.part, s.metadata, s.lockPath, req.Destination} {
				if _, e := os.Stat(p); e != nil {
					t.Fatal("evidence removed", e)
				}
			}
		})
	}
}
