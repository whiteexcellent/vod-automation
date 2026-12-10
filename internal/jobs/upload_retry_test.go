package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"time"
)

func claimUpload(t *testing.T, s *Store, key string) Job {
	t.Helper()
	ctx := context.Background()
	created, _, err := s.Create(ctx, Request{Kind: "youtube_upload", Key: key, Payload: json.RawMessage(`{"account_id":"account1"}`)})
	if err != nil {
		t.Fatal(err)
	}
	return claimUploadID(t, s, created.ID)
}

func claimUploadID(t *testing.T, s *Store, id string) Job {
	t.Helper()
	j, err := s.Claim(context.Background(), 30*time.Second)
	if err != nil || j.ID != id || j.Kind != "youtube_upload" {
		t.Fatalf("claim upload: %+v %v", j, err)
	}
	return j
}

func assertUploadState(t *testing.T, s *Store, id string, state State, fresh bool) Job {
	t.Helper()
	j, err := s.Get(context.Background(), id)
	if err != nil || j.State != state || j.FreshUploadRetry != fresh {
		t.Fatalf("upload: %+v, err=%v; want state=%s fresh=%v", j, err, state, fresh)
	}
	return j
}

func TestFreshUploadRetryDurableAndConsumedBeforeEffect(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "upload-retry.sqlite")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	j := claimUpload(t, s, "fresh-space")
	if j.FreshUploadRetry {
		t.Fatal("first attempt is not a retry")
	}
	// Runner's initial check is deliberately non-consuming.
	r := Runner{Store: s, Bus: NewBus(), Logger: slog.Default(), Handlers: map[string]Handler{
		j.Kind: func(context.Context, Job, func(int) error) Outcome {
			return Outcome{State: WaitingSpace, Message: "synthetic disk shortage"}
		},
	}}
	r.execute(ctx, j)
	assertUploadState(t, s, j.ID, WaitingSpace, true)
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	other, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	assertUploadState(t, other, j.ID, WaitingSpace, true)
	for i := 0; i < 2; i++ {
		q, err := other.Requeue(ctx, j.ID, WaitingSpace)
		if err != nil || !q.FreshUploadRetry {
			t.Fatalf("retry queue: %+v %v", q, err)
		}
		j = claimUploadID(t, other, j.ID)
		if !j.FreshUploadRetry || j.Attempts != i+2 {
			t.Fatalf("retry claim: %+v", j)
		}
		if err = other.CheckLease(ctx, j.ID, j.LeaseToken); err != nil {
			t.Fatal(err)
		}
		if err = other.Progress(ctx, j.ID, j.LeaseToken, 5); err != nil {
			t.Fatal(err)
		}
		assertUploadState(t, other, j.ID, Running, true)
		if i == 0 {
			if err = other.Finish(ctx, j.ID, j.LeaseToken, WaitingSpace, nil, "still no space"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err = other.BeginEffect(ctx, j.ID, "stale"); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale effect: %v", err)
	}
	assertUploadState(t, other, j.ID, Running, true)
	if err = other.BeginEffect(ctx, j.ID, j.LeaseToken); err != nil {
		t.Fatal(err)
	}
	assertUploadState(t, other, j.ID, Running, false)
	// A handler must not restore fresh permission by returning WaitingSpace
	// after a provider operation has been authorized.
	if err = other.Finish(ctx, j.ID, j.LeaseToken, WaitingSpace, nil, "disk after effect"); err != nil {
		t.Fatal(err)
	}
	assertUploadState(t, other, j.ID, NeedsReview, false)
	if _, err = other.Requeue(ctx, j.ID, WaitingSpace); !errors.Is(err, ErrConflict) {
		t.Fatalf("unsafe retry: %v", err)
	}
	if q, err := other.Requeue(ctx, j.ID, NeedsReview); err != nil || q.FreshUploadRetry {
		t.Fatalf("review retry: %+v %v", q, err)
	}
}

func TestUploadCancelPreservesPriorAmbiguityAndIdentity(t *testing.T) {
	for _, running := range []bool{false, true} {
		name := "queued"
		if running {
			name = "running"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := testStore(t)
			j := claimUpload(t, s, name)
			identity := json.RawMessage(`{"video":{"id":"abcdefghijk"},"thumbnail_set":false}`)
			if err := s.Finish(ctx, j.ID, j.LeaseToken, NeedsReview, identity, "ambiguous upload"); err != nil {
				t.Fatal(err)
			}
			if q, err := s.Requeue(ctx, j.ID, NeedsReview); err != nil || q.FreshUploadRetry {
				t.Fatalf("resume: %+v %v", q, err)
			}
			if running {
				j = claimUploadID(t, s, j.ID)
			}
			if _, err := s.Cancel(ctx, j.ID); err != nil {
				t.Fatal(err)
			}
			if running {
				called := false
				r := Runner{Store: s, Bus: NewBus(), Logger: slog.Default(), Handlers: map[string]Handler{
					j.Kind: func(context.Context, Job, func(int) error) Outcome {
						called = true
						return Outcome{State: Succeeded}
					},
				}}
				r.execute(ctx, j)
				if called {
					t.Fatal("canceled resumed upload invoked handler")
				}
			}
			got := assertUploadState(t, s, j.ID, NeedsReview, false)
			if !got.CancelRequested || string(got.Result) != string(identity) {
				t.Fatalf("prior identity lost: %+v", got)
			}
			if _, err := s.Cancel(ctx, j.ID); err != nil {
				t.Fatalf("repeat cancel: %v", err)
			}
		})
	}
}

func TestUploadFirstEffectCancellationAndSuccess(t *testing.T) {
	for _, tc := range []struct {
		name          string
		begin         bool
		outcome, want State
	}{
		{"cancel-before-effect", false, Canceled, Canceled},
		{"cancel-after-effect", true, Canceled, NeedsReview},
		{"success-after-effect", true, Succeeded, Succeeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s := testStore(t)
			j := claimUpload(t, s, tc.name)
			if tc.begin {
				if err := s.BeginEffect(ctx, j.ID, j.LeaseToken); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.Cancel(ctx, j.ID); err != nil {
				t.Fatal(err)
			}
			if err := s.BeginEffect(ctx, j.ID, j.LeaseToken); !errors.Is(err, ErrCancelRequested) {
				t.Fatalf("cancel fence: %v", err)
			}
			var result json.RawMessage
			if tc.outcome == Succeeded {
				result = json.RawMessage(`{"video":{"id":"abcdefghijk"}}`)
			}
			if err := s.Finish(ctx, j.ID, j.LeaseToken, tc.outcome, result, "synthetic"); err != nil {
				t.Fatal(err)
			}
			got := assertUploadState(t, s, j.ID, tc.want, false)
			if string(got.Result) != string(result) {
				t.Fatalf("outcome lost: %+v", got)
			}
		})
	}
}

func TestUploadLegacyWaitingSpaceAndExpiredFreshFailClosed(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	j := claimUpload(t, s, "legacy-waiting")
	if err := s.Finish(ctx, j.ID, j.LeaseToken, WaitingSpace, nil, "disk"); err != nil {
		t.Fatal(err)
	}
	// Simulate a database written before the provenance marker existed.
	if _, err := s.db.ExecContext(ctx, "DELETE FROM settings WHERE key=?", uploadRetryPrefix+j.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Requeue(ctx, j.ID, WaitingSpace); !errors.Is(err, ErrConflict) {
		t.Fatalf("legacy WaitingSpace was trusted: %v", err)
	}
	if _, err := s.Cancel(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	assertUploadState(t, s, j.ID, NeedsReview, false)
	j = claimUpload(t, s, "expired-fresh")
	if err := s.Finish(ctx, j.ID, j.LeaseToken, WaitingSpace, nil, "disk"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Requeue(ctx, j.ID, WaitingSpace); err != nil {
		t.Fatal(err)
	}
	j = claimUploadID(t, s, j.ID)
	if _, err := s.db.ExecContext(ctx, "UPDATE jobs SET lease_until_ms=0 WHERE id=?", j.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := s.RecoverExpired(ctx); err != nil || n != 1 {
		t.Fatalf("recover: %d %v", n, err)
	}
	assertUploadState(t, s, j.ID, NeedsReview, false)
	if q, err := s.Requeue(ctx, j.ID, NeedsReview); err != nil || q.FreshUploadRetry {
		t.Fatalf("expired retry trusted: %+v %v", q, err)
	}
	if _, err := s.Cancel(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	assertUploadState(t, s, j.ID, NeedsReview, false)
}

func TestLegacyCanceledUploadWithRecordedIdentityProtectedOnOpen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy-cancel.sqlite")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	j := claimUpload(t, s, "old-canceled")
	identity := json.RawMessage(`{"video":{"id":"abcdefghijk"}}`)
	if err = s.Finish(ctx, j.ID, j.LeaseToken, NeedsReview, identity, "old ambiguous upload"); err != nil {
		t.Fatal(err)
	}
	// Model an old build that incorrectly canceled the resumed job.
	if _, err = s.db.ExecContext(ctx, "UPDATE jobs SET state='canceled' WHERE id=?", j.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, "DELETE FROM settings WHERE key=?", uploadRetryPrefix+j.ID); err != nil {
		t.Fatal(err)
	}
	ordinary := claimUpload(t, s, "old-canceled-without-effect")
	if err = s.Finish(ctx, ordinary.ID, ordinary.LeaseToken, Canceled, nil, "no effects"); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got := assertUploadState(t, s, j.ID, NeedsReview, false)
	if string(got.Result) != string(identity) || !got.CancelRequested {
		t.Fatalf("legacy identity lost: %+v", got)
	}
	assertUploadState(t, s, ordinary.ID, Canceled, false)
}

func TestFreshUploadRetryCancelWithoutEffects(t *testing.T) {
	for _, running := range []bool{false, true} {
		name := "queued"
		if running {
			name = "running"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := testStore(t)
			j := claimUpload(t, s, name)
			if err := s.Finish(ctx, j.ID, j.LeaseToken, WaitingSpace, nil, "disk"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Requeue(ctx, j.ID, WaitingSpace); err != nil {
				t.Fatal(err)
			}
			if running {
				j = claimUploadID(t, s, j.ID)
			}
			if _, err := s.Cancel(ctx, j.ID); err != nil {
				t.Fatal(err)
			}
			if running {
				if err := s.BeginEffect(ctx, j.ID, j.LeaseToken); !errors.Is(err, ErrCancelRequested) {
					t.Fatalf("effect authorized despite cancellation: %v", err)
				}
				if err := s.Finish(ctx, j.ID, j.LeaseToken, Canceled, nil, "canceled before effect"); err != nil {
					t.Fatal(err)
				}
			}
			assertUploadState(t, s, j.ID, Canceled, false)
		})
	}
}

func TestWorkflowCancelRetainsResumedUploadReview(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	spec := workflowFixture()
	if err := s.AddYouTubeAccount(ctx, YouTubeAccount{ID: spec.AccountID, Label: "test", ChannelID: "UCsynthetic"}); err != nil {
		t.Fatal(err)
	}
	w, _, err := s.CreateWorkflow(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	d, err := s.Claim(ctx, 30*time.Second)
	if err != nil || d.ID != w.DownloadJobID {
		t.Fatalf("download claim: %+v %v", d, err)
	}
	asset, err := s.AddAsset(ctx, Asset{ID: d.ID, Name: "example.mp4", Filename: d.ID + ".mp4", Bytes: 123, SHA256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]any{"asset": asset})
	if err = s.Finish(ctx, d.ID, d.LeaseToken, Succeeded, data, ""); err != nil {
		t.Fatal(err)
	}
	if n, err := s.AdvanceWorkflows(ctx, true); err != nil || n != 1 {
		t.Fatalf("advance: %d %v", n, err)
	}
	w, err = s.Workflow(ctx, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	u := claimUploadID(t, s, w.UploadJobID)
	identity := json.RawMessage(`{"video":{"id":"abcdefghijk"}}`)
	if err = s.Finish(ctx, u.ID, u.LeaseToken, NeedsReview, identity, "prior upload"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Requeue(ctx, u.ID, NeedsReview); err != nil {
		t.Fatal(err)
	}
	w, err = s.CancelWorkflow(ctx, w.ID)
	if err != nil || !w.Canceled || w.UploadState != NeedsReview || w.DownloadState != Succeeded {
		t.Fatalf("canceled workflow: %+v %v", w, err)
	}
	got := assertUploadState(t, s, u.ID, NeedsReview, false)
	if string(got.Result) != string(identity) || !got.CancelRequested {
		t.Fatalf("lost upload identity: %+v", got)
	}
	if _, err = s.Requeue(ctx, u.ID, NeedsReview); !errors.Is(err, ErrConflict) {
		t.Fatalf("canceled workflow resumed: %v", err)
	}
}
