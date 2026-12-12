package backup

import (
	"context"
	"database/sql"
	"errors"
)

func checkForeignKeys(ctx context.Context, db *sql.DB, schema string) error {
	if schema != "main" && schema != "original" {
		return ErrDatabase
	}
	var table, parent string
	var rowid sql.NullInt64
	var fk int
	err := db.QueryRowContext(ctx, "PRAGMA "+schema+".foreign_key_check").Scan(&table, &rowid, &parent, &fk)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return ErrDatabase
}
