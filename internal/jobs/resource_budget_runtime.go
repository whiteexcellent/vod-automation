package jobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/resource"
	"github.com/whiteexcellent/vod-automation/internal/transferbudget"
)

const resourceBudgetMigrationMarkerVersion = 1

// ResourceBudgetMigrationMarker is a recovery receipt for the explicit
// pre-migration VACUUM snapshot. Keep the backup until an operator has
// independently verified the post-migration database and its portable backup.
type ResourceBudgetMigrationMarker struct {
	Version      int    `json:"version"`
	UserVersion  int    `json:"user_version"`
	BackupName   string `json:"backup_name"`
	BackupSHA256 string `json:"backup_sha256"`
	CreatedUTC   string `json:"created_utc"`
}

type ResourceBudgetStatus struct {
	SchemaPresent        bool
	SchemaVersion        int
	CoverageStart        *time.Time
	Rows                 int64
	ContinuityUnverified bool
}

func resourceBudgetPolicyConfigured(s resource.Settings) bool {
	t := s.Transfer
	return t.DailyBytes > 0 || t.MonthlyBytes > 0 || t.WindowEnabled || t.BlockMetered || t.LiveBytesPerSecond > 0
}

// ResourceBudgetStatus recognizes only the complete independent V1 schema.
// A partial schema or a row-count mismatch is an integrity failure.
func (s *Store) ResourceBudgetStatus(ctx context.Context) (ResourceBudgetStatus, error) {
	var out ResourceBudgetStatus
	if ctx == nil || ctx.Err() != nil {
		if ctx == nil {
			return out, ErrInvalid
		}
		return out, ctx.Err()
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	out, err = resourceBudgetStatusInSnapshot(ctx, tx)
	if err != nil {
		return ResourceBudgetStatus{}, err
	}
	if err = tx.Commit(); err != nil {
		return ResourceBudgetStatus{}, err
	}
	return out, nil
}

// resourceBudgetStatusInSnapshot reads schema presence, metadata and chunk
// count through one read transaction. The metadata and actual count share one
// SQL statement, so a concurrent writer cannot create a mixed status result.
func resourceBudgetStatusInSnapshot(ctx context.Context, tx *sql.Tx) (ResourceBudgetStatus, error) {
	var out ResourceBudgetStatus
	if ctx == nil || tx == nil {
		return out, ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	var objects int
	err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE
		(type='table' AND name IN ('resource_budget_meta','resource_budget_chunks')) OR
		(type='index' AND name IN ('resource_budget_settled','resource_budget_open'))`).Scan(&objects)
	if err != nil {
		return out, err
	}
	if err = ctx.Err(); err != nil {
		return out, err
	}
	restoreState, err := readBudgetRestoreState(ctx, tx)
	if err != nil {
		return out, err
	}
	if objects == 0 {
		if restoreState != budgetRestoreLocal {
			return out, ErrInvalid
		}
		return out, nil
	}
	if objects != 4 {
		return out, ErrInvalid
	}
	var version int
	var coverage, last sql.NullInt64
	var rows, actual int64
	if err = tx.QueryRowContext(ctx, `SELECT version,coverage_started_ms,last_observed_ms,row_count,
		(SELECT count(*) FROM resource_budget_chunks)
		FROM resource_budget_meta WHERE id=1`).Scan(&version, &coverage, &last, &rows, &actual); err != nil {
		return out, err
	}
	if version != ResourceBudgetSchemaVersion || !last.Valid || last.Int64 < 0 || rows < 0 || rows > MaxResourceBudgetRows || actual != rows ||
		(coverage.Valid && (coverage.Int64 < 0 || coverage.Int64 > last.Int64)) || (!coverage.Valid && (last.Int64 != 0 || rows != 0)) {
		return out, ErrInvalid
	}
	if restoreState == budgetRestoreNewEpoch && !coverage.Valid {
		return out, ErrInvalid
	}
	out = ResourceBudgetStatus{SchemaPresent: true, SchemaVersion: version, Rows: rows, ContinuityUnverified: restoreState == budgetRestoreUnverified}
	if coverage.Valid && !out.ContinuityUnverified {
		v := time.UnixMilli(coverage.Int64).UTC()
		out.CoverageStart = &v
	}
	return out, nil
}

// MigrateResourceBudgetV1WithBackup is an explicit operation. The caller must
// hold the application's exclusive instance lock and pause job dispatch. It
// creates and verifies a raw SQLite snapshot (including committed WAL state),
// persists a recovery marker, then performs the independent V1 migration in
// one transaction. Open never invokes this method.
func (s *Store) MigrateResourceBudgetV1WithBackup(ctx context.Context, dbPath, backupPath, markerPath string) (ResourceBudgetMigrationMarker, error) {
	return s.migrateResourceBudgetV1WithBackup(ctx, dbPath, backupPath, markerPath, MigrateResourceBudgetV1)
}

func (s *Store) migrateResourceBudgetV1WithBackup(ctx context.Context, dbPath, backupPath, markerPath string, apply func(context.Context, *sql.Tx) error) (ResourceBudgetMigrationMarker, error) {
	var zero ResourceBudgetMigrationMarker
	if ctx == nil || apply == nil {
		return zero, ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	dbPath, err := filepath.Abs(dbPath)
	if err != nil {
		return zero, err
	}
	backupPath, err = filepath.Abs(backupPath)
	if err != nil {
		return zero, err
	}
	markerPath, err = filepath.Abs(markerPath)
	if err != nil {
		return zero, err
	}
	parent := filepath.Dir(dbPath)
	if filepath.Clean(filepath.Dir(backupPath)) != filepath.Clean(parent) || filepath.Clean(filepath.Dir(markerPath)) != filepath.Clean(parent) ||
		backupPath == dbPath || markerPath == dbPath || backupPath == markerPath || filepath.Base(backupPath) == "." || filepath.Base(markerPath) == "." {
		return zero, ErrInvalid
	}
	if err = requireRegular(dbPath); err != nil {
		return zero, err
	}
	var openedPath string
	if err = s.db.QueryRowContext(ctx, "SELECT file FROM pragma_database_list WHERE name='main'").Scan(&openedPath); err != nil || openedPath == "" {
		return zero, ErrInvalid
	}
	openedPath, err = filepath.Abs(openedPath)
	if err != nil || !strings.EqualFold(filepath.Clean(openedPath), filepath.Clean(dbPath)) {
		return zero, errors.New("migration database path does not match the opened Store")
	}
	var globalVersion int
	if err = s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&globalVersion); err != nil {
		return zero, err
	}
	if globalVersion != resourceBudgetRequiredUserVersion {
		return zero, fmt.Errorf("resource budget migration requires global schema 5, got %d", globalVersion)
	}
	dataID, err := resourceBudgetMigrationIdentity(ctx, s.db, "")
	if err != nil {
		return zero, err
	}
	status, err := s.ResourceBudgetStatus(ctx)
	if err != nil {
		return zero, err
	}

	var marker ResourceBudgetMigrationMarker
	if _, err = os.Lstat(markerPath); err == nil {
		marker, err = readResourceBudgetMarker(markerPath)
		if err != nil {
			return zero, err
		}
		if marker.BackupName != filepath.Base(backupPath) || marker.UserVersion != globalVersion {
			return zero, errors.New("resource budget recovery marker does not match this database or backup path")
		}
		if err = verifyResourceBudgetBackup(ctx, backupPath, marker, dataID); err != nil {
			return zero, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return zero, err
	} else {
		if status.SchemaPresent {
			return zero, ErrInvalid
		}
		if err = ensureAbsent(backupPath); err != nil {
			return zero, err
		}
		if err = createResourceBudgetBackup(ctx, s.db, backupPath); err != nil {
			return zero, err
		}
		digest, e := hashRegularFile(backupPath)
		if e != nil {
			return zero, e
		}
		marker = ResourceBudgetMigrationMarker{Version: resourceBudgetMigrationMarkerVersion, UserVersion: resourceBudgetRequiredUserVersion,
			BackupName: filepath.Base(backupPath), BackupSHA256: digest, CreatedUTC: time.Now().UTC().Format(time.RFC3339Nano)}
		if err = verifyResourceBudgetBackupContents(ctx, backupPath, marker.UserVersion, dataID); err != nil {
			return zero, err
		}
		if err = writeResourceBudgetMarker(markerPath, marker); err != nil {
			return zero, err
		}
	}

	if err = s.applyVerifiedResourceBudgetMigration(ctx, dataID, apply); err != nil {
		return zero, err
	}
	return marker, nil
}

// Read the source identity and quiescence from a single statement. The final
// check runs under the SQLite write fence, so a claim or unpause cannot slip
// between verification and the schema transaction.
func resourceBudgetMigrationIdentity(ctx context.Context, q resourceQueryer, expectedID string) (string, error) {
	var dataID string
	var paused, idle bool
	err := q.QueryRowContext(ctx, `SELECT value,
		COALESCE((SELECT value FROM settings WHERE key='paused')='1',0),
		NOT EXISTS(SELECT 1 FROM jobs WHERE state='running')
		FROM settings WHERE key='data_id_v1' AND typeof(value)='text'
		AND (SELECT count(*) FROM settings WHERE key COLLATE NOCASE='data_id_v1')=1`).Scan(&dataID, &paused, &idle)
	if err != nil {
		return "", err
	}
	if !budgetHexID(dataID) || (expectedID != "" && dataID != expectedID) {
		return "", ErrConflict
	}
	if !paused {
		return "", errors.New("resource budget migration requires the durable queue to be paused")
	}
	if !idle {
		return "", errors.New("resource budget migration requires no running jobs")
	}
	return dataID, nil
}

func (s *Store) applyVerifiedResourceBudgetMigration(ctx context.Context, dataID string, apply func(context.Context, *sql.Tx) error) error {
	if !budgetHexID(dataID) || apply == nil {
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
	if _, err = resourceBudgetMigrationIdentity(ctx, tx, dataID); err != nil {
		return err
	}
	var globalVersion int
	if err = tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&globalVersion); err != nil {
		return err
	}
	if globalVersion != resourceBudgetRequiredUserVersion {
		return ErrConflict
	}
	// A previous process may have committed DDL and exited before observing
	// it. Reconcile only the same database and a complete schema, without
	// reapplying DDL or touching existing coverage and reservations.
	status, err := resourceBudgetStatusInSnapshot(ctx, tx)
	if err != nil {
		return err
	}
	if status.SchemaPresent {
		return tx.Commit()
	}
	if err = apply(ctx, tx); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	status, err = resourceBudgetStatusInSnapshot(ctx, tx)
	if err != nil {
		return err
	}
	if !status.SchemaPresent || status.SchemaVersion != ResourceBudgetSchemaVersion {
		return ErrInvalid
	}
	return tx.Commit()
}

func requireRegular(path string) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() {
		return ErrInvalid
	}
	return nil
}

func ensureAbsent(path string) error {
	if _, err := os.Lstat(path); err == nil {
		return os.ErrExist
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func createResourceBudgetBackup(ctx context.Context, db *sql.DB, path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if _, err = db.ExecContext(ctx, "VACUUM main INTO ?", filepath.ToSlash(path)); err != nil {
		_ = os.Remove(path)
		return err
	}
	if err = requireRegular(path); err != nil {
		return err
	}
	f, err = os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	err = f.Sync()
	closeErr := f.Close()
	return errors.Join(err, closeErr)
}

func hashRegularFile(path string) (string, error) {
	if err := requireRegular(path); err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.CopyBuffer(h, f, make([]byte, 64<<10)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func writeResourceBudgetMarker(path string, marker ResourceBudgetMigrationMarker) error {
	raw, err := json.Marshal(marker)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(raw)
	syncErr := f.Sync()
	closeErr := f.Close()
	if err = errors.Join(writeErr, syncErr, closeErr); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		return err
	}
	return nil
}

func readResourceBudgetMarker(path string) (ResourceBudgetMigrationMarker, error) {
	var marker ResourceBudgetMigrationMarker
	if err := requireRegular(path); err != nil {
		return marker, err
	}
	f, err := os.Open(path)
	if err != nil {
		return marker, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || len(raw) == 0 || len(raw) > 4096 {
		return marker, ErrInvalid
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&marker) != nil || d.Decode(new(any)) != io.EOF {
		return marker, ErrInvalid
	}
	canonical, err := json.Marshal(marker)
	if err != nil || !bytes.Equal(raw, canonical) || marker.Version != resourceBudgetMigrationMarkerVersion ||
		marker.UserVersion != resourceBudgetRequiredUserVersion || marker.BackupName == "" || filepath.Base(marker.BackupName) != marker.BackupName || len(marker.BackupSHA256) != 64 ||
		strings.ToLower(marker.BackupSHA256) != marker.BackupSHA256 {
		return ResourceBudgetMigrationMarker{}, ErrInvalid
	}
	if b, e := hex.DecodeString(marker.BackupSHA256); e != nil || len(b) != sha256.Size {
		return ResourceBudgetMigrationMarker{}, ErrInvalid
	}
	if _, e := time.Parse(time.RFC3339Nano, marker.CreatedUTC); e != nil {
		return ResourceBudgetMigrationMarker{}, ErrInvalid
	}
	return marker, nil
}

func verifyResourceBudgetBackup(ctx context.Context, path string, marker ResourceBudgetMigrationMarker, expectedID string) error {
	digest, err := hashRegularFile(path)
	if err != nil || digest != marker.BackupSHA256 {
		return errors.New("verified pre-migration backup is missing or changed")
	}
	return verifyResourceBudgetBackupContents(ctx, path, marker.UserVersion, expectedID)
}

func verifyResourceBudgetBackupContents(ctx context.Context, path string, expectedVersion int, expectedID string) error {
	// VACUUM INTO produces a standalone database. Its digest does not cover
	// a companion WAL or journal; refuse those rather than reading unpinned
	// state. Open the verified snapshot without creating or changing files.
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			return errors.New("pre-migration backup has unexpected or inaccessible SQLite sidecar")
		}
	}
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	u := url.URL{Scheme: "file", Path: p, RawQuery: "mode=ro&immutable=1"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var integrity string
	var version int
	if err = db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&integrity); err != nil {
		return err
	}
	if err = db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if integrity != "ok" || version != expectedVersion {
		return errors.New("pre-migration backup no longer verifies")
	}
	if _, err = resourceBudgetMigrationIdentity(ctx, db, expectedID); err != nil {
		return fmt.Errorf("pre-migration backup does not match the paused source database: %w", err)
	}
	var ledgerObjects int
	if err = db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE name IN
		('resource_budget_meta','resource_budget_chunks','resource_budget_settled','resource_budget_open')`).Scan(&ledgerObjects); err != nil {
		return err
	}
	if ledgerObjects != 0 {
		return errors.New("pre-migration backup already contains resource budget schema objects")
	}
	return nil
}

// NewResourceBudgetHooks returns nil for the legacy path when no transfer
// budget policy is configured and coverage is not active. A configured policy
// with a missing migration/coverage state fails closed. The Job is trusted only
// after a live lease check; every reserve/settle repeats the DB lease fence.
func (s *Store) NewResourceBudgetHooks(ctx context.Context, j Job, direction resource.Direction, jobRate int64) (*transferbudget.Hooks, error) {
	if ctx == nil || (direction != resource.Download && direction != resource.Upload) || !resource.ValidRate(jobRate) {
		return nil, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	settings, _, err := readResourceSettings(ctx, tx)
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
	if !status.SchemaPresent || status.CoverageStart == nil {
		if resourceBudgetPolicyConfigured(settings) {
			return nil, ErrResourceBudgetInactive
		}
		return nil, nil
	}
	if j.State != Running || !budgetHexID(j.ID) || !budgetHexID(j.LeaseToken) || j.Attempts < 1 {
		return nil, ErrLeaseLost
	}
	if err = rejectUnsettledBudgetInvocation(ctx, tx, j.ID); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	if err = s.CheckLease(ctx, j.ID, j.LeaseToken); err != nil {
		return nil, err
	}
	return &transferbudget.Hooks{
		Reserve: func(reserveCtx context.Context, request transferbudget.Request) (transferbudget.Grant, error) {
			if request.Direction != direction {
				return transferbudget.Grant{}, ErrInvalid
			}
			g, e := s.ReserveResourceBudget(reserveCtx, j.ID, j.LeaseToken, ResourceBudgetRequest{
				OperationID: request.OperationID, Direction: direction, RequestedBytes: request.Bytes,
				Automatic: true, MeteredKnown: false, LiveKnown: false, JobBytesPerSecond: jobRate,
			})
			if e != nil {
				return transferbudget.Grant{}, e
			}
			return transferbudget.Grant{OperationID: g.OperationID, Allowed: g.Allowed, Bytes: g.GrantBytes,
				BytesPerSecond: g.BytesPerSecond, NotAfter: g.NotAfter}, nil
		},
		Settle: func(settleCtx context.Context, operationID string, actual int64) error {
			return s.SettleResourceBudget(settleCtx, j.ID, j.LeaseToken, operationID, actual)
		},
	}, nil
}
