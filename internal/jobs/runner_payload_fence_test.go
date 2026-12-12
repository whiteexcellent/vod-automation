package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func claimRunnerFenceYouTubeJob(t *testing.T, s *Store, key string) Job {
	t.Helper()
	ctx := context.Background()
	created, fresh, err := s.Create(ctx, Request{Kind: "youtube_upload", Key: key, Payload: json.RawMessage(`{"account_id":"fixture"}`)})
	if err != nil || !fresh {
		t.Fatalf("create YouTube fence job: fresh=%v err=%v", fresh, err)
	}
	j, err := s.Claim(ctx, time.Minute)
	if err != nil || j.ID != created.ID || j.PayloadSHA256 == "" {
		t.Fatalf("claim YouTube fence job: %+v %v", j, err)
	}
	return j
}

func mutateRunnerPayload(t *testing.T, s *Store, j Job) {
	t.Helper()
	if _, err := s.db.ExecContext(context.Background(), `UPDATE jobs SET payload=?,updated_ms=updated_ms+1 WHERE id=?`,
		[]byte(`{"asset_id":"changed-after-claim"}`), j.ID); err != nil {
		t.Fatal(err)
	}
}

func recoverFencedRunnerJob(t *testing.T, s *Store, j Job) Job {
	t.Helper()
	ctx := context.Background()
	if _, err := s.db.ExecContext(ctx, `UPDATE jobs SET lease_until_ms=0 WHERE id=?`, j.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecoverExpired(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(ctx, j.ID)
	if err != nil || got.State != NeedsReview || got.LeaseToken != "" {
		t.Fatalf("stale runner was not quarantined: %+v %v", got, err)
	}
	return got
}

// The Runner must carry the original claimed payload digest through its
// pre-handler check, progress callback and heartbeat. A same-token payload
// edit cannot reach the handler or authorize an effect; an edit during work
// cancels the handler and prevents progress/effect continuation.
func TestRunnerPayloadFenceBeforeHandlerAndProgress(t *testing.T) {
	t.Run("before handler", func(t *testing.T) {
		ctx := context.Background()
		s := testStore(t)
		j := claimRunnerFenceYouTubeJob(t, s, "payload-drift-before-handler")
		mutateRunnerPayload(t, s, j)
		var handlers, effects atomic.Int32
		r := Runner{Store: s, Bus: NewBus(), Logger: slog.Default(), Handlers: map[string]Handler{
			j.Kind: func(c context.Context, job Job, _ func(int) error) Outcome {
				handlers.Add(1)
				if s.BeginEffectChecked(c, job) == nil {
					effects.Add(1)
				}
				return Outcome{State: Succeeded}
			},
		}}
		r.execute(ctx, j)
		current, err := s.Get(ctx, j.ID)
		if err != nil || handlers.Load() != 0 || effects.Load() != 0 || current.State != Running ||
			current.LeaseToken != j.LeaseToken || current.Progress != 0 {
			t.Fatalf("changed payload reached handler or changed job: handlers=%d effects=%d job=%+v err=%v", handlers.Load(), effects.Load(), current, err)
		}
		recoverFencedRunnerJob(t, s, j)
	})

	t.Run("progress callback", func(t *testing.T) {
		ctx := context.Background()
		s := testStore(t)
		j := claimRunnerFenceYouTubeJob(t, s, "payload-drift-progress")
		started, continueHandler := make(chan struct{}), make(chan struct{})
		progressResult := make(chan error, 1)
		effectResult := make(chan error, 1)
		var effects atomic.Int32
		r := Runner{Store: s, Bus: NewBus(), Logger: slog.Default(), Handlers: map[string]Handler{
			j.Kind: func(c context.Context, job Job, progress func(int) error) Outcome {
				close(started)
				<-continueHandler
				err := progress(40)
				progressResult <- err
				effectErr := s.BeginEffectChecked(context.Background(), job)
				effectResult <- effectErr
				if effectErr == nil {
					effects.Add(1)
				}
				return Outcome{State: NeedsReview}
			},
		}}
		done := make(chan struct{})
		go func() { defer close(done); r.execute(ctx, j) }()
		select {
		case <-started:
		case <-done:
			t.Fatal("runner rejected unchanged claimed payload before handler start")
		case <-time.After(3 * time.Second):
			t.Fatal("handler did not start")
		}
		defer func() {
			select {
			case <-continueHandler:
			default:
				close(continueHandler)
			}
		}()
		mutateRunnerPayload(t, s, j)
		close(continueHandler)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("runner did not stop after checked progress rejected payload drift")
		}
		if err := <-progressResult; !errors.Is(err, ErrConflict) {
			t.Fatalf("progress accepted changed payload: %v", err)
		}
		if err := <-effectResult; !errors.Is(err, ErrConflict) {
			t.Fatalf("provider effect accepted changed payload after progress rejection: %v", err)
		}
		current, err := s.Get(ctx, j.ID)
		if err != nil || effects.Load() != 0 || current.State != Running || current.Progress != 0 || current.LeaseToken != j.LeaseToken {
			t.Fatalf("stale handler progressed or effected: effects=%d job=%+v err=%v", effects.Load(), current, err)
		}
		recoverFencedRunnerJob(t, s, j)
	})
}

func TestRunnerPayloadFenceHeartbeatStopsHandler(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	s := testStore(t)
	j := claimRunnerFenceYouTubeJob(t, s, "payload-drift-heartbeat")
	started := make(chan struct{})
	observed := make(chan error, 1)
	var effects atomic.Int32
	r := Runner{Store: s, Bus: NewBus(), Logger: slog.Default(), Handlers: map[string]Handler{
		j.Kind: func(c context.Context, job Job, _ func(int) error) Outcome {
			close(started)
			<-c.Done() // the checked heartbeat must cancel this exact handler
			err := s.BeginEffectChecked(context.Background(), job)
			observed <- err
			if err == nil {
				effects.Add(1)
			}
			return Outcome{State: NeedsReview}
		},
	}}
	start := time.Now()
	done := make(chan struct{})
	go func() { defer close(done); r.execute(ctx, j) }()
	select {
	case <-started:
	case <-done:
		t.Fatal("runner rejected unchanged claimed payload before handler start")
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not start")
	}
	mutateRunnerPayload(t, s, j)
	select {
	case <-done:
	case <-time.After(6 * time.Second):
		t.Fatal("checked heartbeat did not stop the handler")
	}
	if elapsed := time.Since(start); elapsed >= 6*time.Second {
		t.Fatalf("handler stopped only at the outer timeout, not the heartbeat: %s", elapsed)
	}
	if err := <-observed; !errors.Is(err, ErrConflict) {
		t.Fatalf("handler retained effect authority after payload drift: %v", err)
	}
	current, err := s.Get(context.Background(), j.ID)
	if err != nil || effects.Load() != 0 || current.State != Running || current.Progress != 0 || current.LeaseToken != j.LeaseToken {
		t.Fatalf("heartbeat allowed stale handler effect: effects=%d job=%+v err=%v", effects.Load(), current, err)
	}
	recoverFencedRunnerJob(t, s, j)
}

func TestRunnerPayloadFenceRejectsReplacedLeaseBeforeHandler(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	j := claimRunnerFenceYouTubeJob(t, s, "payload-fence-replaced-lease")
	newToken := strings.Repeat("a", 32)
	if _, err := s.db.ExecContext(ctx, `UPDATE jobs SET lease_token=?,updated_ms=updated_ms+1 WHERE id=?`, newToken, j.ID); err != nil {
		t.Fatal(err)
	}
	var handlers, effects atomic.Int32
	r := Runner{Store: s, Bus: NewBus(), Logger: slog.Default(), Handlers: map[string]Handler{
		j.Kind: func(c context.Context, job Job, _ func(int) error) Outcome {
			handlers.Add(1)
			if s.BeginEffectChecked(c, job) == nil {
				effects.Add(1)
			}
			return Outcome{State: Succeeded}
		},
	}}
	r.execute(ctx, j)
	current, err := s.Get(ctx, j.ID)
	if err != nil || handlers.Load() != 0 || effects.Load() != 0 || current.State != Running || current.LeaseToken != newToken || current.Progress != 0 {
		t.Fatalf("replaced lease reached handler: handlers=%d effects=%d job=%+v err=%v", handlers.Load(), effects.Load(), current, err)
	}
	if _, err = s.db.ExecContext(ctx, `UPDATE jobs SET lease_until_ms=0 WHERE id=?`, j.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.RecoverExpired(ctx); err != nil {
		t.Fatal(err)
	}
	current, err = s.Get(ctx, j.ID)
	if err != nil || current.State != NeedsReview || current.LeaseToken != "" {
		t.Fatalf("replaced lease not quarantined: %+v %v", current, err)
	}
}
