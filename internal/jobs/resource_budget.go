package jobs

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/resource"
)

var (
	ErrResourceBudgetInactive   = errors.New("resource budget coverage not started")
	ErrResourceBudgetReplay     = errors.New("resource budget operation already recorded; inspect status, do not replay payload")
	ErrResourceBudgetFull       = errors.New("resource budget ledger capacity reached")
	ErrResourceBudgetClock      = errors.New("resource budget clock moved backwards")
	ErrResourceBudgetContinuity = errors.New("restored resource budget continuity is unverified")
	ErrResourceBudgetUnresolved = errors.New("job has unresolved resource budget reservations from a previous transfer")
)

// ResourceBudgetRequest contains trusted handler evidence, not API-client
// supplied usage or timestamps. A fresh operation ID is a lower-case 16-byte
// random hex identifier, persisted by the caller before attempting a chunk.
type ResourceBudgetRequest struct {
	OperationID                              string
	Direction                                resource.Direction
	RequestedBytes                           int64
	Automatic                                bool
	MeteredKnown, Metered                    bool
	LiveKnown, Live                          bool
	ChannelBytesPerSecond, JobBytesPerSecond int64
}

// Only a successful fresh ReserveResourceBudget return with Allowed=true is
// a grant. The caller must cap body I/O and stop before NotAfter, then settle
// measured payload. A grant is not provider-effect authorization.
type ResourceBudgetGrant struct {
	resource.TransferDecision
	OperationID          string
	PolicyFingerprint    string
	ReservedAt, NotAfter time.Time
}

// ResourceBudgetChunk is read-only reconciliation evidence. A nil ActualBytes
// represents unresolved consumption, never zero. It cannot authorize I/O.
type ResourceBudgetChunk struct {
	OperationID, JobID, ChannelID string
	Attempt                       int
	Direction                     resource.Direction
	RequestedBytes, GrantedBytes  int64
	PolicyFingerprint             string
	ReservedAt, NotAfter          time.Time
	SettledAt                     *time.Time
	ActualBytes                   *int64
}

type budgetMeta struct {
	start        sql.NullInt64
	last         int64
	count        int
	restoreState budgetRestoreState
}

func budgetMetadata(ctx context.Context, tx *sql.Tx) (budgetMeta, error) {
	var m budgetMeta
	var version int
	err := tx.QueryRowContext(ctx, "SELECT version,coverage_started_ms,last_observed_ms,row_count FROM resource_budget_meta WHERE id=1").Scan(&version, &m.start, &m.last, &m.count)
	if err != nil {
		return budgetMeta{}, err
	}
	if version != ResourceBudgetSchemaVersion || m.last < 0 || m.count < 0 || m.count > MaxResourceBudgetRows ||
		(m.start.Valid && (m.start.Int64 < 0 || m.start.Int64 > m.last)) || (!m.start.Valid && (m.last != 0 || m.count != 0)) {
		return budgetMeta{}, ErrInvalid
	}
	m.restoreState, err = readBudgetRestoreState(ctx, tx)
	if err != nil || (m.restoreState == budgetRestoreNewEpoch && !m.start.Valid) {
		if err != nil {
			return budgetMeta{}, err
		}
		return budgetMeta{}, ErrInvalid
	}
	return m, nil
}

func budgetClock(ctx context.Context, tx *sql.Tx, m budgetMeta) (time.Time, error) {
	var ms int64
	if err := tx.QueryRowContext(ctx, "SELECT CAST(unixepoch('subsec')*1000 AS INTEGER)").Scan(&ms); err != nil {
		return time.Time{}, err
	}
	if ms < 0 || ms < m.last {
		return time.Time{}, ErrResourceBudgetClock
	}
	return time.UnixMilli(ms).UTC(), nil
}

func budgetHexID(v string) bool {
	if len(v) != 32 {
		return false
	}
	for _, c := range v {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func budgetFingerprint(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func budgetSettings(ctx context.Context, tx *sql.Tx) (resource.Settings, error) {
	v, _, err := readResourceSettings(ctx, tx)
	return v, err
}

// StartResourceBudgetCoverage is an explicit trusted cutover. Only invoke
// after ALL relevant payload paths are instrumented and pre-cutover transfers
// have stopped. It is idempotent and never backdates or resets coverage.
// A partial first calendar period remains incomplete; no historical zeros
// are inferred. No migration or settings save calls this method.
func (s *Store) StartResourceBudgetCoverage(ctx context.Context) error {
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
	if m.restoreState == budgetRestoreUnverified {
		return ErrResourceBudgetContinuity
	}
	now, err := budgetClock(ctx, tx, m)
	if err != nil {
		return err
	}
	if !m.start.Valid {
		var ready int
		if err = tx.QueryRowContext(ctx, `SELECT (SELECT value FROM settings WHERE key='paused')='1'
			AND NOT EXISTS(SELECT 1 FROM jobs WHERE state='running')
			AND NOT EXISTS(SELECT 1 FROM resource_budget_chunks)`).Scan(&ready); err != nil {
			return err
		}
		if ready != 1 {
			return ErrConflict
		}
		if _, err = tx.ExecContext(ctx, "UPDATE resource_budget_meta SET coverage_started_ms=?,last_observed_ms=? WHERE id=1 AND coverage_started_ms IS NULL", now.UnixMilli(), now.UnixMilli()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ReserveResourceBudget serializes the lease, current settings, actual ledger
// usage, and a new reservation. It intentionally rejects every duplicate
// operation ID, even an exact replay after a lost commit response.
func (s *Store) ReserveResourceBudget(ctx context.Context, jobID, token string, req ResourceBudgetRequest) (ResourceBudgetGrant, error) {
	return s.reserveResourceBudget(ctx, jobID, token, req, nil)
}

func (s *Store) reserveResourceBudget(ctx context.Context, jobID, token string, req ResourceBudgetRequest, scope *localTransferBudgetScope) (ResourceBudgetGrant, error) {
	if !budgetHexID(jobID) || !budgetHexID(token) || !budgetHexID(req.OperationID) ||
		(req.Direction != resource.Download && req.Direction != resource.Upload) ||
		req.RequestedBytes < 1 || req.RequestedBytes > resource.MaxTransferChunkBytes ||
		!resource.ValidRate(req.ChannelBytesPerSecond) || !resource.ValidRate(req.JobBytesPerSecond) {
		return ResourceBudgetGrant{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ResourceBudgetGrant{}, err
	}
	defer tx.Rollback()
	j, err := lockRunning(ctx, tx, jobID, token)
	if err != nil {
		return ResourceBudgetGrant{}, err
	}
	if j.CancelRequested {
		return ResourceBudgetGrant{}, ErrCancelRequested
	}
	if j.Attempts < 1 || len(j.ChannelID) > 128 {
		return ResourceBudgetGrant{}, ErrInvalid
	}
	m, err := budgetMetadata(ctx, tx)
	if err != nil {
		return ResourceBudgetGrant{}, err
	}
	if m.restoreState == budgetRestoreUnverified {
		return ResourceBudgetGrant{}, ErrResourceBudgetContinuity
	}
	if !m.start.Valid {
		return ResourceBudgetGrant{}, ErrResourceBudgetInactive
	}
	// Check scope, generation and lease inside the same write transaction
	// as the reservation. Download-only authority cannot acquire quota grants.
	if scope != nil {
		if req.Direction != scope.direction {
			return ResourceBudgetGrant{}, ErrInvalid
		}
		if err = scope.checkIdentity(ctx, tx, j, m, false); err != nil {
			return ResourceBudgetGrant{}, err
		}
	}
	var exists int
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM resource_budget_chunks WHERE operation_id=?)", req.OperationID).Scan(&exists); err != nil {
		return ResourceBudgetGrant{}, err
	}
	if exists != 0 {
		return ResourceBudgetGrant{}, ErrResourceBudgetReplay
	}
	if err = rejectPreviousBudgetReservations(ctx, tx, jobID, j.Attempts, token); err != nil {
		return ResourceBudgetGrant{}, err
	}
	if m.count >= MaxResourceBudgetRows {
		return ResourceBudgetGrant{}, ErrResourceBudgetFull
	}
	var settings resource.Settings
	if scope != nil {
		var current resource.Snapshot
		current, err = readResourceSnapshot(ctx, tx)
		if err != nil {
			return ResourceBudgetGrant{}, err
		}
		if current.DataID != scope.snapshot.DataID {
			return ResourceBudgetGrant{}, ErrConflict
		}
		if current.Revision != scope.snapshot.Revision || current.Settings != scope.snapshot.Settings ||
			(!scope.allowQuota && (current.Settings.Transfer.DailyBytes > 0 || current.Settings.Transfer.MonthlyBytes > 0)) {
			return ResourceBudgetGrant{TransferDecision: resource.TransferDecision{Reason: resource.UsageUnavailable}}, nil
		}
		settings = current.Settings
	} else {
		settings, err = budgetSettings(ctx, tx)
		if err != nil {
			return ResourceBudgetGrant{}, err
		}
	}
	policy, err := settings.CompileTransferPolicy()
	if err != nil {
		return ResourceBudgetGrant{}, err
	}
	now, err := budgetClock(ctx, tx, m)
	if err != nil {
		return ResourceBudgetGrant{}, err
	}
	usage, day, err := budgetUsageAt(ctx, tx, settings, policy, m, now)
	if err != nil {
		return ResourceBudgetGrant{}, err
	}
	decision, err := policy.Plan(ctx, resource.TransferRequest{
		Direction: req.Direction, Now: now, RequestedBytes: req.RequestedBytes,
		Automatic: req.Automatic, MeteredKnown: req.MeteredKnown, Metered: req.Metered,
		LiveKnown: req.LiveKnown, Live: req.Live, ChannelBytesPerSecond: req.ChannelBytesPerSecond,
		JobBytesPerSecond: req.JobBytesPerSecond, Usage: usage.snapshot(settings),
	})
	if err != nil {
		return ResourceBudgetGrant{}, err
	}
	if !decision.Allowed {
		return ResourceBudgetGrant{TransferDecision: decision}, nil
	}
	if decision.GrantBytes < 1 || decision.GrantBytes > req.RequestedBytes {
		return ResourceBudgetGrant{}, ErrInvalid
	}
	var leaseUntil int64
	if err = tx.QueryRowContext(ctx, "SELECT lease_until_ms FROM jobs WHERE id=? AND state='running' AND lease_token=?", jobID, token).Scan(&leaseUntil); err != nil {
		return ResourceBudgetGrant{}, err
	}
	deadline, err := budgetDeadline(now, day, settings, decision.PeriodKeys, time.UnixMilli(leaseUntil).UTC())
	if err != nil {
		return ResourceBudgetGrant{}, err
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		return ResourceBudgetGrant{}, err
	}
	fingerprint := budgetFingerprint(raw)
	// A second DB-clock read and lease check after policy calculation ensures
	// time spent waiting on DB/aggregation cannot grant expired work.
	finalNow, err := budgetClock(ctx, tx, budgetMeta{last: now.UnixMilli()})
	if err != nil {
		return ResourceBudgetGrant{}, err
	}
	if !finalNow.Before(deadline) {
		return ResourceBudgetGrant{}, ErrConflict
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO resource_budget_chunks(operation_id,job_id,channel_id,attempt,lease_fingerprint,
		policy_fingerprint,direction,requested_bytes,granted_bytes,rate,reserved_ms,deadline_ms)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, req.OperationID, jobID, j.ChannelID, j.Attempts, budgetFingerprint([]byte(token)),
		fingerprint, req.Direction, req.RequestedBytes, decision.GrantBytes, decision.BytesPerSecond, now.UnixMilli(), deadline.UnixMilli()); err != nil {
		return ResourceBudgetGrant{}, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE resource_budget_meta SET row_count=row_count+1,last_observed_ms=?
		WHERE id=1 AND row_count=? AND row_count<1000000 AND last_observed_ms<=?
		AND EXISTS(SELECT 1 FROM jobs WHERE id=? AND state='running' AND lease_token=? AND attempts=?
		AND cancel_requested=0 AND lease_until_ms>CAST(unixepoch('subsec')*1000 AS INTEGER))
		AND CAST(unixepoch('subsec')*1000 AS INTEGER) < ?`, finalNow.UnixMilli(), m.count, finalNow.UnixMilli(),
		jobID, token, j.Attempts, deadline.UnixMilli())
	if err != nil {
		return ResourceBudgetGrant{}, err
	}
	if err = budgetOneRow(result); err != nil {
		return ResourceBudgetGrant{}, err
	}
	if err = tx.Commit(); err != nil {
		return ResourceBudgetGrant{}, err
	}
	return ResourceBudgetGrant{TransferDecision: decision, OperationID: req.OperationID, PolicyFingerprint: fingerprint,
		ReservedAt: now, NotAfter: deadline}, nil
}

func budgetOneRow(result sql.Result) error {
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrConflict
	}
	return nil
}

// SettleResourceBudget records exact measured application payload bytes from
// this attempt. Zero is valid only with positive evidence no payload passed.
// An expired/stolen lease, conflicting replay or missing measurement never
// releases any uncertainty. A still-live canceled lease may settle facts.
func (s *Store) SettleResourceBudget(ctx context.Context, jobID, token, operationID string, actualBytes int64) error {
	return s.settleResourceBudget(ctx, jobID, token, operationID, actualBytes, nil)
}

func (s *Store) settleResourceBudget(ctx context.Context, jobID, token, operationID string, actualBytes int64, scope *localTransferBudgetScope) error {
	if !budgetHexID(jobID) || !budgetHexID(token) || !budgetHexID(operationID) || actualBytes < 0 || actualBytes > resource.MaxTransferChunkBytes {
		return ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	j, err := lockRunning(ctx, tx, jobID, token)
	if err != nil {
		return err
	}
	m, err := budgetMetadata(ctx, tx)
	if err != nil {
		return err
	}
	if m.restoreState == budgetRestoreUnverified {
		return ErrResourceBudgetContinuity
	}
	if !m.start.Valid {
		return ErrResourceBudgetInactive
	}
	if scope != nil {
		// A policy edit cannot erase actual bytes already measured by this
		// lease. Identity/epoch must still match, but the revision need not.
		if err = scope.checkIdentity(ctx, tx, j, m, true); err != nil {
			return err
		}
	}
	now, err := budgetClock(ctx, tx, m)
	if err != nil {
		return err
	}
	var attempt int
	var hash string
	var direction resource.Direction
	var grant, reserved int64
	var actual sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT attempt,lease_fingerprint,direction,granted_bytes,reserved_ms,actual_bytes FROM resource_budget_chunks
		WHERE operation_id=? AND job_id=?`, operationID, jobID).Scan(&attempt, &hash, &direction, &grant, &reserved, &actual)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if attempt != j.Attempts || hash != budgetFingerprint([]byte(token)) {
		return ErrLeaseLost
	}
	if scope != nil && direction != scope.direction {
		return ErrInvalid
	}
	if actualBytes > grant || now.UnixMilli() < reserved {
		return ErrInvalid
	}
	if actual.Valid {
		if actual.Int64 != actualBytes {
			return ErrConflict
		}
		return tx.Commit()
	}
	result, err := tx.ExecContext(ctx, `UPDATE resource_budget_chunks SET settled_ms=?,actual_bytes=?
		WHERE operation_id=? AND job_id=? AND attempt=? AND lease_fingerprint=? AND actual_bytes IS NULL
		AND EXISTS(SELECT 1 FROM jobs WHERE id=? AND state='running' AND lease_token=? AND attempts=?
		AND lease_until_ms>CAST(unixepoch('subsec')*1000 AS INTEGER))`, now.UnixMilli(), actualBytes,
		operationID, jobID, attempt, hash, jobID, token, attempt)
	if err != nil {
		return err
	}
	if err = budgetOneRow(result); err != nil {
		return err
	}
	result, err = tx.ExecContext(ctx, "UPDATE resource_budget_meta SET last_observed_ms=? WHERE id=1 AND last_observed_ms<=?", now.UnixMilli(), now.UnixMilli())
	if err != nil {
		return err
	}
	if err = budgetOneRow(result); err != nil {
		return err
	}
	return tx.Commit()
}

// GetResourceBudgetChunk permits read-only inspection after restart or an
// ambiguous SQL response. It never returns a fresh I/O grant or lease token.
func (s *Store) GetResourceBudgetChunk(ctx context.Context, jobID, operationID string) (ResourceBudgetChunk, error) {
	if !budgetHexID(jobID) || !budgetHexID(operationID) {
		return ResourceBudgetChunk{}, ErrInvalid
	}
	var v ResourceBudgetChunk
	var reserved, deadline int64
	var settled, actual sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT operation_id,job_id,channel_id,attempt,direction,requested_bytes,granted_bytes,
		policy_fingerprint,reserved_ms,deadline_ms,settled_ms,actual_bytes FROM resource_budget_chunks WHERE job_id=? AND operation_id=?`, jobID, operationID).
		Scan(&v.OperationID, &v.JobID, &v.ChannelID, &v.Attempt, &v.Direction, &v.RequestedBytes, &v.GrantedBytes,
			&v.PolicyFingerprint, &reserved, &deadline, &settled, &actual)
	if errors.Is(err, sql.ErrNoRows) {
		return ResourceBudgetChunk{}, ErrNotFound
	}
	if err != nil {
		return ResourceBudgetChunk{}, err
	}
	if settled.Valid != actual.Valid {
		return ResourceBudgetChunk{}, fmt.Errorf("invalid resource budget settlement")
	}
	v.ReservedAt, v.NotAfter = time.UnixMilli(reserved).UTC(), time.UnixMilli(deadline).UTC()
	if settled.Valid {
		t := time.UnixMilli(settled.Int64).UTC()
		v.SettledAt = &t
		v.ActualBytes = &actual.Int64
	}
	return v, nil
}
