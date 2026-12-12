package jobs

import (
	"context"
	"database/sql"
	"errors"
)

// ResourceBudgetRestoreKey is a reserved settings key, not a user-editable
// resource preference. The portable backup always writes the unverified state.
// Keep the V1 ledger DDL unchanged; older local V1 ledgers have no marker.
const ResourceBudgetRestoreKey = "resource_budget_restore_v1"
const ResourceBudgetRestoreUnverified = "unverified"
const ResourceBudgetRestoreNewEpoch = "new_epoch"

type budgetRestoreState int

const (
	budgetRestoreLocal budgetRestoreState = iota
	budgetRestoreUnverified
	budgetRestoreNewEpoch
)

func readBudgetRestoreState(ctx context.Context, tx *sql.Tx) (budgetRestoreState, error) {
	var state int
	err := tx.QueryRowContext(ctx, `SELECT CASE value WHEN ? THEN 1 WHEN ? THEN 2 ELSE -1 END FROM settings WHERE key=?`,
		ResourceBudgetRestoreUnverified, ResourceBudgetRestoreNewEpoch, ResourceBudgetRestoreKey).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return budgetRestoreLocal, nil
	}
	if err != nil {
		return budgetRestoreLocal, err
	}
	if state != 1 && state != 2 {
		return budgetRestoreLocal, ErrInvalid
	}
	return budgetRestoreState(state), nil
}

// StartResourceBudgetRestoredEpoch is an explicit trusted cutover, never a
// startup or restore action. The caller must hold the exclusive instance lock,
// prove all relevant payload paths are metered and stop pre-cutover transfers.
// The store additionally checks the paused queue and absence of running jobs.
// Prior charges and unresolved grants are retained; only the start of newly
// provable coverage advances. The missing interval is never deemed covered.
// No caller may use this method as proof of global instrumentation.
func (s *Store) StartResourceBudgetRestoredEpoch(ctx context.Context) error {
	if ctx == nil {
		return ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = fenceStoreWrite(ctx, tx); err != nil {
		return err
	}
	m, err := budgetMetadata(ctx, tx)
	if err != nil {
		return err
	}
	if m.restoreState == budgetRestoreNewEpoch {
		return tx.Commit()
	}
	if m.restoreState != budgetRestoreUnverified {
		return ErrConflict
	}
	var ready int
	if err = tx.QueryRowContext(ctx, `SELECT (SELECT value FROM settings WHERE key='paused')='1'
		AND NOT EXISTS(SELECT 1 FROM jobs WHERE state='running')`).Scan(&ready); err != nil {
		return err
	}
	if ready != 1 {
		return ErrConflict
	}
	var count int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM resource_budget_chunks`).Scan(&count); err != nil {
		return err
	}
	if count != m.count {
		return ErrInvalid
	}
	now, err := budgetClock(ctx, tx, m)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE resource_budget_meta SET coverage_started_ms=?,last_observed_ms=? WHERE id=1`, now.UnixMilli(), now.UnixMilli())
	if err != nil {
		return err
	}
	if err = budgetOneRow(result); err != nil {
		return err
	}
	result, err = tx.ExecContext(ctx, `UPDATE settings SET value=? WHERE key=? AND value=?`, ResourceBudgetRestoreNewEpoch, ResourceBudgetRestoreKey, ResourceBudgetRestoreUnverified)
	if err != nil {
		return err
	}
	if err = budgetOneRow(result); err != nil {
		return err
	}
	return tx.Commit()
}

// Previous attempts may have passed unknown payload. Do not start another
// transfer for the same job even if the current quota has room. Parallel
// chunks in the same live attempt/lease still use the ordinary budget fence.
func rejectPreviousBudgetReservations(ctx context.Context, tx *sql.Tx, jobID string, attempt int, token string) error {
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM resource_budget_chunks
		WHERE job_id=? AND settled_ms IS NULL AND (attempt<>? OR lease_fingerprint<>?))`,
		jobID, attempt, budgetFingerprint([]byte(token))).Scan(&exists); err != nil {
		return err
	}
	if exists != 0 {
		return ErrResourceBudgetUnresolved
	}
	return nil
}

// A fresh hook factory represents a new transfer invocation. Even a still
// live lease cannot be used to construct a replacement transport when an
// earlier invocation has a durable unsettled reservation. Once a factory has
// been issued, its own concurrent chunks use the normal same-lease checks.
func rejectUnsettledBudgetInvocation(ctx context.Context, tx *sql.Tx, jobID string) error {
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM resource_budget_chunks WHERE job_id=? AND settled_ms IS NULL)`, jobID).Scan(&exists); err != nil {
		return err
	}
	if exists != 0 {
		return ErrResourceBudgetUnresolved
	}
	return nil
}
