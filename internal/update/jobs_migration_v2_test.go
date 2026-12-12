package update

import (
	"errors"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/jobschema"
	"path/filepath"
	"testing"
)

func TestV2ProductMigrationRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	id := createJobsSlot(t, path)
	db := openSlotsDB(t, path)
	for _, q := range []string{"DROP TABLE job_dependencies", "DROP TABLE kick_channel_tracking", "DROP INDEX jobs_dispatch", "DROP INDEX jobs_channel_history", "ALTER TABLE jobs DROP COLUMN channel_id", "ALTER TABLE jobs DROP COLUMN retry_not_before_ms", jobschema.DispatchIndex, "PRAGMA user_version=4", "INSERT INTO settings(key,value) VALUES('v2_fixture','keep')"} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	_, err := CaptureJobsSnapshot(t.Context(), db, dir, id, 4)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("CREATE TABLE kick_channel_tracking(collision INTEGER)"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if s, err := jobs.Open(t.Context(), path); err == nil {
		s.Close()
		t.Fatal("expected migration failure")
	}
	db = openSlotsDB(t, path)
	if err := VerifySQLiteSnapshot(t.Context(), db, 4); err != nil {
		t.Fatal(err)
	}
	var n int
	if err = db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name='job_dependencies'").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	db.Close()
	// Boot an independent copy of the saved v4 DB through the normal v5 entry.
	restore := filepath.Join(t.TempDir(), "restored.sqlite")
	if err := fixtureCopyNew(filepath.Join(dir, "original.sqlite"), restore); err != nil {
		t.Fatal(err)
	}
	s, err := jobs.Open(t.Context(), restore)
	if err != nil {
		t.Fatal(err)
	}
	actual, err := s.DataID(t.Context())
	if err != nil || actual != id {
		t.Fatal(actual, err)
	}
	s.Close()
	db = openSlotsDB(t, restore)
	defer db.Close()
	if err = VerifySQLiteSnapshot(t.Context(), db, 5); err != nil {
		t.Fatal(err)
	}
	var value string
	if err = db.QueryRow("SELECT value FROM settings WHERE key='v2_fixture'").Scan(&value); err != nil || value != "keep" {
		t.Fatal(value, err)
	}
}
func TestV2ForeignKeyHealth(t *testing.T) {
	db := openSlotsDB(t, filepath.Join(t.TempDir(), "invalid.sqlite"))
	defer db.Close()
	_, err := db.Exec("PRAGMA foreign_keys=OFF;CREATE TABLE parent(id INTEGER PRIMARY KEY);CREATE TABLE child(p REFERENCES parent(id));INSERT INTO child VALUES(1)")
	if err != nil {
		t.Fatal(err)
	}
	if err = VerifySQLiteSnapshot(t.Context(), db, 0); !errors.Is(err, ErrIntegrity) {
		t.Fatal(err)
	}
}
