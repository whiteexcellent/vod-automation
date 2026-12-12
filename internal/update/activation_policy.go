package update

import (
	"context"
	"errors"
	"math"
)

// Healthy must return ErrCandidateUnhealthy only for a completed negative
// health probe. A timeout, lost process, or unknown observation is ambiguous.
var ErrCandidateUnhealthy = errors.New("candidate failed health check")

// ActivationSpaceOps supplies a conservative measured upper bound for all
// additional install, DB migration, backup and temporary bytes combined.
type ActivationSpaceOps interface {
	ActivationOps
	AdditionalBytes(context.Context, ActivationPlan) (uint64, error)
}
type monitoredActivation struct {
	ActivationSpaceOps
	candidate ActivationIdentity
	failed    bool
}

func (a *monitoredActivation) Healthy(ctx context.Context, p ActivationPlan, id ActivationIdentity) error {
	err := a.ActivationSpaceOps.Healthy(ctx, p, id)
	if id == a.candidate && err == ErrCandidateUnhealthy {
		a.failed = true
	}
	return err
}

func (a *monitoredActivation) Compatible(ctx context.Context, p ActivationPlan) error {
	if err := a.ActivationSpaceOps.Compatible(ctx, p); err != nil {
		return err
	}
	required, err := a.AdditionalBytes(ctx, p)
	if err != nil {
		return err
	}
	if required == 0 || required > math.MaxUint64-uint64(OfflineReserveBytes) {
		return ErrSpace
	}
	for _, path := range []string{p.InstallRoot, p.DataRoot, p.BackupRoot, p.StagingRoot} {
		root, err := safeDir(path)
		if err != nil {
			return err
		}
		available, err := offlineFreeBytes(root)
		root.Close()
		if err != nil || available < required+uint64(OfflineReserveBytes) {
			return ErrSpace
		}
	}
	return ctx.Err()
}

// ActivateWithHealthRollback requires separate explicit authorization of both
// transitions. Returns the rollback receipt and the candidate health error
// when rollback succeeds. There is no retry after interruption.
func ActivateWithHealthRollback(ctx context.Context, p ActivationPlan, key, activate, rollback string, ops ActivationSpaceOps) (ActivationResult, error) {
	if ops == nil || rollback != "rollback:"+p.ID {
		return ActivationResult{}, ErrInvalid
	}
	monitor := &monitoredActivation{ActivationSpaceOps: ops, candidate: p.Next}
	result, err := ActivateOffline(ctx, p, key, activate, monitor)
	if err != ErrCandidateUnhealthy || !monitor.failed || ctx.Err() != nil {
		return result, err
	}
	result, rollbackErr := RollbackActivation(ctx, p, key, rollback, ops)
	return result, errors.Join(err, rollbackErr)
}
