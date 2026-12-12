package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/resource"
)

func TestResourceBudgetRestoreGapAndExplicitEpoch(t *testing.T) {
	ctx := context.Background()
	s, path := budgetTestStore(t)
	budgetTestPriorCoverage(t, s, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
	j := budgetTestClaim(t, s, "restore-gap")
	measured := budgetTestReserve(t, s, j, budgetTestReq(110, resource.Download, 100))
	budgetTestSettle(t, s, j, measured, 73)
	open := budgetTestReserve(t, s, j, budgetTestReq(111, resource.Upload, 200))
	if h, err := s.NewResourceBudgetHooks(ctx, j, resource.Download, 0); !errors.Is(err, ErrResourceBudgetUnresolved) || h != nil {
		t.Fatal(h, err)
	}
	if _, err := s.db.Exec(`INSERT INTO settings(key,value) VALUES(?,?)`, ResourceBudgetRestoreKey, ResourceBudgetRestoreUnverified); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	status, err := s.ResourceBudgetStatus(ctx)
	if err != nil || !status.SchemaPresent || !status.ContinuityUnverified || status.CoverageStart != nil || status.Rows != 2 {
		t.Fatal(status, err)
	}
	usage, err := s.ResourceBudgetUsage(ctx)
	if err != nil || !usage.ContinuityUnverified || usage.CoverageStartedAt != nil || usage.Daily.Complete || usage.Monthly.Complete || usage.Daily.MeasuredDownloadBytes != 73 || usage.Daily.ReservedUploadBytes != 200 || usage.Daily.ChargeBytes != 273 {
		t.Fatal(usage, err)
	}
	if h, err := s.NewResourceBudgetHooks(ctx, j, resource.Download, 0); !errors.Is(err, ErrResourceBudgetContinuity) || h != nil {
		t.Fatal(h, err)
	}
	if g, err := s.ReserveResourceBudget(ctx, j.ID, j.LeaseToken, budgetTestReq(112, resource.Download, 1)); !errors.Is(err, ErrResourceBudgetContinuity) || g.Allowed {
		t.Fatal(g, err)
	}
	if err := s.SettleResourceBudget(ctx, j.ID, j.LeaseToken, open.OperationID, 0); !errors.Is(err, ErrResourceBudgetContinuity) {
		t.Fatal(err)
	}
	if err := s.StartResourceBudgetCoverage(ctx); !errors.Is(err, ErrResourceBudgetContinuity) {
		t.Fatal(err)
	}
	if err := s.StartResourceBudgetRestoredEpoch(ctx); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if err := s.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := s.StartResourceBudgetRestoredEpoch(ctx); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, j.ID, j.LeaseToken, NeedsReview, nil, "synthetic lost transfer"); err != nil {
		t.Fatal(err)
	}
	// Synthetic fixture supplies the trusted cutover preconditions. No live
	// application caller is authorized to activate this epoch yet.
	if err := s.StartResourceBudgetRestoredEpoch(ctx); err != nil {
		t.Fatal(err)
	}
	status, err = s.ResourceBudgetStatus(ctx)
	if err != nil || status.ContinuityUnverified || status.CoverageStart == nil || !status.CoverageStart.After(time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)) || status.Rows != 2 {
		t.Fatal(status, err)
	}
	if err := s.StartResourceBudgetRestoredEpoch(ctx); err != nil {
		t.Fatal(err)
	}
	second, err := s.ResourceBudgetStatus(ctx)
	if err != nil || second.CoverageStart == nil || !second.CoverageStart.Equal(*status.CoverageStart) {
		t.Fatal(second, err)
	}
	usage, err = s.ResourceBudgetUsage(ctx)
	if err != nil || usage.ContinuityUnverified || usage.Monthly.Complete || usage.Daily.ChargeBytes != 273 || usage.Monthly.ChargeBytes != 273 {
		t.Fatal(usage, err)
	}
	chunk, err := s.GetResourceBudgetChunk(ctx, j.ID, open.OperationID)
	if err != nil || chunk.ActualBytes != nil || chunk.GrantedBytes != 200 {
		t.Fatal(chunk, err)
	}
	if _, err := s.Requeue(ctx, j.ID, NeedsReview); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
	newLease, err := s.Claim(ctx, time.Minute)
	if err != nil || newLease.ID != j.ID || newLease.Attempts != j.Attempts+1 {
		t.Fatal(newLease, err)
	}
	if h, err := s.NewResourceBudgetHooks(ctx, newLease, resource.Download, 0); !errors.Is(err, ErrResourceBudgetUnresolved) || h != nil {
		t.Fatal(h, err)
	}
	if g, err := s.ReserveResourceBudget(ctx, newLease.ID, newLease.LeaseToken, budgetTestReq(113, resource.Download, 1)); !errors.Is(err, ErrResourceBudgetUnresolved) || g.Allowed {
		t.Fatal(g, err)
	}
	settings := resource.Default()
	settings.Transfer.DailyBytes = 4096
	settings.Transfer.MonthlyBytes = 4096
	if err := s.SetResources(ctx, settings); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, newLease.ID, newLease.LeaseToken, NeedsReview, nil, "synthetic unresolved grant"); err != nil {
		t.Fatal(err)
	}
	other := budgetTestClaim(t, s, "fresh-job-in-incomplete-period")
	if g, err := s.ReserveResourceBudget(ctx, other.ID, other.LeaseToken, budgetTestReq(114, resource.Download, 1)); err != nil || g.Allowed || g.Reason != resource.UsageUnavailable {
		t.Fatal(g, err)
	}
}

func TestResourceBudgetRestoreInvalidMarkerFailsClosed(t *testing.T) {
	ctx := context.Background()
	s, _ := budgetTestStore(t)
	if _, err := s.db.Exec(`INSERT INTO settings(key,value) VALUES(?,?)`, ResourceBudgetRestoreKey, "tampered"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResourceBudgetStatus(ctx); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := s.ResourceBudgetUsage(ctx); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if err := s.StartResourceBudgetRestoredEpoch(ctx); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}
