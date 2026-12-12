package update

import (
	"context"
	"errors"
	"testing"
)

type failedCandidate struct{ *activationFixtureOps }

func (f failedCandidate) Healthy(ctx context.Context, p ActivationPlan, id ActivationIdentity) error {
	if id == p.Next {
		return ErrCandidateUnhealthy
	}
	return f.activationFixtureOps.Healthy(ctx, p, id)
}
func TestConfirmedCandidateFailureRollback(t *testing.T) {
	p, key, ops := activationFixture(t)
	result, err := ActivateWithHealthRollback(t.Context(), p, key, "activate:"+p.ID, "rollback:"+p.ID, failedCandidate{ops})
	if !errors.Is(err, ErrCandidateUnhealthy) {
		t.Fatal(err)
	}
	assertActivation(t, result, nil, ActivationRolledBack)
	assertActivationIdentity(t, p, ops, p.Old, true)
}

func (f failedCandidate) AdditionalBytes(context.Context, ActivationPlan) (uint64, error) {
	return 4096, nil
}

type insufficientSpace struct{ failedCandidate }

func (insufficientSpace) AdditionalBytes(context.Context, ActivationPlan) (uint64, error) {
	return 1 << 62, nil
}
func TestActivationPreflightPreservesOriginal(t *testing.T) {
	p, key, ops := activationFixture(t)
	_, err := ActivateWithHealthRollback(t.Context(), p, key, "activate:"+p.ID, "rollback:"+p.ID, insufficientSpace{failedCandidate{ops}})
	if !errors.Is(err, ErrSpace) || ops.calls["stop"] != 0 {
		t.Fatal(err, ops.calls)
	}
	got, err := InspectActivation(t.Context(), p, key)
	assertActivation(t, got, err, ActivationAbsent)
}

type inconclusiveHealth struct{ failedCandidate }

func (f inconclusiveHealth) Healthy(ctx context.Context, p ActivationPlan, id ActivationIdentity) error {
	if id == p.Next {
		return context.DeadlineExceeded
	}
	return f.activationFixtureOps.Healthy(ctx, p, id)
}
func TestAmbiguousHealthNeverStartsRollback(t *testing.T) {
	p, key, ops := activationFixture(t)
	_, err := ActivateWithHealthRollback(t.Context(), p, key, "activate:"+p.ID, "rollback:"+p.ID, inconclusiveHealth{failedCandidate{ops}})
	if !errors.Is(err, context.DeadlineExceeded) || ops.calls["restore"] != 0 {
		t.Fatal(err, ops.calls)
	}
	result, err := InspectActivation(t.Context(), p, key)
	assertActivation(t, result, err, ActivationPending)
}
