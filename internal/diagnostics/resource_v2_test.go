package diagnostics

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestV2RetentionDuringConcurrentObservation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h, err := OpenHistory(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	// Fill a previous session's ring in one transaction, then exercise real
	// Record and Restore concurrently across the retention boundary.
	_, err = db.Exec("WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<?) INSERT INTO diagnostic_event(observed,operation,code,correlation) SELECT ?,1,1,zeroblob(16) FROM n", MaxEvents, time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE diagnostic_event SET observed=0 WHERE seq=2"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var store HealthStore
	results := make(chan error, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := 0; j < 16; j++ {
				if worker%2 == 0 {
					if err := h.Record(t.Context(), Queue, Completed, Correlation{}); err != nil {
						results <- err
						return
					}
					if err := store.Observe(QueuePending, uint64(j), time.Now(), true); err != nil {
						results <- err
						return
					}
				} else {
					l, err := h.Restore(t.Context())
					if err != nil {
						results <- err
						return
					}
					if l.Stats().Retained > MaxEvents {
						results <- ErrQuota
						return
					}
					if len(store.Snapshot(time.Now(), time.Minute)) != len(metrics) {
						results <- ErrInvalid
						return
					}
				}
			}
		}(i)
	}
	wg.Wait()
	close(results)
	for err := range results {
		t.Fatal(err)
	}
	var count, expired int
	if err = db.QueryRow("SELECT count(*),sum(observed=0) FROM diagnostic_event").Scan(&count, &expired); err != nil || count != MaxEvents || expired != 0 {
		t.Fatal(count, expired, err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() > historyBytes {
		t.Fatal(info, err)
	}
	t.Logf("main_bytes=%d events=%d max_connections=%d", info.Size(), count, db.Stats().MaxOpenConnections)
	// A reader waiting for the single SQLite connection honors cancellation.
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if _, err = h.Restore(ctx); err == nil || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatal(err)
	}
}
func TestV2OversizedHistoryRefusedAtOpen(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "large.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("CREATE TABLE filler AS SELECT zeroblob(1048576) AS bytes"); err != nil {
		t.Fatal(err)
	}
	if _, err = OpenHistory(t.Context(), db); !errors.Is(err, ErrQuota) {
		t.Fatal(err)
	}
	var n int
	if err = db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name='diagnostic_event'").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}
func BenchmarkV2HealthSnapshot(b *testing.B) {
	var s HealthStore
	now := time.Now()
	for _, m := range metrics {
		if err := s.Observe(m, 1, now, true); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = s.Snapshot(now, time.Minute)
	}
}
func BenchmarkV2HistoryRecord(b *testing.B) {
	db, err := sql.Open("sqlite", filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	h, err := OpenHistory(b.Context(), db)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := h.Record(b.Context(), Core, Completed, Correlation{}); err != nil {
			b.Fatal(err)
		}
	}
}
