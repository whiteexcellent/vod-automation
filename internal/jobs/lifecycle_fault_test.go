package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func p0Runner(s *Store, kind string, handler Handler) *Runner {
	return &Runner{Store: s, Bus: NewBus(), Logger: slog.Default(), Handlers: map[string]Handler{kind: handler}}
}

func TestP0WorkflowHundredConcurrentDeliveries(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "dedup.sqlite")
	a, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	spec := workflowFixture()
	spec.AccountID, spec.UploadTitle, spec.MadeForKids = "", "", nil
	type result struct {
		workflow Workflow
		created  bool
		err      error
	}
	results := make(chan result, 100)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, store := range []*Store{a, b, a, b} {
		wg.Add(1)
		go func(s *Store) {
			defer wg.Done()
			<-start
			for range 25 {
				w, created, err := s.CreateWorkflow(ctx, spec)
				results <- result{w, created, err}
			}
		}(store)
	}
	close(start)
	wg.Wait()
	close(results)
	var workflowID, downloadID string
	createdCount := 0
	for result := range results {
		if result.err != nil {
			t.Errorf("duplicate delivery did not resolve: %v", result.err)
			continue
		}
		if workflowID == "" {
			workflowID, downloadID = result.workflow.ID, result.workflow.DownloadJobID
		}
		if result.workflow.ID != workflowID || result.workflow.DownloadJobID != downloadID {
			t.Error("same source produced different workflow or job identity")
		}
		if result.created {
			createdCount++
		}
	}
	workflows, _, err := a.Workflows(ctx, "", 10)
	if err != nil || len(workflows) != 1 || createdCount != 1 {
		t.Fatalf("workflows=%d creations=%d err=%v", len(workflows), createdCount, err)
	}
	queued, _, err := a.List(ctx, "", 10)
	if err != nil || len(queued) != 1 || queued[0].ID != downloadID {
		t.Fatalf("duplicate or missing jobs: %+v %v", queued, err)
	}
}

func TestP0RetryDelayPersistsAndDoesNotBlockOtherWork(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "retry.sqlite")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	first := claimTestJob(t, s, "retry-p0")
	handler := func(_ context.Context, _ Job, progress func(int) error) Outcome {
		if err := progress(40); err != nil {
			t.Errorf("progress: %v", err)
		}
		return Outcome{State: Failed, Message: "Synthetic temporary read failure", Retry: &RetryDirective{After: 30 * time.Minute}}
	}
	before := time.Now()
	p0Runner(s, first.Kind, handler).execute(ctx, first)
	current, err := s.Get(ctx, first.ID)
	if err != nil || current.State != Queued || current.Progress != 0 || current.Attempts != 1 || current.LeaseToken != "" {
		t.Fatalf("retry transition: %+v %v", current, err)
	}
	var persisted int64
	if err := s.db.QueryRowContext(ctx, "SELECT retry_not_before_ms FROM jobs WHERE id=?", first.ID).Scan(&persisted); err != nil {
		t.Fatal(err)
	}
	if persisted < before.Add(30*time.Minute).UnixMilli() {
		t.Fatalf("provider delay shortened: %v", time.UnixMilli(persisted))
	}
	// Manual scheduling and a process restart must not bypass a provider delay.
	if _, err := s.SetSchedule(ctx, first.ID, Schedule{Priority: 1}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	var reopened int64
	if err := s.db.QueryRowContext(ctx, "SELECT retry_not_before_ms FROM jobs WHERE id=?", first.ID).Scan(&reopened); err != nil || reopened != persisted {
		t.Fatalf("lost retry timing: %d != %d, %v", reopened, persisted, err)
	}
	other := claimTestJob(t, s, "unrelated-p0")
	if err := s.Finish(ctx, other.ID, other.LeaseToken, Succeeded, nil, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(ctx, time.Minute); !errors.Is(err, ErrNotFound) {
		t.Fatalf("retry claimed before due: %v", err)
	}
	// Fault injection advances only this test row's eligibility, avoiding an
	// actual 30-minute wait. Each attempt retains the original identity.
	for attempt := 2; attempt <= maxAutomaticAttempts; attempt++ {
		if _, err := s.db.ExecContext(ctx, "UPDATE jobs SET retry_not_before_ms=0 WHERE id=?", first.ID); err != nil {
			t.Fatal(err)
		}
		job, err := s.Claim(ctx, time.Minute)
		if err != nil || job.ID != first.ID || job.Attempts != attempt || job.LeaseToken == first.LeaseToken {
			t.Fatalf("attempt %d: %+v %v", attempt, job, err)
		}
		if err := s.Finish(ctx, first.ID, first.LeaseToken, Succeeded, nil, ""); !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("stale owner wrote across retries: %v", err)
		}
		p0Runner(s, job.Kind, handler).execute(ctx, job)
	}
	current, err = s.Get(ctx, first.ID)
	if err != nil || current.State != Failed || current.Attempts != maxAutomaticAttempts {
		t.Fatalf("attempt budget exceeded: %+v %v", current, err)
	}
	if _, err := s.Claim(ctx, time.Minute); !errors.Is(err, ErrNotFound) {
		t.Fatalf("exhausted job still dispatchable: %v", err)
	}
}

func TestP0RetryFailsClosedForMutationsAndEffectEvidence(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"youtube_upload", "youtube_metadata", "youtube_thumbnail", "youtube_playlist_add", "custom", "media_probe"} {
		t.Run(kind, func(t *testing.T) {
			s := testStore(t)
			if _, _, err := s.Create(ctx, Request{Kind: kind, Key: "retry-forbidden"}); err != nil {
				t.Fatal(err)
			}
			j, err := s.Claim(ctx, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			want := Failed
			var result json.RawMessage
			if kind == "youtube_upload" {
				if err := s.BeginEffect(ctx, j.ID, j.LeaseToken); err != nil {
					t.Fatal(err)
				}
				want = NeedsReview
			}
			if kind == "media_probe" {
				result = json.RawMessage(`{"possible_effect":true}`)
			}
			p0Runner(s, kind, func(context.Context, Job, func(int) error) Outcome {
				return Outcome{State: Failed, Result: result, Retry: &RetryDirective{After: time.Second}}
			}).execute(ctx, j)
			got, err := s.Get(ctx, j.ID)
			if err != nil || got.State != want || got.Attempts != 1 || string(got.Result) != string(result) {
				t.Fatalf("unsafe retry: %+v %v", got, err)
			}
			if _, err := s.Claim(ctx, time.Minute); !errors.Is(err, ErrNotFound) {
				t.Fatalf("unsafe automatic dispatch: %v", err)
			}
		})
	}
}

func TestP0RetryCancellationAndStaleLease(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	j := claimTestJob(t, s, "retry-cancel")
	if _, err := s.Cancel(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.scheduleRetry(ctx, j.ID, j.LeaseToken, RetryDirective{}, "temporary"); ok || !errors.Is(err, ErrCancelRequested) {
		t.Fatalf("canceled retry scheduled: %v %v", ok, err)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE jobs SET lease_until_ms=0 WHERE id=?", j.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.scheduleRetry(ctx, j.ID, j.LeaseToken, RetryDirective{}, "temporary"); ok || !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale retry scheduled: %v %v", ok, err)
	}
	if n, err := s.RecoverExpired(ctx); n != 1 || err != nil {
		t.Fatalf("recovery: %d %v", n, err)
	}
	got, err := s.Get(ctx, j.ID)
	if err != nil || got.State != NeedsReview || !got.CancelRequested {
		t.Fatalf("lost cancellation or uncertainty: %+v %v", got, err)
	}
}

func TestP0RetryCannotDiscardRegisteredDownload(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	if _, _, err := s.Create(ctx, Request{Kind: "media_download", Key: "download-registered"}); err != nil {
		t.Fatal(err)
	}
	j, err := s.Claim(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// Register the durable output record but inject a failed handler report.
	// A contradictory no-effect directive must not authorize another download.
	if _, err := s.AddAsset(ctx, Asset{ID: j.ID, Name: "fixture.mp4", Filename: j.ID + ".mp4", Bytes: 123, SHA256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}); err != nil {
		t.Fatal(err)
	}
	p0Runner(s, j.Kind, func(context.Context, Job, func(int) error) Outcome {
		return Outcome{State: Failed, Retry: &RetryDirective{}}
	}).execute(ctx, j)
	got, err := s.Get(ctx, j.ID)
	if err != nil || got.State != NeedsReview {
		t.Fatalf("registered download not quarantined: %+v %v", got, err)
	}
	if _, err := s.Claim(ctx, time.Minute); !errors.Is(err, ErrNotFound) {
		t.Fatalf("registered download automatically dispatched: %v", err)
	}
}

func TestP0JobDeadlineAndPanicStayReviewOnly(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"deadline", "panic"} {
		t.Run(mode, func(t *testing.T) {
			s := testStore(t)
			j := claimTestJob(t, s, mode)
			r := p0Runner(s, j.Kind, func(c context.Context, _ Job, _ func(int) error) Outcome {
				if mode == "panic" {
					panic("synthetic handler fault")
				}
				<-c.Done()
				if !errors.Is(c.Err(), context.DeadlineExceeded) {
					t.Errorf("deadline missing: %v", c.Err())
				}
				return Outcome{State: Failed, Message: "timeout", Retry: &RetryDirective{}}
			})
			r.Timeouts = map[string]time.Duration{j.Kind: 50 * time.Millisecond}
			r.execute(ctx, j)
			got, err := s.Get(ctx, j.ID)
			if err != nil || got.State != NeedsReview || got.Attempts != 1 || got.LeaseToken != "" || got.CancelRequested {
				t.Fatalf("ambiguous timeout/panic: %+v %v", got, err)
			}
			if _, err := s.Claim(ctx, time.Minute); !errors.Is(err, ErrNotFound) {
				t.Fatalf("ambiguous job automatically retried: %v", err)
			}
		})
	}
}

func TestP0BackoffBoundsAndProviderMinimum(t *testing.T) {
	for attempt := 1; attempt < maxAutomaticAttempts; attempt++ {
		for _, id := range []string{"alpha", "bravo", "charlie"} {
			j := Job{Kind: "media_download", ID: id, Attempts: attempt}
			base := (5 * time.Second) << (attempt - 1)
			delay, ok := retryDelay(j, RetryDirective{})
			if !ok || delay < base || delay > base+base/2 {
				t.Fatalf("attempt %d jitter=%v allowed=%v", attempt, delay, ok)
			}
			if delay, ok := retryDelay(j, RetryDirective{After: time.Hour}); !ok || delay < time.Hour {
				t.Fatalf("provider delay shortened: %v %v", delay, ok)
			}
			if _, ok := retryDelay(j, RetryDirective{After: maxRetryDelay + time.Second}); ok {
				t.Fatal("unbounded provider delay shortened or accepted")
			}
		}
	}
}
