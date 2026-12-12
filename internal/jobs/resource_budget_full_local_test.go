package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/resource"
	"github.com/whiteexcellent/vod-automation/internal/transferbudget"
)

func TestResourceBudgetFullLocalCrossPathAdmission(t *testing.T) {
	ctx := context.Background()
	s, _ := budgetTestStore(t)
	now := time.Now().UTC()
	budgetTestPriorCoverage(t, s, time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC))
	settings := resource.Default()
	settings.Transfer.DailyBytes, settings.Transfer.MonthlyBytes = 300, 300
	if err := s.SetResources(ctx, settings); err != nil {
		t.Fatal(err)
	}
	download := resourceAdmissionJob(t, s, "", "media_hls_download", "local-download", 1)
	upload := resourceAdmissionJob(t, s, "", "youtube_upload", "local-upload", 0)
	blocked := resourceAdmissionJob(t, s, "", "youtube_thumbnail", "local-thumbnail", -1)
	if _, _, err := s.claimForRunner(ctx, time.Minute, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("legacy download-only mode acquired shared quota: %v", err)
	}
	if err := s.CheckUnaccountedTransfer(ctx); !errors.Is(err, ErrResourceBudgetInactive) {
		t.Fatalf("active quota allowed unaccounted remote payload: %v", err)
	}
	for _, tc := range []struct {
		job                    Job
		dir                    resource.Direction
		request, grant, actual int64
	}{{download, resource.Download, 128, 128, 96}, {upload, resource.Upload, 256, 204, 204}} {
		j, a, err := s.claimForRunner(ctx, time.Minute, false, true)
		if err != nil || j.ID != tc.job.ID {
			t.Fatalf("claim %v %v", j.ID, err)
		}
		bound := resourceAdmissionContext(ctx, a)
		if !LocalTransferBudgetOptedIn(bound, j) || LocalTransferBudgetOptedIn(ctx, j) {
			t.Fatal("runner admission is not invocation bound")
		}
		if hooks, err := s.NewLocalTransferBudgetHooks(ctx, j, tc.dir, 0); hooks != nil || !errors.Is(err, ErrResourceBudgetInactive) {
			t.Fatalf("unarmed authority was created: %v", err)
		}
		hooks, err := s.NewLocalTransferBudgetHooks(bound, j, tc.dir, 0)
		if err != nil {
			t.Fatal(err)
		}
		r, err := hooks.Begin(bound, tc.dir, tc.request)
		if err != nil || r.Grant.Bytes != tc.grant {
			t.Fatalf("shared budget grant: %v", err)
		}
		// The upload owns the last grant; its mutation boundary must not
		// mistake that same reservation for a second competing request.
		if err = s.CheckRunnerTransferAdmission(bound, j); err != nil {
			t.Fatal(err)
		}
		if tc.dir == resource.Upload {
			if err = s.BeginEffect(bound, j.ID, j.LeaseToken); err != nil {
				t.Fatal(err)
			}
		}
		if err = r.Finish(tc.actual); err != nil {
			t.Fatal(err)
		}
		r.Cancel()
		if tc.dir == resource.Upload {
			if next, e := hooks.Begin(bound, tc.dir, 1); next != nil || !errors.Is(e, transferbudget.ErrDenied) {
				t.Fatalf("additional payload escaped quota: %v", e)
			}
		}
		if err = s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, nil, ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := s.claimForRunner(ctx, time.Minute, false, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("quota exhausted but next payload admitted: %v", err)
	}
	got, err := s.Get(ctx, blocked.ID)
	if err != nil || got.State != Queued || got.Attempts != 0 || got.Error != resourceWaitUpload {
		t.Fatalf("quota wait consumed work: %+v %v", got, err)
	}
	usage, err := s.ResourceBudgetUsage(ctx)
	if err != nil || !usage.Daily.Complete || usage.Daily.MeasuredDownloadBytes != 96 || usage.Daily.MeasuredUploadBytes != 204 || usage.Daily.ChargeBytes != 300 || usage.Monthly.ChargeBytes != 300 {
		t.Fatalf("combined measured usage: %+v %v", usage, err)
	}
}

func TestResourceBudgetUnaccountedRemotePatchFence(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	if err := s.CheckUnaccountedTransfer(ctx); err != nil {
		t.Fatal(err)
	}
	initial, err := s.ResourceSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	patch, err := resource.DecodePatch([]byte(`{"expected_revision":0,"transfer":{"daily_bytes":1024}}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.PatchResourcesWithUnaccountedRemote(ctx, initial.DataID, patch); !errors.Is(err, ErrConflict) {
		t.Fatalf("unaccounted remote policy change: %v", err)
	}
	if got, e := s.ResourceSnapshot(ctx); e != nil || got != initial {
		t.Fatalf("denied patch changed settings or revision: %v", e)
	}
	if _, err = s.PatchResources(ctx, initial.DataID, patch); err != nil {
		t.Fatal(err)
	}
	if err = s.CheckUnaccountedTransfer(ctx); !errors.Is(err, ErrResourceBudgetInactive) {
		t.Fatalf("configured policy admitted unaccounted remote: %v", err)
	}
}

func TestResourceBudgetFullLocalPayloadDrift(t *testing.T) {
	ctx := context.Background()
	s, _ := budgetTestStore(t)
	if err := s.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := s.StartResourceBudgetCoverage(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
	resourceAdmissionJob(t, s, "", "youtube_upload", "drift", 0)
	j, a, err := s.claimForRunner(ctx, time.Minute, false, true)
	if err != nil {
		t.Fatal(err)
	}
	bound := resourceAdmissionContext(ctx, a)
	hooks, err := s.NewLocalTransferBudgetHooks(bound, j, resource.Upload, 0)
	if err != nil {
		t.Fatal(err)
	}
	r, err := hooks.Begin(bound, resource.Upload, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Cancel()
	// Simulate durable payload drift while retaining the live lease.
	if _, err = s.db.ExecContext(ctx, "UPDATE jobs SET payload=? WHERE id=?", `{"changed":true}`, j.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.CheckRunnerTransferAdmission(bound, j); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("request boundary accepted drift: %v", err)
	}
	if err = s.BeginEffect(bound, j.ID, j.LeaseToken); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("mutation boundary accepted drift: %v", err)
	}
	if next, e := hooks.Begin(bound, resource.Upload, 1); next != nil || !errors.Is(e, transferbudget.ErrUncertain) {
		t.Fatalf("new bytes authorized after drift: %v", e)
	}
	// A body already consumed 17 bytes. Do not discard that fact because the
	// job's payload changed; the original reservation remains authoritative.
	if err = r.Finish(17); err != nil {
		t.Fatal(err)
	}
	chunk, err := s.GetResourceBudgetChunk(ctx, j.ID, r.Grant.OperationID)
	if err != nil || chunk.ActualBytes == nil || *chunk.ActualBytes != 17 {
		t.Fatalf("settlement lost: %+v %v", chunk, err)
	}
}
