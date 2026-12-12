package backup

import (
	"context"
	"errors"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/backupschedule"
	"github.com/whiteexcellent/vod-automation/internal/instance"
)

func TestScheduledWatchDueCoalescesAndStopsAtRunLimit(t *testing.T) {
	ctx := context.Background()
	_, j, c, _ := scheduledFixture(t, backupschedule.Catalog, false)
	a := scheduleAuthority(c)
	now := c.NextDueUTC.Add(-time.Minute)
	clock := func() time.Time { return now }
	wakes, keyCalls := 0, 0
	key := syntheticBackupKey()
	resolve := func(_ context.Context, ref string) ([]byte, error) {
		keyCalls++
		if ref != c.KeyRef {
			t.Fatal("incorrect key reference")
		}
		return key, nil
	}
	wait := func(waitCtx context.Context, delay time.Duration) error {
		if delay <= 0 || delay > scheduledWatchPoll {
			t.Fatal("unbounded or busy-loop wait", delay)
		}
		if _, err := InspectScheduled(waitCtx, j, a); err != nil {
			t.Fatal("journal locked while idle", err)
		}
		lock, err := instance.Acquire(c.SourceDir)
		if err != nil {
			t.Fatal("source locked while idle", err)
		}
		lock.Close()
		wakes++
		switch wakes {
		case 1:
			if keyCalls != 0 {
				t.Fatal("key resolved before due")
			}
			now = c.NextDueUTC
		case 2:
			// Simulate waking after several missed slots: only the latest
			// due slot is admitted, never an unbounded catch-up queue.
			now = c.NextDueUTC.Add(3 * c.Interval)
		default:
			t.Fatal("watch exceeded intended runs")
		}
		return nil
	}
	result, err := watchScheduled(ctx, j, 1, a, resolve, clock, ScheduledWatchOptions{MaxRuntime: time.Minute, MaxRuns: 2}, wait)
	if err != nil {
		t.Fatal(err)
	}
	state := scheduledState(t, j)
	if result.StopReason != "run_limit" || result.Sequence != 7 || state.Sequence != 7 ||
		len(result.VerifiedIDs) != 2 || len(state.History) != 2 || state.Current != nil ||
		wakes != 2 || keyCalls != 2 || !result.NextDueUTC.Equal(c.NextDueUTC.Add(4*c.Interval)) {
		t.Fatal(result, state, wakes, keyCalls)
	}
	for i, record := range state.History {
		if record.Status != backupschedule.Verified || record.Occurrence.ID != result.VerifiedIDs[i] ||
			record.Receipt == nil || !record.Receipt.ValidFor(record.Occurrence) {
			t.Fatal("unverified occurrence counted")
		}
		if _, err := VerifyEncrypted(ctx, record.Occurrence.ArchivePath, key); err != nil {
			t.Fatal(err)
		}
	}
	if !state.History[0].Occurrence.DueUTC.Equal(c.NextDueUTC) ||
		!state.History[1].Occurrence.DueUTC.Equal(c.NextDueUTC.Add(3*c.Interval)) {
		t.Fatal("incorrect coalesced occurrences")
	}
}

func TestScheduledWatchStopsOnConcurrentRevisionOrSequence(t *testing.T) {
	for _, change := range []string{"revision", "sequence"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			_, j, c, _ := scheduledFixture(t, backupschedule.Catalog, false)
			a := scheduleAuthority(c)
			now := c.NextDueUTC.Add(-time.Minute)
			waitCalls := 0
			resolve := func(context.Context, string) ([]byte, error) {
				t.Fatal("stale watch acquired key")
				return nil, nil
			}
			wait := func(ctx context.Context, _ time.Duration) error {
				waitCalls++
				now = c.NextDueUTC
				switch change {
				case "revision":
					_, err := ConfigureScheduled(ctx, j, 1, a, true, c.Interval, c.NextDueUTC, c.MaxVerified, now)
					return err
				case "sequence":
					return j.WithSession(ctx, func(s *backupschedule.Session) error {
						_, err := s.Begin(ctx, 1, now)
						return err
					})
				}
				return nil
			}
			result, err := watchScheduled(ctx, j, 1, a, resolve, func() time.Time { return now }, ScheduledWatchOptions{time.Minute, 2}, wait)
			want := ErrScheduledAuthority
			if change == "sequence" {
				want = backupschedule.ErrJournalConflict
			}
			if !errors.Is(err, want) || waitCalls != 1 || len(result.VerifiedIDs) != 0 {
				t.Fatal("watch followed another actor", result, err, waitCalls)
			}
			state := scheduledState(t, j)
			if state.Sequence != 2 || len(state.History) != 0 {
				t.Fatal("stale watch mutated schedule", state)
			}
		})
	}
}

func TestScheduledWatchStopsOnBusyCoreAndUncertainOccurrence(t *testing.T) {
	ctx := context.Background()
	for _, wrongSource := range []bool{false, true} {
		name := "busy_core"
		if wrongSource {
			name = "wrong_source_requires_review"
		}
		t.Run(name, func(t *testing.T) {
			_, j, c, _ := scheduledFixture(t, backupschedule.Catalog, wrongSource)
			if !wrongSource {
				lock, err := instance.Acquire(c.SourceDir)
				if err != nil {
					t.Fatal(err)
				}
				defer lock.Close()
			}
			calls := 0
			resolve := func(context.Context, string) ([]byte, error) {
				calls++
				return syntheticBackupKey(), nil
			}
			wait := func(context.Context, time.Duration) error {
				t.Fatal("failed admission retried")
				return nil
			}
			result, err := watchScheduled(ctx, j, 1, scheduleAuthority(c), resolve, scheduledClock(c), ScheduledWatchOptions{time.Minute, 2}, wait)
			state := scheduledState(t, j)
			if len(result.VerifiedIDs) != 0 || len(state.History) != 0 {
				t.Fatal("failed occurrence counted", state)
			}
			if !wrongSource {
				if !errors.Is(err, instance.ErrLocked) || state.Sequence != 1 || state.Current != nil || calls != 0 {
					t.Fatal("busy source admitted", state, calls, err)
				}
				return
			}
			if !errors.Is(err, ErrSourceIdentity) || !errors.Is(err, ErrScheduledReview) || state.Sequence != 2 ||
				state.Current == nil || state.Current.Status != backupschedule.Running || calls != 1 {
				t.Fatal("uncertain occurrence not fenced", state, calls, err)
			}
			if _, err := os.Stat(state.Current.Occurrence.ArchivePath); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("wrong source published", err)
			}
			// Reopening a running occurrence must stop even with the new
			// exact sequence and a valid key capability.
			if _, err := watchScheduled(ctx, j, 2, scheduleAuthority(c), resolve, scheduledClock(c), ScheduledWatchOptions{time.Minute, 2}, wait); !errors.Is(err, ErrScheduledReview) || calls != 1 {
				t.Fatal("uncertain occurrence retried", err)
			}
			if got := scheduledState(t, j); !reflect.DeepEqual(state, got) {
				t.Fatal("watch changed uncertain occurrence")
			}
		})
	}
}

func TestScheduledWatchIdleCancellationDeadlineAndClockRegression(t *testing.T) {
	for _, stop := range []string{"cancel", "deadline", "clock_regression"} {
		t.Run(stop, func(t *testing.T) {
			parent, cancel := context.WithCancel(context.Background())
			defer cancel()
			_, j, c, _ := scheduledFixture(t, backupschedule.Catalog, false)
			now := c.NextDueUTC.Add(-time.Minute)
			initial := scheduledState(t, j)
			resolve := func(context.Context, string) ([]byte, error) {
				t.Fatal("idle watch resolved key")
				return nil, nil
			}
			opts := ScheduledWatchOptions{time.Minute, 1}
			wait := func(ctx context.Context, _ time.Duration) error {
				if stop == "cancel" {
					cancel()
					return ctx.Err()
				}
				now = now.Add(-time.Second)
				return nil
			}
			if stop == "deadline" {
				// Exercise real context-limited idle wait without wall-clock
				// schedule changes or touching any live data.
				opts.MaxRuntime = time.Second
				wait = waitScheduledWatch
			}
			result, err := watchScheduled(parent, j, 1, scheduleAuthority(c), resolve, func() time.Time { return now }, opts, wait)
			switch stop {
			case "cancel":
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			case "deadline":
				if err != nil || result.StopReason != "runtime_elapsed" || result.Sequence != 1 {
					t.Fatal(result, err)
				}
			case "clock_regression":
				if !errors.Is(err, backupschedule.ErrJournalConflict) {
					t.Fatal(err)
				}
			}
			if got := scheduledState(t, j); !reflect.DeepEqual(initial, got) {
				t.Fatal("idle stop mutated schedule")
			}
		})
	}
}
