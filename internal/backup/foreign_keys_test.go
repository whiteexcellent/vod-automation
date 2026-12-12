package backup

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestP0ForeignKeyIntegrityRejectsOrphan(t *testing.T) {
	ctx := context.Background()
	db, err := openDB(ctx, filepath.Join(t.TempDir(), "catalog.sqlite"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExec(t, db, "PRAGMA foreign_keys=OFF")
	mustExec(t, db, "CREATE TABLE parent(id TEXT PRIMARY KEY)")
	mustExec(t, db, "CREATE TABLE child(id TEXT PRIMARY KEY, parent_id TEXT REFERENCES parent(id))")
	mustExec(t, db, "INSERT INTO parent VALUES('parent')")
	mustExec(t, db, "INSERT INTO child VALUES('valid','parent')")
	if err = checkIntegrity(ctx, db, "main"); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "INSERT INTO child VALUES('orphan','missing')")
	var ordinary string
	if err = db.QueryRow("PRAGMA integrity_check(1)").Scan(&ordinary); err != nil || ordinary != "ok" {
		t.Fatalf("fixture should pass structural integrity: %q %v", ordinary, err)
	}
	if err = checkIntegrity(ctx, db, "main"); !errors.Is(err, ErrDatabase) {
		t.Fatalf("orphan accepted: %v", err)
	}
}
