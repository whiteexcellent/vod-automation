package jobs

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestScheduledDispatchSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "studio.sqlite")
	store, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	create := func(key string, priority int, at *time.Time) Job {
		t.Helper()
		req := request(key)
		req.Schedule = Schedule{Priority: priority, NotBefore: at}
		j, fresh, err := store.Create(ctx, req)
		if err != nil || !fresh {
			t.Fatalf("create %s: fresh=%v err=%v", key, fresh, err)
		}
		return j
	}
	low := create("low", -1, nil)
	promoted := create("promoted", -1, nil)
	future := time.Now().Add(time.Hour).Truncate(time.Millisecond)
	delayed := create("delayed", 1, &future)
	if _, err := store.SetSchedule(ctx, promoted.ID, Schedule{Priority: 1}, &promoted.Schedule); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetSchedule(ctx, promoted.ID, Schedule{}, &promoted.Schedule); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale schedule overwritten: %v", err)
	}
	// A lost create response may be replayed after an operator has edited the schedule.
	replay, fresh, err := store.Create(ctx, request("promoted"))
	if err != nil || fresh || replay.ID != promoted.ID || replay.Priority != 1 {
		t.Fatalf("replay: %+v, %v", replay, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	current, err := store.Get(ctx, delayed.ID)
	if err != nil || current.NotBefore == nil || !current.NotBefore.Equal(future) || current.Priority != 1 {
		t.Fatalf("persisted schedule %+v %v", current, err)
	}
	for _, want := range []Job{promoted, low} {
		j, err := store.Claim(ctx, time.Minute)
		if err != nil || j.ID != want.ID {
			t.Fatalf("claim %s: %s, %v", want.ID, j.ID, err)
		}
		if _, err := store.SetSchedule(ctx, j.ID, Schedule{}, nil); !errors.Is(err, ErrConflict) {
			t.Fatalf("changed running job: %v", err)
		}
		if err := store.Finish(ctx, j.ID, j.LeaseToken, Succeeded, nil, ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Claim(ctx, time.Minute); !errors.Is(err, ErrNotFound) {
		t.Fatalf("claimed before due: %v", err)
	}
	due := time.Now().Add(80 * time.Millisecond)
	if _, err := store.SetSchedule(ctx, delayed.ID, Schedule{NotBefore: &due}, &delayed.Schedule); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Until(due.Add(2 * time.Millisecond)))
	j, err := store.Claim(ctx, time.Minute)
	if err != nil || j.ID != delayed.ID {
		t.Fatalf("due job: %+v, %v", j, err)
	}
}

func TestInvalidScheduleCannotChangeQueue(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	req := request("bad")
	req.Priority = 2
	if _, _, err := s.Create(ctx, req); !errors.Is(err, ErrInvalid) {
		t.Fatalf("priority: %v", err)
	}
	j, _, err := s.Create(ctx, request("queued"))
	if err != nil {
		t.Fatal(err)
	}
	past := time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := s.SetSchedule(ctx, j.ID, Schedule{NotBefore: &past}, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid time: %v", err)
	}
	if _, err := s.SetSchedule(ctx, "missing", Schedule{}, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
}

func TestDispatchIndexBoundsIncludeEligibilityTime(t *testing.T) {
	store := testStore(t)
	rows, err := store.db.Query("EXPLAIN QUERY PLAN SELECT "+nextDueJob, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	details := strings.Join(plan, "\n")
	if !strings.Contains(details, "jobs_dispatch (priority=? AND <expr><?)") || strings.Contains(details, "TEMP B-TREE") {
		t.Fatalf("ready-job lookup must bound the index by priority and time without sorting:\n%s", details)
	}
}

// Measure the real claim transaction with a backlog of future high-priority
// jobs. Registration, cleanup, and fixture creation are outside the timer.
func BenchmarkScheduledDispatch(b *testing.B) {
	for _, size := range []int{1_000, 10_000, 100_000} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			ctx := context.Background()
			store, err := Open(ctx, filepath.Join(b.TempDir(), "studio.sqlite"))
			if err != nil {
				b.Fatal(err)
			}
			defer store.Close()
			_, err = store.db.ExecContext(ctx, `WITH RECURSIVE n(x) AS (
				VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<?)
				INSERT INTO jobs(id,kind,idem_key,payload,state,created_ms,updated_ms,priority,not_before_ms)
				SELECT printf('%032x',x),'media_probe','future:'||x,'{}','queued',x,x,1,? FROM n`, size, time.Now().Add(24*time.Hour).UnixMilli())
			if err != nil {
				b.Fatal(err)
			}
			b.ResetTimer()
			b.StopTimer()
			for i := 0; i < b.N; i++ {
				j, _, err := store.Create(ctx, request(fmt.Sprint("ready:", i)))
				if err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				got, err := store.Claim(ctx, time.Minute)
				b.StopTimer()
				if err != nil || got.ID != j.ID {
					b.Fatalf("unexpected claim %v, %v", got.ID, err)
				}
				if err := store.Finish(ctx, got.ID, got.LeaseToken, Succeeded, nil, ""); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
