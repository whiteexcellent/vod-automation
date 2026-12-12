package core

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/kick"
)

type lifecycleKick struct {
	state       kick.SubscriptionPlanState
	id          string
	unknown     bool
	writes      int
	beforeWrite func()
}

func (f *lifecycleKick) PlanSubscription(_ context.Context, b kick.SubscriptionBinding) (kick.SubscriptionPlan, error) {
	p := kick.SubscriptionPlan{Binding: b, State: f.state}
	if f.state == kick.SubscriptionPresent {
		p.Matches = []kick.RemoteSubscription{{SubscriptionBinding: b, ID: f.id, Method: "webhook"}}
	}
	return p, nil
}
func (f *lifecycleKick) CreateSubscription(ctx context.Context, b kick.SubscriptionBinding, a kick.SubscriptionAuthorizer) (kick.MutationReceipt, error) {
	if f.state != kick.SubscriptionMissing {
		return kick.MutationReceipt{}, kick.ErrSubscriptionConflict
	}
	action := kick.SubscriptionAction{Kind: "create", Binding: b}
	if err := a(ctx, action); err != nil {
		return kick.MutationReceipt{}, err
	}
	if f.beforeWrite != nil {
		f.beforeWrite()
	}
	f.writes++
	if f.unknown {
		return kick.MutationReceipt{}, kick.ErrSubscriptionOutcomeUnknown
	}
	f.state = kick.SubscriptionPresent
	f.id = "fixture-subscription"
	return kick.MutationReceipt{Action: action, SubscriptionID: f.id}, nil
}
func (f *lifecycleKick) DeleteSubscription(ctx context.Context, b kick.SubscriptionBinding, id string, a kick.SubscriptionAuthorizer) (kick.MutationReceipt, error) {
	if f.state != kick.SubscriptionPresent || id != f.id {
		return kick.MutationReceipt{}, kick.ErrSubscriptionConflict
	}
	action := kick.SubscriptionAction{Kind: "delete", Binding: b, SubscriptionID: id}
	if err := a(ctx, action); err != nil {
		return kick.MutationReceipt{}, err
	}
	if f.beforeWrite != nil {
		f.beforeWrite()
	}
	f.writes++
	if f.unknown {
		return kick.MutationReceipt{}, kick.ErrSubscriptionOutcomeUnknown
	}
	f.state = kick.SubscriptionMissing
	return kick.MutationReceipt{Action: action, SubscriptionID: id}, nil
}

func TestP0KickSubscriptionLifecycle(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	store, err := jobs.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	ch, err := store.CreateChannel(ctx, "kick", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	ch, err = store.SetKickTracking(ctx, ch.ID, true, true)
	if err != nil {
		t.Fatal(err)
	}
	ch, err = store.BindKickObservation(ctx, ch.ID, "9007199254740993", "fixture", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	f := &lifecycleKick{state: kick.SubscriptionMissing, unknown: true}
	verifier := &kick.Verifier{}
	m, err := NewKickSubscriptionManager(ctx, store, f, verifier, "fixture-app")
	if err != nil {
		t.Fatal(err)
	}
	event := kick.EventChatMessage
	input := func(action, id string, revision int64) kickSubscriptionInput {
		return kickSubscriptionInput{Event: event, Action: action, Revision: &revision, SubscriptionID: id, Authorized: true}
	}
	plan, err := m.Plan(ctx, ch.ID, event)
	if err != nil || plan.Local.BroadcasterID != "9007199254740993" || f.writes != 0 {
		t.Fatalf("plan=%+v err=%v", plan, err)
	}
	f.beforeWrite = func() {
		r, e := store.KickSubscription(ctx, ch.ID, "fixture-app", event)
		if e != nil || r.State != "create_pending" {
			t.Fatalf("intent not durable before create: %+v %v", r, e)
		}
	}
	if _, err = m.Apply(ctx, ch.ID, input("create", "", 0)); !errors.Is(err, kick.ErrSubscriptionOutcomeUnknown) {
		t.Fatalf("create=%v", err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = jobs.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	m, err = NewKickSubscriptionManager(ctx, store, f, verifier, "fixture-app")
	if err != nil {
		t.Fatal(err)
	}
	plan, err = m.Plan(ctx, ch.ID, event)
	if err != nil || plan.Local.State != "create_pending" {
		t.Fatalf("restart plan=%+v err=%v", plan, err)
	}
	if _, err = m.Apply(ctx, ch.ID, input("create", "", plan.Local.Revision)); !errors.Is(err, jobs.ErrConflict) || f.writes != 1 {
		t.Fatalf("uncertain duplicate create: %v writes=%d", err, f.writes)
	}
	if _, err = m.Apply(ctx, ch.ID, input("reconcile", "missing", plan.Local.Revision)); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("absence cleared create intent: %v", err)
	}
	f.state = kick.SubscriptionPresent
	f.id = "observed-id"
	plan, err = m.Apply(ctx, ch.ID, input("reconcile", f.id, plan.Local.Revision))
	if err != nil || plan.Local.State != "present" || f.writes != 1 {
		t.Fatalf("reconcile=%+v err=%v", plan, err)
	}
	f.beforeWrite = func() {
		r, e := store.KickSubscription(ctx, ch.ID, "fixture-app", event)
		if e != nil || r.State != "delete_pending" {
			t.Fatalf("intent not durable before delete: %+v %v", r, e)
		}
		rs, e := store.ConfirmedKickSubscriptions(ctx, "fixture-app")
		if e != nil || len(rs) != 0 {
			t.Fatalf("deleted binding remains active: %v %v", rs, e)
		}
	}
	if _, err = m.Apply(ctx, ch.ID, input("delete", f.id, plan.Local.Revision)); !errors.Is(err, kick.ErrSubscriptionOutcomeUnknown) {
		t.Fatalf("delete=%v", err)
	}
	plan, err = m.Plan(ctx, ch.ID, event)
	if err != nil || plan.Local.State != "delete_pending" {
		t.Fatalf("delete plan=%+v err=%v", plan, err)
	}
	if _, err = m.Apply(ctx, ch.ID, input("delete", f.id, plan.Local.Revision)); !errors.Is(err, jobs.ErrConflict) || f.writes != 2 {
		t.Fatalf("duplicate delete: %v writes=%d", err, f.writes)
	}
	f.state = kick.SubscriptionMissing
	plan, err = m.Apply(ctx, ch.ID, input("reconcile", f.id, plan.Local.Revision))
	if err != nil || plan.Local.State != "absent" || f.writes != 2 {
		t.Fatalf("delete reconcile=%+v err=%v", plan, err)
	}
	f.unknown = false
	f.beforeWrite = nil
	plan, err = m.Apply(ctx, ch.ID, input("create", "", plan.Local.Revision))
	if err != nil || plan.Local.State != "present" || plan.Local.SubscriptionID != "fixture-subscription" || f.writes != 3 {
		t.Fatalf("fresh authorized create=%+v err=%v", plan, err)
	}
	old := plan.Local.Revision - 1
	if _, err = m.Apply(ctx, ch.ID, input("delete", plan.Local.SubscriptionID, old)); !errors.Is(err, jobs.ErrConflict) || f.writes != 3 {
		t.Fatalf("stale delete: %v", err)
	}
}
