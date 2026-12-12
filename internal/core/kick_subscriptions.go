package core

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/kick"
)

type kickSubscriptionsProvider interface {
	PlanSubscription(context.Context, kick.SubscriptionBinding) (kick.SubscriptionPlan, error)
	CreateSubscription(context.Context, kick.SubscriptionBinding, kick.SubscriptionAuthorizer) (kick.MutationReceipt, error)
	DeleteSubscription(context.Context, kick.SubscriptionBinding, string, kick.SubscriptionAuthorizer) (kick.MutationReceipt, error)
}

// Managed mode is deliberately separate from static webhook configuration.
// A user must opt in at startup, and every write has an explicit local action
// plus a durable, CAS-protected intent before the provider request is sent.
type KickSubscriptionManager struct {
	store          *jobs.Store
	client         kickSubscriptionsProvider
	verifier       *kick.Verifier
	app            string
	slot           chan struct{}
	driftCursor    string
	nextDriftCheck time.Time
}

// Each opted-in monitor poll checks at most one due binding. Large channel
// sets may expire before their turn; stale evidence never implies delivery.
const managedBindingTTL = 15 * time.Minute
const managedRecheckInterval = 5 * time.Minute

var remoteSubscriptionID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)

type kickSubscriptionView struct {
	Local       jobs.KickSubscriptionRecord `json:"local"`
	Observed    kick.SubscriptionPlanState  `json:"observed"`
	MatchingIDs []string                    `json:"matching_ids"`
}
type kickSubscriptionInput struct {
	Event          string `json:"event"`
	Action         string `json:"action"`
	Revision       *int64 `json:"expected_revision"`
	SubscriptionID string `json:"subscription_id,omitempty"`
	Authorized     bool   `json:"authorized"`
}

func NewKickSubscriptionManager(ctx context.Context, s *jobs.Store, c kickSubscriptionsProvider, v *kick.Verifier, app string) (*KickSubscriptionManager, error) {
	if s == nil || c == nil || v == nil || app == "" {
		return nil, jobs.ErrInvalid
	}
	m := &KickSubscriptionManager{store: s, client: c, verifier: v, app: app, slot: make(chan struct{}, 1)}
	if err := m.refreshBindings(ctx); err != nil {
		return nil, err
	}
	return m, nil
}

func (m *KickSubscriptionManager) RefreshBindings(ctx context.Context) error {
	// All provider mutations and local snapshot publication use the same slot.
	select {
	case m.slot <- struct{}{}:
		defer func() { <-m.slot }()
	default:
		return jobs.ErrConflict
	}
	if err := m.refreshBindings(ctx); err != nil {
		return err
	}
	return m.checkOneDrift(ctx)
}
func (m *KickSubscriptionManager) refreshBindings(ctx context.Context) error {
	records, err := m.store.ConfirmedKickSubscriptions(ctx, m.app)
	if err != nil {
		_ = m.verifier.ReplaceSubscriptions(map[string]kick.Subscription{})
		return err
	}
	bindings := map[string]kick.Subscription{}
	now := time.Now()
	for _, r := range records {
		c, e := m.store.RegisteredKickChannelByID(ctx, r.ChannelID)
		if e != nil || c.BroadcasterID != r.BroadcasterID {
			_ = m.verifier.ReplaceSubscriptions(map[string]kick.Subscription{})
			return jobs.ErrConflict
		}
		if !c.Enabled || (r.Event == kick.EventChatMessage && !c.CollectChat) {
			continue
		}
		if r.Observation != "match" || r.ObservedAt == nil || r.ObservedAt.After(now) || !now.Before(r.ObservedAt.Add(managedBindingTTL)) {
			continue
		}
		slug := c.ProviderSlug
		if slug == "" {
			slug = c.Slug
		}
		if _, duplicate := bindings[r.SubscriptionID]; duplicate {
			_ = m.verifier.ReplaceSubscriptions(map[string]kick.Subscription{})
			return jobs.ErrConflict
		}
		bindings[r.SubscriptionID] = kick.Subscription{BroadcasterID: r.BroadcasterID, Channel: slug, Event: r.Event, Version: 1, ValidUntil: r.ObservedAt.Add(managedBindingTTL)}
	}
	if err = m.verifier.ReplaceSubscriptions(bindings); err != nil {
		_ = m.verifier.ReplaceSubscriptions(map[string]kick.Subscription{})
		return err
	}
	return nil
}

// Provider plan observations must match the complete requested tuple even
// when supplied by a test adapter. Never adopt a different app or version.
func validKickPlan(b kick.SubscriptionBinding, p kick.SubscriptionPlan) bool {
	if p.Binding != b || len(p.Matches) > 4096 {
		return false
	}
	seen := make(map[string]bool, len(p.Matches))
	for _, row := range p.Matches {
		if row.AppID != b.AppID || row.BroadcasterID != b.BroadcasterID || row.Event != b.Event ||
			row.Version <= 0 || row.Method == "" || !remoteSubscriptionID.MatchString(row.ID) || seen[row.ID] {
			return false
		}
		seen[row.ID] = true
	}
	switch p.State {
	case kick.SubscriptionMissing:
		return len(p.Matches) == 0
	case kick.SubscriptionPresent:
		return len(p.Matches) == 1 && p.Matches[0].SubscriptionBinding == b &&
			p.Matches[0].Method == "webhook" && p.Matches[0].ID != ""
	case kick.SubscriptionConflict:
		return len(p.Matches) > 0
	default:
		return false
	}
}

func (m *KickSubscriptionManager) observePlan(ctx context.Context, r jobs.KickSubscriptionRecord, b kick.SubscriptionBinding) (jobs.KickSubscriptionRecord, kick.SubscriptionPlan, error) {
	at := time.Now().UTC()
	p, err := m.client.PlanSubscription(ctx, b)
	if err == nil && !validKickPlan(b, p) {
		err = kick.ErrSubscriptionConflict
	}
	if r.State == "present" {
		observation := "unknown"
		if err == nil {
			observation = "drift"
			if p.State == kick.SubscriptionPresent && p.Matches[0].ID == r.SubscriptionID {
				observation = "match"
			}
		}
		// A canceled request still may have observed an unavailable or
		// conflicting provider state. Save the denial independently of
		// that request, with a short bounded local-only cleanup deadline.
		recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		next, e := m.store.RecordKickSubscriptionObservation(recordCtx, r, observation, at)
		if e != nil {
			cancel()
			_ = m.verifier.ReplaceSubscriptions(map[string]kick.Subscription{})
			return r, p, e
		}
		r = next
		e = m.refreshBindings(recordCtx)
		cancel()
		if e != nil {
			return r, p, e
		}
	}
	if err != nil {
		var he *kick.HTTPError
		delay := time.Minute
		if errors.As(err, &he) {
			if he.RetryAfter > delay {
				delay = he.RetryAfter
			}
			if (he.Status == 401 || he.Status == 403) && delay < 5*time.Minute {
				delay = 5 * time.Minute
			}
		}
		next := time.Now().Add(delay)
		if next.After(m.nextDriftCheck) {
			m.nextDriftCheck = next
		}
	}
	return r, p, err
}

func (m *KickSubscriptionManager) checkOneDrift(ctx context.Context) error {
	now := time.Now()
	if now.Before(m.nextDriftCheck) {
		return nil
	}
	records, err := m.store.ConfirmedKickSubscriptions(ctx, m.app)
	if err != nil {
		return err
	}
	key := func(r jobs.KickSubscriptionRecord) string { return r.ChannelID + ":" + r.Event }
	sort.Slice(records, func(i, j int) bool { return key(records[i]) < key(records[j]) })
	start := sort.Search(len(records), func(i int) bool { return key(records[i]) > m.driftCursor })
	for offset := 0; offset < len(records); offset++ {
		r := records[(start+offset)%len(records)]
		if r.ObservedAt != nil && now.Sub(*r.ObservedAt) < managedRecheckInterval {
			continue
		}
		c, e := m.store.RegisteredKickChannelByID(ctx, r.ChannelID)
		if e != nil {
			return e
		}
		if !c.Enabled || (r.Event == kick.EventChatMessage && !c.CollectChat) {
			continue
		}
		_, b, e := m.target(ctx, r.ChannelID, r.Event)
		if e != nil {
			return e
		}
		m.driftCursor = key(r)
		checkCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		_, _, e = m.observePlan(checkCtx, r, b)
		cancel()
		return e
	}
	return nil
}
func (m *KickSubscriptionManager) target(ctx context.Context, id, event string) (jobs.KickSubscriptionRecord, kick.SubscriptionBinding, error) {
	r, err := m.store.KickSubscription(ctx, id, m.app, event)
	if err != nil {
		return r, kick.SubscriptionBinding{}, err
	}
	bid, err := strconv.ParseInt(r.BroadcasterID, 10, 64)
	if err != nil || bid <= 0 || strconv.FormatInt(bid, 10) != r.BroadcasterID {
		return r, kick.SubscriptionBinding{}, jobs.ErrConflict
	}
	return r, kick.SubscriptionBinding{AppID: r.AppID, BroadcasterID: kick.BroadcasterID(bid), Event: r.Event, Version: 1}, nil
}
func kickView(r jobs.KickSubscriptionRecord, p kick.SubscriptionPlan) kickSubscriptionView {
	v := kickSubscriptionView{Local: r, Observed: p.State, MatchingIDs: []string{}}
	for _, row := range p.Matches {
		v.MatchingIDs = append(v.MatchingIDs, row.ID)
	}
	return v
}
func (m *KickSubscriptionManager) Plan(ctx context.Context, id, event string) (kickSubscriptionView, error) {
	select {
	case m.slot <- struct{}{}:
		defer func() { <-m.slot }()
	default:
		return kickSubscriptionView{}, jobs.ErrConflict
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	r, b, err := m.target(ctx, id, event)
	if err != nil {
		return kickSubscriptionView{}, err
	}
	r, p, err := m.observePlan(ctx, r, b)
	if err != nil {
		return kickSubscriptionView{}, err
	}
	return kickView(r, p), nil
}

// Reconcile observes the current desired tuple, not the success of a prior
// HTTP call. Absence after a pending create is never enough to permit replay.
func (m *KickSubscriptionManager) reconcile(ctx context.Context, r jobs.KickSubscriptionRecord, p kick.SubscriptionPlan, id string) (jobs.KickSubscriptionRecord, error) {
	if p.State == kick.SubscriptionPresent && len(p.Matches) == 1 && p.Matches[0].ID == id && id != "" && r.State != "delete_pending" {
		return m.store.CompareKickSubscription(ctx, r, "present", id)
	}
	if p.State == kick.SubscriptionMissing && (r.State == "delete_pending" || r.State == "present") && id == r.SubscriptionID && id != "" {
		return m.store.CompareKickSubscription(ctx, r, "absent", id)
	}
	return r, jobs.ErrConflict
}
func (m *KickSubscriptionManager) Apply(ctx context.Context, id string, in kickSubscriptionInput) (kickSubscriptionView, error) {
	if !in.Authorized || in.Revision == nil || *in.Revision < 0 {
		return kickSubscriptionView{}, jobs.ErrInvalid
	}
	select {
	case m.slot <- struct{}{}:
		defer func() { <-m.slot }()
	default:
		return kickSubscriptionView{}, jobs.ErrConflict
	}
	ctx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	r, b, err := m.target(ctx, id, in.Event)
	if err != nil {
		return kickSubscriptionView{}, err
	}
	if r.Revision != *in.Revision {
		return kickSubscriptionView{}, jobs.ErrConflict
	}
	if in.Action == "reconcile" {
		r, p, e := m.observePlan(ctx, r, b)
		if e != nil {
			return kickSubscriptionView{}, e
		}
		next, e := m.reconcile(ctx, r, p, in.SubscriptionID)
		if e != nil {
			return kickView(r, p), e
		}
		if e = m.refreshBindings(ctx); e != nil {
			return kickView(next, p), e
		}
		return kickView(next, p), nil
	}
	if in.Action != "create" && in.Action != "delete" {
		return kickSubscriptionView{}, jobs.ErrInvalid
	}
	if in.Action == "create" && ((r.State != "unmanaged" && r.State != "absent") || in.SubscriptionID != "") {
		return kickSubscriptionView{}, jobs.ErrConflict
	}
	if in.Action == "delete" && (r.State != "present" || in.SubscriptionID != r.SubscriptionID) {
		return kickSubscriptionView{}, jobs.ErrConflict
	}
	authorized := false
	authorize := func(c context.Context, a kick.SubscriptionAction) error {
		if authorized || a.Binding != b || a.Kind != in.Action || a.SubscriptionID != in.SubscriptionID {
			return jobs.ErrConflict
		}
		var e error
		r, e = m.store.CompareKickSubscription(c, r, in.Action+"_pending", a.SubscriptionID)
		if e != nil {
			return e
		}
		authorized = true
		// A delete intent stops accepting that managed subscription before
		// a possible external delete. A failed snapshot leaves intent pending.
		return m.refreshBindings(c)
	}
	var receipt kick.MutationReceipt
	if in.Action == "create" {
		receipt, err = m.client.CreateSubscription(ctx, b, authorize)
	} else {
		receipt, err = m.client.DeleteSubscription(ctx, b, in.SubscriptionID, authorize)
	}
	if err != nil {
		return kickSubscriptionView{Local: r, MatchingIDs: []string{}}, err
	}
	if !authorized || receipt.Action.Binding != b || receipt.Action.Kind != in.Action || receipt.Action.SubscriptionID != in.SubscriptionID || receipt.SubscriptionID == "" {
		return kickSubscriptionView{Local: r}, jobs.ErrConflict
	}
	if in.Action == "create" {
		r, err = m.store.CompareKickSubscription(ctx, r, "create_pending", receipt.SubscriptionID)
		if err != nil {
			return kickSubscriptionView{}, err
		}
	} else if receipt.SubscriptionID != in.SubscriptionID {
		return kickSubscriptionView{Local: r}, jobs.ErrConflict
	}
	p, err := m.client.PlanSubscription(ctx, b)
	if err != nil {
		return kickSubscriptionView{Local: r}, err
	}
	if !validKickPlan(b, p) {
		return kickSubscriptionView{Local: r}, kick.ErrSubscriptionConflict
	}
	next, err := m.reconcile(ctx, r, p, receipt.SubscriptionID)
	if err != nil {
		return kickView(r, p), err
	}
	if err = m.refreshBindings(ctx); err != nil {
		return kickView(next, p), err
	}
	return kickView(next, p), nil
}

func (s *Server) kickSubscriptionPlan(w http.ResponseWriter, r *http.Request) {
	if s.KickSubscriptions == nil {
		jsonResponse(w, 422, map[string]string{"error": "Managed Kick subscriptions are not configured"})
		return
	}
	v, err := s.KickSubscriptions.Plan(r.Context(), r.PathValue("id"), r.URL.Query().Get("event"))
	if err != nil {
		s.kickSubscriptionFailure(w, err)
		return
	}
	jsonResponse(w, 200, v)
}
func (s *Server) kickSubscriptionApply(w http.ResponseWriter, r *http.Request) {
	if s.KickSubscriptions == nil {
		jsonResponse(w, 422, map[string]string{"error": "Managed Kick subscriptions are not configured"})
		return
	}
	var in kickSubscriptionInput
	if readJSON(w, r, &in) != nil {
		s.failure(w, jobs.ErrInvalid)
		return
	}
	v, err := s.KickSubscriptions.Apply(r.Context(), r.PathValue("id"), in)
	if err != nil {
		s.kickSubscriptionFailure(w, err)
		return
	}
	if s.Bus != nil {
		s.Bus.Publish(jobs.Event{Type: "refresh"})
	}
	jsonResponse(w, 200, v)
}
func (s *Server) kickSubscriptionFailure(w http.ResponseWriter, err error) {
	var he *kick.HTTPError
	switch {
	case errors.Is(err, kick.ErrSubscriptionOutcomeUnknown):
		jsonResponse(w, 409, map[string]string{"error": "Subscription outcome uncertain. Refresh and reconcile; do not repeat the mutation."})
	case errors.Is(err, kick.ErrSubscriptionConflict), errors.Is(err, kick.ErrSubscriptionAuthorization):
		s.failure(w, jobs.ErrConflict)
	case errors.As(err, &he) && he.Status == 429:
		if he.RetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.FormatInt(int64(he.RetryAfter/time.Second)+1, 10))
		}
		jsonResponse(w, 429, map[string]string{"error": "Kick rate limited the request; wait before checking again."})
	case errors.Is(err, jobs.ErrInvalid), errors.Is(err, jobs.ErrNotFound), errors.Is(err, jobs.ErrConflict):
		s.failure(w, err)
	default:
		jsonResponse(w, 502, map[string]string{"error": "Kick observation unavailable. Any pending intent remains protected."})
	}
}
