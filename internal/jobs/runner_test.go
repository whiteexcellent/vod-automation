package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func claimTestJob(t *testing.T, s *Store, key string) Job {
	t.Helper()
	ctx := context.Background()
	created, _, err := s.Create(ctx, request(key))
	if err != nil {
		t.Fatal(err)
	}
	j, err := s.Claim(ctx, 30*time.Second)
	if err != nil || j.ID != created.ID {
		t.Fatalf("claim: %+v %v", j, err)
	}
	return j
}

func TestBeginEffectCancellationOrderAndFencing(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "effects.sqlite")
	owner, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	controller, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer controller.Close()
	for _, effectFirst := range []bool{false, true} {
		name := "cancel-first"
		if effectFirst {
			name = "effect-first"
		}
		t.Run(name, func(t *testing.T) {
			j := claimTestJob(t, owner, name)
			if err := owner.Progress(ctx, j.ID, j.LeaseToken, 5); err != nil {
				t.Fatal(err)
			}
			// Separate database connections exercise the persisted ordering,
			// independent of any process-local lock or heartbeat timer.
			if effectFirst {
				if err := owner.BeginEffect(ctx, j.ID, j.LeaseToken); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := controller.Cancel(ctx, j.ID); err != nil {
				t.Fatal(err)
			}
			if err := owner.BeginEffect(ctx, j.ID, j.LeaseToken); !errors.Is(err, ErrCancelRequested) {
				t.Fatalf("effect after durable cancellation: %v", err)
			}
			if err := owner.Progress(ctx, j.ID, j.LeaseToken, 80); !errors.Is(err, ErrCancelRequested) {
				t.Fatalf("progress after cancellation: %v", err)
			}
			if err := owner.BeginEffect(ctx, j.ID, "stale-token"); !errors.Is(err, ErrLeaseLost) {
				t.Fatalf("wrong lease: %v", err)
			}
			current, err := owner.Get(ctx, j.ID)
			if err != nil || current.Progress != 5 || !current.CancelRequested || current.State != Running {
				t.Fatalf("canceled guard modified job: %+v %v", current, err)
			}
			state := Canceled
			var result json.RawMessage
			if effectFirst {
				state = Succeeded
				result = json.RawMessage(`{"committed":true}`)
			}
			if err := owner.Finish(ctx, j.ID, j.LeaseToken, state, result, ""); err != nil {
				t.Fatal(err)
			}
			current, err = owner.Get(ctx, j.ID)
			if err != nil || current.State != state || string(current.Result) != string(result) {
				t.Fatalf("finish did not preserve outcome: %+v %v", current, err)
			}
		})
	}
	j := claimTestJob(t, owner, "expired")
	if _, err := controller.db.ExecContext(ctx, "UPDATE jobs SET lease_until_ms=0 WHERE id=?", j.ID); err != nil {
		t.Fatal(err)
	}
	if err := owner.BeginEffect(ctx, j.ID, j.LeaseToken); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expired lease: %v", err)
	}
}

func TestRunnerSkipsHandlerCanceledAfterClaim(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	j := claimTestJob(t, s, "before-handler")
	if _, err := s.Cancel(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	called := false
	r := Runner{Store: s, Bus: NewBus(), Logger: slog.Default(), Handlers: map[string]Handler{
		j.Kind: func(context.Context, Job, func(int) error) Outcome {
			called = true
			return Outcome{State: Succeeded}
		},
	}}
	events, unsubscribe := r.Bus.Subscribe()
	defer unsubscribe()
	r.execute(ctx, j)
	got, err := s.Get(ctx, j.ID)
	if called || err != nil || got.State != Canceled || !got.CancelRequested {
		t.Fatalf("handler=%v job=%+v err=%v", called, got, err)
	}
	select {
	case e := <-events:
		if e.State != Canceled {
			t.Fatalf("unexpected event: %+v", e)
		}
	default:
		t.Fatal("missing canceled event")
	}
}

func TestRunnerCancellationAtProgress(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	j := claimTestJob(t, s, "during-handler")
	r := Runner{Store: s, Bus: NewBus(), Logger: slog.Default(), Handlers: map[string]Handler{
		j.Kind: func(c context.Context, job Job, progress func(int) error) Outcome {
			if _, err := s.Cancel(ctx, job.ID); err != nil {
				t.Fatal(err)
			}
			err := progress(5)
			if !errors.Is(err, ErrCancelRequested) || c.Err() == nil {
				t.Fatalf("progress failed to cancel immediately: %v, %v", err, c.Err())
			}
			return Outcome{State: Failed, Message: err.Error()}
		},
	}}
	r.execute(ctx, j)
	got, err := s.Get(ctx, j.ID)
	if err != nil || got.State != Canceled || got.Progress != 0 {
		t.Fatalf("job: %+v %v", got, err)
	}
}

func TestRunnerShutdownAndCommittedOutcome(t *testing.T) {
	for _, tc := range []struct {
		name          string
		userCanceled  bool
		outcome, want State
	}{
		{"shutdown-canceled", false, Canceled, NeedsReview},
		{"shutdown-failed", false, Failed, NeedsReview},
		{"shutdown-success", false, Succeeded, Succeeded},
		{"shutdown-ambiguous", false, NeedsReview, NeedsReview},
		{"user-cancel-and-shutdown", true, Canceled, Canceled},
		{"user-cancel-after-commit", true, Succeeded, Succeeded},
		{"user-cancel-ambiguous", true, NeedsReview, NeedsReview},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStore(t)
			j := claimTestJob(t, s, tc.name)
			ctx, shutdown := context.WithCancel(context.Background())
			defer shutdown()
			result := json.RawMessage(`{"effect":"synthetic"}`)
			r := Runner{Store: s, Bus: NewBus(), Logger: slog.Default(), Handlers: map[string]Handler{
				j.Kind: func(c context.Context, job Job, _ func(int) error) Outcome {
					if tc.userCanceled {
						if _, err := s.Cancel(c, job.ID); err != nil {
							t.Fatal(err)
						}
					}
					shutdown()
					return Outcome{State: tc.outcome, Result: result, Message: "handler outcome"}
				},
			}}
			events, unsubscribe := r.Bus.Subscribe()
			defer unsubscribe()
			r.execute(ctx, j)
			got, err := s.Get(context.Background(), j.ID)
			if err != nil || got.State != tc.want || got.CancelRequested != tc.userCanceled || string(got.Result) != string(result) {
				t.Fatalf("job: %+v %v", got, err)
			}
			if tc.want == NeedsReview && tc.outcome != NeedsReview && !strings.Contains(got.Error, "without an explicit cancel request") {
				t.Fatalf("missing interruption reason: %q", got.Error)
			}
			if tc.want == Succeeded && got.Progress != 100 {
				t.Fatalf("success progress: %d", got.Progress)
			}
			for _, want := range []State{Running, tc.want} {
				select {
				case e := <-events:
					if e.State != want {
						t.Fatalf("event: %+v want %s", e, want)
					}
				default:
					t.Fatalf("missing event: %s", want)
				}
			}
		})
	}
}
