package core

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/kick"
)

type driftKickFixture struct {
	lifecycleKick
	plans   int
	failure error
}

func (f *driftKickFixture) PlanSubscription(ctx context.Context, b kick.SubscriptionBinding) (kick.SubscriptionPlan, error) {
	f.plans++
	if f.failure != nil {
		return kick.SubscriptionPlan{}, f.failure
	}
	return f.lifecycleKick.PlanSubscription(ctx, b)
}

func TestP0KickManagedDriftExpiryAndRecovery(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	s, err := jobs.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	c, err := s.CreateChannel(ctx, "kick", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	c, err = s.BindKickObservation(ctx, c.ID, "9007199254740993", "fixture", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	event := kick.EventChatMessage
	const app = "fixture-app"
	r, err := s.KickSubscription(ctx, c.ID, app, event)
	if err != nil {
		t.Fatal(err)
	}
	r, err = s.CompareKickSubscription(ctx, r, "present", "remote-id")
	if err != nil {
		t.Fatal(err)
	}
	if r.Observation != "match" || r.ObservedAt == nil {
		t.Fatalf("missing observation %+v", r)
	}
	v := &kick.Verifier{}
	f := &driftKickFixture{lifecycleKick: lifecycleKick{state: kick.SubscriptionPresent, id: "remote-id"}}
	m, err := NewKickSubscriptionManager(ctx, s, f, v, app)
	if err != nil {
		t.Fatal(err)
	}
	if f.plans != 0 || v.Subscriptions["remote-id"].ValidUntil.IsZero() {
		t.Fatalf("initial binding %v plans=%d", v.Subscriptions, f.plans)
	}
	revision := r.Revision
	f.state = kick.SubscriptionMissing
	plan, err := m.Plan(ctx, c.ID, event)
	if err != nil || plan.Local.State != "present" || plan.Local.Revision != revision || plan.Local.Observation != "drift" || len(v.Subscriptions) != 0 || f.writes != 0 {
		t.Fatalf("drift %+v bindings=%+v writes=%d err=%v", plan, v.Subscriptions, f.writes, err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = jobs.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	m, err = NewKickSubscriptionManager(ctx, s, f, v, app)
	if err != nil || len(v.Subscriptions) != 0 {
		t.Fatalf("restart restored drifted binding %v %v", v.Subscriptions, err)
	}
	f.state = kick.SubscriptionPresent
	f.id = "different"
	plan, err = m.Plan(ctx, c.ID, event)
	if err != nil || plan.Local.Observation != "drift" || len(v.Subscriptions) != 0 {
		t.Fatalf("wrong ID activated %+v %v", plan, err)
	}
	f.id = "remote-id"
	plan, err = m.Plan(ctx, c.ID, event)
	if err != nil || plan.Local.Observation != "match" || plan.Local.Revision != revision || len(v.Subscriptions) != 1 {
		t.Fatalf("exact match failed %+v %v", plan, err)
	}
	f.failure = &kick.HTTPError{Status: 429, RetryAfter: time.Minute}
	_, err = m.Plan(ctx, c.ID, event)
	var he *kick.HTTPError
	if !errors.As(err, &he) || len(v.Subscriptions) != 0 || m.nextDriftCheck.Before(time.Now().Add(55*time.Second)) {
		t.Fatalf("rate-limit not protected %v bindings=%v", err, v.Subscriptions)
	}
	r, err = s.KickSubscription(ctx, c.ID, app, event)
	if err != nil || r.Observation != "unknown" || r.Revision != revision {
		t.Fatalf("unknown observation %+v %v", r, err)
	}
	count := f.plans
	if err = m.RefreshBindings(ctx); err != nil || f.plans != count {
		t.Fatalf("backoff not respected %d %d %v", count, f.plans, err)
	}
}

func TestP0KickManagedRoundRobinOneDueAndStaleCAS(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	s, err := jobs.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const app = "fixture-app"
	var records []jobs.KickSubscriptionRecord
	for i, slug := range []string{"alpha", "bravo"} {
		c, e := s.CreateChannel(ctx, "kick", slug)
		if e != nil {
			t.Fatal(e)
		}
		bid := []string{"42", "43"}[i]
		c, e = s.BindKickObservation(ctx, c.ID, bid, slug, time.Now())
		if e != nil {
			t.Fatal(e)
		}
		r, e := s.KickSubscription(ctx, c.ID, app, kick.EventChatMessage)
		if e != nil {
			t.Fatal(e)
		}
		r, e = s.CompareKickSubscription(ctx, r, "present", slug+"-id")
		if e != nil {
			t.Fatal(e)
		}
		records = append(records, r)
	}
	f := &driftKickFixture{lifecycleKick: lifecycleKick{state: kick.SubscriptionMissing}}
	v := &kick.Verifier{}
	m, err := NewKickSubscriptionManager(ctx, s, f, v, app)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.RefreshBindings(ctx); err != nil || f.plans != 0 {
		t.Fatalf("fresh records need no poll %d %v", f.plans, err)
	}
	for _, r := range records {
		if _, e := s.RecordKickSubscriptionObservation(ctx, r, "drift", time.Now().Add(-time.Hour)); !errors.Is(e, jobs.ErrConflict) {
			t.Fatalf("stale observation overwrote fresh state %v", e)
		}
	}
	// Simulate a restart from a previous build with no freshness fields.
	// This is a fresh isolated test DB, never a production archive.
	raw, e := sql.Open("sqlite", filepath.ToSlash(path))
	if e != nil {
		t.Fatal(e)
	}
	if _, e = raw.Exec("UPDATE settings SET value=json_remove(value,'$.observed_at','$.observation') WHERE key GLOB 'kick_subscription_v1:*'"); e != nil {
		_ = raw.Close()
		t.Fatal(e)
	}
	if e = raw.Close(); e != nil {
		t.Fatal(e)
	}
	m, err = NewKickSubscriptionManager(ctx, s, f, v, app)
	if err != nil || len(v.Subscriptions) != 0 || f.plans != 0 {
		t.Fatalf("stale startup bindings %+v plans=%d err=%v", v.Subscriptions, f.plans, err)
	}
	if err = m.RefreshBindings(ctx); err != nil || f.plans != 1 {
		t.Fatalf("one due check %d %v", f.plans, err)
	}
	first := m.driftCursor
	if err = m.RefreshBindings(ctx); err != nil || f.plans != 2 || m.driftCursor == first {
		t.Fatalf("round robin %d cursor=%s %v", f.plans, m.driftCursor, err)
	}
	if err = m.RefreshBindings(ctx); err != nil || f.plans != 2 {
		t.Fatalf("fresh negative observations immediately rechecked %d %v", f.plans, err)
	}
	old := records[0]
	pending, e := s.CompareKickSubscription(ctx, old, "delete_pending", old.SubscriptionID)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.RecordKickSubscriptionObservation(ctx, old, "match", time.Now()); !errors.Is(e, jobs.ErrConflict) {
		t.Fatalf("stale observation reactivated revoked pending %v", e)
	}
	if pending.State != "delete_pending" || pending.Observation != "" || pending.ObservedAt != nil {
		t.Fatalf("pending state contains active evidence %+v", pending)
	}
}
