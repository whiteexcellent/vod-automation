package remote

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client only makes outbound requests to one explicitly configured HTTPS
// origin. It holds no bearer or enrollment code and never follows redirects.
type Client struct {
	origin string
	http   *http.Client
}

// NewClient uses the system trust store if roots is nil. A supplied pool is
// cloned and replaces system roots. Hostname verification remains mandatory.
func NewClient(origin string, roots *x509.CertPool) (*Client, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Opaque != "" ||
		(u.Path != "" && u.Path != "/") || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery ||
		strings.Contains(origin, "#") || strings.ContainsAny(origin, "\r\n\t") {
		return nil, ErrInvalid
	}
	if roots != nil {
		roots = roots.Clone()
	}
	t := &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		IdleConnTimeout:       30 * time.Second,
		MaxIdleConns:          4, MaxIdleConnsPerHost: 2, MaxConnsPerHost: 4,
		MaxResponseHeaderBytes: 32 << 10, DisableCompression: true,
	}
	return &Client{origin: "https://" + u.Host, http: &http.Client{
		Transport: t, Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}
func (c *Client) CloseIdleConnections() { c.http.CloseIdleConnections() }

func (c *Client) call(ctx context.Context, path, bearer string, in, out any, allowEmpty bool) (bool, error) {
	if bearer != "" && !validToken(bearer) {
		return false, ErrUnauthorized
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(in); err != nil || b.Len() > maxBody {
		return false, ErrInvalid
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.origin+ProtocolPrefix+path, bytes.NewReader(b.Bytes()))
	if err != nil {
		return false, ErrInvalid
	}
	req.GetBody = nil // no replayable request body on a failed connection
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNoContent && allowEmpty {
		return false, nil
	}
	if res.StatusCode != http.StatusOK {
		// Do not return arbitrary remote response text (it may contain secrets).
		switch res.StatusCode {
		case http.StatusBadRequest, http.StatusUnsupportedMediaType, http.StatusRequestEntityTooLarge:
			return false, ErrInvalid
		case http.StatusUnauthorized, http.StatusForbidden:
			return false, ErrUnauthorized
		case http.StatusConflict:
			return false, ErrConflict
		case http.StatusNotFound:
			return false, ErrNotFound
		case http.StatusServiceUnavailable:
			raw, e := io.ReadAll(io.LimitReader(res.Body, 1025))
			if e == nil && len(raw) <= 1024 {
				var x struct {
					Error string `json:"error"`
				}
				if decode(raw, &x, "error") == nil && x.Error == "clock_rollback" {
					return false, ErrClock
				}
			}
		}
		return false, fmt.Errorf("%w: HTTP %d", ErrUnavailable, res.StatusCode)
	}
	ct, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || ct != "application/json" || len(res.Header.Values("Content-Encoding")) != 0 || res.ContentLength > maxBody {
		return false, ErrUnavailable
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil || len(raw) > maxBody || validateJSON(raw, nil) != nil {
		return false, ErrUnavailable
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err = d.Decode(out); err != nil {
		return false, ErrUnavailable
	}
	return true, nil
}

func (c *Client) Enroll(ctx context.Context, req EnrollmentRequest) (Credentials, error) {
	var out Credentials
	if !validToken(req.Code) || !validLabel(req.Label) {
		return out, ErrInvalid
	}
	_, err := c.call(ctx, "enroll", "", req, &out, false)
	if err != nil {
		return Credentials{}, err
	}
	if !validToken(out.Bearer) || !validToken(out.Device.ID) || !identifier.MatchString(out.Device.Scope) ||
		out.Device.Role != RoleAgent || out.Device.RevokedMS != 0 || out.Device.CreatedMS <= 0 ||
		out.Device.LastSeenMS < out.Device.CreatedMS || out.Device.Label != strings.TrimSpace(req.Label) {
		return Credentials{}, ErrUnavailable
	}
	return out, nil
}

func validJob(j Job) bool {
	if !validToken(j.ID) || !identifier.MatchString(j.Scope) || !identifier.MatchString(j.Kind) ||
		!idempotencyKey.MatchString(j.Key) || j.CreatedMS <= 0 || j.UpdatedMS < j.CreatedMS ||
		!validToken(j.OwnerID) || len(j.Payload) > maxJSON || validateJSON(j.Payload, nil) != nil ||
		!artifactSHA.MatchString(j.PayloadSHA256) {
		return false
	}
	digest, err := ResumablePayloadSHA256(j.Payload)
	if err != nil || digest != j.PayloadSHA256 {
		return false
	}
	if len(j.Result) > 0 && (len(j.Result) > maxJSON || validateJSON(j.Result, nil) != nil) {
		return false
	}
	return true
}

// LeaseDuration is the advertised server-side lease lifetime. To avoid wall
// clock skew, agents should add it to the monotonic time just BEFORE the
// successful claim/heartbeat request, not the time the response arrives.
func (j Job) LeaseDuration() time.Duration {
	if j.State != StateLeased || j.UpdatedMS <= 0 || j.LeaseUntilMS <= j.UpdatedMS ||
		j.LeaseUntilMS-j.UpdatedMS > int64((5*time.Minute)/time.Millisecond) {
		return 0
	}
	return time.Duration(j.LeaseUntilMS-j.UpdatedMS) * time.Millisecond
}

func (c *Client) Claim(ctx context.Context, bearer string, req ClaimRequest) (*Lease, error) {
	if !validToken(bearer) {
		return nil, ErrUnauthorized
	}
	if !validToken(req.AttemptID) {
		return nil, ErrInvalid
	}
	var out Lease
	started := time.Now()
	ok, err := c.call(ctx, "claim", bearer, req, &out, true)
	if err != nil || !ok {
		return nil, err
	}
	if !validToken(out.Fence) || !validJob(out.Job) || out.Job.LeaseDuration() < 5*time.Second ||
		time.Since(started) >= out.Job.LeaseDuration() {
		return nil, ErrConflict
	}
	return &out, nil
}
func (c *Client) Heartbeat(ctx context.Context, bearer string, req HeartbeatRequest) (Job, error) {
	if !validToken(bearer) {
		return Job{}, ErrUnauthorized
	}
	if !validToken(req.JobID) || !validToken(req.Fence) || !artifactSHA.MatchString(req.PayloadSHA256) {
		return Job{}, ErrInvalid
	}
	var out Job
	started := time.Now()
	_, err := c.call(ctx, "heartbeat", bearer, req, &out, false)
	if err != nil {
		return Job{}, err
	}
	if out.ID != req.JobID || out.PayloadSHA256 != req.PayloadSHA256 || !validJob(out) || out.LeaseDuration() < 5*time.Second ||
		time.Since(started) >= out.LeaseDuration() {
		return Job{}, ErrConflict
	}
	return out, nil
}
func (c *Client) Finish(ctx context.Context, bearer string, req FinishRequest) (Job, error) {
	if !validToken(bearer) {
		return Job{}, ErrUnauthorized
	}
	if !validToken(req.JobID) || !validToken(req.Fence) || !artifactSHA.MatchString(req.PayloadSHA256) ||
		(req.State != StateSucceeded && req.State != StateFailed && req.State != StateNeedsReview) {
		return Job{}, ErrInvalid
	}
	result, err := canonicalObject(req.Result)
	if err != nil {
		return Job{}, err
	}
	req.Result = result
	var out Job
	_, err = c.call(ctx, "finish", bearer, req, &out, false)
	if err != nil {
		return Job{}, err
	}
	if !validJob(out) || out.ID != req.JobID || out.PayloadSHA256 != req.PayloadSHA256 || out.State != req.State || !bytes.Equal(out.Result, result) {
		return Job{}, fmt.Errorf("%w: finish response does not match the submitted result", ErrUnavailable)
	}
	return out, nil
}
