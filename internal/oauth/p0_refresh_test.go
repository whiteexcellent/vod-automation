package oauth

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type refreshTransport func(*http.Request) (*http.Response, error)

func (f refreshTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type cancelSensitiveStore struct{ memoryStore }

func (s *cancelSensitiveStore) Save(ctx context.Context, tok Token) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.memoryStore.Save(ctx, tok)
}

func TestRevokedRefreshBlocksStillUnexpiredTokenAcrossRestart(t *testing.T) {
	old := Token{AccessToken: "old-access", RefreshToken: "old-refresh", TokenType: "Bearer", Scope: ScopeYouTube, Expiry: time.Now().Add(time.Hour)}
	store := &memoryStore{t: old, present: true}
	calls := 0
	hc := &http.Client{Transport: refreshTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`)), Header: make(http.Header)}, nil
	})}
	cfg := Config{ClientID: "fixture", Store: store, HTTPClient: hc}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if token, err := c.AccessToken(context.Background()); err != nil || token != old.AccessToken || calls != 0 {
		t.Fatal("valid cached token did not load")
	}
	if _, err := c.Refresh(context.Background()); !errors.Is(err, ErrReauthorize) {
		t.Fatal(err)
	}
	c2, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, client := range []*Client{c, c2} {
		if tok, err := client.AccessToken(context.Background()); !errors.Is(err, ErrReauthorize) || tok != "" {
			t.Fatal("revoked cached token was accepted")
		}
	}
	old.ReauthorizationRequired = true
	saved, err := store.Load(context.Background())
	if err != nil || saved != old || calls != 1 {
		t.Fatal("denial not persisted without replacing original credential")
	}
}

func TestRotatedRefreshTokenSurvivesLateCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := &cancelSensitiveStore{memoryStore{t: Token{AccessToken: "old-access", RefreshToken: "old-refresh", TokenType: "Bearer", Scope: ScopeYouTube, Expiry: time.Now().Add(-time.Hour)}, present: true}}
	calls := 0
	hc := &http.Client{Transport: refreshTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		cancel()
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"access_token":"new-access","refresh_token":"rotated","token_type":"Bearer","expires_in":3600}`)), Header: make(http.Header)}, nil
	})}
	cfg := Config{ClientID: "fixture", Store: store, HTTPClient: hc}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if tok, err := c.AccessToken(ctx); !errors.Is(err, context.Canceled) || tok != "" {
		t.Fatalf("canceled job returned credential: %v", err)
	}
	saved, err := store.Load(context.Background())
	if err != nil || saved.AccessToken != "new-access" || saved.RefreshToken != "rotated" || saved.Scope != ScopeYouTube {
		t.Fatal("rotated credentials lost after cancellation")
	}
	c2, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if tok, err := c2.AccessToken(context.Background()); err != nil || tok != "new-access" || calls != 1 {
		t.Fatalf("restarted client attempted stale refresh: %v", err)
	}
}
