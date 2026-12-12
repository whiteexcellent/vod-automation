package jobs

import (
	"context"
	"database/sql"

	"github.com/whiteexcellent/vod-automation/internal/resource"
	"github.com/whiteexcellent/vod-automation/internal/transferbudget"
)

// localTransferBudgetScope is an in-memory authority for one invocation of
// an explicitly enabled local transfer. Its identity and policy generation
// come from durable SQLite state, never from API request fields.
type localTransferBudgetScope struct {
	jobID, channelID, kind string
	payloadDigest          string
	attempt                int
	snapshot               resource.Snapshot
	coverageStart          int64
	restoreState           budgetRestoreState
	allowQuota             bool
	direction              resource.Direction
}

func localDownloadKind(kind string) bool {
	return kind == "media_download" || kind == "media_hls_download"
}

func (v localTransferBudgetScope) checkIdentity(ctx context.Context, tx *sql.Tx, j Job, m budgetMeta, settling bool) error {
	if j.ID != v.jobID || j.Kind != v.kind || j.ChannelID != v.channelID || j.Attempts != v.attempt {
		return ErrLeaseLost
	}
	// A changed payload cannot authorize another request. It must not erase
	// already measured bytes belonging to this same live lease and epoch.
	if !settling && v.payloadDigest != budgetFingerprint(j.Payload) {
		return ErrLeaseLost
	}
	if !m.start.Valid || m.start.Int64 != v.coverageStart || m.restoreState != v.restoreState {
		return ErrResourceBudgetContinuity
	}
	var id string
	if err := tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE key='data_id_v1' AND typeof(value)='text'
		AND (SELECT count(*) FROM settings WHERE key COLLATE NOCASE='data_id_v1')=1`).Scan(&id); err != nil {
		return err
	}
	if id != v.snapshot.DataID {
		return ErrConflict
	}
	return nil
}

// NewLocalDownloadBudgetHooks is a deliberately narrower factory than
// NewResourceBudgetHooks. Only a trusted local downloader that has separately
// established opt-in authority may call it. It never migrates/activates the
// ledger, starts coverage or asserts global upload/download enforcement.
// Policy edits, even ABA changes back to identical settings, invalidate new
// reservations from this invocation. Already measured facts can still settle.
func (s *Store) NewLocalDownloadBudgetHooks(ctx context.Context, j Job, jobRate int64) (*transferbudget.Hooks, error) {
	return s.newLocalTransferBudgetHooks(ctx, j, resource.Download, jobRate, false)
}

// NewLocalTransferBudgetHooks is available only to an explicitly opted-in
// local runner. A single authority accounts for video and thumbnail bodies as
// well as direct/HLS downloads. It cannot authorize external transfer agents.
func (s *Store) NewLocalTransferBudgetHooks(ctx context.Context, j Job, direction resource.Direction, jobRate int64) (*transferbudget.Hooks, error) {
	if ctx == nil || !LocalTransferBudgetOptedIn(ctx, j) {
		return nil, ErrResourceBudgetInactive
	}
	return s.newLocalTransferBudgetHooks(ctx, j, direction, jobRate, true)
}

func (s *Store) newLocalTransferBudgetHooks(ctx context.Context, j Job, direction resource.Direction, jobRate int64, allowQuota bool) (*transferbudget.Hooks, error) {
	if ctx == nil || !resource.ValidRate(jobRate) ||
		!(direction == resource.Download && localDownloadKind(j.Kind) || allowQuota && direction == resource.Upload && localUploadKind(j.Kind)) {
		return nil, ErrInvalid
	}
	if j.State != Running || !budgetHexID(j.ID) || !budgetHexID(j.LeaseToken) || j.Attempts < 1 {
		return nil, ErrLeaseLost
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	current, err := lockRunning(ctx, tx, j.ID, j.LeaseToken)
	if err != nil {
		return nil, err
	}
	if current.CancelRequested {
		return nil, ErrCancelRequested
	}
	if current.Kind != j.Kind || current.ChannelID != j.ChannelID || current.Attempts != j.Attempts || budgetFingerprint(current.Payload) != budgetFingerprint(j.Payload) {
		return nil, ErrLeaseLost
	}
	if err = checkRunnerTransferAdmissionTx(ctx, tx, current); err != nil {
		return nil, err
	}
	snapshot, err := readResourceSnapshot(ctx, tx)
	if err != nil {
		return nil, err
	}
	status, err := resourceBudgetStatusInSnapshot(ctx, tx)
	if err != nil {
		return nil, err
	}
	if status.ContinuityUnverified {
		return nil, ErrResourceBudgetContinuity
	}
	if !status.SchemaPresent || status.CoverageStart == nil ||
		(!allowQuota && (snapshot.Settings.Transfer.DailyBytes > 0 || snapshot.Settings.Transfer.MonthlyBytes > 0)) {
		return nil, ErrResourceBudgetInactive
	}
	if status.Rows >= MaxResourceBudgetRows {
		return nil, ErrResourceBudgetFull
	}
	m, err := budgetMetadata(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err = rejectUnsettledBudgetInvocation(ctx, tx, j.ID); err != nil {
		return nil, err
	}
	scope := localTransferBudgetScope{
		jobID: j.ID, channelID: j.ChannelID, kind: j.Kind, attempt: j.Attempts, payloadDigest: budgetFingerprint(j.Payload),
		snapshot: snapshot, coverageStart: m.start.Int64, restoreState: m.restoreState, allowQuota: allowQuota, direction: direction,
	}
	if err = scope.checkIdentity(ctx, tx, current, m, false); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &transferbudget.Hooks{
		Reserve: func(c context.Context, r transferbudget.Request) (transferbudget.Grant, error) {
			if r.Direction != direction {
				return transferbudget.Grant{}, ErrInvalid
			}
			g, err := s.reserveResourceBudget(c, j.ID, j.LeaseToken, ResourceBudgetRequest{
				OperationID: r.OperationID, Direction: direction, RequestedBytes: r.Bytes,
				Automatic: true, MeteredKnown: false, LiveKnown: false, JobBytesPerSecond: jobRate,
			}, &scope)
			if err != nil {
				return transferbudget.Grant{}, err
			}
			return transferbudget.Grant{OperationID: g.OperationID, Allowed: g.Allowed, Bytes: g.GrantBytes,
				BytesPerSecond: g.BytesPerSecond, NotAfter: g.NotAfter}, nil
		},
		Settle: func(c context.Context, op string, actual int64) error {
			return s.settleResourceBudget(c, j.ID, j.LeaseToken, op, actual, &scope)
		},
	}, nil
}
