package diagnostics

import (
	"database/sql"
	_ "modernc.org/sqlite"
	"path/filepath"
	"testing"
)

func TestHistoryRestartRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.db")
	open := func() (*History, *sql.DB) {
		db, e := sql.Open("sqlite", path)
		if e != nil {
			t.Fatal(e)
		}
		db.SetMaxOpenConns(1)
		h, e := OpenHistory(t.Context(), db)
		if e != nil {
			t.Fatal(e)
		}
		return h, db
	}
	h, db := open()
	for i := 0; i <= MaxEvents; i++ {
		if e := h.Record(t.Context(), Core, Started, Correlation{}); e != nil {
			t.Fatal(e)
		}
	}
	db.Close()
	h, db = open()
	defer db.Close()
	l, e := h.Restore(t.Context())
	if e != nil || l.Stats().Retained != MaxEvents || l.sequence != MaxEvents+1 {
		t.Fatal(e)
	}
	if _, e = db.Exec("PRAGMA query_only=ON"); e != nil {
		t.Fatal(e)
	}
	if e = h.Record(t.Context(), Core, Completed, Correlation{}); e != ErrIO {
		t.Fatal(e)
	}
}

func TestHistoryFullDiskAndConcurrentCalls(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h, err := OpenHistory(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 8)
	for i := 0; i < 8; i++ {
		go func() { results <- h.Record(t.Context(), Core, Started, Correlation{}) }()
	}
	for i := 0; i < 8; i++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	// Make the next insert require more pages than the bounded DB permits.
	if _, err = db.Exec("CREATE TABLE filler(b BLOB); CREATE TRIGGER fill AFTER INSERT ON diagnostic_event BEGIN INSERT INTO filler VALUES(zeroblob(1048576)); END;"); err != nil {
		t.Fatal(err)
	}
	if err = h.Record(t.Context(), Core, Completed, Correlation{}); err != ErrIO {
		t.Fatal(err)
	}
	l, err := h.Restore(t.Context())
	if err != nil || l.Stats().Retained != 8 {
		t.Fatal(err)
	}
}
