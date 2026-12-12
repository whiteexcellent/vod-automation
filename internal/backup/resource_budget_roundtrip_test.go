package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/resource"
)

func seedBudgetSnapshot(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := jobs.MigrateResourceBudgetV1(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(-time.Second).UnixMilli()
	mustExec(t, db, `UPDATE resource_budget_meta SET coverage_started_ms=?,last_observed_ms=?,row_count=2 WHERE id=1`, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli(), now+1)
	for i := range 2 {
		var settled, actual any
		direction := "upload"
		if i == 0 {
			settled, actual, direction = now+1, 73, "download"
		}
		mustExec(t, db, `INSERT INTO resource_budget_chunks(operation_id,job_id,channel_id,attempt,lease_fingerprint,policy_fingerprint,direction,requested_bytes,granted_bytes,rate,reserved_ms,deadline_ms,settled_ms,actual_bytes)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, fmt.Sprintf("%032x", 9001+i), fmt.Sprintf("%032x", 1), secret, 2, fmt.Sprintf("%064x", 123), fmt.Sprintf("%064x", 456), direction, 100, 100, 0, now, now+60000, settled, actual)
	}
}

func TestResourceBudgetLedgerPortableBackupRestore(t *testing.T) {
	ctx := context.Background()
	f := makeFixture(t)
	seedBudgetSnapshot(t, f.db)
	manifest, err := Backup(ctx, f.data, f.archive)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Redactions.ResourceBudgetVersion != 1 || manifest.Redactions.ResourceBudgetChunks != 2 || manifest.Redactions.ResourceBudgetContinuity != jobs.ResourceBudgetRestoreUnverified {
		t.Fatal(manifest.Redactions)
	}
	verified, err := Verify(ctx, f.archive)
	if err != nil || verified.Redactions != manifest.Redactions {
		t.Fatal(verified.Redactions, err)
	}
	dest := filepath.Join(f.root, "restored-budget")
	if _, err := Restore(ctx, f.archive, dest); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dest, "studio.sqlite")
	// The marker and redactions are mandatory, even if manifest and archive
	// hashes were rebuilt. Verification must not accept trusted coverage.
	db, err := openDB(ctx, path, false)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM resource_budget_chunks WHERE channel_id='' AND lease_fingerprint=?`, portableLeaseFingerprint).Scan(&n); err != nil || n != 2 {
		t.Fatal(n, err)
	}
	mustExec(t, db, `UPDATE settings SET value=? WHERE key=?`, jobs.ResourceBudgetRestoreNewEpoch, jobs.ResourceBudgetRestoreKey)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyDB(ctx, path, true, manifest.Redactions); !errors.Is(err, ErrDatabase) {
		t.Fatalf("trusted restore marker accepted: %v", err)
	}
	db, err = openDB(ctx, path, false)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `UPDATE settings SET value=? WHERE key=?`, jobs.ResourceBudgetRestoreUnverified, jobs.ResourceBudgetRestoreKey)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := jobs.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	status, err := store.ResourceBudgetStatus(ctx)
	if err != nil || !status.SchemaPresent || !status.ContinuityUnverified || status.CoverageStart != nil || status.Rows != 2 {
		t.Fatal(status, err)
	}
	usage, err := store.ResourceBudgetUsage(ctx)
	if err != nil || !usage.ContinuityUnverified || usage.Daily.Complete || usage.Monthly.Complete || usage.Daily.ChargeBytes != 173 || usage.Daily.MeasuredDownloadBytes != 73 || usage.Daily.ReservedUploadBytes != 100 {
		t.Fatal(usage, err)
	}
	if hooks, err := store.NewResourceBudgetHooks(ctx, jobs.Job{}, resource.Download, 0); !errors.Is(err, jobs.ErrResourceBudgetContinuity) || hooks != nil {
		t.Fatal(hooks, err)
	}
	if err := store.StartResourceBudgetCoverage(ctx); !errors.Is(err, jobs.ErrResourceBudgetContinuity) {
		t.Fatal(err)
	}
}

func TestResourceBudgetBackupRejectsCountMismatchAndPartialSchema(t *testing.T) {
	ctx := context.Background()
	for _, fault := range []string{"count", "partial"} {
		t.Run(fault, func(t *testing.T) {
			f := makeFixture(t)
			seedBudgetSnapshot(t, f.db)
			if fault == "count" {
				mustExec(t, f.db, `UPDATE resource_budget_meta SET row_count=1`)
			} else {
				mustExec(t, f.db, `DROP INDEX resource_budget_open`)
			}
			if _, err := Backup(ctx, f.data, f.archive); !errors.Is(err, ErrDatabase) {
				t.Fatal(err)
			}
		})
	}
}

func TestResourceBudgetBackupLegacySchemaRoundtrip(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	data := filepath.Join(root, "legacy-data")
	if err := os.Mkdir(data, 0700); err != nil {
		t.Fatal(err)
	}
	legacyQueue(t, filepath.Join(data, "studio.sqlite"), 3)
	archive := filepath.Join(root, "legacy-v3.zip")
	manifest, err := Backup(ctx, data, archive)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Redactions.ResourceBudgetVersion != 0 || manifest.Redactions.ResourceBudgetChunks != 0 || manifest.Redactions.ResourceBudgetContinuity != "" {
		t.Fatal(manifest.Redactions)
	}
	dest := filepath.Join(root, "legacy-restored")
	if _, err := Restore(ctx, archive, dest); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dest, "studio.sqlite")
	db, err := openDB(ctx, path, true)
	if err != nil {
		t.Fatal(err)
	}
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != 3 {
		t.Fatal(version, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := jobs.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	status, err := s.ResourceBudgetStatus(ctx)
	if err != nil || status.SchemaPresent || status.ContinuityUnverified {
		t.Fatal(status, err)
	}
	if _, err := s.MigrateResourceBudgetV1WithBackup(ctx, path, filepath.Join(dest, "before-budget-v1.sqlite"), filepath.Join(dest, "budget-v1.marker.json")); err != nil {
		t.Fatal(err)
	}
	status, err = s.ResourceBudgetStatus(ctx)
	if err != nil || !status.SchemaPresent || status.CoverageStart != nil || status.ContinuityUnverified || status.Rows != 0 {
		t.Fatal(status, err)
	}
}
