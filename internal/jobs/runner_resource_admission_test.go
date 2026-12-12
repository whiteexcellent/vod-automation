package jobs

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/resource"
)

func resourceAdmissionJob(t *testing.T, s *Store, channel, kind, key string, priority int) Job {
	t.Helper()
	j, fresh, err := s.Create(context.Background(), Request{
		ChannelID: channel, Kind: kind, Key: key, Schedule: Schedule{Priority: priority},
	})
	if err != nil || !fresh {
		t.Fatalf("create: %v %v", fresh, err)
	}
	return j
}

func resourceAdmissionContext(ctx context.Context, a *runnerTransferAdmission) context.Context {
	return context.WithValue(ctx, runnerTransferAdmissionKey{}, a)
}

func TestRunnerResourceAdmissionTwoChannelsDiskAndNetworkWaitRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "admission.sqlite")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	other, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	a := queueChannel(t, s, "alpha")
	b := queueChannel(t, s, "bravo")
	upload := resourceAdmissionJob(t, s, a.ID, "youtube_upload", "disk-wait", 1)
	j, admission, err := s.claimForRunner(ctx, time.Minute, false)
	if err != nil || j.ID != upload.ID || admission == nil {
		t.Fatalf("legacy upload claim: %v", err)
	}
	// The initial upload stops at disk reserve, before any provider effect.
	r := Runner{Store: s, Bus: NewBus(), Logger: slog.Default(), Handlers: map[string]Handler{
		"youtube_upload": func(context.Context, Job, func(int) error) Outcome {
			return Outcome{State: WaitingSpace, Message: "synthetic disk reserve"}
		},
	}}
	r.execute(resourceAdmissionContext(ctx, admission), j)
	waiting, err := s.Get(ctx, upload.ID)
	if err != nil || waiting.State != WaitingSpace || !waiting.FreshUploadRetry {
		t.Fatalf("disk wait lost fresh evidence: %v", err)
	}
	if _, err = s.Requeue(ctx, waiting.ID, WaitingSpace); err != nil {
		t.Fatal(err)
	}
	download := resourceAdmissionJob(t, s, b.ID, "media_download", "network-wait", 0)
	local := resourceAdmissionJob(t, s, b.ID, "media_probe", "local-work", -1)
	// Preserve a pre-existing retry diagnostic while adding the new wait line.
	if _, err = s.db.ExecContext(ctx, "UPDATE jobs SET error=? WHERE id=?", "previous network retry diagnostic", download.ID); err != nil {
		t.Fatal(err)
	}
	settings := resource.Default()
	settings.Transfer.DailyBytes = 4096
	if err = other.SetResources(ctx, settings); err != nil {
		t.Fatal(err)
	}
	// Two independent production Runners contend for the same queue.
	runCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	bus := NewBus()
	events, unsubscribe := bus.Subscribe()
	defer unsubscribe()
	started, release := make(chan struct{}, 2), make(chan struct{})
	var calls, networkEffects atomic.Int32
	localHandler := func(c context.Context, got Job, _ func(int) error) Outcome {
		calls.Add(1)
		if got.ID != local.ID || got.ChannelID != b.ID {
			t.Error("wrong local job")
		}
		started <- struct{}{}
		select {
		case <-release:
			return Outcome{State: Succeeded}
		case <-c.Done():
			return Outcome{State: NeedsReview, Message: "fixture canceled"}
		}
	}
	networkHandler := func(context.Context, Job, func(int) error) Outcome {
		networkEffects.Add(1)
		return Outcome{State: NeedsReview, Message: "unexpected external effect"}
	}
	handlers := map[string]Handler{"media_probe": localHandler, "media_download": networkHandler, "youtube_upload": networkHandler}
	var wg sync.WaitGroup
	for _, store := range []*Store{s, other} {
		worker := &Runner{Store: store, Bus: bus, Handlers: handlers, Logger: slog.Default()}
		wg.Add(1)
		go func() { defer wg.Done(); worker.Run(runCtx) }()
	}
	defer func() { cancel(); wg.Wait() }()
	select {
	case <-started:
	case <-runCtx.Done():
		t.Fatal("eligible local job was starved by blocked transfers")
	}
	if _, _, err = other.claimForRunner(ctx, time.Minute, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second live claim was possible: %v", err)
	}
	close(release)
	for done := false; !done; {
		select {
		case e := <-events:
			done = e.ID == local.ID && e.State == Succeeded
		case <-runCtx.Done():
			t.Fatal("local runner did not complete")
		}
	}
	cancel()
	wg.Wait()
	if calls.Load() != 1 || networkEffects.Load() != 0 {
		t.Fatalf("duplicate or unaccounted effect: local=%d network=%d", calls.Load(), networkEffects.Load())
	}
	for _, expected := range []struct {
		job      Job
		attempts int
		message  string
	}{{upload, 1, resourceWaitUpload}, {download, 0, resourceWaitDownload + "\nprevious network retry diagnostic"}} {
		got, e := s.Get(ctx, expected.job.ID)
		if e != nil || got.State != Queued || got.Attempts != expected.attempts || got.LeaseToken != "" || got.Error != expected.message {
			t.Fatalf("blocked job consumed an attempt or lost wait evidence: %s %d %v", got.State, got.Attempts, e)
		}
		if expected.job.ID == upload.ID && !got.FreshUploadRetry {
			t.Fatal("network wait consumed disk-wait provenance")
		}
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if err = other.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, _, err = reopened.claimForRunner(ctx, time.Minute, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("restart escaped configured policy: %v", err)
	}
	status, err := reopened.ResourceBudgetStatus(ctx)
	if err != nil || status.SchemaPresent || status.Rows != 0 {
		t.Fatalf("dispatch silently activated a budget: %v", err)
	}
	// Explicit settings change, not an automatic quota reset.
	if err = reopened.SetResources(ctx, resource.Default()); err != nil {
		t.Fatal(err)
	}
	j, admission, err = reopened.claimForRunner(ctx, time.Minute, false)
	if err != nil || j.ID != upload.ID || j.Attempts != 2 || !j.FreshUploadRetry || j.Error != "" {
		t.Fatalf("fresh disk continuation was not retained: %v", err)
	}
	// Change away and back while the lease is live. The durable revision,
	// not equality of the final settings, must fence the earlier admission.
	if err = reopened.SetResources(ctx, settings); err != nil {
		t.Fatal(err)
	}
	if err = reopened.SetResources(ctx, resource.Default()); err != nil {
		t.Fatal(err)
	}
	bound := resourceAdmissionContext(ctx, admission)
	if err = reopened.BeginEffect(bound, j.ID, j.LeaseToken); !errors.Is(err, ErrResourceAdmissionChanged) {
		t.Fatalf("stale admission authorized provider effect: %v", err)
	}
	got, err := reopened.Get(ctx, j.ID)
	if err != nil || !got.FreshUploadRetry {
		t.Fatalf("denied effect consumed fresh provenance: %v", err)
	}
	if err = reopened.Finish(ctx, j.ID, j.LeaseToken, NeedsReview, nil, "synthetic stale admission"); err != nil {
		t.Fatal(err)
	}
	j, admission, err = reopened.claimForRunner(ctx, time.Minute, false)
	if err != nil || j.ID != download.ID || j.Attempts != 1 || j.Error != "previous network retry diagnostic" || admission == nil {
		t.Fatalf("wait line was not cleared without losing original diagnostic: %v", err)
	}
	if LocalDownloadBudgetOptedIn(resourceAdmissionContext(ctx, admission), j) {
		t.Fatal("legacy default silently enabled accounting")
	}
	if err = reopened.Finish(ctx, j.ID, j.LeaseToken, NeedsReview, nil, "fixture stopped before I/O"); err != nil {
		t.Fatal(err)
	}
	if _, _, err = reopened.claimForRunner(ctx, time.Minute, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("uncertain effect was automatically retried: %v", err)
	}
}

func TestRunnerResourceAdmissionUnknownNetworkAndRestoreStayBlocked(t *testing.T) {
	ctx := context.Background()
	s, _ := budgetTestStore(t)
	budgetTestStart(t, s) // explicit isolated test fixture only
	j := resourceAdmissionJob(t, s, "", "media_hls_download", "scope-unknown", 0)
	for _, settings := range []resource.Settings{
		{Profile: "balanced", Transfer: resource.TransferSettings{BlockMetered: true}},
		{Profile: "balanced", Transfer: resource.TransferSettings{LiveBytesPerSecond: resource.MinRate}},
		{Profile: "balanced", Transfer: resource.TransferSettings{MonthlyBytes: 4096}},
	} {
		if err := s.SetResources(ctx, settings); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.claimForRunner(ctx, time.Minute, true); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unverified policy admitted local scope: %v", err)
		}
		got, err := s.Get(ctx, j.ID)
		if err != nil || got.Attempts != 0 || !strings.HasPrefix(got.Error, resourceWaitPrefix) {
			t.Fatalf("network wait not durable: %v", err)
		}
	}
	if err := s.SetResources(ctx, resource.Default()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.claimForRunner(ctx, time.Minute, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("active ledger silently enabled ordinary handler: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,?)", ResourceBudgetRestoreKey, ResourceBudgetRestoreUnverified); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.claimForRunner(ctx, time.Minute, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unverified restore admitted scoped transfer: %v", err)
	}
}
