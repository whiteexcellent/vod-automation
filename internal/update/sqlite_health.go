package update

import (
	"context"
	"database/sql"
)

// VerifySQLiteSnapshot checks a caller-owned read-only connection to a
// quiesced, identity-verified installation or backup. Invoke at activation
// boundaries only. All reads share one transaction and one schema snapshot.
// Version means PRAGMA user_version. A caller with another migration scheme
// must supply its own schema identity verifier.
func VerifySQLiteSnapshot(ctx context.Context, db *sql.DB, version int) error {
	if ctx == nil || db == nil || version < 0 {
		return ErrInvalid
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return sqliteProbeError(ctx)
	}
	defer tx.Rollback()
	var actual int
	if err = tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&actual); err != nil {
		return sqliteProbeError(ctx)
	}
	if actual != version {
		return ErrIntegrity
	}
	rows, err := tx.QueryContext(ctx, "PRAGMA integrity_check(1)")
	if err != nil {
		return sqliteProbeError(ctx)
	}
	defer rows.Close()
	var status string
	if !rows.Next() || rows.Scan(&status) != nil || status != "ok" || rows.Next() || rows.Err() != nil {
		return sqliteProbeError(ctx)
	}
	if err = rows.Close(); err != nil {
		return sqliteProbeError(ctx)
	}
	// SQLite integrity_check deliberately omits foreign-key violations.
	fk, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return sqliteProbeError(ctx)
	}
	defer fk.Close()
	if fk.Next() || fk.Err() != nil {
		return sqliteProbeError(ctx)
	}
	return nil
}
func sqliteProbeError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return ErrIntegrity
}
