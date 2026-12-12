package jobs

import (
	"context"
	"database/sql"
	"fmt"
)

// ResourceBudgetSchemaVersion is the ledger's independent sub-schema version.
// V1 is an opt-in extension of application schema 5: it does not advance
// PRAGMA user_version because it adds no base jobs schema contract. Keep the
// application schema at 5 and migrate this ledger only through an explicit,
// paused, backed-up operation. A future incompatible base-schema change must
// define a new compatibility contract instead of silently reusing this one.
const ResourceBudgetSchemaVersion = 1
const MaxResourceBudgetRows = 1_000_000

const resourceBudgetRequiredUserVersion = 5

// MigrateResourceBudgetV1 is a low-level DDL helper, deliberately not called
// by Open. Production migration must use MigrateResourceBudgetV1WithBackup,
// which checks pause/quiescence and creates the verified snapshot/marker first.
// This helper neither activates coverage nor changes PRAGMA user_version;
// transaction rollback remains the caller's responsibility.
func MigrateResourceBudgetV1(ctx context.Context, tx *sql.Tx) error {
	if tx == nil {
		return ErrInvalid
	}
	var globalVersion int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&globalVersion); err != nil {
		return err
	}
	if globalVersion != resourceBudgetRequiredUserVersion {
		return fmt.Errorf("resource budget V1 requires application schema %d, got %d", resourceBudgetRequiredUserVersion, globalVersion)
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema
		WHERE (type='table' AND name IN ('resource_budget_meta','resource_budget_chunks'))
		OR (type='index' AND name IN ('resource_budget_settled','resource_budget_open'))`).Scan(&n); err != nil {
		return err
	}
	if n == 4 {
		var version int
		if err := tx.QueryRowContext(ctx, "SELECT version FROM resource_budget_meta WHERE id=1").Scan(&version); err != nil {
			return err
		}
		if version != ResourceBudgetSchemaVersion {
			return fmt.Errorf("unsupported resource budget schema %d", version)
		}
		return nil
	}
	if n != 0 {
		return fmt.Errorf("incomplete resource budget schema")
	}
	for _, q := range []string{
		`CREATE TABLE resource_budget_meta (
			id INTEGER PRIMARY KEY CHECK(id=1),
			version INTEGER NOT NULL CHECK(version=1),
			coverage_started_ms INTEGER CHECK(coverage_started_ms>=0),
			last_observed_ms INTEGER NOT NULL DEFAULT 0 CHECK(last_observed_ms>=0),
			row_count INTEGER NOT NULL DEFAULT 0 CHECK(row_count BETWEEN 0 AND 1000000),
			CHECK(coverage_started_ms IS NULL OR coverage_started_ms<=last_observed_ms)
		) STRICT`,
		`INSERT INTO resource_budget_meta(id,version) VALUES(1,1)`,
		`CREATE TABLE resource_budget_chunks (
			operation_id TEXT PRIMARY KEY CHECK(length(operation_id)=32 AND operation_id NOT GLOB '*[^0-9a-f]*'),
			job_id TEXT NOT NULL CHECK(length(job_id)=32 AND job_id NOT GLOB '*[^0-9a-f]*'),
			channel_id TEXT NOT NULL CHECK(length(channel_id)<=128),
			attempt INTEGER NOT NULL CHECK(attempt>0),
			lease_fingerprint TEXT NOT NULL CHECK(length(lease_fingerprint)=64 AND lease_fingerprint NOT GLOB '*[^0-9a-f]*'),
			policy_fingerprint TEXT NOT NULL CHECK(length(policy_fingerprint)=64 AND policy_fingerprint NOT GLOB '*[^0-9a-f]*'),
			direction TEXT NOT NULL CHECK(direction IN ('download','upload')),
			requested_bytes INTEGER NOT NULL CHECK(requested_bytes BETWEEN 1 AND 8388608),
			granted_bytes INTEGER NOT NULL CHECK(granted_bytes BETWEEN 1 AND requested_bytes),
			rate INTEGER NOT NULL CHECK(rate=0 OR rate BETWEEN 65536 AND 1073741824),
			reserved_ms INTEGER NOT NULL CHECK(reserved_ms>=0),
			deadline_ms INTEGER NOT NULL CHECK(deadline_ms>reserved_ms),
			settled_ms INTEGER,
			actual_bytes INTEGER,
			CHECK((settled_ms IS NULL AND actual_bytes IS NULL) OR
				(settled_ms IS NOT NULL AND actual_bytes IS NOT NULL AND settled_ms>=reserved_ms
				AND actual_bytes BETWEEN 0 AND granted_bytes))
		) STRICT`,
		`CREATE INDEX resource_budget_settled ON resource_budget_chunks(settled_ms,reserved_ms) WHERE settled_ms IS NOT NULL`,
		`CREATE INDEX resource_budget_open ON resource_budget_chunks(reserved_ms) WHERE settled_ms IS NULL`,
	} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return nil
}
