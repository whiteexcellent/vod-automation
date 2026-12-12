package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func recoveryJob(t *testing.T, s *Store, kind, key string) Job {
	t.Helper()
	j, _, err := s.Create(context.Background(), Request{Kind: kind, Key: key, Payload: json.RawMessage(`{"url":"https://example.invalid/media","name":"fixture.mp4"}`)})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := s.Claim(context.Background(), time.Minute)
	if err != nil || claimed.ID != j.ID {
		t.Fatalf("claim: %+v %v", claimed, err)
	}
	return claimed
}

func recoveryGet(t *testing.T, s *Store, id string) Job {
	t.Helper()
	j, err := s.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func recoveryFinish(t *testing.T, s *Store, j Job, state State, result json.RawMessage) Job {
	t.Helper()
	if err := s.Finish(context.Background(), j.ID, j.LeaseToken, state, result, "synthetic recovery fixture"); err != nil {
		t.Fatal(err)
	}
	return recoveryGet(t, s, j.ID)
}

func recoveryNoClaim(t *testing.T, s *Store) {
	t.Helper()
	if _, err := s.Claim(context.Background(), time.Minute); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unexpected dispatch: %v", err)
	}
}

func TestP0DownloadCrashRecoveryRequiresExplicitVerifiedCheckpoint(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "crash.sqlite")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	first := recoveryJob(t, s, "media_download", "crash")
	if _, err := s.ResumeDownload(ctx, first, DownloadResumeCheckpoint); !errors.Is(err, ErrConflict) {
		t.Fatalf("live lease resumed: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE jobs SET lease_until_ms=0 WHERE id=?", first.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := s.RecoverExpired(ctx); n != 1 || err != nil {
		t.Fatalf("recover: %d %v", n, err)
	}
	crashed := recoveryGet(t, s, first.ID)
	if crashed.State != NeedsReview || crashed.Attempts != 1 || crashed.LeaseToken != "" || crashed.CancelRequested {
		t.Fatalf("crash: %+v", crashed)
	}
	recoveryNoClaim(t, s)
	if _, err := s.Requeue(ctx, first.ID, NeedsReview); !errors.Is(err, ErrConflict) {
		t.Fatalf("generic resume bypass: %v", err)
	}
	if _, err := s.ResumeDownload(ctx, crashed, DownloadResumeFresh); !errors.Is(err, ErrConflict) {
		t.Fatalf("crash allowed fresh transfer: %v", err)
	}
	if _, err := s.ResumeDownload(ctx, crashed, DownloadResumeEvidence("unknown")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown evidence: %v", err)
	}
	queued, err := s.ResumeDownload(ctx, crashed, DownloadResumeCheckpoint)
	if err != nil || queued.State != Queued || !queued.DownloadResumeRequired || queued.Attempts != 1 || queued.ID != first.ID {
		t.Fatalf("explicit continuation: %+v %v", queued, err)
	}
	if _, err := s.ResumeDownload(ctx, crashed, DownloadResumeCheckpoint); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale checkpoint approval reused: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := s.Claim(ctx, time.Minute)
	if err != nil || resumed.ID != first.ID || !resumed.DownloadResumeRequired || resumed.Attempts != 2 || string(resumed.Payload) != string(first.Payload) || resumed.LeaseToken == first.LeaseToken {
		t.Fatalf("resumed claim: %+v %v", resumed, err)
	}
	if err := s.Progress(ctx, first.ID, first.LeaseToken, 99); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale owner progress: %v", err)
	}
	if err := s.Finish(ctx, first.ID, first.LeaseToken, Succeeded, nil, "stale"); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale owner completion: %v", err)
	}
}

func TestP0DownloadWaitingSpaceFreshAndCheckpointCannotDowngrade(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	first := recoveryJob(t, s, "media_hls_download", "space")
	waiting := recoveryFinish(t, s, first, WaitingSpace, nil)
	if _, err := s.Requeue(ctx, waiting.ID, WaitingSpace); !errors.Is(err, ErrConflict) {
		t.Fatalf("generic space resume bypass: %v", err)
	}
	queued, err := s.ResumeDownload(ctx, waiting, DownloadResumeFresh)
	if err != nil || queued.DownloadResumeRequired || queued.State != Queued {
		t.Fatalf("verified empty destination: %+v %v", queued, err)
	}
	j, err := s.Claim(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	waiting = recoveryFinish(t, s, j, WaitingSpace, nil)
	queued, err = s.ResumeDownload(ctx, waiting, DownloadResumeCheckpoint)
	if err != nil || !queued.DownloadResumeRequired {
		t.Fatalf("verified partial: %+v %v", queued, err)
	}
	j, err = s.Claim(ctx, time.Minute)
	if err != nil || !j.DownloadResumeRequired {
		t.Fatalf("claim checkpoint requirement: %+v %v", j, err)
	}
	waiting = recoveryFinish(t, s, j, WaitingSpace, nil)
	if _, err := s.ResumeDownload(ctx, waiting, DownloadResumeFresh); !errors.Is(err, ErrConflict) {
		t.Fatalf("checkpoint requirement downgraded: %v", err)
	}
	if _, err := s.ResumeDownload(ctx, waiting, DownloadResumeCheckpoint); err != nil {
		t.Fatalf("manual recovery after three claims: %v", err)
	}
}

func TestP0DownloadDiskWaitLatchesCheckpointBeforeFirstManualResume(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	j := recoveryJob(t, s, "media_download", "first-disk-wait")
	p0Runner(s, j.Kind, func(context.Context, Job, func(int) error) Outcome {
		return Outcome{State: WaitingSpace, RequireCheckpoint: true, Message: "partial retained"}
	}).execute(ctx, j)
	waiting := recoveryGet(t, s, j.ID)
	if waiting.State != WaitingSpace || !waiting.DownloadResumeRequired {
		t.Fatalf("lost checkpoint requirement at disk wait: %+v", waiting)
	}
	if _, err := s.ResumeDownload(ctx, waiting, DownloadResumeFresh); !errors.Is(err, ErrConflict) {
		t.Fatalf("missing partial mistaken for fresh empty destination: %v", err)
	}
	if _, err := s.ResumeDownload(ctx, waiting, DownloadResumeCheckpoint); err != nil {
		t.Fatal(err)
	}
}

func TestP0DownloadShutdownRetainsKnownCheckpointAndRetryAfter(t *testing.T) {
	ctx, shutdown := context.WithCancel(context.Background())
	defer shutdown()
	s := testStore(t)
	j := recoveryJob(t, s, "media_hls_download", "shutdown-after-response")
	before := time.Now()
	p0Runner(s, j.Kind, func(context.Context, Job, func(int) error) Outcome {
		shutdown()
		return Outcome{State: Failed, Retry: &RetryDirective{After: time.Hour, RequireCheckpoint: true}}
	}).execute(ctx, j)
	review := recoveryGet(t, s, j.ID)
	if review.State != NeedsReview || !review.DownloadResumeRequired || review.CancelRequested || review.RetryNotBefore == nil || review.RetryNotBefore.Before(before.Add(time.Hour)) {
		t.Fatalf("shutdown discarded checkpoint or provider delay: %+v", review)
	}
	recoveryNoClaim(t, s)
	if _, err := s.ResumeDownload(context.Background(), review, DownloadResumeCheckpoint); err != nil {
		t.Fatal(err)
	}
	recoveryNoClaim(t, s)
}

func TestP0DownloadRecoveryCancellationAndRegisteredEvidence(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"cancel-review", "cancel-running", "registered", "result", "cancel-workflow"} {
		t.Run(mode, func(t *testing.T) {
			s := testStore(t)
			var j Job
			if mode == "cancel-workflow" {
				spec := workflowFixture()
				spec.AccountID, spec.UploadTitle, spec.MadeForKids = "", "", nil
				w, _, err := s.CreateWorkflow(ctx, spec)
				if err != nil {
					t.Fatal(err)
				}
				j, err = s.Claim(ctx, time.Minute)
				if err != nil {
					t.Fatal(err)
				}
				review := recoveryFinish(t, s, j, NeedsReview, nil)
				if _, err := s.CancelWorkflow(ctx, w.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := s.ResumeDownload(ctx, review, DownloadResumeCheckpoint); !errors.Is(err, ErrConflict) {
					t.Fatalf("canceled workflow resumed: %v", err)
				}
				recoveryNoClaim(t, s)
				return
			}
			j = recoveryJob(t, s, "media_download", mode)
			var review Job
			switch mode {
			case "cancel-review":
				review = recoveryFinish(t, s, j, NeedsReview, nil)
				if _, err := s.Cancel(ctx, j.ID); err != nil {
					t.Fatal(err)
				}
			case "cancel-running":
				if _, err := s.Cancel(ctx, j.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := s.db.ExecContext(ctx, "UPDATE jobs SET lease_until_ms=0 WHERE id=?", j.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := s.RecoverExpired(ctx); err != nil {
					t.Fatal(err)
				}
				review = recoveryGet(t, s, j.ID)
			case "registered":
				if _, err := s.AddAsset(ctx, Asset{ID: j.ID, Name: "fixture.mp4", Filename: j.ID + ".mp4", Bytes: 123, SHA256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}); err != nil {
					t.Fatal(err)
				}
				review = recoveryFinish(t, s, j, WaitingSpace, nil)
			case "result":
				review = recoveryFinish(t, s, j, Failed, json.RawMessage(`{"effect":"unknown"}`))
			}
			if _, err := s.ResumeDownload(ctx, review, DownloadResumeCheckpoint); !errors.Is(err, ErrConflict) {
				t.Fatalf("unsafe resume: %v", err)
			}
			current := recoveryGet(t, s, j.ID)
			if current.State != NeedsReview || ((mode == "cancel-review" || mode == "cancel-running") && !current.CancelRequested) {
				t.Fatalf("review evidence lost: %+v", current)
			}
			recoveryNoClaim(t, s)
		})
	}
}

func TestP0DownloadRecoveryRetryBudgetAndDelay(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	j := recoveryJob(t, s, "media_download", "budget")
	for attempt := 1; attempt <= maxAutomaticAttempts; attempt++ {
		r := p0Runner(s, j.Kind, func(context.Context, Job, func(int) error) Outcome {
			return Outcome{State: Failed, Retry: &RetryDirective{After: time.Minute, RequireCheckpoint: true}, Message: "temporary"}
		})
		r.execute(ctx, j)
		current := recoveryGet(t, s, j.ID)
		if !current.DownloadResumeRequired || current.Attempts != attempt || current.RetryNotBefore == nil || current.LeaseToken != "" {
			t.Fatalf("retry evidence: %+v", current)
		}
		if attempt == maxAutomaticAttempts {
			if current.State != NeedsReview {
				t.Fatalf("exhausted partial hidden: %+v", current)
			}
			before := *current.RetryNotBefore
			queued, err := s.ResumeDownload(ctx, current, DownloadResumeCheckpoint)
			if err != nil || queued.RetryNotBefore == nil || !queued.RetryNotBefore.Equal(before) || queued.Attempts != attempt {
				t.Fatalf("manual recovery changed retry delay or budget: %+v %v", queued, err)
			}
			recoveryNoClaim(t, s)
		} else if current.State != Queued {
			t.Fatalf("automatic retry not queued: %+v", current)
		}
		if _, err := s.db.ExecContext(ctx, "UPDATE jobs SET retry_not_before_ms=0 WHERE id=?", j.ID); err != nil {
			t.Fatal(err)
		}
		var err error
		j, err = s.Claim(ctx, time.Minute)
		if err != nil || !j.DownloadResumeRequired || j.Attempts != attempt+1 {
			t.Fatalf("retry claim: %+v %v", j, err)
		}
	}
	// The manual allowance is bounded and never resets the persisted attempts.
	for j.Attempts <= maxDownloadAttempts {
		current := recoveryFinish(t, s, j, WaitingSpace, nil)
		queued, err := s.ResumeDownload(ctx, current, DownloadResumeCheckpoint)
		if j.Attempts == maxDownloadAttempts {
			if !errors.Is(err, ErrConflict) {
				t.Fatalf("manual cap bypass: %+v %v", queued, err)
			}
			recoveryNoClaim(t, s)
			break
		}
		if err != nil || queued.Attempts != j.Attempts {
			t.Fatalf("manual attempt: %+v %v", queued, err)
		}
		j, err = s.Claim(ctx, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestP0DownloadRecoveryLongRetryAfterAndConcurrentApproval(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "concurrent.sqlite")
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
	j := recoveryJob(t, a, "media_hls_download", "long-delay")
	long := 9 * 24 * time.Hour
	before := time.Now()
	p0Runner(a, j.Kind, func(context.Context, Job, func(int) error) Outcome {
		return Outcome{State: Failed, Retry: &RetryDirective{After: long, RequireCheckpoint: true}}
	}).execute(ctx, j)
	review := recoveryGet(t, a, j.ID)
	if review.State != NeedsReview || !review.DownloadResumeRequired || review.RetryNotBefore == nil || review.RetryNotBefore.Before(before.Add(long)) {
		t.Fatalf("long Retry-After lost: %+v", review)
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, s := range []*Store{a, b} {
		wg.Add(1)
		go func(store *Store) {
			defer wg.Done()
			_, err := store.ResumeDownload(ctx, review, DownloadResumeCheckpoint)
			results <- err
		}(s)
	}
	wg.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		} else if !errors.Is(err, ErrConflict) {
			t.Fatal(err)
		}
	}
	if successes != 1 {
		t.Fatalf("approved %d concurrent recoveries", successes)
	}
	recoveryNoClaim(t, a)
}
