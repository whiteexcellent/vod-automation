package jobs

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobschema"
	"github.com/whiteexcellent/vod-automation/internal/resource"
)

var ErrResourceAdmissionChanged = errors.New("transfer policy or local admission authority changed; review required")

const (
	localDownloadKindsSQL = "kind IN ('media_download','media_hls_download')"
	localUploadKindsSQL   = "kind IN ('youtube_upload','youtube_thumbnail')"
	resourceWaitPrefix    = "Waiting for transfer policy: "
	resourceWaitDownload  = resourceWaitPrefix + "local download accounting is unavailable or policy denies admission."
	resourceWaitUpload    = resourceWaitPrefix + "local YouTube accounting is unavailable or policy denies admission."
)

func localUploadKind(kind string) bool {
	return kind == "youtube_upload" || kind == "youtube_thumbnail"
}

type runnerResourcePolicy struct {
	snapshot                       resource.Snapshot
	downloadAllowed, uploadAllowed bool
	localBudget                    bool
	fullLocal                      bool
}

// This is a dispatch check, not a quota grant or global coverage assertion.
// Read only the bounded metadata here; the scoped hook factory verifies the
// complete ledger (including row count) before opening an accounted body.
func runnerResourcePolicyInTx(ctx context.Context, tx *sql.Tx, optIn, fullLocal, recheck bool) (runnerResourcePolicy, error) {
	var p runnerResourcePolicy
	p.fullLocal = fullLocal
	var err error
	p.snapshot, err = readResourceSnapshot(ctx, tx)
	if err != nil {
		return p, err
	}
	var objects int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE
		(type='table' AND name IN ('resource_budget_meta','resource_budget_chunks')) OR
		(type='index' AND name IN ('resource_budget_settled','resource_budget_open'))`).Scan(&objects); err != nil {
		return p, err
	}
	restoreState, err := readBudgetRestoreState(ctx, tx)
	if err != nil {
		if errors.Is(err, ErrInvalid) {
			return p, nil
		}
		return p, err
	}
	if restoreState == budgetRestoreUnverified || (objects != 0 && objects != 4) {
		return p, nil
	}
	active := false
	var m budgetMeta
	if objects == 4 {
		m, err = budgetMetadata(ctx, tx)
		if err != nil {
			if errors.Is(err, ErrInvalid) || errors.Is(err, sql.ErrNoRows) {
				return p, nil
			}
			return p, err
		}
		active = m.start.Valid
		if !active {
			// Inactive metadata promises an empty ledger. An existence
			// probe is sufficient here and avoids scanning historical rows.
			var anyChunks bool
			if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM resource_budget_chunks)").Scan(&anyChunks); err != nil {
				return p, err
			}
			if anyChunks {
				return p, nil
			}
		}
	}
	if objects == 0 && restoreState != budgetRestoreLocal {
		return p, nil
	}
	configured := resourceBudgetPolicyConfigured(p.snapshot.Settings)
	if !active && !configured {
		// Explicit scope opt-in never falls back to an unmetered download.
		p.downloadAllowed = !optIn && !fullLocal
		p.uploadAllowed = !fullLocal
		return p, nil
	}
	// No other local payload path has established the shared accounting
	// contract. Never turn a local-only capability into a global quota.
	t := p.snapshot.Settings.Transfer
	if (!optIn && !fullLocal) || !active || (!recheck && m.count >= MaxResourceBudgetRows) || (!fullLocal && (t.DailyBytes > 0 || t.MonthlyBytes > 0)) {
		return p, nil
	}
	now, err := budgetClock(ctx, tx, m)
	if errors.Is(err, ErrResourceBudgetClock) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	checkSettings := p.snapshot.Settings
	if recheck && fullLocal {
		// The pending request may already own the last available quota bytes.
		// Check only non-quota constraints here; each new payload reservation
		// independently checks authoritative ledger usage.
		checkSettings.Transfer.DailyBytes = 0
		checkSettings.Transfer.MonthlyBytes = 0
	}
	policy, err := checkSettings.CompileTransferPolicy()
	if err != nil {
		return p, err
	}
	var usage resource.UsageSnapshot
	if fullLocal && !recheck && (t.DailyBytes > 0 || t.MonthlyBytes > 0) {
		v, _, e := budgetUsageAt(ctx, tx, p.snapshot.Settings, policy, m, now)
		if e != nil {
			return p, e
		}
		usage = v.snapshot(p.snapshot.Settings)
	}
	plan := func(direction resource.Direction) (bool, error) {
		decision, e := policy.Plan(ctx, resource.TransferRequest{
			Direction: direction, Now: now, Automatic: true, Usage: usage,
			// Host metering and live-channel facts are unverified.
		})
		return decision.Allowed, e
	}
	p.downloadAllowed, err = plan(resource.Download)
	if err != nil {
		return p, err
	}
	if fullLocal {
		p.uploadAllowed, err = plan(resource.Upload)
		if err != nil {
			return p, err
		}
	}
	p.localBudget = p.downloadAllowed || p.uploadAllowed
	return p, nil
}

func (p runnerResourcePolicy) eligibleSQL() string {
	filter := ""
	if !p.downloadAllowed {
		filter += " AND NOT (" + localDownloadKindsSQL + ")"
	}
	if !p.uploadAllowed {
		filter += " AND NOT (" + localUploadKindsSQL + ")"
	}
	return filter
}

// Keep existing retry diagnostics below the current wait line. Remove only
// the line owned by this admission check when the job becomes eligible.
const withoutResourceWaitSQL = `CASE WHEN substr(error,1,length('Waiting for transfer policy: '))='Waiting for transfer policy: '
	THEN CASE WHEN instr(error,char(10))>0 THEN substr(error,instr(error,char(10))+1) ELSE '' END
	ELSE error END`

func markResourceWait(ctx context.Context, tx *sql.Tx, kindFilter, message string) error {
	// At most sixteen durable diagnostics per blocked class per dispatch
	// iteration. No attempts, leases, dependencies or retry dates change.
	_, err := tx.ExecContext(ctx, `UPDATE jobs SET
		error=? || CASE WHEN (`+withoutResourceWaitSQL+`)<>''
			THEN char(10)||(`+withoutResourceWaitSQL+`) ELSE '' END,
		updated_ms=MAX(updated_ms+1,CAST(unixepoch('subsec')*1000 AS INTEGER))
		WHERE id IN (SELECT id FROM jobs WHERE state='queued' AND `+kindFilter+`
		AND cancel_requested=0 AND NOT `+dependencyUnreadySQL+` AND NOT `+channelPausedSQL+`
		AND `+jobschema.RetryEligibility+`<=unixepoch('subsec')*1000
		AND (error<>? AND substr(error,1,length(?)+1)<>?||char(10))
		ORDER BY priority DESC,`+jobschema.RetryEligibility+`,created_ms,id LIMIT 16)`, message, message, message, message)
	return err
}

type runnerTransferAdmission struct {
	snapshot                      resource.Snapshot
	jobID, token, kind, channelID string
	payloadDigest                 string
	attempt                       int
	optIn, fullLocal, localBudget bool
}

type runnerTransferAdmissionKey struct{}

func (p runnerResourcePolicy) admission(j Job, optIn bool) *runnerTransferAdmission {
	if !localDownloadKind(j.Kind) && !localUploadKind(j.Kind) {
		return nil
	}
	return &runnerTransferAdmission{snapshot: p.snapshot, jobID: j.ID, token: j.LeaseToken,
		kind: j.Kind, channelID: j.ChannelID, attempt: j.Attempts, optIn: optIn, payloadDigest: budgetFingerprint(j.Payload),
		fullLocal: p.fullLocal, localBudget: p.localBudget && (localDownloadKind(j.Kind) || p.fullLocal && localUploadKind(j.Kind))}
}

func (a *runnerTransferAdmission) matches(j Job) bool {
	return a != nil && a.jobID == j.ID && a.token == j.LeaseToken &&
		a.kind == j.Kind && a.channelID == j.ChannelID && a.attempt == j.Attempts && a.payloadDigest == budgetFingerprint(j.Payload)
}

// LocalDownloadBudgetOptedIn reports the exact Runner admission, never an
// HTTP-client flag, saved preference, or migration marker alone.
func LocalDownloadBudgetOptedIn(ctx context.Context, j Job) bool {
	a, _ := ctx.Value(runnerTransferAdmissionKey{}).(*runnerTransferAdmission)
	return a.matches(j) && a.localBudget && localDownloadKind(j.Kind)
}

// LocalTransferBudgetOptedIn requires the exact full-local Runner admission.
// A legacy download-only opt-in cannot authorize YouTube or shared quotas.
func LocalTransferBudgetOptedIn(ctx context.Context, j Job) bool {
	a, _ := ctx.Value(runnerTransferAdmissionKey{}).(*runnerTransferAdmission)
	return a.matches(j) && a.fullLocal && a.localBudget
}

// claimForRunner serializes policy admission, wait diagnostics and the
// ordinary single-running-job claim across independent SQLite connections.
// The existing low-level Claim remains available for trusted local fixtures.
func (s *Store) claimForRunner(ctx context.Context, lease time.Duration, optIn bool, fullLocalOptIn ...bool) (Job, *runnerTransferAdmission, error) {
	if lease < time.Second {
		return Job{}, nil, ErrInvalid
	}
	token, err := randomID()
	if err != nil {
		return Job{}, nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Job{}, nil, err
	}
	defer tx.Rollback()
	if err = fenceStoreWrite(ctx, tx); err != nil {
		return Job{}, nil, err
	}
	var ready bool
	if err = tx.QueryRowContext(ctx, `SELECT (SELECT value FROM settings WHERE key='paused')='0'
		AND NOT EXISTS(SELECT 1 FROM jobs WHERE state='running')`).Scan(&ready); err != nil {
		return Job{}, nil, err
	}
	if !ready {
		return Job{}, nil, ErrNotFound
	}
	fullLocal := len(fullLocalOptIn) == 1 && fullLocalOptIn[0]
	p, err := runnerResourcePolicyInTx(ctx, tx, optIn, fullLocal, false)
	if err != nil {
		return Job{}, nil, err
	}
	if !p.downloadAllowed {
		if err = markResourceWait(ctx, tx, localDownloadKindsSQL, resourceWaitDownload); err != nil {
			return Job{}, nil, err
		}
	}
	if !p.uploadAllowed {
		if err = markResourceWait(ctx, tx, localUploadKindsSQL, resourceWaitUpload); err != nil {
			return Job{}, nil, err
		}
	}
	filter := p.eligibleSQL()
	next := nextDueJobBase + filter + nextDueJobOrder
	j, err := scanJob(tx.QueryRowContext(ctx, `UPDATE jobs SET state='running',attempts=attempts+1,lease_token=?,
		lease_until_ms=CAST(unixepoch('subsec')*1000 AS INTEGER)+?,updated_ms=CAST(unixepoch('subsec')*1000 AS INTEGER),
		error=`+withoutResourceWaitSQL+`
		WHERE id=coalesce(`+next+`,`+next+`,`+next+`)
		AND state='queued' AND cancel_requested=0 AND NOT `+dependencyUnreadySQL+` AND NOT `+channelPausedSQL+
		filter+` AND NOT EXISTS(SELECT 1 FROM jobs WHERE state='running')
		AND (SELECT value FROM settings WHERE key='paused')='0'
		RETURNING `+columns, token, lease.Milliseconds(), 1, 0, -1))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Job{}, nil, err
	}
	if commitErr := tx.Commit(); commitErr != nil {
		return Job{}, nil, commitErr
	}
	if err != nil {
		return Job{}, nil, err
	}
	return j, p.admission(j, optIn), nil
}

func checkRunnerTransferAdmissionTx(ctx context.Context, tx *sql.Tx, j Job) error {
	a, _ := ctx.Value(runnerTransferAdmissionKey{}).(*runnerTransferAdmission)
	if a == nil {
		return nil
	}
	if !a.matches(j) {
		return ErrLeaseLost
	}
	p, err := runnerResourcePolicyInTx(ctx, tx, a.optIn, a.fullLocal, true)
	if err != nil {
		return err
	}
	if p.snapshot != a.snapshot ||
		(localDownloadKind(j.Kind) && (!p.downloadAllowed || p.localBudget != a.localBudget)) ||
		(localUploadKind(j.Kind) && (!p.uploadAllowed || (p.fullLocal && p.localBudget) != a.localBudget)) {
		return ErrResourceAdmissionChanged
	}
	return nil
}

// CheckRunnerTransferAdmission revalidates a claimed transfer at its next
// request boundary. A handler invoked by an explicitly trusted non-Runner
// caller keeps its existing lease/opt-in contract.
func (s *Store) CheckRunnerTransferAdmission(ctx context.Context, j Job) error {
	a, _ := ctx.Value(runnerTransferAdmissionKey{}).(*runnerTransferAdmission)
	if a == nil {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := lockRunning(ctx, tx, j.ID, j.LeaseToken)
	if err != nil {
		return err
	}
	if current.CancelRequested {
		return ErrCancelRequested
	}
	if err = checkRunnerTransferAdmissionTx(ctx, tx, current); err != nil {
		return err
	}
	return tx.Commit()
}

// CheckUnaccountedTransfer rejects a payload path outside the local ledger
// (for example a separately leased remote worker) whenever the installation
// has active coverage, configured advanced transfer policy, or inconsistent
// ledger metadata. This is a read-only request-boundary gate, not a lease or
// grant: startup must exclude unaccounted remote roles during a cutover.
func (s *Store) CheckUnaccountedTransfer(ctx context.Context) error {
	if s == nil || ctx == nil {
		return ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	p, err := runnerResourcePolicyInTx(ctx, tx, false, false, false)
	if err != nil {
		return err
	}
	if !p.downloadAllowed || !p.uploadAllowed {
		return ErrResourceBudgetInactive
	}
	return tx.Commit()
}
