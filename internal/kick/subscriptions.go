package kick

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Contract checked against https://api.kick.com/swagger/doc.json and the
// official OAuth 2.1 documentation on 2026-12-10. Only app access tokens
// are supported here. User access tokens require events:subscribe for writes
// and ignore the requested broadcaster on POST; do not substitute them.
const (
	EventChatMessage        = "chat.message.sent"
	EventLivestreamStatus   = "livestream.status.updated"
	SubscriptionScope       = "events:subscribe"
	subscriptionPath        = "/public/v1/events/subscriptions"
	maxChannelSubscriptions = 4096 // local safety bound, not a provider limit
)

var (
	ErrSubscriptionAuthorization  = errors.New("Kick subscription authorization denied")
	ErrSubscriptionConflict       = errors.New("Kick subscription binding conflict")
	ErrSubscriptionOutcomeUnknown = errors.New("Kick subscription mutation outcome requires reconciliation")
	subscriptionIDPattern         = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)
	subscriptionEventPattern      = regexp.MustCompile(`^[a-z][a-z0-9_.]{0,127}$`)
)

type SubscriptionBinding struct {
	AppID         string        `json:"app_id"`
	BroadcasterID BroadcasterID `json:"broadcaster_user_id"`
	Event         string        `json:"event"`
	Version       int           `json:"version"`
}

type RemoteSubscription struct {
	SubscriptionBinding
	ID     string `json:"id"`
	Method string `json:"method"`
}

type SubscriptionPlanState string

const (
	SubscriptionMissing  SubscriptionPlanState = "missing"
	SubscriptionPresent  SubscriptionPlanState = "present"
	SubscriptionConflict SubscriptionPlanState = "conflict"
)

type SubscriptionPlan struct {
	Binding SubscriptionBinding   `json:"binding"`
	State   SubscriptionPlanState `json:"state"`
	Matches []RemoteSubscription  `json:"matches"`
}

type SubscriptionAction struct {
	Kind           string              `json:"kind"` // create or delete
	Binding        SubscriptionBinding `json:"binding"`
	SubscriptionID string              `json:"subscription_id,omitempty"`
}

// A caller must durably authorize the exact action and serialize it against
// competing mutations before returning nil. A failed callback sends no write.
// In particular, an absent list after a previous uncertain write is not
// sufficient authority to create again.
type SubscriptionAuthorizer func(context.Context, SubscriptionAction) error

// A receipt acknowledges the documented HTTP response, not current provider
// state. A fresh exact list observation is required before attaching a webhook
// subscription or declaring a deletion reconciled.
type MutationReceipt struct {
	Action         SubscriptionAction `json:"action"`
	SubscriptionID string             `json:"subscription_id"`
}

func supportedSubscriptionEvent(event string, version int) bool {
	return version == 1 && (event == EventChatMessage || event == EventLivestreamStatus)
}

func (c *Client) validateSubscriptionTarget(appID string, id BroadcasterID) error {
	if id <= 0 || !subscriptionIDPattern.MatchString(appID) || appID != c.cfg.SubscriptionAppID {
		return ErrSubscriptionConflict
	}
	return nil
}

func (c *Client) validateSubscriptionBinding(b SubscriptionBinding) error {
	if !supportedSubscriptionEvent(b.Event, b.Version) {
		return ErrSubscriptionConflict
	}
	return c.validateSubscriptionTarget(b.AppID, b.BroadcasterID)
}

// Obtain and introspect the exact token used for a subscription operation.
// This rejects an inactive, expired, wrong-app or user token before listing
// or mutating. App-token authorization is distinct from user OAuth scopes;
// the official app grant does not take a scope parameter.
func (c *Client) subscriptionToken(ctx context.Context) (string, error) {
	token, err := c.accessToken(ctx)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.IntrospectURL, nil)
	if err != nil {
		return "", ErrSubscriptionAuthorization
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	var out struct {
		Data struct {
			Active   bool   `json:"active"`
			ClientID string `json:"client_id"`
			Type     string `json:"token_type"`
			Expires  int64  `json:"exp"`
		} `json:"data"`
	}
	if err := c.doExpected(req, &out, http.StatusOK); err != nil {
		c.invalidateUnauthorized(token, err)
		return "", err
	}
	if !out.Data.Active || out.Data.ClientID != c.cfg.ClientID || out.Data.Type != "app" || out.Data.Expires <= time.Now().Unix() {
		return "", ErrSubscriptionAuthorization
	}
	return token, nil
}

func (c *Client) subscriptionRequest(ctx context.Context, token, method string, query url.Values, payload string, out any) error {
	endpoint := c.cfg.APIBase + subscriptionPath
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	var req *http.Request
	var err error
	if payload != "" {
		req, err = http.NewRequestWithContext(ctx, method, endpoint, strings.NewReader(payload))
	} else {
		req, err = http.NewRequestWithContext(ctx, method, endpoint, nil)
	}
	if err != nil {
		return errors.New("invalid Kick subscription request")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if payload != "" {
		req.Header.Set("Content-Type", "application/json")
		// Do not make a mutation replayable by net/http after a transport
		// failure. No idempotency header or internal retry is added.
		req.GetBody = nil
	}
	expected := http.StatusOK
	if method == http.MethodDelete {
		expected = http.StatusNoContent
	}
	err = c.doExpected(req, out, expected)
	c.invalidateUnauthorized(token, err)
	return err
}

func (c *Client) listSubscriptions(ctx context.Context, token, appID string, id BroadcasterID) ([]RemoteSubscription, error) {
	var out struct {
		Data       []RemoteSubscription `json:"data"`
		Pagination json.RawMessage      `json:"pagination"`
		NextCursor json.RawMessage      `json:"next_cursor"`
		Cursor     json.RawMessage      `json:"cursor"`
	}
	err := c.subscriptionRequest(ctx, token, http.MethodGet, url.Values{"broadcaster_user_id": {id.String()}}, "", &out)
	if err != nil {
		return nil, err
	}
	// No pagination is documented for this endpoint. Reject an unrecognized
	// pagination signal rather than treating a partial view as authoritative.
	if out.Data == nil || len(out.Data) > maxChannelSubscriptions ||
		!noPageSignal(out.Pagination) || !noPageSignal(out.NextCursor) || !noPageSignal(out.Cursor) {
		return nil, errors.New("incomplete or oversized Kick subscription list")
	}
	seen := make(map[string]bool, len(out.Data))
	for _, row := range out.Data {
		if row.AppID != appID || row.BroadcasterID != id ||
			!subscriptionIDPattern.MatchString(row.ID) || seen[row.ID] ||
			!subscriptionEventPattern.MatchString(row.Event) || row.Version <= 0 || row.Method == "" || len(row.Method) > 64 {
			return nil, ErrSubscriptionConflict
		}
		seen[row.ID] = true
	}
	return out.Data, nil
}

func noPageSignal(raw json.RawMessage) bool {
	return len(raw) == 0 || string(raw) == "null" || string(raw) == `""`
}

// ListSubscriptions reads only the exact configured app and broadcaster.
// A wrong-identity or malformed row invalidates the entire observation.
func (c *Client) ListSubscriptions(ctx context.Context, appID string, id BroadcasterID) ([]RemoteSubscription, error) {
	if err := c.validateSubscriptionTarget(appID, id); err != nil {
		return nil, err
	}
	token, err := c.subscriptionToken(ctx)
	if err != nil {
		return nil, err
	}
	return c.listSubscriptions(ctx, token, appID, id)
}

func makeSubscriptionPlan(b SubscriptionBinding, rows []RemoteSubscription) SubscriptionPlan {
	p := SubscriptionPlan{Binding: b, State: SubscriptionMissing, Matches: make([]RemoteSubscription, 0)}
	for _, row := range rows {
		if row.Event == b.Event {
			p.Matches = append(p.Matches, row)
		}
	}
	if len(p.Matches) == 1 && p.Matches[0].SubscriptionBinding == b && p.Matches[0].Method == "webhook" {
		p.State = SubscriptionPresent
	} else if len(p.Matches) > 0 {
		p.State = SubscriptionConflict
	}
	return p
}

// PlanSubscription is read-only. Missing is an observation, not permission
// to create or proof that an earlier uncertain mutation did not occur.
func (c *Client) PlanSubscription(ctx context.Context, b SubscriptionBinding) (SubscriptionPlan, error) {
	if err := c.validateSubscriptionBinding(b); err != nil {
		return SubscriptionPlan{}, err
	}
	rows, err := c.ListSubscriptions(ctx, b.AppID, b.BroadcasterID)
	if err != nil {
		return SubscriptionPlan{}, err
	}
	return makeSubscriptionPlan(b, rows), nil
}

func unknownSubscriptionOutcome(err error) error {
	return fmt.Errorf("%w: %w", ErrSubscriptionOutcomeUnknown, err)
}

// CreateSubscription sends exactly one event per request. Only a fresh
// missing observation and explicit authorization may lead to a POST. Do not
// retry after an uncertain response, even if a subsequent list is empty.
func (c *Client) CreateSubscription(ctx context.Context, b SubscriptionBinding, authorize SubscriptionAuthorizer) (MutationReceipt, error) {
	if authorize == nil {
		return MutationReceipt{}, ErrSubscriptionAuthorization
	}
	if err := c.validateSubscriptionBinding(b); err != nil {
		return MutationReceipt{}, err
	}
	token, err := c.subscriptionToken(ctx)
	if err != nil {
		return MutationReceipt{}, err
	}
	rows, err := c.listSubscriptions(ctx, token, b.AppID, b.BroadcasterID)
	if err != nil {
		return MutationReceipt{}, err
	}
	if makeSubscriptionPlan(b, rows).State != SubscriptionMissing {
		return MutationReceipt{}, ErrSubscriptionConflict
	}
	body, _ := json.Marshal(map[string]any{
		"broadcaster_user_id": b.BroadcasterID,
		"events":              []map[string]any{{"name": b.Event, "version": b.Version}},
		"method":              "webhook",
	})
	action := SubscriptionAction{Kind: "create", Binding: b}
	if err := ctx.Err(); err != nil {
		return MutationReceipt{}, err
	}
	if err := authorize(ctx, action); err != nil {
		return MutationReceipt{}, ErrSubscriptionAuthorization
	}
	var out struct {
		Data []struct {
			Name    string `json:"name"`
			Version int    `json:"version"`
			ID      string `json:"subscription_id"`
			Error   string `json:"error"`
		} `json:"data"`
	}
	if err := c.subscriptionRequest(ctx, token, http.MethodPost, nil, string(body), &out); err != nil {
		return MutationReceipt{}, unknownSubscriptionOutcome(err)
	}
	// The response does not echo broadcaster or app. Treat even a valid ID
	// only as a receipt; exact GET reconciliation is still required.
	if len(out.Data) != 1 || out.Data[0].Name != b.Event || out.Data[0].Version != b.Version ||
		out.Data[0].Error != "" || !subscriptionIDPattern.MatchString(out.Data[0].ID) {
		return MutationReceipt{}, unknownSubscriptionOutcome(errors.New("incomplete or mismatched Kick subscription result"))
	}
	for _, row := range rows {
		if row.ID == out.Data[0].ID {
			return MutationReceipt{}, unknownSubscriptionOutcome(errors.New("Kick subscription ID was already present"))
		}
	}
	return MutationReceipt{Action: action, SubscriptionID: out.Data[0].ID}, nil
}

// DeleteSubscription never deletes by event or inferred ownership. Verify
// the exact provider ID and tuple in a fresh list and authorize that one ID.
// An absent ID is not reported as a successful deletion.
func (c *Client) DeleteSubscription(ctx context.Context, b SubscriptionBinding, id string, authorize SubscriptionAuthorizer) (MutationReceipt, error) {
	if authorize == nil {
		return MutationReceipt{}, ErrSubscriptionAuthorization
	}
	if err := c.validateSubscriptionBinding(b); err != nil || !subscriptionIDPattern.MatchString(id) {
		return MutationReceipt{}, ErrSubscriptionConflict
	}
	token, err := c.subscriptionToken(ctx)
	if err != nil {
		return MutationReceipt{}, err
	}
	rows, err := c.listSubscriptions(ctx, token, b.AppID, b.BroadcasterID)
	if err != nil {
		return MutationReceipt{}, err
	}
	found := false
	for _, row := range rows {
		if row.ID == id && row.SubscriptionBinding == b && row.Method == "webhook" {
			found = true
		}
	}
	if !found {
		return MutationReceipt{}, ErrSubscriptionConflict
	}
	action := SubscriptionAction{Kind: "delete", Binding: b, SubscriptionID: id}
	if err := ctx.Err(); err != nil {
		return MutationReceipt{}, err
	}
	if err := authorize(ctx, action); err != nil {
		return MutationReceipt{}, ErrSubscriptionAuthorization
	}
	if err := c.subscriptionRequest(ctx, token, http.MethodDelete, url.Values{"id": {id}}, "", nil); err != nil {
		return MutationReceipt{}, unknownSubscriptionOutcome(err)
	}
	return MutationReceipt{Action: action, SubscriptionID: id}, nil
}
