package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/download"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
	"github.com/whiteexcellent/vod-automation/internal/resource"
	"github.com/whiteexcellent/vod-automation/internal/transferbudget"
)

func TestCoreDownloadBudgetUnarmedAndUnmigrated(t *testing.T) {
	for _, kind := range []string{"media_download", "media_hls_download"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			f := newCoreDownloadFixture(t, kind)
			if h, e := downloadAccountingHooks(ctx, f.store, f.job, 0, false); e != nil || h != nil {
				t.Fatalf("legacy handler changed: hooks=%v error=%v", h, e)
			}
			if h, e := downloadAccountingHooks(ctx, f.store, f.job, 1024, false); e != nil || h != nil {
				t.Fatalf("legacy low-rate handler changed: hooks=%v error=%v", h, e)
			}
			if h, e := downloadAccountingHooks(ctx, f.store, f.job, 0, true); !errors.Is(e, jobs.ErrResourceBudgetInactive) || h != nil {
				t.Fatalf("explicit opt-in fell back to unmetered transfer: hooks=%v error=%v", h, e)
			}
			settings := resource.Default()
			settings.Transfer.DailyBytes = 4096
			if e := f.store.SetResources(ctx, settings); e != nil {
				t.Fatal(e)
			}
			out := (MediaJobs{Library: f.library}).runDownload(ctx, f.job, func(int) error {
				t.Fatal("uncovered policy reached dispatch")
				return nil
			}, func(context.Context, string) (media.MediaInfo, error) {
				t.Fatal("uncovered policy reached probe")
				return media.MediaInfo{}, nil
			})
			if out.State != jobs.NeedsReview || !out.RequireCheckpoint || out.Retry != nil || !strings.Contains(out.Message, "no transfer started") {
				t.Fatalf("uncovered policy escaped gate %+v", out)
			}
			requireNoAsset(t, f)
			status, e := f.store.ResourceBudgetStatus(ctx)
			if e != nil || status.SchemaPresent || status.Rows != 0 || status.CoverageStart != nil {
				t.Fatalf("handler automatically migrated or activated ledger: %+v %v", status, e)
			}
		})
	}
}

// Activation is exclusively a fixture operation on the temporary Store. The
// ordinary handler must still refuse active coverage without a trusted opt-in.
func activateCoreBudgetFixture(t *testing.T, f *coreDownloadFixture) {
	t.Helper()
	ctx := context.Background()
	// Preserve a ready receipt, then explicitly queue this same job after the
	// pause/migration. No real transport is needed to test the Core seam.
	f.finish(t, jobs.NeedsReview, nil)
	f.writeReceipt(t, download.CheckpointReady, false)
	if e := f.store.SetPaused(ctx, true); e != nil {
		t.Fatal(e)
	}
	dir := filepath.Dir(f.library.Path)
	if _, e := f.store.MigrateResourceBudgetV1WithBackup(ctx, filepath.Join(dir, "jobs.sqlite"), filepath.Join(dir, "before-budget.sqlite"), filepath.Join(dir, "budget-marker.json")); e != nil {
		t.Fatal(e)
	}
	if e := f.store.StartResourceBudgetCoverage(ctx); e != nil {
		t.Fatal(e)
	}
	if _, e := f.store.ResumeDownload(ctx, f.job, jobs.DownloadResumeCheckpoint); e != nil {
		t.Fatal(e)
	}
	if e := f.store.SetPaused(ctx, false); e != nil {
		t.Fatal(e)
	}
	var e error
	f.job, e = f.store.Claim(ctx, time.Minute)
	if e != nil || !f.job.DownloadResumeRequired || f.job.Kind != "media_download" && f.job.Kind != "media_hls_download" {
		t.Fatalf("fixture claim %+v %v", f.job, e)
	}
}

func TestCoreDownloadBudgetExplicitOptInReadyReceiptAndQualityFence(t *testing.T) {
	for _, kind := range []string{"media_download", "media_hls_download"} {
		for _, badQuality := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/bad_quality=%t", kind, badQuality), func(t *testing.T) {
				ctx := context.Background()
				f := newCoreDownloadFixture(t, kind)
				activateCoreBudgetFixture(t, f)
				m := MediaJobs{Library: f.library}
				// Active DB metadata is never equivalent to caller authority.
				out := m.runDownload(ctx, f.job, func(int) error { t.Fatal("unarmed dispatch"); return nil }, func(context.Context, string) (media.MediaInfo, error) {
					t.Fatal("unarmed probe")
					return media.MediaInfo{}, nil
				})
				if out.State != jobs.NeedsReview || !out.RequireCheckpoint || out.Retry != nil {
					t.Fatalf("active DB enabled ordinary handler %+v", out)
				}
				if h, e := downloadAccountingHooks(ctx, f.store, f.job, 0, true); e != nil || h == nil {
					t.Fatalf("explicit fixture authority did not bind durable hooks: %v %v", h, e)
				}
				if h, e := downloadAccountingHooks(ctx, f.store, f.job, 1024, true); e == nil || h != nil {
					t.Fatalf("unrepresentable ledger rate admitted: %v %v", h, e)
				}
				if h, e := downloadAccountingHooks(ctx, f.store, f.job, 1024, false); e == nil || h != nil {
					t.Fatalf("low legacy rate bypassed active authority: %v %v", h, e)
				}
				// Scope-only hooks cannot claim a global daily or monthly quota.
				for _, monthly := range []bool{false, true} {
					settings := resource.Default()
					if monthly {
						settings.Transfer.MonthlyBytes = 4096
					} else {
						settings.Transfer.DailyBytes = 4096
					}
					if e := f.store.SetResources(ctx, settings); e != nil {
						t.Fatal(e)
					}
					if h, e := downloadAccountingHooks(ctx, f.store, f.job, 0, true); e == nil || h != nil {
						t.Fatalf("local seam accepted global quota: %v %v", h, e)
					}
				}
				if e := f.store.SetResources(ctx, resource.Default()); e != nil {
					t.Fatal(e)
				}
				proof, e := download.InspectCheckpoint(ctx, f.req(t), f.hls)
				if e != nil || proof.State != download.CheckpointReady {
					t.Fatalf("ready proof changed %+v %v", proof, e)
				}
				out = m.runDownloadWithAccounting(ctx, f.job, func(p int) error { return f.store.Progress(ctx, f.job.ID, f.job.LeaseToken, p) }, func(c context.Context, path string) (media.MediaInfo, error) {
					info, e := fixtureProbe(c, path)
					if badQuality {
						info.Streams[0].Width = 0
					}
					return info, e
				}, true)
				if badQuality {
					if out.State != jobs.NeedsReview || !out.RequireCheckpoint || out.Retry != nil {
						t.Fatalf("bad quality bypassed %+v", out)
					}
					requireNoAsset(t, f)
				} else if out.State != jobs.Succeeded {
					t.Fatalf("valid ready receipt rejected %+v", out)
				}
				published, e := download.InspectCheckpoint(ctx, f.req(t), f.hls)
				if e != nil || published.State != download.CheckpointPublished || published.Result != proof.Result {
					t.Fatalf("publication proof %+v %v", published, e)
				}
				status, e := f.store.ResourceBudgetStatus(ctx)
				if e != nil || status.Rows != 0 {
					t.Fatalf("local-only replay charged payload: %+v %v", status, e)
				}
			})
		}
	}
}

func TestCoreDownloadBudgetFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		cause   error
		message string
	}{
		{transferbudget.ErrDenied, "budget denied"},
		{transferbudget.ErrExpired, "grant expired"},
		{transferbudget.ErrUncertain, "accounting is uncertain"},
		{errors.Join(transferbudget.ErrUncertain, download.ErrCheckpoint, download.ErrSpace), "accounting is uncertain"},
		{errors.Join(transferbudget.ErrDenied, download.ErrCheckpoint, download.ErrSpace), "accounting is uncertain"},
	} {
		f := newCoreDownloadFixture(t, "media_download")
		out := downloadFailure(context.Background(), f.req(t), false, tc.cause)
		if out.State != jobs.NeedsReview || !out.RequireCheckpoint || out.Retry != nil || !strings.Contains(out.Message, tc.message) {
			t.Fatalf("blocked cause=%v outcome=%+v", tc.cause, out)
		}
		if _, e := os.Stat(f.req(t).Destination); !errors.Is(e, os.ErrNotExist) {
			t.Fatal("classification published output", e)
		}
	}
}

func TestCoreDownloadBudgetStopsWhenGlobalQuotaConfiguredDuringOptIn(t *testing.T) {
	ctx := context.Background()
	f := newCoreDownloadFixture(t, "media_download")
	activateCoreBudgetFixture(t, f)
	hooks, err := downloadAccountingHooks(ctx, f.store, f.job, 0, true)
	if err != nil || hooks == nil {
		t.Fatal(err)
	}
	grant, err := hooks.Begin(ctx, resource.Download, 64)
	if err != nil {
		t.Fatal(err)
	}
	defer grant.Cancel()
	if err = grant.Finish(32); err != nil {
		t.Fatal(err)
	}
	for _, monthly := range []bool{false, true} {
		settings := resource.Default()
		if monthly {
			settings.Transfer.MonthlyBytes = 4096
		} else {
			settings.Transfer.DailyBytes = 4096
		}
		if err = f.store.SetResources(ctx, settings); err != nil {
			t.Fatal(err)
		}
		if r, e := hooks.Begin(ctx, resource.Download, 64); r != nil || !errors.Is(e, transferbudget.ErrDenied) {
			t.Fatalf("existing scoped hooks admitted global quota: %v %v", r, e)
		}
	}
	status, err := f.store.ResourceBudgetStatus(ctx)
	if err != nil || status.Rows != 1 {
		t.Fatalf("denied read added ledger rows %+v %v", status, err)
	}
}

func TestCoreDownloadBudgetPriorUnresolvedAndRestoredContinuity(t *testing.T) {
	for _, restored := range []bool{false, true} {
		t.Run(fmt.Sprintf("restored=%t", restored), func(t *testing.T) {
			ctx := context.Background()
			f := newCoreDownloadFixture(t, "media_download")
			activateCoreBudgetFixture(t, f)
			hooks, err := downloadAccountingHooks(ctx, f.store, f.job, 0, true)
			if err != nil || hooks == nil {
				t.Fatal(err)
			}
			grant, err := hooks.Begin(ctx, resource.Download, 64)
			if err != nil {
				t.Fatal(err)
			}
			// Deliberately leave an unresolved durable reservation. Canceling
			// the grant context is not settlement or proof of zero bytes.
			grant.Cancel()
			id := grant.Grant.OperationID
			old := f.job
			f.finish(t, jobs.NeedsReview, nil)
			if restored {
				// Test-only marker on this temporary database, modeling the
				// restore owner's contract. Not a portable backup E2E test.
				db, e := sql.Open("sqlite", filepath.Join(filepath.Dir(f.library.Path), "jobs.sqlite"))
				if e != nil {
					t.Fatal(e)
				}
				_, e = db.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,?)", jobs.ResourceBudgetRestoreKey, jobs.ResourceBudgetRestoreUnverified)
				closeErr := db.Close()
				if e != nil || closeErr != nil {
					t.Fatal(e, closeErr)
				}
			}
			if _, err = f.store.ResumeDownload(ctx, f.job, jobs.DownloadResumeCheckpoint); err != nil {
				t.Fatal(err)
			}
			f.job, err = f.store.Claim(ctx, time.Minute)
			if err != nil || f.job.ID != old.ID || f.job.Attempts != old.Attempts+1 {
				t.Fatalf("new attempt %+v %v", f.job, err)
			}
			want := jobs.ErrResourceBudgetUnresolved
			if restored {
				want = jobs.ErrResourceBudgetContinuity
			}
			for _, optedIn := range []bool{false, true} {
				if h, e := downloadAccountingHooks(ctx, f.store, f.job, 0, optedIn); h != nil || !errors.Is(e, want) {
					t.Fatalf("optedIn=%v restored=%v unresolved state allowed: %v %v", optedIn, restored, h, e)
				}
				out := (MediaJobs{Library: f.library}).runDownloadWithAccounting(ctx, f.job, func(int) error {
					t.Fatal("unverified accounting reached dispatch")
					return nil
				}, func(context.Context, string) (media.MediaInfo, error) {
					t.Fatal("unverified accounting reached probe")
					return media.MediaInfo{}, nil
				}, optedIn)
				if out.State != jobs.NeedsReview || !out.RequireCheckpoint || out.Retry != nil {
					t.Fatalf("unverified accounting outcome %+v", out)
				}
			}
			row, err := f.store.GetResourceBudgetChunk(ctx, f.job.ID, id)
			if err != nil || row.ActualBytes != nil || row.GrantedBytes != 64 || row.Attempt != old.Attempts {
				t.Fatalf("unresolved charge lost %+v %v", row, err)
			}
			proof, err := download.InspectCheckpoint(ctx, f.req(t), false)
			if err != nil || proof.State != download.CheckpointReady {
				t.Fatalf("ready receipt mutated %+v %v", proof, err)
			}
			requireNoAsset(t, f)
		})
	}
}

func TestCoreDownloadBudgetRunnerOptInUsesOrdinaryHandler(t *testing.T) {
	for _, kind := range []string{"media_download", "media_hls_download"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			f := newCoreDownloadFixture(t, kind)
			activateCoreBudgetFixture(t, f)
			f.finish(t, jobs.NeedsReview, nil)
			if proof, err := download.InspectCheckpoint(ctx, f.req(t), f.hls); err != nil || proof.State != download.CheckpointReady {
				t.Fatalf("fixture must be fully local and ready: %+v %v", proof, err)
			}
			if _, err := f.store.ResumeDownload(ctx, f.job, jobs.DownloadResumeCheckpoint); err != nil {
				t.Fatal(err)
			}
			bus := jobs.NewBus()
			events, unsubscribe := bus.Subscribe()
			defer unsubscribe()
			runner := jobs.Runner{
				Store: f.store, Bus: bus, LocalDownloadBudgetOptIn: true,
				Handlers: map[string]jobs.Handler{kind: func(c context.Context, j jobs.Job, progress func(int) error) jobs.Outcome {
					if !jobs.LocalDownloadBudgetOptedIn(c, j) {
						t.Error("runner did not bind its local authority to the ordinary handler")
						return jobs.Outcome{State: jobs.NeedsReview}
					}
					return (MediaJobs{Library: f.library}).runDownload(c, j, progress, fixtureProbe)
				}},
			}
			runCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				runner.Run(runCtx)
			}()
			defer func() { cancel(); <-done }()
			for {
				select {
				case event := <-events:
					if event.ID != f.job.ID || event.State == jobs.Running || event.State == jobs.Queued {
						continue
					}
					cancel()
					<-done
					got, err := f.store.Get(ctx, f.job.ID)
					if err != nil || event.State != jobs.Succeeded || got.State != jobs.Succeeded || got.Attempts != f.job.Attempts+1 {
						t.Fatalf("ordinary handler did not complete local receipt: %+v %v", got, err)
					}
					status, err := f.store.ResourceBudgetStatus(ctx)
					if err != nil || status.Rows != 0 {
						t.Fatalf("ready receipt replay charged network payload: %+v %v", status, err)
					}
					return
				case <-runCtx.Done():
					t.Fatal("runner did not complete ready receipt")
				}
			}
		})
	}
}
