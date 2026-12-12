package jobs

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/resource"
)

func budgetTestMigrate(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = MigrateResourceBudgetV1(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func budgetTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "budget.sqlite")
	s, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	budgetTestMigrate(t, s)
	return s, path
}

func budgetTestStart(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	if err := s.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := s.StartResourceBudgetCoverage(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
}

// This explicitly isolated synthetic fixture models continuous coverage from
// an earlier date. Production has no backdating API. Every nonzero usage
// assertion is derived from actual ledger rows, never fabricated counters.
func budgetTestPriorCoverage(t *testing.T, s *Store, start time.Time) {
	t.Helper()
	budgetTestStart(t, s)
	if _, err := s.db.Exec("UPDATE resource_budget_meta SET coverage_started_ms=? WHERE id=1", start.UnixMilli()); err != nil {
		t.Fatal(err)
	}
}

func budgetTestClaim(t *testing.T, s *Store, key string) Job {
	t.Helper()
	ctx := context.Background()
	created, fresh, err := s.Create(ctx, Request{Kind: "synthetic_transfer", Key: key})
	if err != nil || !fresh {
		t.Fatalf("create %v %v", fresh, err)
	}
	j, err := s.Claim(ctx, time.Minute)
	if err != nil || j.ID != created.ID {
		t.Fatalf("claim %+v %v", j, err)
	}
	return j
}

func budgetTestReq(n int, direction resource.Direction, size int64) ResourceBudgetRequest {
	return ResourceBudgetRequest{OperationID: fmt.Sprintf("%032x", n), Direction: direction, RequestedBytes: size}
}

func budgetTestReserve(t *testing.T, s *Store, j Job, req ResourceBudgetRequest) ResourceBudgetGrant {
	t.Helper()
	g, err := s.ReserveResourceBudget(context.Background(), j.ID, j.LeaseToken, req)
	if err != nil || !g.Allowed || g.GrantBytes < 1 || g.OperationID != req.OperationID || !g.NotAfter.After(g.ReservedAt) {
		t.Fatalf("reserve %+v %v", g, err)
	}
	return g
}

func budgetTestSettle(t *testing.T, s *Store, j Job, g ResourceBudgetGrant, actual int64) {
	t.Helper()
	// Measure synthetic application payload using real reader bytes, no
	// external requests or claims about network/provider acceptance.
	n, err := io.Copy(io.Discard, bytes.NewReader(make([]byte, int(actual))))
	if err != nil || n != actual {
		t.Fatal(n, err)
	}
	if err = s.SettleResourceBudget(context.Background(), j.ID, j.LeaseToken, g.OperationID, n); err != nil {
		t.Fatal(err)
	}
}

func TestResourceBudgetMigrationAndActivation(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	var previous int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&previous); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResourceBudgetUsage(ctx); err == nil {
		t.Fatal("unmigrated usage accepted")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = MigrateResourceBudgetV1(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ResourceBudgetUsage(ctx); err == nil {
		t.Fatal("rolled back migration persisted")
	}
	budgetTestMigrate(t, s)
	budgetTestMigrate(t, s)
	var current int
	if err = s.db.QueryRow("PRAGMA user_version").Scan(&current); err != nil || previous != current {
		t.Fatal(previous, current, err)
	}
	u, err := s.ResourceBudgetUsage(ctx)
	if err != nil || u.CoverageStartedAt != nil || u.Daily.Complete || u.Monthly.Complete {
		t.Fatal(u, err)
	}
	j := budgetTestClaim(t, s, "before-coverage")
	if g, e := s.ReserveResourceBudget(ctx, j.ID, j.LeaseToken, budgetTestReq(1, resource.Download, 100)); !errors.Is(e, ErrResourceBudgetInactive) || g.Allowed {
		t.Fatal(g, e)
	}
	if e := s.SetPaused(ctx, true); e != nil {
		t.Fatal(e)
	}
	if e := s.StartResourceBudgetCoverage(ctx); !errors.Is(e, ErrConflict) {
		t.Fatalf("running cutover: %v", e)
	}
	if e := s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, nil, ""); e != nil {
		t.Fatal(e)
	}
	if e := s.StartResourceBudgetCoverage(ctx); e != nil {
		t.Fatal(e)
	}
	first, err := s.ResourceBudgetUsage(ctx)
	if err != nil || first.CoverageStartedAt == nil {
		t.Fatal(first, err)
	}
	if e := s.StartResourceBudgetCoverage(ctx); e != nil {
		t.Fatal(e)
	}
	second, err := s.ResourceBudgetUsage(ctx)
	if err != nil || second.CoverageStartedAt == nil || !second.CoverageStartedAt.Equal(*first.CoverageStartedAt) {
		t.Fatal(second, err)
	}
}

func TestResourceBudgetMeasuredBothDirectionsReplayAndQuota(t *testing.T) {
	ctx := context.Background()
	s, _ := budgetTestStore(t)
	budgetTestPriorCoverage(t, s, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
	settings := resource.Default()
	settings.Transfer.DailyBytes, settings.Transfer.MonthlyBytes = 1000, 1000
	settings.DownloadBytesPerSecond, settings.UploadBytesPerSecond = 2*resource.MinRate, 3*resource.MinRate
	if err := s.SetResources(ctx, settings); err != nil {
		t.Fatal(err)
	}
	j := budgetTestClaim(t, s, "measured")
	r := budgetTestReq(1, resource.Download, 800)
	r.JobBytesPerSecond = resource.MinRate
	g := budgetTestReserve(t, s, j, r)
	if g.GrantBytes != 800 || g.BytesPerSecond != resource.MinRate {
		t.Fatal(g)
	}
	if dup, e := s.ReserveResourceBudget(ctx, j.ID, j.LeaseToken, r); !errors.Is(e, ErrResourceBudgetReplay) || dup.Allowed || dup.GrantBytes != 0 {
		t.Fatal(dup, e)
	}
	if e := s.SettleResourceBudget(ctx, j.ID, j.LeaseToken, g.OperationID, 801); !errors.Is(e, ErrInvalid) {
		t.Fatal(e)
	}
	budgetTestSettle(t, s, j, g, 300)
	if e := s.SettleResourceBudget(ctx, j.ID, j.LeaseToken, g.OperationID, 300); e != nil {
		t.Fatal(e)
	}
	if e := s.SettleResourceBudget(ctx, j.ID, j.LeaseToken, g.OperationID, 299); !errors.Is(e, ErrConflict) {
		t.Fatal(e)
	}
	up := budgetTestReserve(t, s, j, budgetTestReq(2, resource.Upload, 800))
	if up.GrantBytes != 700 || up.BytesPerSecond != 3*resource.MinRate {
		t.Fatal(up)
	}
	u, e := s.ResourceBudgetUsage(ctx)
	if e != nil || !u.Daily.Complete || !u.Monthly.Complete || u.Daily.MeasuredDownloadBytes != 300 || u.Daily.ReservedUploadBytes != 700 || u.Daily.ChargeBytes != 1000 {
		t.Fatal(u, e)
	}
	if deny, e := s.ReserveResourceBudget(ctx, j.ID, j.LeaseToken, budgetTestReq(3, resource.Download, 1)); e != nil || deny.Allowed || deny.Reason != resource.DailyQuotaReached || deny.OperationID != "" {
		t.Fatal(deny, e)
	}
	budgetTestSettle(t, s, j, up, 500)
	u, e = s.ResourceBudgetUsage(ctx)
	if e != nil || u.Daily.MeasuredDownloadBytes != 300 || u.Daily.MeasuredUploadBytes != 500 || u.Daily.ChargeBytes != 800 || u.Monthly.ChargeBytes != 800 {
		t.Fatal(u, e)
	}
	chunk, e := s.GetResourceBudgetChunk(ctx, j.ID, up.OperationID)
	if e != nil || chunk.ActualBytes == nil || *chunk.ActualBytes != 500 || chunk.SettledAt == nil {
		t.Fatal(chunk, e)
	}
	var hash string
	if e = s.db.QueryRow("SELECT lease_fingerprint FROM resource_budget_chunks WHERE operation_id=?", up.OperationID).Scan(&hash); e != nil || hash == j.LeaseToken || len(hash) != 64 {
		t.Fatal("lease fingerprint", e)
	}
	// Current settings, not a caller-supplied stale snapshot, determine every
	// subsequent grant; reducing the quota does not erase prior usage.
	settings.Transfer.DailyBytes = 799
	if e = s.SetResources(ctx, settings); e != nil {
		t.Fatal(e)
	}
	if deny, e := s.ReserveResourceBudget(ctx, j.ID, j.LeaseToken, budgetTestReq(4, resource.Upload, 1)); e != nil || deny.Reason != resource.DailyQuotaReached {
		t.Fatal(deny, e)
	}
}

func TestResourceBudgetConcurrentStoresAndCrashRecovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	s, path := budgetTestStore(t)
	budgetTestPriorCoverage(t, s, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
	settings := resource.Default()
	settings.Transfer.DailyBytes = 1000
	if e := s.SetResources(ctx, settings); e != nil {
		t.Fatal(e)
	}
	j := budgetTestClaim(t, s, "race")
	other, e := Open(ctx, path)
	if e != nil {
		t.Fatal(e)
	}
	defer other.Close()
	type outcome struct {
		g ResourceBudgetGrant
		e error
	}
	results := make(chan outcome, 2)
	start := make(chan struct{})
	for i, store := range []*Store{s, other} {
		go func(i int, store *Store) {
			<-start
			g, e := store.ReserveResourceBudget(ctx, j.ID, j.LeaseToken, budgetTestReq(i+10, resource.Download, 700))
			results <- outcome{g, e}
		}(i, store)
	}
	close(start)
	var total int64
	var op string
	for range 2 {
		select {
		case r := <-results:
			if r.e != nil || !r.g.Allowed || r.g.GrantBytes < 1 || r.g.GrantBytes > 700 {
				t.Fatal(r)
			}
			total += r.g.GrantBytes
			op = r.g.OperationID
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if total != 1000 {
		t.Fatal(total)
	}
	if _, e = s.db.ExecContext(ctx, "UPDATE jobs SET lease_until_ms=0 WHERE id=?", j.ID); e != nil {
		t.Fatal(e)
	}
	if n, e := s.RecoverExpired(ctx); e != nil || n != 1 {
		t.Fatal(n, e)
	}
	if e = s.SettleResourceBudget(ctx, j.ID, j.LeaseToken, op, 0); !errors.Is(e, ErrLeaseLost) {
		t.Fatal(e)
	}
	if e = other.Close(); e != nil {
		t.Fatal(e)
	}
	if e = s.Close(); e != nil {
		t.Fatal(e)
	}
	reopened, e := Open(ctx, path)
	if e != nil {
		t.Fatal(e)
	}
	defer reopened.Close()
	u, e := reopened.ResourceBudgetUsage(ctx)
	if e != nil || u.Daily.ReservedDownloadBytes != 1000 || u.Daily.ChargeBytes != 1000 {
		t.Fatal(u, e)
	}
	c, e := reopened.GetResourceBudgetChunk(ctx, j.ID, op)
	if e != nil || c.ActualBytes != nil {
		t.Fatal(c, e)
	}
	if _, e = reopened.Requeue(ctx, j.ID, NeedsReview); e != nil {
		t.Fatal(e)
	}
	newLease, e := reopened.Claim(ctx, time.Minute)
	if e != nil || newLease.Attempts != j.Attempts+1 {
		t.Fatal(newLease, e)
	}
	if e = reopened.SettleResourceBudget(ctx, j.ID, newLease.LeaseToken, op, 0); !errors.Is(e, ErrLeaseLost) {
		t.Fatal(e)
	}
	r := budgetTestReq(12, resource.Download, 1)
	r.OperationID = op
	if g, e := reopened.ReserveResourceBudget(ctx, j.ID, newLease.LeaseToken, r); !errors.Is(e, ErrResourceBudgetReplay) || g.Allowed {
		t.Fatal(g, e)
	}
	if g, e := reopened.ReserveResourceBudget(ctx, j.ID, newLease.LeaseToken, budgetTestReq(13, resource.Upload, 1)); !errors.Is(e, ErrResourceBudgetUnresolved) || g.Allowed {
		t.Fatal(g, e)
	}
}

func TestResourceBudgetCancellationAndValidation(t *testing.T) {
	ctx := context.Background()
	s, _ := budgetTestStore(t)
	budgetTestStart(t, s)
	j := budgetTestClaim(t, s, "cancel")
	for _, r := range []ResourceBudgetRequest{
		{OperationID: "url://credential", Direction: resource.Download, RequestedBytes: 1},
		budgetTestReq(1, resource.Download, 0), budgetTestReq(1, resource.Download, resource.MaxTransferChunkBytes+1),
		budgetTestReq(1, "unknown", 1),
	} {
		if g, e := s.ReserveResourceBudget(ctx, j.ID, j.LeaseToken, r); !errors.Is(e, ErrInvalid) || g.Allowed {
			t.Fatal(g, e)
		}
	}
	r := budgetTestReq(1, resource.Download, 100)
	if g, e := s.ReserveResourceBudget(ctx, j.ID, strings.Repeat("a", 32), r); !errors.Is(e, ErrLeaseLost) || g.Allowed {
		t.Fatal(g, e)
	}
	canceled, stop := context.WithCancel(ctx)
	stop()
	if g, e := s.ReserveResourceBudget(canceled, j.ID, j.LeaseToken, r); !errors.Is(e, context.Canceled) || g.Allowed {
		t.Fatal(g, e)
	}
	g := budgetTestReserve(t, s, j, r)
	if _, e := s.Cancel(ctx, j.ID); e != nil {
		t.Fatal(e)
	}
	if deny, e := s.ReserveResourceBudget(ctx, j.ID, j.LeaseToken, budgetTestReq(2, resource.Download, 1)); !errors.Is(e, ErrCancelRequested) || deny.Allowed {
		t.Fatal(deny, e)
	}
	budgetTestSettle(t, s, j, g, 20)
	u, e := s.ResourceBudgetUsage(ctx)
	if e != nil || u.Daily.MeasuredDownloadBytes != 20 || u.Daily.ReservedDownloadBytes != 0 {
		t.Fatal(u, e)
	}
}

func TestResourceBudgetCoverageAndCapacityAndClock(t *testing.T) {
	ctx := context.Background()
	s, _ := budgetTestStore(t)
	budgetTestStart(t, s)
	settings := resource.Default()
	settings.Transfer.MonthlyBytes = 1000
	if e := s.SetResources(ctx, settings); e != nil {
		t.Fatal(e)
	}
	j := budgetTestClaim(t, s, "partial")
	u, e := s.ResourceBudgetUsage(ctx)
	if e != nil || u.CoverageStartedAt == nil {
		t.Fatal(u, e)
	}
	if !u.Monthly.Complete {
		g, e := s.ReserveResourceBudget(ctx, j.ID, j.LeaseToken, budgetTestReq(1, resource.Upload, 10))
		if e != nil || g.Reason != resource.UsageUnavailable || g.Allowed {
			t.Fatal(g, e)
		}
	}
	// No quota permits measured collection during bootstrap.
	settings.Transfer.MonthlyBytes = 0
	if e = s.SetResources(ctx, settings); e != nil {
		t.Fatal(e)
	}
	g := budgetTestReserve(t, s, j, budgetTestReq(2, resource.Upload, 10))
	budgetTestSettle(t, s, j, g, 5)
	// Synthetic capacity fence without allocating a million rows.
	if _, e = s.db.Exec("UPDATE resource_budget_meta SET row_count=?", MaxResourceBudgetRows); e != nil {
		t.Fatal(e)
	}
	if deny, e := s.ReserveResourceBudget(ctx, j.ID, j.LeaseToken, budgetTestReq(3, resource.Download, 1)); !errors.Is(e, ErrResourceBudgetFull) || deny.Allowed {
		t.Fatal(deny, e)
	}
	if _, e = s.db.Exec("UPDATE resource_budget_meta SET row_count=1,last_observed_ms=?", time.Now().Add(time.Hour).UnixMilli()); e != nil {
		t.Fatal(e)
	}
	if deny, e := s.ReserveResourceBudget(ctx, j.ID, j.LeaseToken, budgetTestReq(4, resource.Download, 1)); !errors.Is(e, ErrResourceBudgetClock) || deny.Allowed {
		t.Fatal(deny, e)
	}
	if _, e = s.ResourceBudgetUsage(ctx); !errors.Is(e, ErrResourceBudgetClock) {
		t.Fatal(e)
	}
}

func TestResourceBudgetCalendarAndBoundaryAttribution(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		now      time.Time
		duration time.Duration
	}{
		{time.Date(2026, 3, 8, 12, 0, 0, 0, time.UTC), 23 * time.Hour},
		{time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC), 25 * time.Hour},
	} {
		day, _, e := budgetCalendarPeriods(tc.now, "America/New_York")
		if e != nil || day.end.Sub(day.start) != tc.duration {
			t.Fatal(day, e)
		}
	}
	s, _ := budgetTestStore(t)
	// Historic synthetic ledger rows model an uncertain transfer and exact
	// byte measurements across a local calendar boundary.
	tx, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback()
	old := time.Date(2026, 11, 30, 20, 30, 0, 0, time.UTC)
	settled := old.Add(time.Hour)
	inside := settled.Add(time.Hour)
	later := inside.Add(time.Minute)
	for i, row := range []struct {
		direction resource.Direction
		reserved  time.Time
		settled   any
		actual    any
		grant     int64
	}{
		{resource.Download, old, settled.UnixMilli(), int64(80), 100},
		{resource.Upload, old, nil, nil, 40},
		{resource.Download, inside, later.UnixMilli(), int64(20), 30},
	} {
		_, e = tx.ExecContext(ctx, `INSERT INTO resource_budget_chunks(operation_id,job_id,channel_id,attempt,lease_fingerprint,policy_fingerprint,
			direction,requested_bytes,granted_bytes,rate,reserved_ms,deadline_ms,settled_ms,actual_bytes) VALUES(?,?,?,1,?,?,?,?,?,0,?,?,?,?)`,
			fmt.Sprintf("%032x", i+1), strings.Repeat("a", 32), "", strings.Repeat("b", 64), strings.Repeat("c", 64),
			row.direction, row.grant, row.grant, row.reserved.UnixMilli(), row.reserved.Add(time.Minute).UnixMilli(), row.settled, row.actual)
		if e != nil {
			t.Fatal(e)
		}
	}
	m := budgetMeta{start: sql.NullInt64{Int64: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli(), Valid: true}, last: later.UnixMilli(), count: 3}
	settings := resource.Default()
	settings.Transfer.TimeZone = "Europe/Istanbul"
	p, e := settings.CompileTransferPolicy()
	if e != nil {
		t.Fatal(e)
	}
	u, _, e := budgetUsageAt(ctx, tx, settings, p, m, later)
	if e != nil || u.Day != "2026-12-01" || u.Month != "2026-12" || u.Daily.MeasuredDownloadBytes != 20 ||
		u.Daily.BoundaryDownloadBytes != 80 || u.Daily.ReservedUploadBytes != 40 || u.Daily.ChargeBytes != 140 || u.Monthly.ChargeBytes != 140 {
		t.Fatal(u, e)
	}
	// Reclassification uses persisted UTC intervals, not stale stored local
	// buckets. In UTC every settled row lies inside the November day.
	settings.Transfer.TimeZone = "UTC"
	p, e = settings.CompileTransferPolicy()
	if e != nil {
		t.Fatal(e)
	}
	u, _, e = budgetUsageAt(ctx, tx, settings, p, m, later)
	if e != nil || u.Day != "2026-11-30" || u.Daily.MeasuredDownloadBytes != 100 || u.Daily.BoundaryDownloadBytes != 0 || u.Daily.ChargeBytes != 140 {
		t.Fatal(u, e)
	}
	// Unresolved old reservations continue to consume quota after rollover.
	u, _, e = budgetUsageAt(ctx, tx, settings, p, m, later.AddDate(0, 1, 1))
	if e != nil || u.Daily.ChargeBytes != 40 || u.Monthly.ChargeBytes != 40 || u.Monthly.ReservedUploadBytes != 40 {
		t.Fatal(u, e)
	}
}

func TestResourceBudgetAtomicRollbackAndReplay(t *testing.T) {
	ctx := context.Background()
	s, _ := budgetTestStore(t)
	budgetTestStart(t, s)
	j := budgetTestClaim(t, s, "atomic")
	req := budgetTestReq(1, resource.Download, 100)
	// Abort the metadata write after the chunk INSERT/UPDATE in the same
	// transaction. This tests a failed SQLite write, not a disk-full device.
	abort := func() {
		t.Helper()
		if _, err := s.db.Exec(`CREATE TRIGGER resource_budget_test_abort
			BEFORE UPDATE ON resource_budget_meta BEGIN
			SELECT RAISE(ABORT, 'synthetic write failure'); END`); err != nil {
			t.Fatal(err)
		}
	}
	restore := func() {
		t.Helper()
		if _, err := s.db.Exec("DROP TRIGGER resource_budget_test_abort"); err != nil {
			t.Fatal(err)
		}
	}
	abort()
	if g, err := s.ReserveResourceBudget(ctx, j.ID, j.LeaseToken, req); err == nil || g.Allowed || g.GrantBytes != 0 {
		t.Fatal(g, err)
	}
	if _, err := s.GetResourceBudgetChunk(ctx, j.ID, req.OperationID); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	restore()
	g := budgetTestReserve(t, s, j, req)
	abort()
	if err := s.SettleResourceBudget(ctx, j.ID, j.LeaseToken, g.OperationID, 30); err == nil {
		t.Fatal("failed settlement returned success")
	}
	chunk, err := s.GetResourceBudgetChunk(ctx, j.ID, g.OperationID)
	if err != nil || chunk.ActualBytes != nil {
		t.Fatal(chunk, err)
	}
	u, err := s.ResourceBudgetUsage(ctx)
	if err != nil || u.Daily.ReservedDownloadBytes != 100 || u.Daily.ChargeBytes != 100 {
		t.Fatal(u, err)
	}
	restore()
	budgetTestSettle(t, s, j, g, 30)
	if err := s.SettleResourceBudget(ctx, j.ID, j.LeaseToken, g.OperationID, 30); err != nil {
		t.Fatal(err)
	}
	u, err = s.ResourceBudgetUsage(ctx)
	if err != nil || u.Daily.MeasuredDownloadBytes != 30 || u.Daily.ReservedDownloadBytes != 0 || u.Daily.ChargeBytes != 30 {
		t.Fatal(u, err)
	}
	var count, actualCount int
	if err := s.db.QueryRow("SELECT row_count,(SELECT count(*) FROM resource_budget_chunks) FROM resource_budget_meta WHERE id=1").Scan(&count, &actualCount); err != nil || count != 1 || actualCount != 1 {
		t.Fatal(count, actualCount, err)
	}
}

func TestResourceBudgetCurrentPolicyEvidence(t *testing.T) {
	ctx := context.Background()
	s, _ := budgetTestStore(t)
	budgetTestStart(t, s)
	j := budgetTestClaim(t, s, "evidence")
	settings := resource.Default()
	settings.Transfer.BlockMetered = true
	settings.Transfer.LiveBytesPerSecond = resource.MinRate
	settings.DownloadBytesPerSecond = 4 * resource.MinRate
	if err := s.SetResources(ctx, settings); err != nil {
		t.Fatal(err)
	}
	req := budgetTestReq(1, resource.Download, 100)
	req.Automatic = true
	if g, err := s.ReserveResourceBudget(ctx, j.ID, j.LeaseToken, req); err != nil || g.Allowed || g.Reason != resource.MeteredUnknown {
		t.Fatal(g, err)
	}
	req.MeteredKnown, req.Metered = true, true
	if g, err := s.ReserveResourceBudget(ctx, j.ID, j.LeaseToken, req); err != nil || g.Allowed || g.Reason != resource.MeteredBlocked {
		t.Fatal(g, err)
	}
	req.Metered = false
	if g, err := s.ReserveResourceBudget(ctx, j.ID, j.LeaseToken, req); err != nil || g.Allowed || g.Reason != resource.LiveUnknown {
		t.Fatal(g, err)
	}
	req.LiveKnown, req.Live = true, true
	req.ChannelBytesPerSecond, req.JobBytesPerSecond = 2*resource.MinRate, 3*resource.MinRate
	g := budgetTestReserve(t, s, j, req)
	if g.BytesPerSecond != resource.MinRate {
		t.Fatal(g)
	}
	budgetTestSettle(t, s, j, g, 10)
	settings.Transfer.LiveBytesPerSecond = 0
	if err := s.SetResources(ctx, settings); err != nil {
		t.Fatal(err)
	}
	req.OperationID = budgetTestReq(2, resource.Download, 100).OperationID
	next := budgetTestReserve(t, s, j, req)
	if next.BytesPerSecond != 2*resource.MinRate || next.PolicyFingerprint == g.PolicyFingerprint {
		t.Fatal(next)
	}
}
