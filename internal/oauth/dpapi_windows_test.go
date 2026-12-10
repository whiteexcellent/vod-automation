//go:build windows

package oauth

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDPAPIStoreEncryptedRoundTripAndReplacement(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "tokens.dpapi")
	s, err := NewDPAPIStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Load(ctx); !errors.Is(err, ErrNoToken) {
		t.Fatalf("missing file: %v", err)
	}
	token := Token{AccessToken: "synthetic-access-value", RefreshToken: "synthetic-refresh-value", TokenType: "Bearer", Expiry: time.Now().UTC().Truncate(time.Second).Add(time.Hour), Scope: ScopeYouTube}
	if err = s.Save(ctx, token); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(raw, tokenFileMagic) || bytes.Contains(raw, []byte(token.AccessToken)) || bytes.Contains(raw, []byte(token.RefreshToken)) {
		t.Fatal("token file was not encrypted")
	}
	// Reopen using a separate instance to verify persistence across restarts.
	reopened, err := NewDPAPIStore(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := reopened.Load(ctx)
	if err != nil || got.AccessToken != token.AccessToken || got.RefreshToken != token.RefreshToken || !got.Expiry.Equal(token.Expiry) {
		t.Fatalf("round trip: %v", err)
	}
	token.RefreshToken = "synthetic-rotated-refresh"
	if err = reopened.Save(ctx, token); err != nil {
		t.Fatal(err)
	}
	got, err = s.Load(ctx)
	if err != nil || got.RefreshToken != token.RefreshToken {
		t.Fatalf("replacement: %v", err)
	}
	raw, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// A corrupt file must fail closed.
	raw[len(raw)/2] ^= 0xFF
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Load(ctx); err == nil {
		t.Fatal("corrupt token accepted")
	}
	if err = s.Delete(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Load(ctx); !errors.Is(err, ErrNoToken) {
		t.Fatalf("delete: %v", err)
	}
}

func TestDPAPIBytesStoreCheckpointBindingAndFailedWrite(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "account-a-job-a.dpapi")
	s, err := NewDPAPIBytesStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Load(ctx); !errors.Is(err, ErrNoProtectedData) {
		t.Fatalf("missing checkpoint: %v", err)
	}
	payload := []byte(`{"session_url":"https://www.googleapis.com/upload/youtube/v3/videos?upload_id=synthetic-session","offset":1024}`)
	if err = s.Save(ctx, payload); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("synthetic-session")) {
		t.Fatal("session URL written in plaintext")
	}
	// A blob copied to a different account or job path cannot be decrypted.
	otherPath := filepath.Join(dir, "account-b-job-b.dpapi")
	if err = os.WriteFile(otherPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	other, err := NewDPAPIBytesStore(otherPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = other.Load(ctx); err == nil {
		t.Fatal("checkpoint accepted for another path")
	}
	if err = s.Save(ctx, make([]byte, (64<<10)+1)); err == nil {
		t.Fatal("oversized checkpoint accepted")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err = s.Save(cancelled, []byte("another checkpoint")); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled replacement: %v", err)
	}
	reopened, err := NewDPAPIBytesStore(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := reopened.Load(ctx)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("prior checkpoint lost: %v", err)
	}
	clear(got)
	if err = s.Delete(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = reopened.Load(ctx); !errors.Is(err, ErrNoProtectedData) {
		t.Fatalf("checkpoint delete: %v", err)
	}
}
