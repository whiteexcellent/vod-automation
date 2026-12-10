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

func TestSignedWebhook(t *testing.T) {
	key, e := rsa.GenerateKey(rand.Reader, 2048)
	if e != nil {
		t.Fatal(e)
	}
	der, e := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if e != nil {
		t.Fatal(e)
	}
	public := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"public_key": public}})
	}))
	defer srv.Close()
	v := Verifier{KeyURL: srv.URL, Subscriptions: map[string]Subscription{"sub": {BroadcasterID: "9007199254740993", Channel: "example", Event: "chat.message.sent"}}}
	now := time.Now().UTC()
	body := []byte(`{"broadcaster":{"user_id":9007199254740993,"channel_slug":"example"},"message_id":"m"}`)
	stamp := now.Format(time.RFC3339Nano)
	h := make(http.Header)
	h.Set("Kick-Event-Message-Id", "delivery")
	h.Set("Kick-Event-Subscription-Id", "sub")
	h.Set("Kick-Event-Type", "chat.message.sent")
	h.Set("Kick-Event-Version", "1")
	h.Set("Kick-Event-Message-Timestamp", stamp)
	sign := func(b []byte) {
		digest := sha256.Sum256(append([]byte("delivery."+stamp+"."), b...))
		sig, e := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
		if e != nil {
			t.Fatal(e)
		}
		h.Set("Kick-Event-Signature", base64.StdEncoding.EncodeToString(sig))
	}
	sign(body)
	event, e := v.Verify(context.Background(), h, body, now)
	if e != nil || event.ID != "delivery" {
		t.Fatalf("valid: %v %v", event, e)
	}
	if _, e = v.Verify(context.Background(), h, append(body, ' '), now); e == nil {
		t.Fatal("tampering accepted")
	}
	if _, e = v.Verify(context.Background(), h, body, now.Add(25*time.Hour)); e == nil {
		t.Fatal("stale delivery accepted")
	}
	wrong := []byte(`{"broadcaster":{"user_id":42,"channel_slug":"example"}}`)
	sign(wrong)
	if _, e = v.Verify(context.Background(), h, wrong, now); e == nil {
		t.Fatal("wrong broadcaster accepted")
	}
	sign(body)
	h.Set("Kick-Event-Subscription-Id", "other")
	if _, e = v.Verify(context.Background(), h, body, now); e == nil {
		t.Fatal("wrong subscription accepted")
	}
}
