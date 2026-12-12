// Package dbscaletest provides opt-in synthetic SQLite test instrumentation.
// It is imported only by scale tests, never by the application.
package dbscaletest

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

const Batch = 250
const MiB int64 = 1 << 20

// Config requires exact tier selection. Large tiers also require an explicit
// per-database scratch budget and acknowledgement. No tests use app data.
func Config(t *testing.T, variable string, smoke int, tiers ...int) (int, int64) {
	t.Helper()
	value := os.Getenv(variable)
	if value == "" {
		t.Skip("opt-in: set " + variable)
	}
	n, err := strconv.Atoi(value)
	valid := n == smoke
	for _, tier := range tiers {
		valid = valid || n == tier
	}
	if err != nil || !valid {
		t.Fatalf("unsupported %s=%q (smoke=%d tiers=%v)", variable, value, smoke, tiers)
	}
	budget := int64(32) * MiB
	if n > smoke {
		if os.Getenv("VOD_DB_SCALE_LARGE") != "1" {
			t.Fatal("larger tiers require coordinated VOD_DB_SCALE_LARGE=1")
		}
		raw, err := strconv.ParseInt(os.Getenv("VOD_DB_SCALE_BUDGET_MIB"), 10, 32)
		if err != nil || raw < 32 || raw > 8192 {
			t.Fatal("large tier requires explicit VOD_DB_SCALE_BUDGET_MIB=32..8192")
		}
		budget = raw * MiB
	}
	return n, budget
}

type Meter struct {
	Path                                                     string
	Budget                                                   int64
	peakDB, peakWAL, peakTotal, peakHeap, peakGoSys, peakRSS uint64
	rssAvailable                                             bool
	baselineHeap, baselineRSS                                uint64
}

// Limit the main database to half the scratch budget. Small transactions and
// a truncate checkpoint after every fixture batch bound WAL accumulation.
// Measure named SQLite files at batch/page boundaries; transient temp files
// and OS allocation overhead are not covered by this logical-byte meter.
func NewMeter(t *testing.T, ctx context.Context, db *sql.DB, path string, budget int64) *Meter {
	t.Helper()
	m := &Meter{Path: path, Budget: budget}
	var pageSize, actual int64
	Must(t, db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize))
	maxPages := budget / 2 / pageSize
	Must(t, db.QueryRowContext(ctx, fmt.Sprintf("PRAGMA max_page_count=%d", maxPages)).Scan(&actual))
	if actual != maxPages {
		t.Fatalf("max_page_count=%d want %d", actual, maxPages)
	}
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	m.baselineHeap = stats.HeapAlloc
	m.baselineRSS, _, m.rssAvailable = memory()
	m.Sample(t)
	t.Logf("scratch_budget=%d main_cap=%d page_size=%d", budget, actual*pageSize, pageSize)
	return m
}

func Must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (m *Meter) Sample(t *testing.T) {
	t.Helper()
	var sizes [3]uint64
	for i, suffix := range []string{"", "-wal", "-shm"} {
		info, err := os.Stat(m.Path + suffix)
		if os.IsNotExist(err) {
			continue
		}
		Must(t, err)
		sizes[i] = uint64(info.Size())
	}
	total := sizes[0] + sizes[1] + sizes[2]
	if total > uint64(m.Budget) {
		t.Fatalf("SQLite logical scratch %d exceeds budget %d", total, m.Budget)
	}
	m.peakDB = max(m.peakDB, sizes[0])
	m.peakWAL = max(m.peakWAL, sizes[1])
	m.peakTotal = max(m.peakTotal, total)
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	m.peakHeap = max(m.peakHeap, stats.HeapAlloc)
	m.peakGoSys = max(m.peakGoSys, stats.Sys)
	rss, peak, ok := memory()
	if ok {
		m.rssAvailable = true
		m.peakRSS = max(m.peakRSS, rss, peak)
	}
}

func (m *Meter) Report(t *testing.T) {
	t.Helper()
	m.Sample(t)
	t.Logf("bytes: sampled_db_peak=%d sampled_wal_peak=%d sampled_db_wal_shm_peak=%d go_heap_start=%d sampled_go_heap_peak=%d sampled_go_sys_peak=%d", m.peakDB, m.peakWAL, m.peakTotal, m.baselineHeap, m.peakHeap, m.peakGoSys)
	if m.rssAvailable {
		t.Logf("test_process_working_set_start_bytes=%d test_process_working_set_peak_bytes=%d", m.baselineRSS, m.peakRSS)
	} else {
		t.Log("test_process_working_set=unavailable")
	}
}

func BatchInsert(t *testing.T, ctx context.Context, db *sql.DB, m *Meter, count int, query string, args func(int) []any) {
	t.Helper()
	start := time.Now()
	var lat []time.Duration
	for first := 0; first < count; first += Batch {
		begin := time.Now()
		// Checkpoint outside transactions; sample before and after truncation.
		func() {
			tx, err := db.BeginTx(ctx, nil)
			Must(t, err)
			defer tx.Rollback()
			stmt, err := tx.PrepareContext(ctx, query)
			Must(t, err)
			defer stmt.Close()
			for i := first; i < min(first+Batch, count); i++ {
				_, err = stmt.ExecContext(ctx, args(i)...)
				Must(t, err)
			}
			Must(t, stmt.Close())
			Must(t, tx.Commit())
		}()
		lat = append(lat, time.Since(begin))
		m.Sample(t)
		Checkpoint(t, ctx, db, "TRUNCATE", true)
		m.Sample(t)
	}
	Latency(t, "fixture_batch_250", lat)
	t.Logf("fixture_rows=%d elapsed=%s", count, time.Since(start))
}

func Latency(t *testing.T, label string, samples []time.Duration) {
	t.Helper()
	if len(samples) == 0 {
		t.Fatalf("%s: no latency samples", label)
	}
	values := append([]time.Duration(nil), samples...)
	sort.Slice(values, func(i, j int) bool { return values[i] < values[j] })
	p := func(q float64) time.Duration { return values[int(math.Ceil(q*float64(len(values))))-1] }
	t.Logf("%s n=%d p50=%s p95=%s p99=%s max=%s", label, len(values), p(.50), p(.95), p(.99), values[len(values)-1])
}

func Explain(t *testing.T, ctx context.Context, db *sql.DB, label, query, index string, args ...any) {
	t.Helper()
	rows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
	Must(t, err)
	defer rows.Close()
	found := false
	for rows.Next() {
		var id, parent, unused int
		var detail string
		Must(t, rows.Scan(&id, &parent, &unused, &detail))
		t.Logf("plan %s: %s", label, detail)
		if strings.Contains(detail, index) {
			found = true
		}
	}
	Must(t, rows.Err())
	if !found {
		t.Fatalf("%s missing expected index %q", label, index)
	}
}

func Checkpoint(t *testing.T, ctx context.Context, db *sql.DB, mode string, complete bool) (busy, log, done int) {
	t.Helper()
	if mode != "PASSIVE" && mode != "TRUNCATE" {
		t.Fatal("unsupported checkpoint")
	}
	Must(t, db.QueryRowContext(ctx, "PRAGMA wal_checkpoint("+mode+")").Scan(&busy, &log, &done))
	if complete && (busy != 0 || log != done || (mode == "TRUNCATE" && log != 0)) {
		t.Fatalf("checkpoint %s busy=%d log=%d checkpointed=%d", mode, busy, log, done)
	}
	return
}

func Pragmas(t *testing.T, ctx context.Context, db *sql.DB, cache int) {
	t.Helper()
	var journal string
	Must(t, db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journal))
	if journal != "wal" {
		t.Fatalf("journal_mode=%s", journal)
	}
	for q, want := range map[string]int{"busy_timeout": 5000, "synchronous": 2, "cache_size": cache, "temp_store": 1} {
		var got int
		Must(t, db.QueryRowContext(ctx, "PRAGMA "+q).Scan(&got))
		if got != want {
			t.Fatalf("%s=%d want %d", q, got, want)
		}
		t.Logf("pragma %s=%d", q, got)
	}
	t.Log("pragma journal_mode=wal")
}

func Integrity(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()
	rows, err := db.QueryContext(ctx, "PRAGMA integrity_check")
	Must(t, err)
	defer rows.Close()
	count := 0
	for rows.Next() {
		var answer string
		Must(t, rows.Scan(&answer))
		if answer != "ok" {
			t.Fatalf("integrity_check=%s", answer)
		}
		count++
	}
	Must(t, rows.Err())
	if count != 1 {
		t.Fatalf("integrity_check returned %d rows", count)
	}
	Must(t, rows.Close())
	fk, err := db.QueryContext(ctx, "PRAGMA foreign_key_check")
	Must(t, err)
	defer fk.Close()
	if fk.Next() {
		t.Fatal("foreign_key_check returned violation")
	}
	Must(t, fk.Err())
	t.Log("integrity_check=ok foreign_key_check=empty")
}

func sqliteCode(err error, want int) bool {
	// modernc.org/sqlite.Error.Code contains the extended result code.
	type coder interface{ Code() int }
	for err != nil {
		if e, ok := err.(coder); ok {
			return e.Code()&255 == want
		}
		type unwrapper interface{ Unwrap() error }
		e, ok := err.(unwrapper)
		if !ok {
			break
		}
		err = e.Unwrap()
	}
	return false
}

// Maintenance uses only an isolated fixture DB. Keep one read snapshot open
// while a real public API writes; confirm visibility and checkpoint retention.
// Then hold a peer writer lock and observe actual public API SQLITE_BUSY,
// recover, and inject logical SQLITE_FULL via max_page_count (not OS ENOSPC).
func Maintenance(t *testing.T, ctx context.Context, db, peer *sql.DB, m *Meter, table string, write func() error, read func() error) {
	t.Helper()
	if table != "jobs" && table != "messages" {
		t.Fatal("unsupported fixture table")
	}
	count := func(q interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}) int64 {
		var n int64
		Must(t, q.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&n))
		return n
	}
	Checkpoint(t, ctx, db, "TRUNCATE", true)
	func() {
		tx, err := peer.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		Must(t, err)
		defer tx.Rollback()
		before := count(tx)
		Must(t, write())
		if count(tx) != before || count(db) != before+1 {
			t.Fatal("WAL snapshot visibility mismatch")
		}
		busy, log, done := Checkpoint(t, ctx, db, "PASSIVE", false)
		t.Logf("pinned_snapshot_checkpoint busy=%d log=%d checkpointed=%d", busy, log, done)
		if busy != 0 || log <= done {
			t.Fatal("expected retained WAL frames")
		}
		m.Sample(t)
		Must(t, tx.Commit())
	}()
	Checkpoint(t, ctx, db, "TRUNCATE", true)
	// This is deliberately short; production busy_timeout was verified above.
	Must(t, exec(ctx, db, "PRAGMA busy_timeout=100"))
	func() {
		tx, err := peer.BeginTx(ctx, nil)
		Must(t, err)
		defer tx.Rollback()
		_, err = tx.ExecContext(ctx, "UPDATE "+table+" SET "+map[string]string{"jobs": "progress=progress", "messages": "content=content"}[table]+" WHERE rowid=(SELECT min(rowid) FROM "+table+")")
		Must(t, err)
		before := count(db)
		Must(t, read())
		start := time.Now()
		err = write()
		elapsed := time.Since(start)
		t.Logf("contended_write elapsed=%s sqlite_busy=%t", elapsed, sqliteCode(err, 5))
		if !sqliteCode(err, 5) || elapsed < 50*time.Millisecond {
			t.Fatalf("expected busy timeout, got %v in %s", err, elapsed)
		}
		if count(db) != before {
			t.Fatal("busy write partially committed")
		}
		Must(t, tx.Rollback())
	}()
	Must(t, exec(ctx, db, "PRAGMA busy_timeout=5000"))
	Must(t, write())
	// Limit database pages rather than consuming physical disk; fail an insert
	// inside a transaction and verify previous durable contents.
	Must(t, exec(ctx, db, "CREATE TABLE scale_fault_probe(v BLOB)"))
	Checkpoint(t, ctx, db, "TRUNCATE", true)
	var oldCap, pages, current int64
	Must(t, db.QueryRowContext(ctx, "PRAGMA max_page_count").Scan(&oldCap))
	Must(t, db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages))
	Must(t, db.QueryRowContext(ctx, fmt.Sprintf("PRAGMA max_page_count=%d", pages)).Scan(&current))
	if current != pages {
		t.Fatal("could not clamp max_page_count")
	}
	before := count(db)
	err := exec(ctx, db, "INSERT INTO scale_fault_probe(v) VALUES(zeroblob(1048576))")
	if !sqliteCode(err, 13) {
		t.Fatalf("expected logical SQLITE_FULL, got %v", err)
	}
	var probes int
	Must(t, db.QueryRowContext(ctx, "SELECT count(*) FROM scale_fault_probe").Scan(&probes))
	if probes != 0 || count(db) != before {
		t.Fatal("SQLITE_FULL changed committed rows")
	}
	Must(t, db.QueryRowContext(ctx, fmt.Sprintf("PRAGMA max_page_count=%d", oldCap)).Scan(&current))
	if current != oldCap {
		t.Fatal("could not restore page cap")
	}
	Must(t, exec(ctx, db, "DROP TABLE scale_fault_probe"))
	Must(t, write())
	t.Log("logical SQLITE_FULL rollback and subsequent public write=ok")
	m.Sample(t)
	Checkpoint(t, ctx, db, "TRUNCATE", true)
	Integrity(t, ctx, db)
}

func exec(ctx context.Context, db *sql.DB, q string) error {
	_, err := db.ExecContext(ctx, q)
	return err
}

// OpenPeer creates a second actual connection, initialized for test-only
// maintenance; no migration is performed on the peer.
func OpenPeer(t *testing.T, ctx context.Context, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.ToSlash(path))
	Must(t, err)
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	Must(t, exec(ctx, db, "PRAGMA busy_timeout=5000"))
	return db
}
