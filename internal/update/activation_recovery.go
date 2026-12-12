package update

import "context"

// RecoverActivationReceipt explicitly completes a missing activation receipt
// when the already started candidate is independently verified as exact and
// healthy, and the exact old backup remains intact. It never starts, stops,
// reapplies or restores a runtime. A rollback intent takes precedence even
// when the candidate is still healthy. Existing receipts are historical only.
func RecoverActivationReceipt(ctx context.Context, p ActivationPlan, key, confirmation string, ops ActivationRecoveryOps) (ActivationResult, error) {
	if ops == nil || confirmation != "recover-receipt:"+p.ID {
		return ActivationResult{}, ErrInvalid
	}
	return withActivation(ctx, p, key, func(s *activationSession, j *activationJournal) (ActivationResult, error) {
		fail := func(err error) (ActivationResult, error) { return ActivationResult{}, err }
		if j == nil || !j.seen[aStart] || j.seen[aRollback] {
			return fail(ErrReview)
		}
		if j.seen[aCommit] {
			return j.result(), nil
		}
		// withActivation has checked the original signature, reviewed plan,
		// exact journal prefix and roots while holding the workspace lock.
		// Reflush the existing prefix before writing its missing checkpoint.
		if err := j.sync(ctx); err != nil {
			return fail(err)
		}
		if err := s.backupVerified(ctx, ops); err != nil {
			return fail(err)
		}
		if err := s.healthy(ctx, ops, p.Next); err != nil {
			return fail(err)
		}
		if err := s.guard(ctx); err != nil {
			return fail(err)
		}
		if err := j.mark(ctx, aCommit); err != nil {
			return fail(err)
		}
		return j.result(), nil
	})
}
