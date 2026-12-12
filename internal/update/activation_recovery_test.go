package update

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// Expose only the three read-only callbacks. Receipt recovery cannot invoke
// the lifecycle adapter's Stop, Backup, Apply, Restore or Start methods.
type receiptEvidence struct{ ActivationRecoveryOps }

func receiptMutationCounts(ops *activationFixtureOps) []int {
	return []int{ops.calls["stop"], ops.calls["backup"], ops.calls["apply"], ops.calls["restore"], ops.calls["start"]}
}

func assertReceiptNoMutation(t *testing.T, ops *activationFixtureOps, before []int) {
	t.Helper()
	if got := receiptMutationCounts(ops); !reflect.DeepEqual(got, before) {
		t.Fatalf("receipt recovery repeated a lifecycle effect: before %v, after %v", before, got)
	}
}

func pendingReceiptFixture(t *testing.T, fault string) (ActivationPlan, string, *activationFixtureOps) {
	t.Helper()
	p, key, ops := activationFixture(t)
	ops.fail = fault
	if _, err := ActivateOffline(context.Background(), p, key, "activate:"+p.ID, ops); !errors.Is(err, errActivationFixture) {
		t.Fatalf("expected interrupted activation: %v", err)
	}
	ops.fail = ""
	got, err := InspectActivation(context.Background(), p, key)
	assertActivation(t, got, err, ActivationPending)
	return p, key, ops
}

func receiptPath(p ActivationPlan) string {
	return filepath.Join(p.StagingRoot, transactionName(p.Stage), activationDir, aCommit)
}

func assertReceiptAbsent(t *testing.T, p ActivationPlan) {
	t.Helper()
	if _, err := os.Lstat(receiptPath(p)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected activation receipt: %v", err)
	}
}

func TestRecoverActivationReceiptCompletesObservedCandidate(t *testing.T) {
	ctx := context.Background()
	for _, fault := range []string{"start-after", "candidate-health"} {
		t.Run(fault, func(t *testing.T) {
			p, key, ops := pendingReceiptFixture(t, fault)
			before := receiptMutationCounts(ops)
			assertReceiptAbsent(t, p)
			got, err := RecoverActivationReceipt(ctx, p, key, "recover-receipt:"+p.ID, receiptEvidence{ops})
			assertActivation(t, got, err, ActivationCommitted)
			assertReceiptNoMutation(t, ops, before)
			assertActivationIdentity(t, p, ops, p.Next, true)
			assertFile(t, receiptPath(p), activationRecord(p, aCommit))
			assertFile(t, filepath.Join(p.BackupRoot, "core.bin"), fixtureOldBin)
			assertFile(t, filepath.Join(p.BackupRoot, "data.bin"), fixtureOldData)
			got, err = InspectActivation(ctx, p, key)
			assertActivation(t, got, err, ActivationCommitted)
			verified := ops.calls["verify-backup"]
			got, err = RecoverActivationReceipt(ctx, p, key, "recover-receipt:"+p.ID, receiptEvidence{ops})
			assertActivation(t, got, err, ActivationCommitted)
			assertReceiptNoMutation(t, ops, before)
			if ops.calls["verify-backup"] != verified {
				t.Fatal("historical receipt replay re-entered evidence adapter")
			}
			if _, err = ActivateOffline(ctx, p, key, "activate:"+p.ID, ops); !errors.Is(err, ErrReplay) {
				t.Fatalf("forward replay accepted: %v", err)
			}
			got, err = RollbackActivation(ctx, p, key, "rollback:"+p.ID, ops)
			assertActivation(t, got, err, ActivationRolledBack)
			assertActivationIdentity(t, p, ops, p.Old, true)
			if _, err = RecoverActivationReceipt(ctx, p, key, "recover-receipt:"+p.ID, receiptEvidence{ops}); !errors.Is(err, ErrReview) {
				t.Fatalf("receipt replay after rollback accepted: %v", err)
			}
		})
	}
}

func TestRecoverActivationReceiptRejectsUncertainState(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		fault   string
		prepare func(*testing.T, ActivationPlan, *activationFixtureOps)
		want    error
	}{
		{name: "no-start-intent", fault: "apply-partial", want: ErrReview},
		{name: "candidate-stopped", fault: "start-before", want: ErrReview},
		{name: "candidate-unhealthy", fault: "candidate-health", prepare: func(_ *testing.T, _ ActivationPlan, ops *activationFixtureOps) {
			ops.fail = "candidate-health"
		}, want: errActivationFixture},
		{name: "changed-candidate-data", fault: "start-after", prepare: func(t *testing.T, p ActivationPlan, _ *activationFixtureOps) {
			writeFixture(t, filepath.Join(p.DataRoot, "data.bin"), []byte("preserve newer user data"))
		}, want: ErrReview},
		{name: "tampered-backup", fault: "start-after", prepare: func(t *testing.T, p ActivationPlan, _ *activationFixtureOps) {
			writeFixture(t, filepath.Join(p.BackupRoot, "data.bin"), []byte("tampered backup"))
		}, want: ErrIntegrity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, key, ops := pendingReceiptFixture(t, tc.fault)
			if tc.prepare != nil {
				tc.prepare(t, p, ops)
			}
			before := receiptMutationCounts(ops)
			oldData, err := os.ReadFile(filepath.Join(p.DataRoot, "data.bin"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err = RecoverActivationReceipt(ctx, p, key, "recover-receipt:"+p.ID, receiptEvidence{ops}); !errors.Is(err, tc.want) {
				t.Fatalf("want %v, got %v", tc.want, err)
			}
			assertReceiptAbsent(t, p)
			assertReceiptNoMutation(t, ops, before)
			assertFile(t, filepath.Join(p.DataRoot, "data.bin"), oldData)
			got, err := InspectActivation(ctx, p, key)
			assertActivation(t, got, err, ActivationPending)
		})
	}
}

func TestRecoverActivationReceiptRollbackIntentWins(t *testing.T) {
	ctx := context.Background()
	p, key, ops := pendingReceiptFixture(t, "start-after")
	ops.fail = "stop-after"
	if _, err := RollbackActivation(ctx, p, key, "rollback:"+p.ID, ops); !errors.Is(err, errActivationFixture) {
		t.Fatal(err)
	}
	ops.fail = ""
	// Simulate observing the exact healthy candidate again after an interrupted
	// rollback. The journal still fences receipt recovery; do not reverse intent.
	ops.running = true
	before := receiptMutationCounts(ops)
	if _, err := RecoverActivationReceipt(ctx, p, key, "recover-receipt:"+p.ID, receiptEvidence{ops}); !errors.Is(err, ErrReview) {
		t.Fatalf("rollback intent bypassed: %v", err)
	}
	assertReceiptAbsent(t, p)
	assertReceiptNoMutation(t, ops, before)
	got, err := InspectActivation(ctx, p, key)
	assertActivation(t, got, err, ActivationRollbackPending)
}

func TestRecoverActivationReceiptTrustAndCorruptEvidence(t *testing.T) {
	ctx := context.Background()
	p, key, ops := pendingReceiptFixture(t, "start-after")
	before := receiptMutationCounts(ops)
	if _, err := RecoverActivationReceipt(ctx, p, key, "activate:"+p.ID, receiptEvidence{ops}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("wrong confirmation accepted: %v", err)
	}
	wrongKey := filepath.Join(t.TempDir(), "wrong.pub")
	writeFixture(t, wrongKey, make([]byte, 32))
	if _, err := RecoverActivationReceipt(ctx, p, wrongKey, "recover-receipt:"+p.ID, receiptEvidence{ops}); err == nil {
		t.Fatal("wrong trusted key accepted")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := RecoverActivationReceipt(cancelled, p, key, "recover-receipt:"+p.ID, receiptEvidence{ops}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel ignored: %v", err)
	}
	assertReceiptAbsent(t, p)
	writeFixture(t, receiptPath(p), []byte("partial receipt"))
	if _, err := RecoverActivationReceipt(ctx, p, key, "recover-receipt:"+p.ID, receiptEvidence{ops}); !errors.Is(err, ErrReview) {
		t.Fatalf("corrupt receipt replaced: %v", err)
	}
	assertFile(t, receiptPath(p), []byte("partial receipt"))
	assertReceiptNoMutation(t, ops, before)
}
