package kick

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Subscription struct {
	BroadcasterID string `json:"broadcaster_id"`
	Channel       string `json:"channel"`
	Event         string `json:"event"`
	// Version zero is the original static v1 config format. Reconciled
	// subscriptions must specify version 1 explicitly.
	Version int `json:"version,omitempty"`
	// Managed bindings expire even if the monitor or local refresh stops.
	// Zero preserves explicitly configured static subscriptions.
	ValidUntil time.Time `json:"-"`
}
type Event struct {
	ID             string
	SubscriptionID string
	Type           string
	Version        int
	Timestamp      time.Time
	Body           []byte
	Subscription   Subscription
}
type Verifier struct {
	mu            sync.Mutex
	key           *rsa.PublicKey
	fetched       time.Time
	attempted     time.Time
	retryAt       time.Time
	HTTPClient    *http.Client
	KeyURL        string
	Subscriptions map[string]Subscription
	MaxAge        time.Duration
}

var ErrSigningKeyUnavailable = errors.New("Kick signing key unavailable")

// ReplaceSubscriptions installs a validated, independent snapshot. Do not
// mutate the public legacy map directly after starting concurrent verification.
// A reconciler must supply only confirmed, locally authorized subscriptions.
func (v *Verifier) ReplaceSubscriptions(subs map[string]Subscription) error {
	if len(subs) > 10000 {
		return errors.New("too many Kick webhook subscriptions")
	}
	next := make(map[string]Subscription, len(subs))
	seen := make(map[string]bool, len(subs))
	for id, sub := range subs {
		if !subscriptionIDPattern.MatchString(id) || !validWebhookBinding(sub) || sub.Version != 1 {
			return ErrSubscriptionConflict
		}
		key := sub.BroadcasterID + ":" + sub.Event
		if seen[key] {
			return ErrSubscriptionConflict
		}
		seen[key] = true
		next[id] = sub
	}
	v.mu.Lock()
	v.Subscriptions = next
	v.mu.Unlock()
	return nil
}

func validWebhookBinding(sub Subscription) bool {
	id, err := strconv.ParseInt(sub.BroadcasterID, 10, 64)
	version := sub.Version
	if version == 0 {
		version = 1
	}
	return err == nil && id > 0 && strconv.FormatInt(id, 10) == sub.BroadcasterID &&
		slugPattern.MatchString(sub.Channel) && supportedSubscriptionEvent(sub.Event, version)
}

func (v *Verifier) lookupSubscription(id string) (Subscription, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	sub, ok := v.Subscriptions[id]
	return sub, ok
}

func singleWebhookHeader(h http.Header, name string) string {
	values := h.Values(name)
	if len(values) != 1 {
		return ""
	}
	return values[0]
}

func (v *Verifier) refresh(ctx context.Context, force bool) (*rsa.PublicKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := time.Now()
	if !force && v.key != nil && now.Sub(v.fetched) < time.Hour {
		return v.key, nil
	}
	if now.Before(v.retryAt) || now.Sub(v.attempted) < 30*time.Second {
		if v.key != nil && now.Sub(v.fetched) < time.Hour {
			return v.key, nil
		}
		return nil, errors.New("Kick signing key refresh delayed")
	}
	v.attempted = now
	endpoint := v.KeyURL
	if endpoint == "" {
		endpoint = "https://api.kick.com/public/v1/public-key"
	}
	hc := http.Client{Timeout: 10 * time.Second}
	if v.HTTPClient != nil {
		hc = *v.HTTPClient
	}
	if hc.Timeout == 0 {
		hc.Timeout = 10 * time.Second
	}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, errors.New("Kick key retrieval failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		delay := retryAfter(resp.Header.Get("Retry-After"))
		if delay > 0 {
			v.retryAt = now.Add(delay)
		}
		return nil, &HTTPError{Status: resp.StatusCode, RetryAfter: delay}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
	if err != nil || len(body) > 65536 {
		return nil, errors.New("invalid Kick signing key size")
	}
	var envelope struct {
		Data struct {
			Key string `json:"public_key"`
		} `json:"data"`
	}
	if err = json.Unmarshal(body, &envelope); err != nil {
		return nil, errors.New("invalid Kick signing key response")
	}
	block, rest := pem.Decode([]byte(envelope.Data.Key))
	if block == nil || block.Type != "PUBLIC KEY" || len(strings.TrimSpace(string(rest))) != 0 {
		return nil, errors.New("invalid Kick public key PEM")
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(*rsa.PublicKey)
	if !ok || key.N.BitLen() < 2048 || key.N.BitLen() > 8192 {
		return nil, errors.New("invalid RSA signing key")
	}
	v.key = key
	v.fetched = now
	return key, nil
}
func (v *Verifier) Verify(ctx context.Context, h http.Header, body []byte, now time.Time) (Event, error) {
	if len(body) == 0 || len(body) > 256<<10 {
		return Event{}, errors.New("invalid webhook body size")
	}
	id := singleWebhookHeader(h, "Kick-Event-Message-Id")
	subID := singleWebhookHeader(h, "Kick-Event-Subscription-Id")
	typ := singleWebhookHeader(h, "Kick-Event-Type")
	timestamp := singleWebhookHeader(h, "Kick-Event-Message-Timestamp")
	sub, ok := v.lookupSubscription(subID)
	if !ok || !validWebhookBinding(sub) || (!sub.ValidUntil.IsZero() && !now.Before(sub.ValidUntil)) || sub.Event != typ || !subscriptionIDPattern.MatchString(id) || !subscriptionIDPattern.MatchString(subID) || singleWebhookHeader(h, "Kick-Event-Version") != "1" {
		return Event{}, errors.New("unrecognized webhook subscription")
	}
	ts, err := time.Parse(time.RFC3339Nano, timestamp)
	if err != nil {
		return Event{}, errors.New("invalid webhook timestamp")
	}
	age := v.MaxAge
	if age <= 0 {
		age = 24 * time.Hour
	}
	if ts.After(now.Add(2*time.Minute)) || ts.Before(now.Add(-age)) {
		return Event{}, errors.New("stale webhook")
	}
	rawSignature := singleWebhookHeader(h, "Kick-Event-Signature")
	if len(rawSignature) == 0 || len(rawSignature) > 1368 {
		return Event{}, errors.New("invalid webhook signature")
	}
	signature, err := base64.StdEncoding.DecodeString(rawSignature)
	if err != nil || len(signature) > 1024 {
		return Event{}, errors.New("invalid webhook signature")
	}
	signed := sha256.New()
	io.WriteString(signed, id+"."+timestamp+".")
	signed.Write(body)
	digest := signed.Sum(nil)
	key, err := v.refresh(ctx, false)
	if err != nil {
		return Event{}, errors.Join(ErrSigningKeyUnavailable, err)
	}
	if err = rsa.VerifyPKCS1v15(key, crypto.SHA256, digest, signature); err != nil {
		key, err = v.refresh(ctx, true)
		if err != nil {
			return Event{}, errors.Join(ErrSigningKeyUnavailable, err)
		}
		if err = rsa.VerifyPKCS1v15(key, crypto.SHA256, digest, signature); err != nil {
			return Event{}, errors.New("webhook signature verification failed")
		}
	}
	var identity struct {
		Broadcaster struct {
			ID   BroadcasterID `json:"user_id"`
			Slug string        `json:"channel_slug"`
		} `json:"broadcaster"`
		MessageID string     `json:"message_id"`
		Live      *bool      `json:"is_live"`
		StartedAt *time.Time `json:"started_at"`
		EndedAt   *time.Time `json:"ended_at"`
	}
	if err = json.Unmarshal(body, &identity); err != nil || identity.Broadcaster.ID.String() != sub.BroadcasterID || !strings.EqualFold(identity.Broadcaster.Slug, sub.Channel) {
		return Event{}, errors.New("webhook broadcaster mismatch")
	}
	// Kick's signature does not cover subscription ID, event type, or
	// version headers. Validate signed-body discriminators as well as the
	// locally trusted binding, so changing headers cannot reinterpret a
	// signed chat payload as a stream transition (or the reverse).
	switch typ {
	case EventChatMessage:
		if identity.MessageID == "" || len(identity.MessageID) > 100 || identity.Live != nil || identity.StartedAt != nil || identity.EndedAt != nil {
			return Event{}, errors.New("webhook event payload mismatch")
		}
	case EventLivestreamStatus:
		if identity.MessageID != "" || identity.Live == nil || identity.StartedAt == nil || identity.StartedAt.IsZero() || identity.StartedAt.After(ts.Add(2*time.Minute)) {
			return Event{}, errors.New("webhook event payload mismatch")
		}
		if (*identity.Live && identity.EndedAt != nil) || (!*identity.Live && (identity.EndedAt == nil || !identity.EndedAt.After(*identity.StartedAt) || identity.EndedAt.After(ts.Add(2*time.Minute)))) {
			return Event{}, errors.New("invalid webhook stream interval")
		}
	default:
		return Event{}, errors.New("unsupported webhook event")
	}
	// A reconciliation may have replaced or revoked the binding while a key
	// was fetched. Do not return a result for that stale snapshot.
	if current, ok := v.lookupSubscription(subID); !ok || current != sub || (!current.ValidUntil.IsZero() && !time.Now().Before(current.ValidUntil)) {
		return Event{}, errors.New("webhook subscription changed")
	}
	return Event{ID: id, SubscriptionID: subID, Type: typ, Version: 1, Timestamp: ts, Body: body, Subscription: sub}, nil
}
