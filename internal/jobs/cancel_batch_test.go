package jobs

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestCancelQueuedAtomicScopeAndDependencies(t *testing.T) {
	ctx := t.Context()
	s := testStore(t)
	data, err := s.DataID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	makeJob := func(key string, deps ...string) QueuedSelection {
		req := request(key)
		req.DependsOn = deps
		j, _, e := s.Create(ctx, req)
		if e != nil {
			t.Fatal(e)
		}
		return QueuedSelection{j.ID, j.Kind, j.Attempts, j.UpdatedAt}
	}
	a := makeJob("parent")
	b := makeJob("child", a.ID)
	c := makeJob("other-child", a.ID)
	stale := b
	stale.UpdatedAt = stale.UpdatedAt.Add(time.Second)
	for _, bad := range [][]QueuedSelection{{}, {a, a}, {a, stale}, make([]QueuedSelection, MaxCancelBatch+1)} {
		if got, e := s.CancelQueued(ctx, data, bad); e == nil || got != nil {
			t.Fatal("accepted stale or invalid selection")
		}
	}
	if _, e := s.CancelQueued(ctx, strings.Repeat("0", 32), []QueuedSelection{a}); !errors.Is(e, ErrConflict) {
		t.Fatal(e)
	}
	for _, v := range []QueuedSelection{a, b, c} {
		if j, e := s.Get(ctx, v.ID); e != nil || j.State != Queued || j.CancelRequested {
			t.Fatal("partial cancellation", e)
		}
	}
	got, e := s.CancelQueued(ctx, data, []QueuedSelection{a, b})
	if e != nil || len(got) != 2 {
		t.Fatal(e)
	}
	for _, j := range got {
		if j.State != Canceled || !j.CancelRequested {
			t.Fatal(j.State)
		}
	}
	if j, e := s.Get(ctx, c.ID); e != nil || j.State == Queued {
		t.Fatal("unselected dependent was not fenced", e)
	}
}

func TestCancelQueuedNeverStopsClaimedJobs(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	id, err := s.DataID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	j, _, err := s.Create(ctx, request("claimed"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Claim(ctx, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err = s.CancelQueued(ctx, id, []QueuedSelection{{j.ID, j.Kind, j.Attempts, j.UpdatedAt}}); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if live, e := s.Get(ctx, j.ID); e != nil || live.State != Running || live.CancelRequested {
		t.Fatal("running job stopped", e)
	}
}
