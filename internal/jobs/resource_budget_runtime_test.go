package jobs

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/resource"
)

func TestRuntimeMigrationBackupMarkerRollbackAndRecovery(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "studio.sqlite")
	backupPath := filepath.Join(dir, "before-resource-budget-v1.sqlite")
	markerPath := filepath.Join(dir, "resource-budget-v1.marker.json")
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	status, err := s.ResourceBudgetStatus(ctx)
	if err != nil || status.SchemaPresent {
		t.Fatalf("unexpected pre-migration status %+v %v", status, err)
	}
	_, err = s.migrateResourceBudgetV1WithBackup(ctx, dbPath, backupPath, markerPath, func(c context.Context, tx *sql.Tx) error {
		if e := MigrateResourceBudgetV1(c, tx); e != nil {
			return e
		}
		return errors.New("simulated process interruption before commit")
	})
	if err == nil {
		t.Fatal("expected interrupted transaction")
	}
	marker, err := readResourceBudgetMarker(markerPath)
	if err != nil || marker.Version != 1 {
		t.Fatalf("recovery marker %+v %v", marker, err)
	}
	status, err = s.ResourceBudgetStatus(ctx)
	if err != nil || status.SchemaPresent {
		t.Fatalf("DDL survived rollback %+v %v", status, err)
	}
	if _, err = os.Stat(markerPath); err != nil {
		t.Fatal("recovery marker missing", err)
	}
	backup, err := sql.Open("sqlite", filepath.ToSlash(backupPath))
	if err != nil {
		t.Fatal(err)
	}
	var integrity string
	var userVersion int
	var schemaVersion int
	if err = backup.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil {
		t.Fatal(err)
	}
	if err = backup.QueryRow("PRAGMA user_version").Scan(&userVersion); err != nil {
		t.Fatal(err)
	}
	if err = backup.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name='resource_budget_meta'").Scan(&schemaVersion); err != nil {
		t.Fatal(err)
	}
	backup.Close()
	if integrity != "ok" || userVersion != 5 || schemaVersion != 0 {
		t.Fatalf("snapshot not pre-migration: integrity=%s user_version=%d ledger=%d", integrity, userVersion, schemaVersion)
	}
	marker, err = s.MigrateResourceBudgetV1WithBackup(ctx, dbPath, backupPath, markerPath)
	if err != nil {
		t.Fatal(err)
	}
	status, err = s.ResourceBudgetStatus(ctx)
	if err != nil || !status.SchemaPresent || status.SchemaVersion != 1 || status.CoverageStart != nil || status.Rows != 0 {
		t.Fatalf("migration status %+v %v", status, err)
	}
	markerAgain, err := s.MigrateResourceBudgetV1WithBackup(ctx, dbPath, backupPath, markerPath)
	if err != nil || markerAgain != marker {
		t.Fatalf("committed migration did not reconcile idempotently %+v %+v %v", marker, markerAgain, err)
	}
	if got, err := hashRegularFile(backupPath); err != nil || got != marker.BackupSHA256 {
		t.Fatalf("backup digest changed %s %v", got, err)
	}
}

func TestRuntimeHooksRequirePolicyCoverageAndLiveLease(t *testing.T) {
	ctx := context.Background()
	s, _ := budgetTestStore(t)
	created, fresh, err := s.Create(ctx, Request{Kind: "synthetic_transfer", Key: "runtime-budget"})
	if err != nil || !fresh {
		t.Fatal(fresh, err)
	}
	job, err := s.Claim(ctx, time.Minute)
	if err != nil || job.ID != created.ID {
		t.Fatal(job, err)
	}
	if hooks, e := s.NewResourceBudgetHooks(ctx, job, resource.Download, 0); e != nil || hooks != nil {
		t.Fatalf("default legacy path changed: %v %v", hooks, e)
	}
	settings := resource.Default()
	settings.Transfer.DailyBytes = 1 << 20
	if err = s.SetResources(ctx, settings); err != nil {
		t.Fatal(err)
	}
	if hooks, e := s.NewResourceBudgetHooks(ctx, job, resource.Download, 0); !errors.Is(e, ErrResourceBudgetInactive) || hooks != nil {
		t.Fatalf("configured quota did not fail closed: %v %v", hooks, e)
	}
	if err = s.Finish(ctx, job.ID, job.LeaseToken, Succeeded, nil, ""); err != nil {
		t.Fatal(err)
	}
	if err = s.SetResources(ctx, resource.Default()); err != nil {
		t.Fatal(err)
	}
	budgetTestStart(t, s)
	job = budgetTestClaim(t, s, "runtime-budget-covered")
	hooks, err := s.NewResourceBudgetHooks(ctx, job, resource.Download, 0)
	if err != nil || hooks == nil {
		t.Fatalf("covered lease did not receive hooks %v %v", hooks, err)
	}
	reservation, err := hooks.Begin(ctx, resource.Download, 256)
	if err != nil {
		t.Fatal(err)
	}
	if err = reservation.Wait(128, 0); err != nil {
		t.Fatal(err)
	}
	if err = reservation.Finish(128); err != nil {
		t.Fatal(err)
	}
	chunk, err := s.GetResourceBudgetChunk(ctx, job.ID, reservation.Grant.OperationID)
	if err != nil || chunk.ActualBytes == nil || *chunk.ActualBytes != 128 || chunk.Attempt != job.Attempts {
		t.Fatalf("settled operation %+v %v", chunk, err)
	}
	if err = s.SettleResourceBudget(ctx, job.ID, job.LeaseToken, reservation.Grant.OperationID, 128); err != nil {
		t.Fatalf("same-value settlement replay: %v", err)
	}
	if err = s.SettleResourceBudget(ctx, job.ID, job.LeaseToken, reservation.Grant.OperationID, 127); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflicting settlement replay: %v", err)
	}
	job.LeaseToken = "00000000000000000000000000000000"
	if hooks, e := s.NewResourceBudgetHooks(ctx, job, resource.Upload, 0); !errors.Is(e, ErrLeaseLost) || hooks != nil {
		t.Fatalf("stale lease enabled hooks: %v %v", hooks, e)
	}
}

func TestRuntimeLegacyNoPolicyKeepsNilHooksWithoutAutoMigration(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "legacy.sqlite")
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	created, fresh, err := s.Create(ctx, Request{Kind: "media_download", Key: "legacy-no-budget"})
	if err != nil || !fresh {
		t.Fatal(fresh, err)
	}
	job, err := s.Claim(ctx, time.Minute)
	if err != nil || job.ID != created.ID {
		t.Fatal(job, err)
	}
	hooks, err := s.NewResourceBudgetHooks(ctx, job, resource.Download, 0)
	if err != nil || hooks != nil {
		t.Fatalf("default legacy path changed: hooks=%v err=%v", hooks, err)
	}
	status, err := s.ResourceBudgetStatus(ctx)
	if err != nil || status.SchemaPresent {
		t.Fatalf("legacy call auto-migrated ledger: %+v %v", status, err)
	}
	if _, err = os.Stat(filepath.Join(dir, "before-resource-budget-v1.sqlite")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy call created migration backup: %v", err)
	}
}

func TestRuntimeConfiguredPolicyWithoutSchemaFailsClosedWithoutAutoMigration(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, filepath.Join(dir, "configured-legacy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	settings := resource.Default()
	settings.Transfer.DailyBytes = 4096
	if err = s.SetResources(ctx, settings); err != nil {
		t.Fatal(err)
	}
	created, fresh, err := s.Create(ctx, Request{Kind: "synthetic_transfer", Key: "configured-without-ledger"})
	if err != nil || !fresh {
		t.Fatal(fresh, err)
	}
	job, err := s.Claim(ctx, time.Minute)
	if err != nil || job.ID != created.ID {
		t.Fatal(job, err)
	}
	if hooks, e := s.NewResourceBudgetHooks(ctx, job, resource.Download, 0); !errors.Is(e, ErrResourceBudgetInactive) || hooks != nil {
		t.Fatalf("configured policy escaped missing-ledger denial: hooks=%v err=%v", hooks, e)
	}
	status, err := s.ResourceBudgetStatus(ctx)
	if err != nil || status.SchemaPresent {
		t.Fatalf("configured policy auto-migrated the ledger: %+v %v", status, err)
	}
}

func TestRuntimeHooksSettleMeasuredPayloadAfterCancellation(t *testing.T) {
	ctx := context.Background()
	s, _ := budgetTestStore(t)
	budgetTestStart(t, s)
	job := budgetTestClaim(t, s, "runtime-budget-cancel")
	hooks, err := s.NewResourceBudgetHooks(ctx, job, resource.Upload, 0)
	if err != nil || hooks == nil {
		t.Fatal(hooks, err)
	}
	reservation, err := hooks.Begin(ctx, resource.Upload, 512)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Cancel(ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err = reservation.Finish(73); err != nil {
		t.Fatalf("settlement lost after cancellation: %v", err)
	}
	chunk, err := s.GetResourceBudgetChunk(ctx, job.ID, reservation.Grant.OperationID)
	if err != nil || chunk.ActualBytes == nil || *chunk.ActualBytes != 73 {
		t.Fatalf("canceled payload not settled %+v %v", chunk, err)
	}
	if _, err = hooks.Begin(canceled, resource.Upload, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled context reserved new payload: %v", err)
	}
	usage, err := s.ResourceBudgetUsage(ctx)
	if err != nil || usage.Daily.MeasuredUploadBytes != 73 {
		t.Fatalf("canceled usage %+v %v", usage, err)
	}
}

func TestRuntimeMigrationRequiresVerifiedPreexistingBackupWhenMarkerExists(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "studio.sqlite")
	backupPath := filepath.Join(dir, "before.sqlite")
	markerPath := filepath.Join(dir, "marker.json")
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err = s.MigrateResourceBudgetV1WithBackup(ctx, dbPath, backupPath, markerPath); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(backupPath, []byte("tampered"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = s.MigrateResourceBudgetV1WithBackup(ctx, dbPath, backupPath, markerPath); err == nil {
		t.Fatal("tampered backup was accepted")
	}
	status, err := s.ResourceBudgetStatus(ctx)
	if err != nil || !status.SchemaPresent {
		t.Fatalf("existing migration state was mutated %+v %v", status, err)
	}
}

func TestRuntimeMigrationRejectsUnpausedQueueBeforeCreatingBackup(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "studio.sqlite")
	backupPath := filepath.Join(dir, "before.sqlite")
	markerPath := filepath.Join(dir, "marker.json")
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.MigrateResourceBudgetV1WithBackup(ctx, dbPath, backupPath, markerPath); err == nil {
		t.Fatal("unpaused queue accepted migration")
	}
	for _, path := range []string{backupPath, markerPath} {
		if _, err = os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("migration wrote artifact before pause: %s (%v)", path, err)
		}
	}
	status, err := s.ResourceBudgetStatus(ctx)
	if err != nil || status.SchemaPresent {
		t.Fatalf("unpaused attempt changed schema %+v %v", status, err)
	}
}

func TestRuntimeMigrationRejectsForeignRecoveryBackup(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	firstPath := filepath.Join(dir, "first.sqlite")
	secondPath := filepath.Join(dir, "second.sqlite")
	backupPath := filepath.Join(dir, "before.sqlite")
	markerPath := filepath.Join(dir, "marker.json")
	first, err := Open(ctx, firstPath)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := Open(ctx, secondPath)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	for _, s := range []*Store{first, second} {
		if err = s.SetPaused(ctx, true); err != nil {
			t.Fatal(err)
		}
	}
	firstID, err := resourceBudgetMigrationIdentity(ctx, first.db, "")
	if err != nil {
		t.Fatal(err)
	}
	secondID, err := resourceBudgetMigrationIdentity(ctx, second.db, "")
	if err != nil || firstID == secondID {
		t.Fatalf("fixture database identities not distinct: %v", err)
	}
	// Leave a valid pre-migration backup and receipt after a rolled-back DDL.
	_, err = first.migrateResourceBudgetV1WithBackup(ctx, firstPath, backupPath, markerPath, func(c context.Context, tx *sql.Tx) error {
		if e := MigrateResourceBudgetV1(c, tx); e != nil {
			return e
		}
		return errors.New("simulated interruption")
	})
	if err == nil {
		t.Fatal("expected interruption")
	}
	marker, err := readResourceBudgetMarker(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = second.MigrateResourceBudgetV1WithBackup(ctx, secondPath, backupPath, markerPath); !errors.Is(err, ErrConflict) {
		t.Fatalf("foreign backup must not authorize migration: %v", err)
	}
	status, err := second.ResourceBudgetStatus(ctx)
	if err != nil || status.SchemaPresent {
		t.Fatalf("foreign database was changed: %+v %v", status, err)
	}
	// Rejection preserves the original receipt and its legitimate recovery.
	if got, err := first.MigrateResourceBudgetV1WithBackup(ctx, firstPath, backupPath, markerPath); err != nil || got != marker {
		t.Fatalf("legitimate recovery rejected or receipt changed: %+v %v", got, err)
	}
	if got, err := hashRegularFile(backupPath); err != nil || got != marker.BackupSHA256 {
		t.Fatalf("original backup changed: %s %v", got, err)
	}
}

func TestRuntimeMigrationWriteFenceRechecksSource(t *testing.T) {
	for _, scenario := range []string{"unpaused", "running", "replaced_identity", "ambiguous_identity", "schema_changed"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			dbPath := filepath.Join(t.TempDir(), "studio.sqlite")
			s, err := Open(ctx, dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			other, err := Open(ctx, dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			if err = s.SetPaused(ctx, true); err != nil {
				t.Fatal(err)
			}
			dataID, err := resourceBudgetMigrationIdentity(ctx, s.db, "")
			if err != nil {
				t.Fatal(err)
			}
			// Simulate a competing committed change after the preflight and
			// before the write transaction begins.
			switch scenario {
			case "unpaused":
				err = other.SetPaused(ctx, false)
			case "running":
				if err = other.SetPaused(ctx, false); err != nil {
					t.Fatal(err)
				}
				if _, _, err = other.Create(ctx, Request{Kind: "synthetic_transfer", Key: "migration-race"}); err != nil {
					t.Fatal(err)
				}
				if _, err = other.Claim(ctx, time.Minute); err != nil {
					t.Fatal(err)
				}
				err = other.SetPaused(ctx, true)
			case "replaced_identity":
				replacement := strings.Repeat("a", 32)
				if replacement == dataID {
					replacement = strings.Repeat("b", 32)
				}
				_, err = other.db.ExecContext(ctx, "UPDATE settings SET value=? WHERE key='data_id_v1'", replacement)
			case "ambiguous_identity":
				_, err = other.db.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES('DATA_ID_V1',?)", dataID)
			case "schema_changed":
				_, err = other.db.ExecContext(ctx, "PRAGMA user_version=4")
			}
			if err != nil {
				t.Fatal(err)
			}
			called := false
			err = s.applyVerifiedResourceBudgetMigration(ctx, dataID, func(c context.Context, tx *sql.Tx) error {
				called = true
				return MigrateResourceBudgetV1(c, tx)
			})
			if err == nil || called {
				t.Fatalf("stale preflight authorized DDL: called=%t err=%v", called, err)
			}
			status, err := s.ResourceBudgetStatus(ctx)
			if err != nil || status.SchemaPresent {
				t.Fatalf("rejected attempt changed schema: %+v %v", status, err)
			}
		})
	}
}

func TestRuntimeMigrationRejectsUnpinnedBackupSidecars(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "studio.sqlite")
	backupPath := filepath.Join(dir, "before.sqlite")
	markerPath := filepath.Join(dir, "marker.json")
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	marker, err := s.MigrateResourceBudgetV1WithBackup(ctx, dbPath, backupPath, markerPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		path := backupPath + suffix
		if err = os.WriteFile(path, []byte("not pinned by receipt"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err = s.MigrateResourceBudgetV1WithBackup(ctx, dbPath, backupPath, markerPath); err == nil {
			t.Fatalf("accepted unpinned SQLite sidecar %s", suffix)
		}
		if err = os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := s.MigrateResourceBudgetV1WithBackup(ctx, dbPath, backupPath, markerPath); err != nil || got != marker {
		t.Fatalf("clean recovery no longer idempotent: %+v %v", got, err)
	}
}

func TestRuntimeMigrationRejectsRunningJobsEvenWhenPaused(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "studio.sqlite")
	backupPath := filepath.Join(dir, "before.sqlite")
	markerPath := filepath.Join(dir, "marker.json")
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	created, fresh, err := s.Create(ctx, Request{Kind: "synthetic_transfer", Key: "still-running"})
	if err != nil || !fresh {
		t.Fatal(fresh, err)
	}
	job, err := s.Claim(ctx, time.Minute)
	if err != nil || job.ID != created.ID {
		t.Fatal(job, err)
	}
	if err = s.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err = s.MigrateResourceBudgetV1WithBackup(ctx, dbPath, backupPath, markerPath); err == nil {
		t.Fatal("migration accepted a running job")
	}
	for _, path := range []string{backupPath, markerPath} {
		if _, err = os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("migration wrote artifact while a job was running: %s (%v)", path, err)
		}
	}
}

func TestRuntimeResourceBudgetStatusUsesOneSnapshot(t *testing.T) {
	ctx := context.Background()
	s, path := budgetTestStore(t)
	budgetTestStart(t, s)
	other, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	// Pin a read snapshot before the second Store commits a new chunk and its
	// matching metadata. The status reader must see both old values or both new
	// values, never metadata from one commit and a row count from another.
	reader, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Rollback()
	var schemaObjects int
	if err = reader.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&schemaObjects); err != nil {
		t.Fatal(err)
	}
	if schemaObjects < 4 {
		t.Fatalf("read snapshot did not include the ledger schema: %d objects", schemaObjects)
	}

	write, err := other.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(time.Second).UnixMilli()
	_, err = write.ExecContext(ctx, `INSERT INTO resource_budget_chunks(operation_id,job_id,channel_id,attempt,lease_fingerprint,policy_fingerprint,
		direction,requested_bytes,granted_bytes,rate,reserved_ms,deadline_ms)
		VALUES(?,?,?,1,?,?, 'download',1,1,0,?,?)`, strings.Repeat("a", 32), strings.Repeat("b", 32), "",
		strings.Repeat("c", 64), strings.Repeat("d", 64), now, now+60_000)
	if err != nil {
		write.Rollback()
		t.Fatal(err)
	}
	if _, err = write.ExecContext(ctx, "UPDATE resource_budget_meta SET row_count=1,last_observed_ms=? WHERE id=1", now); err != nil {
		write.Rollback()
		t.Fatal(err)
	}
	if err = write.Commit(); err != nil {
		t.Fatal(err)
	}

	old, err := resourceBudgetStatusInSnapshot(ctx, reader)
	if err != nil || !old.SchemaPresent || old.Rows != 0 || old.CoverageStart == nil {
		t.Fatalf("pinned snapshot was mixed: %+v %v", old, err)
	}
	if err = reader.Commit(); err != nil {
		t.Fatal(err)
	}
	current, err := s.ResourceBudgetStatus(ctx)
	if err != nil || !current.SchemaPresent || current.Rows != 1 || current.CoverageStart == nil {
		t.Fatalf("new snapshot missed committed ledger row: %+v %v", current, err)
	}
}

func TestRuntimeResourceBudgetStatusRejectsPartialSchemaAndCountMismatch(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	partial, err := Open(ctx, filepath.Join(dir, "partial.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer partial.Close()
	if _, err = partial.db.ExecContext(ctx, "CREATE TABLE resource_budget_meta(id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	if _, err = partial.ResourceBudgetStatus(ctx); !errors.Is(err, ErrInvalid) {
		t.Fatalf("partial schema accepted: %v", err)
	}

	s, _ := budgetTestStore(t)
	if _, err = s.db.ExecContext(ctx, "UPDATE resource_budget_meta SET row_count=1 WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ResourceBudgetStatus(ctx); !errors.Is(err, ErrInvalid) {
		t.Fatalf("metadata/count mismatch accepted: %v", err)
	}
}

func TestRuntimeMigrationPreservesExistingCoverageAndGlobalSchemaVersion(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "studio.sqlite")
	backupPath := filepath.Join(dir, "before.sqlite")
	markerPath := filepath.Join(dir, "marker.json")
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err = s.MigrateResourceBudgetV1WithBackup(ctx, dbPath, backupPath, markerPath); err != nil {
		t.Fatal(err)
	}
	var globalVersion int
	if err = s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&globalVersion); err != nil || globalVersion != resourceBudgetRequiredUserVersion {
		t.Fatalf("ledger migration changed application schema version: %d %v", globalVersion, err)
	}
	if err = s.StartResourceBudgetCoverage(ctx); err != nil {
		t.Fatal(err)
	}
	if err = s.SetPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
	job := budgetTestClaim(t, s, "coverage-preserved")
	grant := budgetTestReserve(t, s, job, budgetTestReq(991, resource.Download, 64))
	budgetTestSettle(t, s, job, grant, 32)
	if err = s.Finish(ctx, job.ID, job.LeaseToken, Succeeded, nil, ""); err != nil {
		t.Fatal(err)
	}
	if err = s.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err = s.StartResourceBudgetCoverage(ctx); err != nil {
		t.Fatalf("idempotent coverage start with retained ledger rows: %v", err)
	}
	before, err := s.ResourceBudgetStatus(ctx)
	if err != nil || !before.SchemaPresent || before.CoverageStart == nil || before.Rows != 1 {
		t.Fatalf("pre-reconcile coverage status %+v %v", before, err)
	}
	if _, err = s.MigrateResourceBudgetV1WithBackup(ctx, dbPath, backupPath, markerPath); err != nil {
		t.Fatal(err)
	}
	after, err := s.ResourceBudgetStatus(ctx)
	if err != nil || !after.SchemaPresent || after.CoverageStart == nil || !after.CoverageStart.Equal(*before.CoverageStart) || after.Rows != before.Rows {
		t.Fatalf("migration reset existing coverage or count: before=%+v after=%+v err=%v", before, after, err)
	}
}

func TestMigrateResourceBudgetV1RejectsOtherApplicationSchemaVersions(t *testing.T) {
	ctx := context.Background()
	s, _ := budgetTestStore(t)
	if _, err := s.db.ExecContext(ctx, "DROP INDEX resource_budget_settled"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "DROP INDEX resource_budget_open"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "DROP TABLE resource_budget_chunks"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "DROP TABLE resource_budget_meta"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "PRAGMA user_version=4"); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = MigrateResourceBudgetV1(ctx, tx); err == nil {
		t.Fatal("schema-5 sub-schema migration accepted application schema 4")
	}
	_ = tx.Rollback()
}
