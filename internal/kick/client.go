// Package kick contains only documented public Kick API integrations. No
// website protection bypass or undocumented VOD endpoints are used.
package kick

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type HTTPError struct {
	Status     int
	RetryAfter time.Duration
}

func (e *HTTPError) Error() string { return fmt.Sprintf("Kick API HTTP %d", e.Status) }

type Config struct {
	ClientID     string
	ClientSecret string
	// SubscriptionAppID is the expected app_id in the subscription list.
	// If omitted, the client ID is used. Configure explicitly if they differ.
	SubscriptionAppID string
	HTTPClient        *http.Client
	APIBase           string
	TokenURL          string
	IntrospectURL     string
}
type Client struct {
	cfg    Config
	http   *http.Client
	mu     sync.Mutex
	token  string
	expiry time.Time
}

func New(cfg Config) (*Client, error) {
	if cfg.ClientID == "" || cfg.ClientSecret == "" {
		return nil, errors.New("Kick client credentials required")
	}
	if cfg.APIBase == "" {
		cfg.APIBase = "https://api.kick.com"
	}
	if cfg.TokenURL == "" {
		cfg.TokenURL = "https://id.kick.com/oauth/token"
	}
	if cfg.IntrospectURL == "" {
		cfg.IntrospectURL = strings.TrimRight(cfg.TokenURL, "/") + "/introspect"
	}
	if cfg.SubscriptionAppID == "" {
		cfg.SubscriptionAppID = cfg.ClientID
	}
	hc := http.Client{Timeout: 20 * time.Second}
	if cfg.HTTPClient != nil {
		hc = *cfg.HTTPClient
	}
	if hc.Timeout == 0 {
		hc.Timeout = 20 * time.Second
	}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{cfg: cfg, http: &hc}, nil
}
func retryAfter(raw string) time.Duration {
	if n, err := strconv.ParseInt(raw, 10, 32); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(raw); err == nil && t.After(time.Now()) {
		return time.Until(t)
	}
	return 0
}
func (c *Client) do(req *http.Request, dst any) error {
	return c.doExpected(req, dst, 0)
}
func (c *Client) doExpected(req *http.Request, dst any, status int) error {
	resp, err := c.http.Do(req)
	if err != nil {
		if req.Context().Err() != nil {
			return req.Context().Err()
		}
		return errors.New("Kick API connection failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &HTTPError{Status: resp.StatusCode, RetryAfter: retryAfter(resp.Header.Get("Retry-After"))}
	}
	if status != 0 && resp.StatusCode != status {
		return errors.New("unexpected Kick response status")
	}
	if dst == nil {
		if resp.StatusCode != http.StatusNoContent {
			return errors.New("unexpected Kick mutation response status")
		}
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, (2<<20)+1))
	if err != nil || len(b) > 2<<20 {
		return errors.New("invalid Kick response size")
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.UseNumber()
	if err = dec.Decode(dst); err != nil {
		return errors.New("invalid Kick API response")
	}
	if err = dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errors.New("invalid Kick API response")
	}
	return nil
}
func (c *Client) accessToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && time.Until(c.expiry) > time.Minute {
		return c.token, nil
	}
	data := url.Values{"grant_type": {"client_credentials"}, "client_id": {c.cfg.ClientID}, "client_secret": {c.cfg.ClientSecret}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.TokenURL, strings.NewReader(data.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var result struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err = c.do(req, &result); err != nil {
		return "", err
	}
	if result.AccessToken == "" || result.ExpiresIn <= 0 || result.ExpiresIn > 365*24*60*60 {
		return "", errors.New("invalid Kick OAuth response")
	}
	c.token = result.AccessToken
	c.expiry = time.Now().Add(time.Duration(result.ExpiresIn) * time.Second)
	return c.token, nil
}

// Reject a revoked cached token without silently replaying the request.
func (c *Client) invalidateUnauthorized(token string, err error) {
	var he *HTTPError
	if errors.As(err, &he) && he.Status == http.StatusUnauthorized {
		c.mu.Lock()
		if c.token == token {
			c.token = ""
		}
		c.mu.Unlock()
	}
}

type BroadcasterID int64

func (id BroadcasterID) String() string { return strconv.FormatInt(int64(id), 10) }

type Channel struct {
	BroadcasterID BroadcasterID `json:"broadcaster_user_id"`
	Slug          string        `json:"slug"`
	Title         string        `json:"stream_title"`
	Stream        *Stream       `json:"stream"`
}

// Stream represents an observation, not a VOD. A nil Live means unknown;
// only an explicit false is an offline observation. Offline responses need
// not carry a usable start time.
type Stream struct {
	Live  *bool     `json:"is_live"`
	Start time.Time `json:"start_time"`
}

func (s *Stream) UnmarshalJSON(data []byte) error {
	var wire struct {
		Live  *bool           `json:"is_live"`
		Start json.RawMessage `json:"start_time"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	var start time.Time
	if len(wire.Start) > 0 {
		if err := json.Unmarshal(wire.Start, &start); err != nil {
			if wire.Live != nil && *wire.Live {
				return errors.New("invalid Kick live stream start time")
			}
			start = time.Time{}
		}
	}
	if wire.Live != nil && *wire.Live && start.IsZero() {
		return errors.New("missing Kick live stream start time")
	}
	*s = Stream{Live: wire.Live, Start: start.UTC()}
	return nil
}

var slugPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]{0,24}$`)

// Channels returns documented channel status, ignoring secret stream keys and
// ingest URLs even if the provider includes them in the response. Missing rows
// or status flags are unknown, not offline. A malformed or conflicting batch
// is rejected before callers can persist observations from it.
func (c *Client) Channels(ctx context.Context, slugs []string) ([]Channel, error) {
	if len(slugs) == 0 || len(slugs) > 50 {
		return nil, errors.New("Kick channel batch must contain 1–50 slugs")
	}
	query := url.Values{}
	requested := make(map[string]bool, len(slugs))
	for _, slug := range slugs {
		if !slugPattern.MatchString(slug) {
			return nil, errors.New("invalid Kick channel slug")
		}
		slug = strings.ToLower(slug)
		if requested[slug] {
			return nil, errors.New("duplicate Kick channel slug")
		}
		requested[slug] = true
		query.Add("slug", slug)
	}
	return c.channels(ctx, query, requested, nil)
}

// ChannelsByID follows a verified channel across renames. The official API
// supports repeated broadcaster_user_id parameters, but not mixed filters.
func (c *Client) ChannelsByID(ctx context.Context, ids []BroadcasterID) ([]Channel, error) {
	if len(ids) == 0 || len(ids) > 50 {
		return nil, errors.New("Kick channel batch must contain 1–50 IDs")
	}
	query := url.Values{}
	requested := make(map[BroadcasterID]bool, len(ids))
	for _, id := range ids {
		if id <= 0 || requested[id] {
			return nil, errors.New("invalid or duplicate Kick broadcaster ID")
		}
		requested[id] = true
		query.Add("broadcaster_user_id", id.String())
	}
	return c.channels(ctx, query, nil, requested)
}

func (c *Client) channels(ctx context.Context, query url.Values, slugs map[string]bool, ids map[BroadcasterID]bool) ([]Channel, error) {
	token, err := c.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.APIBase+"/public/v1/channels?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	var out struct {
		Data []Channel `json:"data"`
	}
	if err = c.do(req, &out); err != nil {
		c.invalidateUnauthorized(token, err)
		return nil, err
	}
	if out.Data == nil {
		return nil, errors.New("Kick response missing channel data")
	}
	seenIDs := make(map[BroadcasterID]bool, len(out.Data))
	seenSlugs := make(map[string]bool, len(out.Data))
	for i := range out.Data {
		row := &out.Data[i]
		if !slugPattern.MatchString(row.Slug) {
			return nil, errors.New("invalid Kick response channel slug")
		}
		row.Slug = strings.ToLower(row.Slug)
		if slugs != nil && !slugs[row.Slug] || ids != nil && !ids[row.BroadcasterID] {
			return nil, errors.New("unexpected or duplicate Kick response channel")
		}
		delete(slugs, row.Slug)
		delete(ids, row.BroadcasterID)
		if row.BroadcasterID <= 0 || seenIDs[row.BroadcasterID] || seenSlugs[row.Slug] {
			return nil, errors.New("invalid or duplicate Kick response broadcaster ID")
		}
		seenIDs[row.BroadcasterID] = true
		seenSlugs[row.Slug] = true
		if row.Stream != nil && row.Stream.Live != nil && *row.Stream.Live && row.Stream.Start.After(time.Now().Add(2*time.Minute)) {
			return nil, errors.New("Kick live stream start time is in the future")
		}
	}
	return out.Data, nil
}
