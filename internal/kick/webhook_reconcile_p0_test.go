package kick

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestP0KickWebhookReconciledBindingAndUnsignedHeaderMismatch(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	public := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"public_key": public}})
	}))
	defer srv.Close()
	v := &Verifier{KeyURL: srv.URL}
	chat := Subscription{BroadcasterID: "9007199254740993", Channel: "example", Event: EventChatMessage, Version: 1}
	live := chat
	live.Event = EventLivestreamStatus
	bindings := map[string]Subscription{"chat-id": chat, "live-id": live}
	if err := v.ReplaceSubscriptions(bindings); err != nil {
		t.Fatal(err)
	}
	delete(bindings, "chat-id") // verifier must own its independent copy
	if err := v.ReplaceSubscriptions(map[string]Subscription{"live-id": live, "duplicate": live}); err == nil {
		t.Fatal("duplicate binding accepted")
	}
	legacy := chat
	legacy.Version = 0
	if err := v.ReplaceSubscriptions(map[string]Subscription{"chat-id": legacy}); err == nil {
		t.Fatal("implicit version accepted during reconciliation")
	}
	now := time.Now().UTC()
	stamp := now.Format(time.RFC3339Nano)
	chatBody := []byte(`{"broadcaster":{"user_id":9007199254740993,"channel_slug":"example"},"message_id":"chat-message"}`)
	streamBody, err := json.Marshal(map[string]any{
		"broadcaster": map[string]any{"user_id": int64(9007199254740993), "channel_slug": "example"},
		"is_live":     false, "started_at": now.Add(-time.Hour), "ended_at": now.Add(-time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	headers := func(id, typ string, b []byte) http.Header {
		h := make(http.Header)
		h.Set("Kick-Event-Message-Id", "delivery")
		h.Set("Kick-Event-Subscription-Id", id)
		h.Set("Kick-Event-Type", typ)
		h.Set("Kick-Event-Version", "1")
		h.Set("Kick-Event-Message-Timestamp", stamp)
		digest := sha256.Sum256(append([]byte("delivery."+stamp+"."), b...))
		sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
		if err != nil {
			t.Fatal(err)
		}
		h.Set("Kick-Event-Signature", base64.StdEncoding.EncodeToString(sig))
		return h
	}
	ctx := context.Background()
	for _, tc := range []struct {
		id, typ string
		body    []byte
	}{
		{"chat-id", EventChatMessage, chatBody},
		{"live-id", EventLivestreamStatus, streamBody},
	} {
		if ev, err := v.Verify(ctx, headers(tc.id, tc.typ, tc.body), tc.body, now); err != nil || ev.SubscriptionID != tc.id || ev.Version != 1 {
			t.Fatalf("valid reconciled webhook %+v %v", ev, err)
		}
	}
	// These headers are not part of Kick's signed bytes. A valid signature
	// for one event must not authorize a different event's interpretation.
	for _, tc := range []struct {
		id, typ string
		body    []byte
	}{
		{"live-id", EventLivestreamStatus, chatBody},
		{"chat-id", EventChatMessage, streamBody},
		{"chat-id", EventChatMessage, []byte(`{"broadcaster":{"user_id":"9007199254740993","channel_slug":"example"},"message_id":"chat-message"}`)},
		{"live-id", EventLivestreamStatus, []byte(`{"broadcaster":{"user_id":9007199254740993,"channel_slug":"example"},"is_live":false,"started_at":"2025-01-01T00:00:00Z","ended_at":"2024-01-01T00:00:00Z"}`)},
	} {
		if _, err := v.Verify(ctx, headers(tc.id, tc.typ, tc.body), tc.body, now); err == nil {
			t.Fatalf("mismatched signed payload accepted: %s", tc.typ)
		}
	}
	h := headers("chat-id", EventChatMessage, chatBody)
	h.Add("Kick-Event-Type", EventChatMessage)
	if _, err := v.Verify(ctx, h, chatBody, now); err == nil {
		t.Fatal("duplicate header accepted")
	}
	h = headers("chat-id", EventChatMessage, chatBody)
	h.Set("Kick-Event-Version", "2")
	if _, err := v.Verify(ctx, h, chatBody, now); err == nil {
		t.Fatal("wrong version accepted")
	}
	if err := v.ReplaceSubscriptions(map[string]Subscription{"live-id": live}); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Verify(ctx, headers("chat-id", EventChatMessage, chatBody), chatBody, now); err == nil {
		t.Fatal("revoked binding accepted")
	}
}
