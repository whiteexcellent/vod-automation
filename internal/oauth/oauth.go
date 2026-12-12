package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// ScopeYouTube is required by videos.update as well as uploads and thumbnails.
	ScopeYouTube  = "https://www.googleapis.com/auth/youtube"
	ScopeUpload   = "https://www.googleapis.com/auth/youtube.upload"
	ScopeForceSSL = "https://www.googleapis.com/auth/youtube.force-ssl"
)

var (
	ErrNoToken           = errors.New("oauth: no saved token")
	ErrReauthorize       = errors.New("oauth: authorization required")
	ErrDenied            = errors.New("oauth: authorization denied")
	ErrInsufficientScope = fmt.Errorf("%w: required permissions were not granted", ErrReauthorize)
)

// Token is sensitive. A Store must persist it securely and atomically; never log or export it.
type Token struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	TokenType    string    `json:"token_type"`
	Expiry       time.Time `json:"expiry"`
	Scope        string    `json:"scope,omitempty"`
	// Keep the protected previous credential for review, but prohibit reuse
	// after a definitive revoked or reduced refresh grant.
	ReauthorizationRequired bool `json:"reauthorization_required,omitempty"`
}

func (Token) String() string   { return "oauth.Token{redacted}" }
func (Token) GoString() string { return "oauth.Token{redacted}" }

// Store represents a single OAuth client/account. Load returns ErrNoToken when absent.
// Use the operating system's credential storage (or equivalent protected storage).
// Save must replace the previous token atomically; implementations must not log token values.
type Store interface {
	Load(context.Context) (Token, error)
	Save(context.Context, Token) error
	Delete(context.Context) error
}

type Config struct {
	ClientID     string
	ClientSecret string
	Scopes       []string
	AuthURL      string
	TokenURL     string
	HTTPClient   *http.Client
	Store        Store
}

type Client struct {
	id, secret        string
	scopes            []string
	authURL, tokenURL string
	http              *http.Client
	store             Store
	mu                sync.Mutex
	reauthErr         error
}

func NewClient(cfg Config) (*Client, error) {
	if strings.TrimSpace(cfg.ClientID) == "" || cfg.Store == nil {
		return nil, errors.New("oauth: client ID and token store required")
	}
	if cfg.AuthURL == "" {
		cfg.AuthURL = "https://accounts.google.com/o/oauth2/v2/auth"
	}
	if cfg.TokenURL == "" {
		cfg.TokenURL = "https://oauth2.googleapis.com/token"
	}
	for _, raw := range []string{cfg.AuthURL, cfg.TokenURL} {
		if !safeEndpoint(raw) {
			return nil, errors.New("oauth: invalid endpoint")
		}
	}
	if len(cfg.Scopes) == 0 {
		cfg.Scopes = []string{ScopeYouTube}
	}
	for _, scope := range cfg.Scopes {
		if strings.TrimSpace(scope) == "" || strings.ContainsAny(scope, " \r\n\t") {
			return nil, errors.New("oauth: invalid scope")
		}
	}
	hc := http.Client{Timeout: 30 * time.Second}
	if cfg.HTTPClient != nil {
		hc = *cfg.HTTPClient
	}
	// Never follow redirects with a client secret, refresh token or authorization code.
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{id: cfg.ClientID, secret: cfg.ClientSecret, scopes: append([]string(nil), cfg.Scopes...), authURL: cfg.AuthURL, tokenURL: cfg.TokenURL, http: &hc, store: cfg.Store}, nil
}

func safeEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	ip := net.ParseIP(u.Hostname())
	return u.Scheme == "http" && ip != nil && ip.IsLoopback()
}

func nonce() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// A successful token response may omit scope only when it is unchanged.
// Never accept an explicitly reduced grant as a fully authorized account.
func (c *Client) hasRequiredScopes(scope string) bool {
	if scope == "" {
		return true
	}
	granted := make(map[string]bool)
	for _, s := range strings.Fields(scope) {
		granted[s] = true
	}
	for _, s := range c.scopes {
		if !granted[s] {
			return false
		}
	}
	return true
}

func validTokenValue(s string) bool {
	return s != "" && strings.IndexFunc(s, func(r rune) bool { return r <= ' ' || r > '~' }) < 0
}

// Authorize uses the system browser, a random loopback port, PKCE S256 and a single-use state.
// openBrowser must open the URL in the default external browser and return promptly.
// The caller can cancel the context; without a deadline authorization expires after five minutes.
func (c *Client) Authorize(ctx context.Context, openBrowser func(string) error) error {
	if openBrowser == nil {
		return errors.New("oauth: browser opener required")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	state, err := nonce()
	if err != nil {
		return err
	}
	verifier, err := nonce()
	if err != nil {
		return err
	}
	challenge := sha256.Sum256([]byte(verifier))
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return errors.New("oauth: unable to listen on loopback")
	}
	defer ln.Close()
	host := ln.Addr().String()
	redirect := "http://" + host
	type callback struct {
		code string
		err  error
	}
	done := make(chan callback, 1)
	var accepted atomic.Bool
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if r.Method != http.MethodGet || r.URL.Path != "/" || r.Host != host {
			http.Error(w, "Invalid callback.", http.StatusBadRequest)
			return
		}
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || len(q["state"]) != 1 || subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 {
			http.Error(w, "Invalid authorization state.", http.StatusBadRequest)
			return
		}
		if len(q["code"]) > 1 || len(q["error"]) > 1 || (q.Get("code") == "") == (q.Get("error") == "") {
			http.Error(w, "Invalid authorization response.", http.StatusBadRequest)
			return
		}
		if !accepted.CompareAndSwap(false, true) {
			http.Error(w, "Authorization already handled.", http.StatusConflict)
			return
		}
		if q.Get("error") != "" {
			_, _ = io.WriteString(w, "Authorization was not granted. Return to the application.")
			done <- callback{err: ErrDenied}
			return
		}
		_, _ = io.WriteString(w, "Authorization response received. Return to the application.")
		done <- callback{code: q.Get("code")}
	})
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, MaxHeaderBytes: 16 << 10}
	serverErr := make(chan error, 1)
	go func() { serverErr <- server.Serve(ln) }()
	defer func() {
		closeCtx, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		if server.Shutdown(closeCtx) != nil {
			_ = server.Close()
		}
	}()
	auth, _ := url.Parse(c.authURL)
	q := auth.Query()
	q.Set("client_id", c.id)
	q.Set("redirect_uri", redirect)
	q.Set("response_type", "code")
	q.Set("scope", strings.Join(c.scopes, " "))
	q.Set("state", state)
	q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(challenge[:]))
	q.Set("code_challenge_method", "S256")
	q.Set("access_type", "offline")
	q.Set("prompt", "consent select_account")
	auth.RawQuery = q.Encode()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := openBrowser(auth.String()); err != nil {
		return errors.New("oauth: could not open browser")
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-serverErr:
		return errors.New("oauth: loopback server stopped")
	case result := <-done:
		if result.err != nil {
			return result.err
		}
		values := url.Values{"grant_type": {"authorization_code"}, "code": {result.code}, "code_verifier": {verifier}, "redirect_uri": {redirect}}
		t, err := c.exchange(ctx, values)
		if err != nil {
			return err
		}
		// Never retain a refresh token belonging to a previous login/account.
		if t.RefreshToken == "" {
			return errors.New("oauth: offline refresh token not granted")
		}
		if t.Scope == "" {
			t.Scope = strings.Join(c.scopes, " ")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := c.store.Save(ctx, t); err != nil {
			return errors.New("oauth: saving token failed")
		}
		c.reauthErr = nil
		return nil
	}
}

// AccessToken returns a valid token and refreshes it once it is about to expire.
// A single Client serializes token refreshes to prevent races.
func (c *Client) AccessToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, err := c.load(ctx)
	if err != nil {
		return "", err
	}
	if !c.hasRequiredScopes(t.Scope) {
		return "", ErrInsufficientScope
	}
	if validTokenValue(t.AccessToken) && validTokenValue(t.RefreshToken) && strings.EqualFold(t.TokenType, "Bearer") && t.Expiry.After(time.Now().Add(time.Minute)) {
		return t.AccessToken, nil
	}
	t, err = c.refresh(ctx, t)
	if err != nil {
		return "", err
	}
	return t.AccessToken, nil
}

// Refresh forces a refresh; useful after an authentication failure.
func (c *Client) Refresh(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, err := c.load(ctx)
	if err != nil {
		return "", err
	}
	t, err = c.refresh(ctx, t)
	if err != nil {
		return "", err
	}
	return t.AccessToken, nil
}

func (c *Client) Forget(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.store.Delete(ctx); err != nil {
		return errors.New("oauth: deleting saved token failed")
	}
	c.reauthErr = nil
	return nil
}

func (c *Client) load(ctx context.Context) (Token, error) {
	if err := ctx.Err(); err != nil {
		return Token{}, err
	}
	if c.reauthErr != nil {
		return Token{}, c.reauthErr
	}
	t, err := c.store.Load(ctx)
	if errors.Is(err, ErrNoToken) {
		return Token{}, ErrReauthorize
	}
	if err != nil {
		return Token{}, errors.New("oauth: loading saved token failed")
	}
	if t.ReauthorizationRequired {
		return Token{}, ErrReauthorize
	}
	return t, nil
}

func (c *Client) refresh(ctx context.Context, old Token) (Token, error) {
	if !validTokenValue(old.RefreshToken) {
		return Token{}, ErrReauthorize
	}
	if !c.hasRequiredScopes(old.Scope) {
		return Token{}, ErrInsufficientScope
	}
	t, err := c.exchange(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {old.RefreshToken}})
	if err != nil {
		if errors.Is(err, ErrReauthorize) {
			// A forced refresh may have failed while the old access token is
			// still unexpired. Preserve the old credential bytes, but persist
			// the denial so neither this nor a new Client may reuse them.
			c.reauthErr = err
			old.ReauthorizationRequired = true
			if saveErr := c.saveKnownRefresh(ctx, old); saveErr != nil {
				return Token{}, errors.Join(err, saveErr)
			}
		}
		return Token{}, err
	}
	if t.RefreshToken == "" {
		t.RefreshToken = old.RefreshToken
	}
	if t.Scope == "" {
		t.Scope = old.Scope
	}
	if t.Scope == "" {
		t.Scope = strings.Join(c.scopes, " ")
	}
	// The provider may have rotated the refresh token. Once its response is
	// known, preserve the replacement even if the calling job was canceled.
	// Never issue a subsequent provider request from this detached context.
	if err := c.saveKnownRefresh(ctx, t); err != nil {
		if t.RefreshToken != old.RefreshToken {
			c.reauthErr = ErrReauthorize
		}
		return Token{}, err
	}
	if err := ctx.Err(); err != nil {
		return Token{}, err
	}
	return t, nil
}

func (c *Client) saveKnownRefresh(ctx context.Context, t Token) error {
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := c.store.Save(saveCtx, t); err != nil {
		return errors.New("oauth: saving refreshed token failed")
	}
	return nil
}

func (c *Client) exchange(ctx context.Context, form url.Values) (Token, error) {
	form.Set("client_id", c.id)
	if c.secret != "" {
		form.Set("client_secret", c.secret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return Token{}, errors.New("oauth: could not construct token request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return Token{}, ctx.Err()
		}
		return Token{}, errors.New("oauth: token request failed")
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, (64<<10)+1))
	if err != nil || len(body) > 64<<10 {
		return Token{}, errors.New("oauth: invalid token response")
	}
	if resp.StatusCode != http.StatusOK {
		var failure struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(body, &failure)
		if failure.Error == "invalid_grant" {
			return Token{}, ErrReauthorize
		}
		return Token{}, fmt.Errorf("oauth: token endpoint returned HTTP %d", resp.StatusCode)
	}
	var data struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int64  `json:"expires_in"`
		Scope        string `json:"scope"`
	}
	if err := json.Unmarshal(body, &data); err != nil || !validTokenValue(data.AccessToken) || (data.RefreshToken != "" && !validTokenValue(data.RefreshToken)) || !strings.EqualFold(data.TokenType, "Bearer") || data.ExpiresIn <= 0 || data.ExpiresIn > 365*24*60*60 {
		return Token{}, errors.New("oauth: malformed token response")
	}
	if !c.hasRequiredScopes(data.Scope) {
		return Token{}, ErrInsufficientScope
	}
	return Token{AccessToken: data.AccessToken, RefreshToken: data.RefreshToken, TokenType: "Bearer", Expiry: time.Now().Add(time.Duration(data.ExpiresIn) * time.Second), Scope: data.Scope}, nil
}
