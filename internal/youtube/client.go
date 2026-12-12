package youtube

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/resource"
	"github.com/whiteexcellent/vod-automation/internal/transferbudget"
)

const (
	DefaultChunkSize     int64 = 8 << 20
	ChunkAlignment       int64 = 256 << 10
	MaxVideoSize         int64 = 256 << 30
	MaxThumbnailSize     int64 = 2 << 20 // Studio intentionally enforces the 2 MiB product limit.
	defaultUploadBaseURL       = "https://www.googleapis.com/upload/youtube/v3"
)

var (
	ErrCheckpointNotFound         = errors.New("youtube: checkpoint not found")
	ErrSessionExpired             = errors.New("youtube: upload session expired; review before starting a new upload")
	ErrSourceChanged              = errors.New("youtube: upload source or settings changed")
	ErrProtocol                   = errors.New("youtube: unexpected resumable upload response")
	ErrRetryExhausted             = errors.New("youtube: upload interrupted; resume with the existing checkpoint")
	ErrRetryAfterPending          = errors.New("youtube: provider retry deadline has not elapsed")
	ErrRetryCheckpointUnconfirmed = errors.New("youtube: provider retry deadline could not be durably recorded; review required")
	ErrVideoNotFound              = errors.New("youtube: video not found")
	ErrOwnershipMismatch          = errors.New("youtube: video or authenticated channel does not belong to the configured account")
	ErrMutationUnconfirmed        = errors.New("youtube: requested mutation was not confirmed; review before retrying")
)

// APIError exposes the HTTP status, but never includes credentials, response bodies or session URLs.
type APIError struct {
	Operation  string
	StatusCode int
}

func (e *APIError) Error() string {
	return fmt.Sprintf("youtube: %s returned HTTP %d", e.Operation, e.StatusCode)
}

type TokenSource func(context.Context) (string, error)

type Config struct {
	HTTPClient    *http.Client
	TokenSource   TokenSource
	BaseURL       string
	UploadBaseURL string
	// ExpectedChannelID binds reads and mutations to a configured channel.
	// Leave empty only for a deliberately unbound low-level client.
	ExpectedChannelID string
	// BeforeMutation is called at the HTTP transport boundary for each mutation.
	// A per-job guard may also be supplied with WithMutationGuard.
	BeforeMutation func(context.Context) error
	ChunkSize      int64
	// MaxRetries defaults to 3. Use -1 to disable retries.
	MaxRetries int
}

type Client struct {
	http             *http.Client
	token            TokenSource
	base, upload     *url.URL
	chunkSize        int64
	maxRetries       int
	channelID        string
	identityMu       sync.Mutex
	verifiedBearer   [sha256.Size]byte
	verifiedIdentity bool
}

func NewClient(cfg Config) (*Client, error) {
	if cfg.TokenSource == nil {
		return nil, errors.New("youtube: token source required")
	}
	if cfg.ExpectedChannelID != "" && !channelIDPattern.MatchString(cfg.ExpectedChannelID) {
		return nil, errors.New("youtube: invalid expected channel ID")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://www.googleapis.com/youtube/v3"
	}
	if cfg.UploadBaseURL == "" {
		cfg.UploadBaseURL = defaultUploadBaseURL
	}
	base, err := parseEndpoint(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	upload, err := parseEndpoint(cfg.UploadBaseURL)
	if err != nil {
		return nil, err
	}
	if cfg.ChunkSize == 0 {
		cfg.ChunkSize = DefaultChunkSize
	}
	if cfg.ChunkSize < ChunkAlignment || cfg.ChunkSize%ChunkAlignment != 0 || cfg.ChunkSize > 64<<20 {
		return nil, errors.New("youtube: chunk size must be a multiple of 256 KiB between 256 KiB and 64 MiB")
	}
	if cfg.MaxRetries == 0 {
		cfg.MaxRetries = 3
	}
	if cfg.MaxRetries < -1 || cfg.MaxRetries > 10 {
		return nil, errors.New("youtube: invalid retry limit")
	}
	if cfg.MaxRetries == -1 {
		cfg.MaxRetries = 0
	}
	hc := http.Client{Timeout: 5 * time.Minute}
	if cfg.HTTPClient != nil {
		hc = *cfg.HTTPClient
	}
	// 308 is a protocol response, not a redirect. Never forward a bearer token to another host.
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	transport := hc.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	hc.Transport = mutationTransport{next: transport, before: cfg.BeforeMutation}
	return &Client{http: &hc, token: cfg.TokenSource, base: base, upload: upload, chunkSize: cfg.ChunkSize, maxRetries: cfg.MaxRetries, channelID: cfg.ExpectedChannelID}, nil
}

func parseEndpoint(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || !secureURL(u) {
		return nil, errors.New("youtube: invalid endpoint")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return u, nil
}

func secureURL(u *url.URL) bool {
	if u.Scheme == "https" {
		return true
	}
	ip := net.ParseIP(u.Hostname())
	return u.Scheme == "http" && ip != nil && ip.IsLoopback()
}

func endpoint(base *url.URL, path string, q url.Values) string {
	u := *base
	u.Path += path
	u.RawQuery = q.Encode()
	return u.String()
}

// Session URLs are opaque credentials. Only accept the expected upload endpoint,
// with the configured origin (or the documented Google API aliases for production).
func (c *Client) sessionURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || !secureURL(u) || u.Path != c.upload.Path+"/videos" {
		return "", ErrProtocol
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(q["upload_id"]) != 1 || strings.TrimSpace(q["upload_id"][0]) == "" {
		return "", ErrProtocol
	}
	sameOrigin := u.Scheme == c.upload.Scheme && strings.EqualFold(u.Host, c.upload.Host)
	isGoogle := func(x *url.URL) bool {
		return x.Scheme == "https" && (x.Host == "www.googleapis.com" || x.Host == "youtube.googleapis.com")
	}
	if !sameOrigin && !(isGoogle(u) && isGoogle(c.upload)) {
		return "", ErrProtocol
	}
	return u.String(), nil
}

func (c *Client) request(ctx context.Context, method, raw string, body io.Reader, n int64, headers map[string]string) (*http.Response, error) {
	token, err := c.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	// A token source can refresh or change credentials between requests. Do
	// not authorize a different bearer using an earlier channel verification.
	if c.channelID != "" {
		if err = c.verifyBearer(ctx, token); err != nil {
			return nil, err
		}
	}
	return c.requestWithToken(ctx, token, method, raw, body, n, headers)
}

func (c *Client) accessToken(ctx context.Context) (string, error) {
	token, err := c.token(ctx)
	if err != nil {
		return "", err
	}
	if token == "" || strings.IndexFunc(token, func(r rune) bool { return r <= ' ' || r > '~' }) >= 0 {
		return "", errors.New("youtube: invalid access token")
	}
	return token, nil
}

func (c *Client) requestWithToken(ctx context.Context, token, method, raw string, body io.Reader, n int64, headers map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, raw, body)
	if err != nil {
		return nil, ErrProtocol
	}
	req.ContentLength = n
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	// Do not advertise a replayable body for mutations. Upload retries are
	// explicit and must pass the guard again before dispatch.
	if isMutation(req) {
		req.GetBody = nil
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// net/http wraps RoundTripper errors in url.Error, which can expose
		// the sensitive session URL. Return the sanitized guard error itself.
		var denied *mutationGuardError
		if errors.As(err, &denied) {
			return nil, denied
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// net/http errors can embed the secret resumable URL.
		return nil, errTransport
	}
	return resp, nil
}

var errTransport = errors.New("youtube: transport request failed")

func decode(resp *http.Response, out any) error {
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil || len(b) > 1<<20 {
		return ErrProtocol
	}
	if err := json.Unmarshal(b, out); err != nil {
		return ErrProtocol
	}
	return nil
}

func discard(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 16<<10))
	_ = resp.Body.Close()
}

func apiError(resp *http.Response, op string) error {
	code := resp.StatusCode
	discard(resp)
	return &APIError{Operation: op, StatusCode: code}
}

type Privacy string

const (
	Private  Privacy = "private"
	Unlisted Privacy = "unlisted"
	Public   Privacy = "public"
)

// Metadata describes the desired upload metadata. Empty privacy always defaults to private.
// Public publishing requires explicit AllowPublic for the individual upload.
type Metadata struct {
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	CategoryID  string   `json:"categoryId"`
	Privacy     Privacy  `json:"privacyStatus"`
	MadeForKids *bool    `json:"selfDeclaredMadeForKids,omitempty"`
	AllowPublic bool     `json:"-"`
}

func normalizeMetadata(m Metadata) (Metadata, error) {
	if strings.TrimSpace(m.Title) == "" {
		return m, errors.New("youtube: video title required")
	}
	if m.CategoryID == "" {
		m.CategoryID = "22"
	}
	if m.Privacy == "" {
		m.Privacy = Private
	}
	if m.Privacy != Private && m.Privacy != Unlisted && !(m.Privacy == Public && m.AllowPublic) {
		return m, errors.New("youtube: public upload requires explicit confirmation")
	}
	if m.Tags == nil {
		m.Tags = []string{}
	}
	return m, nil
}

type Snippet struct {
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Tags        []string `json:"tags,omitempty"`
	CategoryID  string   `json:"categoryId"`
	ChannelID   string   `json:"channelId,omitempty"`
}
type Status struct {
	Privacy      Privacy `json:"privacyStatus"`
	UploadStatus string  `json:"uploadStatus,omitempty"`
	MadeForKids  *bool   `json:"selfDeclaredMadeForKids,omitempty"`
}

type Video struct {
	ID      string  `json:"id"`
	Snippet Snippet `json:"snippet"`
	Status  Status  `json:"status"`
}

func (c *Client) GetVideo(ctx context.Context, id string) (Video, error) {
	raw, err := c.getRawVideo(ctx, id)
	if err != nil {
		return Video{}, err
	}
	var v Video
	if err = json.Unmarshal(raw, &v); err != nil || v.ID != id {
		return Video{}, ErrProtocol
	}
	return v, nil
}

func (c *Client) getRawVideo(ctx context.Context, id string) (json.RawMessage, error) {
	if strings.TrimSpace(id) == "" {
		return nil, errors.New("youtube: video ID required")
	}
	if c.channelID != "" && !videoIDPattern.MatchString(id) {
		return nil, ErrProtocol
	}
	raw := endpoint(c.base, "/videos", url.Values{"part": {"snippet,status"}, "id": {id}})
	resp, err := c.request(ctx, http.MethodGet, raw, nil, 0, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, apiError(resp, "get video")
	}
	var data struct {
		Items []json.RawMessage `json:"items"`
	}
	if err = decode(resp, &data); err != nil {
		return nil, err
	}
	if len(data.Items) == 0 {
		return nil, ErrVideoNotFound
	}
	if len(data.Items) != 1 {
		return nil, ErrProtocol
	}
	// UpdateMetadata also reads through this method. Verify the same response
	// that supplies the snippet to update, not just an earlier ownership lookup.
	var identity Video
	if err = json.Unmarshal(data.Items[0], &identity); err != nil || identity.ID != id {
		return nil, ErrProtocol
	}
	if c.channelID != "" && identity.Snippet.ChannelID != c.channelID {
		return nil, ErrOwnershipMismatch
	}
	return data.Items[0], nil
}

// MetadataPatch changes only fields explicitly provided. An empty patch is rejected.
// It reads the existing writable snippet fields before sending videos.update because
// omitted fields within an updated part can be cleared by YouTube. Privacy is not
// modified by this operation (the separate upload policy defaults to private).
type MetadataPatch struct {
	Title       *string
	Description *string
	Tags        *[]string
	CategoryID  *string
}

// Snapshot once before provider reads so a callback cannot change the desired patch.
func snapshotMetadataPatch(p MetadataPatch) (MetadataPatch, error) {
	if p.Title == nil && p.Description == nil && p.Tags == nil && p.CategoryID == nil {
		return MetadataPatch{}, errors.New("youtube: empty metadata patch")
	}
	if p.Title != nil && strings.TrimSpace(*p.Title) == "" {
		return MetadataPatch{}, errors.New("youtube: video title required")
	}
	if p.CategoryID != nil && strings.TrimSpace(*p.CategoryID) == "" {
		return MetadataPatch{}, errors.New("youtube: category required")
	}
	if p.Title != nil {
		v := *p.Title
		p.Title = &v
	}
	if p.Description != nil {
		v := *p.Description
		p.Description = &v
	}
	if p.CategoryID != nil {
		v := *p.CategoryID
		p.CategoryID = &v
	}
	if p.Tags != nil {
		v := slices.Clone(*p.Tags)
		p.Tags = &v
	}
	return p, nil
}

func metadataMatches(v Video, p MetadataPatch) bool {
	return (p.Title == nil || v.Snippet.Title == *p.Title) &&
		(p.Description == nil || v.Snippet.Description == *p.Description) &&
		(p.CategoryID == nil || v.Snippet.CategoryID == *p.CategoryID) &&
		(p.Tags == nil || slices.Equal(v.Snippet.Tags, *p.Tags))
}

// CheckMetadata reads the owned video and compares the requested fields.
// A mismatch is not authorization to replay a previous ambiguous mutation.
func (c *Client) CheckMetadata(ctx context.Context, id string, p MetadataPatch) (Video, bool, error) {
	p, err := snapshotMetadataPatch(p)
	if err != nil {
		return Video{}, false, err
	}
	v, err := c.GetVideo(ctx, id)
	return v, err == nil && metadataMatches(v, p), err
}

func (c *Client) UpdateMetadata(ctx context.Context, id string, p MetadataPatch) (Video, error) {
	p, err := snapshotMetadataPatch(p)
	if err != nil {
		return Video{}, err
	}
	raw, err := c.getRawVideo(ctx, id)
	if err != nil {
		return Video{}, err
	}
	var prior struct {
		ID      string                     `json:"id"`
		Snippet map[string]json.RawMessage `json:"snippet"`
		Status  Status                     `json:"status"`
	}
	if err = json.Unmarshal(raw, &prior); err != nil || prior.ID != id || prior.Snippet == nil {
		return Video{}, ErrProtocol
	}
	// Copy only writable snippet properties. Never send server-managed fields.
	snippet := map[string]json.RawMessage{}
	for _, k := range []string{"title", "description", "tags", "categoryId", "defaultLanguage", "defaultAudioLanguage"} {
		if val, ok := prior.Snippet[k]; ok {
			snippet[k] = val
		}
	}
	set := func(k string, v any) { b, _ := json.Marshal(v); snippet[k] = b }
	if p.Title != nil {
		set("title", *p.Title)
	}
	if p.Description != nil {
		set("description", *p.Description)
	}
	if p.Tags != nil {
		tags := *p.Tags
		if tags == nil {
			tags = []string{}
		}
		set("tags", tags)
	}
	if p.CategoryID != nil {
		set("categoryId", *p.CategoryID)
	}
	var title, category string
	if json.Unmarshal(snippet["title"], &title) != nil || strings.TrimSpace(title) == "" || json.Unmarshal(snippet["categoryId"], &category) != nil || strings.TrimSpace(category) == "" {
		return Video{}, ErrProtocol
	}
	data, err := json.Marshal(map[string]any{"id": id, "snippet": snippet})
	if err != nil {
		return Video{}, ErrProtocol
	}
	resp, err := c.request(ctx, http.MethodPut, endpoint(c.base, "/videos", url.Values{"part": {"snippet"}}), bytes.NewReader(data), int64(len(data)), map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return Video{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return Video{}, apiError(resp, "update metadata")
	}
	var video Video
	if err = decode(resp, &video); err != nil || video.ID != id {
		return Video{}, ErrProtocol
	}
	if c.channelID != "" && video.Snippet.ChannelID != c.channelID {
		return video, ErrOwnershipMismatch
	}
	// The response includes only the updated part; retain the status observed
	// immediately before this metadata-only operation.
	video.Status = prior.Status
	if !metadataMatches(video, p) {
		return video, ErrMutationUnconfirmed
	}
	return video, nil
}

// SetThumbnail sends a PNG/JPEG file as the raw media body, with the product's
// 2 MiB cap. Failures are returned for the job scheduler to retry independently.
func (c *Client) SetThumbnail(ctx context.Context, id, path string) error {
	if strings.TrimSpace(id) == "" {
		return errors.New("youtube: video ID required")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() < 4 || info.Size() > MaxThumbnailSize {
		return errors.New("youtube: thumbnail must be a regular PNG/JPEG file up to 2 MiB")
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxThumbnailSize+1))
	if err != nil {
		return err
	}
	if int64(len(data)) != info.Size() {
		return ErrSourceChanged
	}
	return c.setThumbnailSnapshot(ctx, id, data, "", nil, 0)
}

// SetThumbnailBytes accepts a caller-verified, bounded image snapshot. Copy
// the slice before any provider request, then validate and send those exact
// bytes without reopening a pathname or referencing the caller's buffer.
func (c *Client) SetThumbnailBytes(ctx context.Context, id string, data []byte) error {
	return c.SetThumbnailBytesAccounted(ctx, id, data, nil, 0)
}

// SetThumbnailBytesAccounted meters the attempted image payload independently
// of provider success. A thumbnail is indivisible: a partial grant cannot
// authorize any body, and a failed or canceled request still settles facts.
func (c *Client) SetThumbnailBytesAccounted(ctx context.Context, id string, data []byte, accounting *transferbudget.Hooks, rate int64) error {
	if len(data) < 4 || int64(len(data)) > MaxThumbnailSize {
		return errors.New("youtube: thumbnail must be a PNG/JPEG image up to 2 MiB")
	}
	return c.setThumbnailSnapshot(ctx, id, bytes.Clone(data), "", accounting, rate)
}

// SetThumbnailBytesForPrivacy applies a thumbnail to an exact channel-bound
// video only when its latest ownership read also confirms the requested
// visibility. This is for upload completion and recovery; generic standalone
// thumbnail edits have no expected-privacy contract. The provider does not
// expose an atomic privacy precondition for thumbnails.set, so this check
// narrows the read-to-write window without promising remote atomicity.
func (c *Client) SetThumbnailBytesForPrivacy(ctx context.Context, id string, data []byte, wanted Privacy) error {
	return c.SetThumbnailBytesForPrivacyAccounted(ctx, id, data, wanted, nil, 0)
}

func (c *Client) SetThumbnailBytesForPrivacyAccounted(ctx context.Context, id string, data []byte, wanted Privacy, accounting *transferbudget.Hooks, rate int64) error {
	if c.channelID == "" {
		return ErrOwnershipMismatch
	}
	if wanted != Private && wanted != Unlisted && wanted != Public {
		return ErrPrivacyMismatch
	}
	if len(data) < 4 || int64(len(data)) > MaxThumbnailSize {
		return errors.New("youtube: thumbnail must be a PNG/JPEG image up to 2 MiB")
	}
	return c.setThumbnailSnapshot(ctx, id, bytes.Clone(data), wanted, accounting, rate)
}

func (c *Client) setThumbnailSnapshot(ctx context.Context, id string, data []byte, wanted Privacy, accounting *transferbudget.Hooks, rate int64) error {
	if !resource.ValidRate(rate) {
		return resource.ErrInvalid
	}
	if err := accounting.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(id) == "" {
		return errors.New("youtube: video ID required")
	}
	if len(data) < 4 || int64(len(data)) > MaxThumbnailSize {
		return errors.New("youtube: thumbnail must be a PNG/JPEG image up to 2 MiB")
	}
	kind := http.DetectContentType(data)
	if kind != "image/jpeg" && kind != "image/png" {
		return errors.New("youtube: unsupported thumbnail type")
	}
	// Validate the image header without decoding the entire pixel buffer. A
	// matching magic number alone does not establish a valid PNG/JPEG.
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || config.Width <= 0 || config.Height <= 0 || "image/"+format != kind {
		return errors.New("youtube: invalid thumbnail image")
	}
	if c.channelID != "" {
		video, lookupErr := c.GetVideo(ctx, id)
		if lookupErr != nil {
			return lookupErr
		}
		if wanted != "" && video.Status.Privacy != wanted {
			return ErrPrivacyMismatch
		}
	}
	var reservation *transferbudget.Reservation
	if accounting != nil {
		reservation, err = accounting.Begin(ctx, resource.Upload, int64(len(data)))
		if err != nil {
			return err
		}
		defer reservation.Cancel()
		rate = resource.Limit(rate, reservation.Grant.BytesPerSecond)
		deadline, _ := reservation.Context.Deadline()
		if reservation.Grant.Bytes != int64(len(data)) || reservation.Expired() || reservation.Context.Err() != nil ||
			(rate > 0 && time.Duration(int64(len(data))*int64(time.Second)/rate) >= time.Until(deadline)) {
			return errors.Join(transferbudget.ErrDenied, reservation.Finish(0))
		}
		ctx = reservation.Context
	}
	var body io.Reader = resource.Reader(ctx, bytes.NewReader(data), rate)
	var payload *uploadPayload
	if reservation != nil {
		payload = &uploadPayload{ctx: ctx, reader: body, reservation: reservation}
		body = payload
	}
	u := endpoint(c.upload, "/thumbnails/set", url.Values{"videoId": {id}, "uploadType": {"media"}})
	resp, err := c.request(ctx, http.MethodPost, u, body, int64(len(data)), map[string]string{"Content-Type": kind})
	if reservation != nil {
		actual := payload.freeze()
		if settleErr := reservation.Finish(actual); settleErr != nil {
			if resp != nil {
				discard(resp)
			}
			return errors.Join(settleErr, err)
		}
		if resp != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 && actual != int64(len(data)) {
			discard(resp)
			return ErrMutationUnconfirmed
		}
	}
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return apiError(resp, "set thumbnail")
	}
	discard(resp)
	return nil
}

func contentType(path, declared string) (string, error) {
	if declared == "" {
		switch strings.ToLower(filepath.Ext(path)) {
		case ".mp4", ".m4v":
			declared = "video/mp4"
		case ".webm":
			declared = "video/webm"
		case ".mov":
			declared = "video/quicktime"
		case ".mkv":
			declared = "video/x-matroska"
		case ".ts":
			declared = "video/mp2t"
		default:
			declared = "application/octet-stream"
		}
	}
	declared = strings.ToLower(strings.TrimSpace(declared))
	if strings.ContainsAny(declared, "\r\n; ") || (declared != "application/octet-stream" && (!strings.HasPrefix(declared, "video/") || len(declared) <= 6)) {
		return "", errors.New("youtube: invalid video content type")
	}
	return declared, nil
}

func retryable(code int) bool {
	return code == 429 || code == 500 || code == 502 || code == 503 || code == 504
}

// retryDelay honors Retry-After without creating an unbounded local wait.
// Invalid, negative or unrepresentable values stop for review instead of
// falling back to a shorter local backoff and retrying before the provider's
// requested time.
func retryDelay(value string, attempt int) (time.Duration, error) {
	if value == "" {
		return retryDelayHeaders(nil, "", attempt)
	}
	return retryDelayHeaders([]string{value}, "", attempt)
}

func retryDelayHeaders(values []string, serverDate string, attempt int) (time.Duration, error) {
	if attempt < 0 || attempt > 10 {
		return 0, ErrRetryExhausted
	}
	d := time.Second * time.Duration(1<<attempt)
	providerDelay, err := providerRetryDelay(values, serverDate, 2*time.Minute)
	if err != nil {
		return 0, err
	}
	return max(d, providerDelay), nil
}

// Parse the provider's longest advertised interval independently of the
// local retry backoff. The durable upload checkpoint accepts longer waits
// than a single invocation; an unrepresentable delay remains review-only.
func providerRetryDelay(values []string, serverDate string, limit time.Duration) (time.Duration, error) {
	var providerDelay time.Duration
	for _, value := range values {
		raw := strings.TrimSpace(value)
		if raw == "" {
			return 0, ErrRetryExhausted
		}
		var delay time.Duration
		if strings.Trim(raw, "0123456789") == "" {
			seconds, err := strconv.ParseUint(raw, 10, 64)
			if err != nil || seconds > uint64(limit/time.Second) {
				return 0, ErrRetryExhausted
			}
			delay = time.Duration(seconds) * time.Second
		} else {
			target, err := http.ParseTime(raw)
			if err != nil {
				return 0, ErrRetryExhausted
			}
			// Retry-After HTTP dates use the provider's clock. When Date is
			// available, calculate the full server-relative interval so a fast
			// local clock cannot cause an early retry.
			reference, dateErr := http.ParseTime(serverDate)
			if serverDate == "" || dateErr != nil {
				return 0, ErrRetryExhausted
			}
			delay = target.Sub(reference)
			if delay < 0 {
				delay = 0
			}
			if delay > limit {
				return 0, ErrRetryExhausted
			}
		}
		if delay > providerDelay {
			providerDelay = delay
		}
	}
	return providerDelay, nil
}

func waitRetry(ctx context.Context, headers []string, serverDate string, attempt int) error {
	d, err := retryDelayHeaders(headers, serverDate, attempt)
	if err != nil {
		return err
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
