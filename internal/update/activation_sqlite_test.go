package update

import (
	"database/sql"
	"errors"
	_ "modernc.org/sqlite"
	"os"
	"path/filepath"
	"testing"
)

// Only closed checkpointed synthetic DBs are copied. An active WAL backup
// requires a coordinated online backup or a verified quiesce in the adapter.
func TestRollbackRetainsSQLiteUserData(t *testing.T) {
	p, key, ops := activationFixture(t)
	path := filepath.Join(p.DataRoot, "data.bin")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	exec := func(file, sqlText string) {
		db, err := sql.Open("sqlite", file)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err = db.Exec(sqlText); err != nil {
			t.Fatal(err)
		}
	}
	exec(path, "CREATE TABLE items(id INTEGER PRIMARY KEY, title TEXT); INSERT INTO items VALUES(1,'synthetic title'); PRAGMA user_version=1")
	next := filepath.Join(t.TempDir(), "migrated.db")
	if err := fixtureCopyNew(path, next); err != nil {
		t.Fatal(err)
	}
	exec(next, "ALTER TABLE items ADD COLUMN visible INTEGER DEFAULT 1; PRAGMA user_version=2")
	oldBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ops.nextData, err = os.ReadFile(next)
	if err != nil {
		t.Fatal(err)
	}
	p.Old.DataSHA256 = shaHex(oldBytes)
	p.Next.DataSHA256 = shaHex(ops.nextData)
	p, err = BindActivation(p)
	if err != nil {
		t.Fatal(err)
	}
	result, err := ActivateWithHealthRollback(t.Context(), p, key, "activate:"+p.ID, "rollback:"+p.ID, failedCandidate{ops})
	if !errors.Is(err, ErrCandidateUnhealthy) || result.State != ActivationRolledBack {
		t.Fatal(result, err)
	}
	assertFile(t, path, oldBytes)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := VerifySQLiteSnapshot(t.Context(), db, 1); err != nil {
		t.Fatal(err)
	}
	if err := VerifySQLiteSnapshot(t.Context(), db, 2); !errors.Is(err, ErrIntegrity) {
		t.Fatal(err)
	}
	for query, want := range map[string]string{"PRAGMA integrity_check": "ok", "PRAGMA user_version": "1", "SELECT title FROM items WHERE id=1": "synthetic title"} {
		var got string
		if err = db.QueryRow(query).Scan(&got); err != nil || got != want {
			t.Fatal(query, got, err)
		}
	}
}
