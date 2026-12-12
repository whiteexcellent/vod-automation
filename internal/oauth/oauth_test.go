package oauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

type memoryStore struct {
	mu      sync.Mutex
	t       Token
	present bool
}

func (s *memoryStore) Load(context.Context) (Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.present {
		return Token{}, ErrNoToken
	}
	return s.t, nil
}
func (s *memoryStore) Save(_ context.Context, t Token) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.t = t
	s.present = true
	return nil
}
func (s *memoryStore) Delete(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.t = Token{}
	s.present = false
	return nil
}

func TestDesktopPKCEStateAndRefresh(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	store := &memoryStore{}
	var challenge, redirect string
	exchanges, refreshes := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
			t.Error("wrong token request")
		}
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		if r.Form.Get("client_id") != "test-id" || r.Form.Get("client_secret") != "test-secret" {
			t.Error("wrong client identity")
		}
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			exchanges++
			verifier := r.Form.Get("code_verifier")
			hash := sha256.Sum256([]byte(verifier))
			if len(verifier) < 43 || base64.RawURLEncoding.EncodeToString(hash[:]) != challenge || r.Form.Get("redirect_uri") != redirect || r.Form.Get("code") != "mock-code" {
				t.Error("invalid PKCE exchange")
			}
			_, _ = io.WriteString(w, `{"access_token":"mock-access","refresh_token":"mock-refresh","token_type":"Bearer","expires_in":3600,"scope":"https://www.googleapis.com/auth/youtube"}`)
		case "refresh_token":
			refreshes++
			if r.Form.Get("refresh_token") != "mock-refresh" {
				t.Error("missing saved refresh token")
			}
			// Google may omit the refresh token on refresh; keep the prior one.
			_, _ = io.WriteString(w, `{"access_token":"refreshed-access","token_type":"Bearer","expires_in":3600}`)
		default:
			t.Error("unexpected grant")
		}
	}))
	defer server.Close()
	client, err := NewClient(Config{ClientID: "test-id", ClientSecret: "test-secret", AuthURL: server.URL + "/auth", TokenURL: server.URL + "/token", HTTPClient: server.Client(), Store: store})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = client.AccessToken(ctx); !errors.Is(err, ErrReauthorize) {
		t.Fatalf("no token: %v", err)
	}
	err = client.Authorize(ctx, func(raw string) error {
		u, err := url.Parse(raw)
		if err != nil {
			return err
		}
		q := u.Query()
		state := q.Get("state")
		challenge = q.Get("code_challenge")
		redirect = q.Get("redirect_uri")
		if q.Get("response_type") != "code" || q.Get("access_type") != "offline" || q.Get("scope") != ScopeYouTube || q.Get("code_challenge_method") != "S256" || q.Get("prompt") != "consent select_account" || len(state) < 43 || state == challenge || q.Get("client_secret") != "" || !strings.HasPrefix(redirect, "http://127.0.0.1:") {
			t.Error("invalid authorization URL")
		}
		// Invalid and duplicated state values must not consume the pending login.
		for _, bad := range []string{"?state=wrong&code=mock-code", "?state=" + state + "&state=" + state + "&code=mock-code", "/unexpected?state=" + state + "&code=mock-code"} {
			resp, err := http.Get(redirect + bad)
			if err != nil {
				return err
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("invalid callback: %d", resp.StatusCode)
			}
		}
		resp, err := http.Get(redirect + "?" + url.Values{"state": {state}, "code": {"mock-code"}}.Encode())
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Cache-Control") != "no-store" {
			t.Error("valid callback rejected")
		}
		// A valid callback cannot be consumed twice.
		resp, err = http.Get(redirect + "?" + url.Values{"state": {state}, "code": {"second-code"}}.Encode())
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusConflict {
			t.Error("callback accepted twice")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if token, err := client.AccessToken(ctx); err != nil || token != "mock-access" || exchanges != 1 || refreshes != 0 {
		t.Fatalf("cached token: %v", err)
	}
	old, err := store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	old.Expiry = time.Now().Add(-time.Second)
	if err = store.Save(ctx, old); err != nil {
		t.Fatal(err)
	}
	if token, err := client.AccessToken(ctx); err != nil || token != "refreshed-access" || refreshes != 1 {
		t.Fatalf("refreshed token: %v", err)
	}
	saved, err := store.Load(ctx)
	if err != nil || saved.RefreshToken != "mock-refresh" || saved.Scope != ScopeYouTube || !saved.Expiry.After(time.Now()) {
		t.Fatal("refresh token/scope not preserved")
	}
	if err := client.Forget(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = client.AccessToken(ctx); !errors.Is(err, ErrReauthorize) {
		t.Fatal("saved token not forgotten")
	}
}

func TestConsentDeniedAndCancellationDoNotExchange(t *testing.T) {
	store := &memoryStore{}
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++; t.Error("unexpected token exchange") }))
	defer server.Close()
	c, err := NewClient(Config{ClientID: "test-id", AuthURL: server.URL + "/auth", TokenURL: server.URL + "/token", Store: store, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	err = c.Authorize(context.Background(), func(raw string) error {
		u, _ := url.Parse(raw)
		q := u.Query()
		callback := q.Get("redirect_uri") + "?" + url.Values{"state": {q.Get("state")}, "error": {"access_denied"}}.Encode()
		resp, err := http.Get(callback)
		if err != nil {
			return err
		}
		resp.Body.Close()
		return nil
	})
	if !errors.Is(err, ErrDenied) {
		t.Fatalf("denial: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	err = c.Authorize(ctx, func(string) error { cancel(); return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	if calls != 0 || store.present {
		t.Fatal("unexpected token")
	}
}

func TestRefreshInvalidGrantAndTokenRedirectRejected(t *testing.T) {
	ctx := context.Background()
	store := &memoryStore{t: Token{RefreshToken: "mock-refresh", TokenType: "Bearer", Expiry: time.Now().Add(-time.Hour)}, present: true}
	redirectCalls := 0
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirectCalls++ }))
	defer other.Close()
	mode := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mode == 0 {
			w.Header().Set("Location", other.URL+"/token")
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"secret response should not appear"}`)
	}))
	defer server.Close()
	client, err := NewClient(Config{ClientID: "test-id", TokenURL: server.URL + "/token", Store: store, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = client.AccessToken(ctx); err == nil || redirectCalls != 0 {
		t.Fatal("token redirect followed")
	}
	mode = 1
	if _, err = client.AccessToken(ctx); !errors.Is(err, ErrReauthorize) {
		t.Fatalf("invalid_grant: %v", err)
	}
	if _, err = NewClient(Config{ClientID: "test-id", TokenURL: "http://example.com/token", Store: store}); err == nil {
		t.Fatal("accepted insecure endpoint")
	}
}

func TestConcurrentRefreshOnlyOnce(t *testing.T) {
	store := &memoryStore{t: Token{RefreshToken: "mock-refresh", TokenType: "Bearer", Expiry: time.Now().Add(-time.Hour)}, present: true}
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = io.WriteString(w, `{"access_token":"refreshed","refresh_token":"rotated","token_type":"Bearer","expires_in":3600}`)
	}))
	defer server.Close()
	c, err := NewClient(Config{ClientID: "test-id", TokenURL: server.URL + "/token", Store: store, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if tok, err := c.AccessToken(context.Background()); err != nil || tok != "refreshed" {
				t.Errorf("refresh: %v", err)
			}
		}()
	}
	wg.Wait()
	saved, _ := store.Load(context.Background())
	if calls != 1 || saved.RefreshToken != "rotated" {
		t.Fatalf("refresh count %d or rotation missing", calls)
	}
}

func TestReducedScopeReconnectAndRefreshPreserveStoredToken(t *testing.T) {
	ctx := context.Background()
	old := Token{AccessToken: "old-access", RefreshToken: "old-refresh", TokenType: "Bearer", Scope: ScopeYouTube, Expiry: time.Now().Add(time.Hour)}
	store := &memoryStore{t: old, present: true}
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = io.WriteString(w, `{"access_token":"new-access","refresh_token":"new-refresh","token_type":"Bearer","expires_in":3600,"scope":"https://www.googleapis.com/auth/youtube.upload"}`)
	}))
	defer server.Close()
	c, err := NewClient(Config{ClientID: "test-id", AuthURL: server.URL + "/auth", TokenURL: server.URL + "/token", Store: store, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	err = c.Authorize(ctx, func(raw string) error {
		u, err := url.Parse(raw)
		if err != nil {
			return err
		}
		q := u.Query()
		resp, err := http.Get(q.Get("redirect_uri") + "?" + url.Values{"state": {q.Get("state")}, "code": {"mock-code"}}.Encode())
		if err != nil {
			return err
		}
		resp.Body.Close()
		return nil
	})
	if !errors.Is(err, ErrInsufficientScope) || !errors.Is(err, ErrReauthorize) {
		t.Fatalf("reconnect: %v", err)
	}
	if saved, _ := store.Load(ctx); saved != old {
		t.Fatal("rejected reconnect changed existing token")
	}
	if _, err = c.Refresh(ctx); !errors.Is(err, ErrInsufficientScope) {
		t.Fatalf("refresh: %v", err)
	}
	marked := old
	marked.ReauthorizationRequired = true
	if saved, _ := store.Load(ctx); saved != marked {
		t.Fatal("rejected refresh replaced the existing credential or failed to persist the denial")
	}
	restarted, err := NewClient(Config{ClientID: "test-id", TokenURL: server.URL + "/token", Store: store, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = restarted.AccessToken(ctx); !errors.Is(err, ErrReauthorize) || calls != 2 {
		t.Fatal("reduced refresh scope allowed stale credentials after restart")
	}
	old.Scope = ScopeUpload
	if err = store.Save(ctx, old); err != nil {
		t.Fatal(err)
	}
	if _, err = c.AccessToken(ctx); !errors.Is(err, ErrReauthorize) || calls != 2 {
		t.Fatal("known insufficient saved scope was used or refreshed")
	}
}

func TestMalformedBearerTokenRejected(t *testing.T) {
	ctx := context.Background()
	store := &memoryStore{t: Token{RefreshToken: "mock-refresh", TokenType: "Bearer", Expiry: time.Now().Add(-time.Hour)}, present: true}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"bad\r\nheader","token_type":"Bearer","expires_in":3600}`)
	}))
	defer server.Close()
	c, err := NewClient(Config{ClientID: "test-id", TokenURL: server.URL + "/token", Store: store, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.AccessToken(ctx); err == nil {
		t.Fatal("malformed bearer token accepted")
	}
	if saved, _ := store.Load(ctx); saved.AccessToken != "" {
		t.Fatal("malformed token persisted")
	}
}
