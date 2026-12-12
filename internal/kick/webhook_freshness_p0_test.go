package kick

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestP0ManagedWebhookExpiryAndSigningKeyBackoff(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(429)
	}))
	defer srv.Close()
	now := time.Now().UTC()
	h := make(http.Header)
	h.Set("Kick-Event-Message-Id", "delivery")
	h.Set("Kick-Event-Subscription-Id", "remote-id")
	h.Set("Kick-Event-Type", EventLivestreamStatus)
	h.Set("Kick-Event-Version", "1")
	h.Set("Kick-Event-Message-Timestamp", now.Format(time.RFC3339Nano))
	h.Set("Kick-Event-Signature", base64.StdEncoding.EncodeToString([]byte("synthetic")))
	body := []byte(`{"broadcaster":{"user_id":42,"channel_slug":"fixture"},"is_live":true,"started_at":"2026-01-01T00:00:00Z"}`)
	v := &Verifier{KeyURL: srv.URL}
	binding := Subscription{BroadcasterID: "42", Channel: "fixture", Event: EventLivestreamStatus, Version: 1, ValidUntil: now.Add(-time.Second)}
	if err := v.ReplaceSubscriptions(map[string]Subscription{"remote-id": binding}); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Verify(context.Background(), h, body, now); err == nil || errors.Is(err, ErrSigningKeyUnavailable) || calls != 0 {
		t.Fatalf("expired managed binding reached key fetch: %v calls=%d", err, calls)
	}
	binding.ValidUntil = now.Add(time.Minute)
	if err := v.ReplaceSubscriptions(map[string]Subscription{"remote-id": binding}); err != nil {
		t.Fatal(err)
	}
	_, err := v.Verify(context.Background(), h, body, now)
	var he *HTTPError
	if !errors.Is(err, ErrSigningKeyUnavailable) || !errors.As(err, &he) || he.Status != 429 || he.RetryAfter != 120*time.Second || calls != 1 {
		t.Fatalf("key rate limit not preserved %v calls=%d", err, calls)
	}
	// Advance beyond the old 30-second generic refresh throttle, without
	// sleeping or bypassing the actual Retry-After gate.
	v.mu.Lock()
	v.attempted = time.Now().Add(-31 * time.Second)
	v.mu.Unlock()
	if _, err = v.Verify(context.Background(), h, body, now); !errors.Is(err, ErrSigningKeyUnavailable) || calls != 1 {
		t.Fatalf("key retry ignored provider backoff %v calls=%d", err, calls)
	}
}
