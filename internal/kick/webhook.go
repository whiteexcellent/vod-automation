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
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

type Subscription struct {
	BroadcasterID string `json:"broadcaster_id"`
	Channel       string `json:"channel"`
	Event         string `json:"event"`
}
type Event struct {
	ID             string
	SubscriptionID string
	Type           string
	Timestamp      time.Time
	Body           []byte
	Subscription   Subscription
}
type Verifier struct {
	mu            sync.Mutex
	key           *rsa.PublicKey
	fetched       time.Time
	attempted     time.Time
	HTTPClient    *http.Client
	KeyURL        string
	Subscriptions map[string]Subscription
	MaxAge        time.Duration
}

func (v *Verifier) refresh(ctx context.Context, force bool) (*rsa.PublicKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := time.Now()
	if !force && v.key != nil && now.Sub(v.fetched) < time.Hour {
		return v.key, nil
	}
	if now.Sub(v.attempted) < 30*time.Second {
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
		return nil, fmt.Errorf("Kick signing key HTTP %d", resp.StatusCode)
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
	if !ok || key.N.BitLen() < 2048 {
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
	id := h.Get("Kick-Event-Message-Id")
	subID := h.Get("Kick-Event-Subscription-Id")
	typ := h.Get("Kick-Event-Type")
	timestamp := h.Get("Kick-Event-Message-Timestamp")
	sub, ok := v.Subscriptions[subID]
	if !ok || sub.Event != typ || len(id) == 0 || len(id) > 100 || strings.ContainsAny(id, ".\r\n") || h.Get("Kick-Event-Version") != "1" {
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
	signature, err := base64.StdEncoding.DecodeString(h.Get("Kick-Event-Signature"))
	if err != nil || len(signature) > 1024 {
		return Event{}, errors.New("invalid webhook signature")
	}
	signed := sha256.New()
	io.WriteString(signed, id+"."+timestamp+".")
	signed.Write(body)
	digest := signed.Sum(nil)
	key, err := v.refresh(ctx, false)
	if err != nil {
		return Event{}, err
	}
	if err = rsa.VerifyPKCS1v15(key, crypto.SHA256, digest, signature); err != nil {
		key, err = v.refresh(ctx, true)
		if err != nil {
			return Event{}, err
		}
		if err = rsa.VerifyPKCS1v15(key, crypto.SHA256, digest, signature); err != nil {
			return Event{}, errors.New("webhook signature verification failed")
		}
	}
	var identity struct {
		Broadcaster struct {
			ID   json.Number `json:"user_id"`
			Slug string      `json:"channel_slug"`
		} `json:"broadcaster"`
	}
	if err = json.Unmarshal(body, &identity); err != nil || identity.Broadcaster.ID.String() != sub.BroadcasterID || !strings.EqualFold(identity.Broadcaster.Slug, sub.Channel) {
		return Event{}, errors.New("webhook broadcaster mismatch")
	}
	return Event{ID: id, SubscriptionID: subID, Type: typ, Timestamp: ts, Body: body, Subscription: sub}, nil
}
