package youtube

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/resource"
	"github.com/whiteexcellent/vod-automation/internal/transferbudget"
)

var ErrPrivacyMismatch = errors.New("youtube: upload completed but returned privacy does not match requested privacy")

// Checkpoint is persisted by the caller's durable store. SessionURL is sensitive.
// Save must be atomic. The caller must serialize concurrent Upload calls for a key.
// The source file must remain immutable while the upload is active or resumable.
type Checkpoint struct {
	SessionURL             string `json:"session_url,omitempty"`
	ChannelID              string `json:"channel_id,omitempty"`
	SourcePath             string `json:"source_path"`
	SourceSize             int64  `json:"source_size"`
	SourceModifiedUnixNano int64  `json:"source_modified_unix_nano"`
	SourceSHA256           string `json:"source_sha256,omitempty"`
	// True when the source or full transfer could not be verified. Even a
	// known remote video ID in this state requires explicit review.
	SourceVerificationFailed bool `json:"source_verification_failed,omitempty"`
	// The provider may defer status probes as well as media retransmission.
	// Keep this deadline across process restarts and explicit resume calls.
	RetryNotBeforeUnixMilli int64 `json:"retry_not_before_unix_milli,omitempty"`
	// A malformed or unsupported Retry-After has no trustworthy deadline.
	// Preserve the session for review instead of clearing that uncertainty.
	RetryAfterUnverified bool   `json:"retry_after_unverified,omitempty"`
	SettingsHash         string `json:"settings_hash"`
	Offset               int64  `json:"offset"`
	Video                Video  `json:"video"`
}

func (Checkpoint) String() string   { return "youtube.Checkpoint{redacted}" }
func (Checkpoint) GoString() string { return "youtube.Checkpoint{redacted}" }

// RetryReady is a local, non-mutating check. A valid session shape alone does
// not authorize a probe while the provider's durable retry embargo is active.
func (cp Checkpoint) RetryReady(now time.Time) error {
	if cp.RetryAfterUnverified || cp.RetryNotBeforeUnixMilli < 0 {
		return ErrRetryExhausted
	}
	if cp.RetryNotBeforeUnixMilli > now.UnixMilli() {
		return ErrRetryAfterPending
	}
	return nil
}

// ValidResumableCheckpoint checks the shape of an incomplete, digest-bound
// production upload checkpoint, including the production session URL allowlist.
// It is pure: it performs no network, token, file or storage operations.
// A valid shape is not proof that the source or remote session still exists.
func ValidResumableCheckpoint(cp Checkpoint) bool {
	if cp.Video.ID != "" || cp.SourceVerificationFailed || cp.RetryNotBeforeUnixMilli < 0 || cp.SourceSize <= 0 || cp.Offset < 0 || cp.Offset >= cp.SourceSize || len(cp.SourceSHA256) != sha256.Size*2 {
		return false
	}
	if digest, err := hex.DecodeString(cp.SourceSHA256); err != nil || len(digest) != sha256.Size {
		return false
	}
	upload, err := parseEndpoint(defaultUploadBaseURL)
	if err != nil {
		return false
	}
	// Reuse the exact validation used for live resumable upload requests.
	validator := Client{upload: upload}
	_, err = validator.sessionURL(cp.SessionURL)
	return err == nil
}

// ValidResumableCheckpointForChannel additionally checks the immutable channel
// binding. Legacy checkpoints lacking a channel stay available for review, but
// must not be resumed automatically as an authenticated production upload.
func ValidResumableCheckpointForChannel(cp Checkpoint, channel string) bool {
	return channelIDPattern.MatchString(channel) && cp.ChannelID == channel && ValidResumableCheckpoint(cp)
}

// CheckpointStore is normally backed by the application's SQLite job database.
// Load returns ErrCheckpointNotFound when the key does not exist. A completed
// checkpoint must remain available until the job itself is durably recorded as done.
type CheckpointStore interface {
	Load(context.Context, string) (Checkpoint, error)
	Save(context.Context, string, Checkpoint) error
}

type UploadRequest struct {
	Key  string
	Path string
	// File is an already-open, caller-owned source. Upload never reopens or
	// closes it. ExpectedSHA256 is required when a descriptor is supplied.
	File           *os.File
	ExpectedSHA256 string
	ContentType    string
	Metadata       Metadata
	BytesPerSecond int64
	// Accounting reserves attempted media payload before each PUT. Remote
	// acknowledged offsets remain authoritative and independent of this meter.
	Accounting *transferbudget.Hooks
}

// verifyUploadSource hashes the exact descriptor with bounded memory and
// checks size and modification time both before and after reading it.
// Without an expected digest the legacy path-only adapter still checks stat.
func verifyUploadSource(ctx context.Context, f *os.File, initial os.FileInfo, expected string) error {
	check := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		current, err := f.Stat()
		if err != nil || !current.Mode().IsRegular() || current.Size() != initial.Size() || !current.ModTime().Equal(initial.ModTime()) || !os.SameFile(initial, current) {
			return ErrSourceChanged
		}
		return nil
	}
	if err := check(); err != nil {
		return err
	}
	if expected != "" {
		h := sha256.New()
		r := io.NewSectionReader(f, 0, initial.Size())
		buf := make([]byte, 64<<10)
		var total int64
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			n, err := r.Read(buf)
			if n > 0 {
				total += int64(n)
				_, _ = h.Write(buf[:n])
			}
			if err == io.EOF {
				break
			}
			if err != nil || n == 0 {
				return ErrSourceChanged
			}
		}
		if total != initial.Size() || hex.EncodeToString(h.Sum(nil)) != expected {
			return ErrSourceChanged
		}
	}
	return check()
}

// Upload starts or resumes a video upload. Each request reads a bounded section
// from the file. The server's confirmed Range is authoritative, and an expired
// session is never silently replaced (which could create a duplicate video).
func (c *Client) Upload(ctx context.Context, req UploadRequest, store CheckpointStore) (Video, error) {
	if store == nil || strings.TrimSpace(req.Key) == "" {
		return Video{}, errors.New("youtube: checkpoint store and key required")
	}
	if !resource.ValidRate(req.BytesPerSecond) {
		return Video{}, resource.ErrInvalid
	}
	if err := req.Accounting.Validate(); err != nil {
		return Video{}, err
	}
	m, err := normalizeMetadata(req.Metadata)
	if err != nil {
		return Video{}, err
	}
	kind, err := contentType(req.Path, req.ContentType)
	if err != nil {
		return Video{}, err
	}
	absolute, err := filepath.Abs(req.Path)
	if err != nil {
		return Video{}, err
	}
	expected := strings.ToLower(req.ExpectedSHA256)
	if expected != "" {
		digest, e := hex.DecodeString(expected)
		if e != nil || len(digest) != sha256.Size {
			return Video{}, ErrSourceChanged
		}
	}
	f := req.File
	if f == nil {
		f, err = os.Open(absolute)
		if err != nil {
			return Video{}, err
		}
		defer f.Close()
	} else if expected == "" {
		return Video{}, ErrSourceChanged
	}
	info, err := f.Stat()
	if err != nil {
		return Video{}, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > MaxVideoSize {
		return Video{}, errors.New("youtube: upload requires a regular nonempty video file up to 256 GiB")
	}
	if req.File != nil {
		// Validate that the requested path and supplied descriptor refer to the
		// same regular file. All media reads below use the descriptor itself.
		pathInfo, e := os.Lstat(absolute)
		if e != nil || !pathInfo.Mode().IsRegular() || !os.SameFile(info, pathInfo) {
			return Video{}, ErrSourceChanged
		}
	}
	if err = verifyUploadSource(ctx, f, info, expected); err != nil {
		return Video{}, err
	}
	// A channel-bound client must verify the authenticated identity before it
	// creates or resumes any upload session. Completion checks alone are too
	// late: a wrong login could already have created a video on another channel.
	verifyIdentity := func() error {
		if c.channelID == "" {
			return nil
		}
		_, err := c.MyChannel(ctx)
		return err
	}
	total := info.Size()
	settings, err := json.Marshal(struct {
		Metadata    Metadata
		ContentType string
	}{m, kind})
	if err != nil {
		return Video{}, ErrProtocol
	}
	hash := sha256.Sum256(settings)
	cp := Checkpoint{ChannelID: c.channelID, SourcePath: absolute, SourceSize: total, SourceModifiedUnixNano: info.ModTime().UnixNano(), SourceSHA256: expected, SettingsHash: hex.EncodeToString(hash[:])}
	persistWith := func(saveCtx context.Context) error {
		if err := store.Save(saveCtx, req.Key, cp); err != nil {
			return errors.New("youtube: saving upload checkpoint failed")
		}
		return nil
	}
	persist := func() error { return persistWith(ctx) }
	// A known remote session or video identity must survive a late local
	// cancellation. Only persistence is detached, never provider requests.
	persistKnown := func() error {
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return persistWith(saveCtx)
	}
	// Persist provider Retry-After before any new session request, including
	// when no retry is allowed or cancellation interrupts the local wait.
	// Long waits exceed the in-process limit but can still be honored on
	// explicit resume. Never silently clear an unsupported delay.
	persistRetryAfter := func() error {
		if err := persistKnown(); err != nil {
			return errors.Join(ErrRetryCheckpointUnconfirmed, err)
		}
		return nil
	}
	recordRetryAfter := func(resp *http.Response) error {
		if resp == nil || len(resp.Header.Values("Retry-After")) == 0 {
			return nil
		}
		delay, parseErr := providerRetryDelay(resp.Header.Values("Retry-After"), resp.Header.Get("Date"), 7*24*time.Hour)
		if parseErr != nil {
			cp.RetryAfterUnverified = true
			return errors.Join(parseErr, persistRetryAfter())
		}
		if delay == 0 {
			return nil
		}
		// Round up to avoid permitting a resume within the truncated
		// final millisecond of the provider's requested interval.
		deadline := time.Now().Add(delay).UnixMilli() + 1
		if deadline <= cp.RetryNotBeforeUnixMilli {
			return nil
		}
		cp.RetryNotBeforeUnixMilli = deadline
		return persistRetryAfter()
	}
	finish := func(v Video, premature bool) (Video, error) {
		// The remote ID is known. Verify the same descriptor again, then retain
		// the ID even if verification failed. A flagged checkpoint is review-only.
		verificationErr := verifyUploadSource(ctx, f, info, expected)
		cp.Offset = total
		cp.Video = v
		cp.SessionURL = ""
		cp.RetryNotBeforeUnixMilli = 0
		cp.RetryAfterUnverified = false
		cp.SourceVerificationFailed = verificationErr != nil || premature
		// A cancellation after the remote write must not discard its identity.
		saveErr := persistKnown()
		if premature {
			return v, errors.Join(ErrProtocol, verificationErr, saveErr)
		}
		if verificationErr != nil {
			if errors.Is(verificationErr, ErrSourceChanged) {
				return v, errors.Join(ErrSourceChanged, saveErr)
			}
			return v, errors.Join(ErrSourceChanged, verificationErr, saveErr)
		}
		if saveErr != nil {
			return v, saveErr
		}
		return c.confirmedVideo(v, m.Privacy)
	}
	old, err := store.Load(ctx, req.Key)
	switch {
	case errors.Is(err, ErrCheckpointNotFound):
		if err = verifyIdentity(); err != nil {
			return Video{}, err
		}
		// Starting a resumable session alone does not transfer video bytes.
		// Persist its URI before sending any data, so a crash can be resumed.
		cp.SessionURL, err = c.start(ctx, m, kind, total)
		if err != nil {
			return Video{}, err
		}
		if err = persistKnown(); err != nil {
			return Video{}, err
		}
		if err = ctx.Err(); err != nil {
			return Video{}, err
		}
	case err != nil:
		return Video{}, errors.New("youtube: loading upload checkpoint failed")
	default:
		if old.SourcePath != cp.SourcePath || old.SourceSize != total || old.SourceModifiedUnixNano != cp.SourceModifiedUnixNano || old.SourceSHA256 != expected || old.SettingsHash != cp.SettingsHash {
			return Video{}, ErrSourceChanged
		}
		if old.ChannelID != cp.ChannelID {
			// Preserve any known video ID in the outcome; never probe or
			// transmit to a session created for a different/unknown channel.
			return old.Video, ErrOwnershipMismatch
		}
		cp = old
		if cp.SourceVerificationFailed {
			return cp.Video, ErrSourceChanged
		}
		if err = cp.RetryReady(time.Now()); err != nil {
			return cp.Video, err
		}
		if err = verifyIdentity(); err != nil {
			return Video{}, err
		}
		if cp.Video.ID != "" {
			if cp.Offset != total || cp.SessionURL != "" {
				return Video{}, ErrProtocol
			}
			return c.confirmedVideo(cp.Video, m.Privacy)
		}
		if cp.Offset < 0 || cp.Offset >= total {
			return Video{}, ErrProtocol
		}
		cp.SessionURL, err = c.sessionURL(cp.SessionURL)
		if err != nil {
			return Video{}, err
		}
		// Always probe on restart. A crash could occur after a remote commit but
		// before Save, including after the last chunk was accepted.
		result, err := c.probe(ctx, cp.SessionURL, total, recordRetryAfter)
		if err != nil {
			return Video{}, err
		}
		if result.video.ID != "" {
			return finish(result.video, false)
		}
		if result.offset < cp.Offset {
			return Video{}, ErrProtocol
		}
		cp.Offset = result.offset
		if err = persist(); err != nil {
			return Video{}, err
		}
		if len(result.retryAfter) > 0 {
			if err = waitRetry(ctx, result.retryAfter, result.retryDate, 0); err != nil {
				return Video{}, err
			}
		}
	}

	// A capped body should not consume the entire HTTP request deadline. Keep
	// each chunk aligned and at most 30 seconds of paced media at the limit.
	chunkSize := c.chunkSize
	if req.BytesPerSecond > 0 {
		chunkSize = min(chunkSize, max(ChunkAlignment, req.BytesPerSecond*30/ChunkAlignment*ChunkAlignment))
	}
	noProgress := 0
	for cp.Offset < total {
		if err := ctx.Err(); err != nil {
			return Video{}, err
		}
		// Check the opened file has not changed between chunks.
		current, err := f.Stat()
		if err != nil {
			return Video{}, err
		}
		if current.Size() != total || current.ModTime().UnixNano() != cp.SourceModifiedUnixNano {
			return Video{}, ErrSourceChanged
		}
		start := cp.Offset
		length := chunkSize
		if total-start < length {
			length = total - start
		}
		resp, end, err, accountingErr := c.uploadChunk(ctx, req, f, cp.SessionURL, kind, start, length, total)
		if resp != nil && resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
			if recordErr := recordRetryAfter(resp); recordErr != nil {
				discard(resp)
				return Video{}, errors.Join(recordErr, accountingErr, err)
			}
		}
		if accountingErr != nil {
			// No new provider calls after a budget failure. Still retain any
			// authoritative identity/offset already present in the response.
			if resp == nil {
				return Video{}, errors.Join(accountingErr, err)
			}
			result, readErr := readUploadResult(resp, total)
			if result.video.ID != "" {
				v, finishErr := finish(result.video, end != total-1)
				return v, errors.Join(accountingErr, finishErr)
			}
			if readErr == nil && result.offset >= start && result.offset <= end+1 {
				if result.offset > start {
					cp.Offset = result.offset
					return Video{}, errors.Join(accountingErr, persistKnown())
				}
			} else if readErr == nil {
				readErr = ErrProtocol
			}
			return Video{}, errors.Join(accountingErr, readErr)
		}
		var result uploadResult
		if err != nil && (errors.Is(err, ErrMutationGuard) || !errors.Is(err, errTransport)) {
			return Video{}, err
		}
		recovered := err != nil || retryable(resp.StatusCode)
		if recovered {
			var after []string
			date := ""
			if resp != nil {
				after = resp.Header.Values("Retry-After")
				date = resp.Header.Get("Date")
				discard(resp)
			}
			if noProgress >= c.maxRetries {
				return Video{}, ErrRetryExhausted
			}
			if err = waitRetry(ctx, after, date, noProgress); err != nil {
				return Video{}, err
			}
			noProgress++
			// A transport error does not tell us whether any bytes were received.
			// Recheck the remote offset before resending anything.
			result, err = c.probe(ctx, cp.SessionURL, total, recordRetryAfter)
		} else {
			result, err = readUploadResult(resp, total)
			if errors.Is(err, ErrProtocol) && end == total-1 && (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated) {
				// A truncated success body can hide a committed video. Ask this
				// session for its identity before handing the upload to review.
				if err = recordRetryAfter(resp); err != nil {
					return Video{}, err
				}
				if len(resp.Header.Values("Retry-After")) > 0 {
					if err = waitRetry(ctx, resp.Header.Values("Retry-After"), resp.Header.Get("Date"), 0); err != nil {
						return Video{}, err
					}
				}
				result, err = c.probe(ctx, cp.SessionURL, total, recordRetryAfter)
				if err == nil && result.video.ID == "" {
					return Video{}, ErrProtocol
				}
			}
		}
		if err != nil {
			return Video{}, err
		}
		if result.video.ID != "" {
			// Even a contradictory early completion can represent a remote
			// write. Preserve the ID, but make it review-only.
			return finish(result.video, end != total-1)
		}
		if result.offset < start || result.offset > end+1 {
			return Video{}, ErrProtocol
		}
		cp.Offset = result.offset
		if cp.Offset > start {
			noProgress = 0
			if err = persist(); err != nil {
				return Video{}, err
			}
			if len(result.retryAfter) > 0 {
				if err = waitRetry(ctx, result.retryAfter, result.retryDate, 0); err != nil {
					return Video{}, err
				}
			}
		} else if recovered {
			// The backoff/probe above already consumed one retry. A probe
			// confirming no progress still permits that one retransmission.
			if len(result.retryAfter) > 0 {
				if err = waitRetry(ctx, result.retryAfter, result.retryDate, 0); err != nil {
					return Video{}, err
				}
			}
		} else {
			if noProgress >= c.maxRetries {
				return Video{}, ErrRetryExhausted
			}
			if err = waitRetry(ctx, result.retryAfter, result.retryDate, noProgress); err != nil {
				return Video{}, err
			}
			noProgress++
		}
	}
	return Video{}, ErrProtocol
}

// uploadPayload tracks bytes handed to HTTP's request body consumer, not
// remote ACK, disk reads, or transport-layer bytes. Close fences late reads:
// a RoundTripper may close a request body asynchronously after returning.
type uploadPayload struct {
	mu          sync.Mutex
	ctx         context.Context
	reader      io.Reader
	reservation *transferbudget.Reservation
	count       int64
	closed      bool
}

func (p *uploadPayload) Read(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return 0, io.ErrClosedPipe
	}
	if p.reservation.Expired() {
		return 0, transferbudget.ErrExpired
	}
	if err := p.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := p.reader.Read(b[:min(len(b), 64<<10)])
	if p.reservation.Expired() {
		return 0, transferbudget.ErrExpired
	}
	p.count += int64(n)
	return n, err
}

func (p *uploadPayload) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	return nil
}

func (p *uploadPayload) freeze() int64 {
	_ = p.Close()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.count
}

type uploadBudgetResponse struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *uploadBudgetResponse) Close() error {
	defer b.cancel()
	return b.ReadCloser.Close()
}

func (c *Client) uploadChunk(ctx context.Context, req UploadRequest, f *os.File, session, kind string, start, length, total int64) (*http.Response, int64, error, error) {
	var reservation *transferbudget.Reservation
	rate := req.BytesPerSecond
	if req.Accounting != nil {
		var err error
		reservation, err = req.Accounting.Begin(ctx, resource.Upload, min(length, resource.MaxTransferChunkBytes))
		if err != nil {
			return nil, start - 1, nil, err
		}
		length = min(length, reservation.Grant.Bytes)
		rate = resource.Limit(rate, reservation.Grant.BytesPerSecond)
		if rate > 0 {
			deadline, _ := reservation.Context.Deadline()
			seconds := int64(min(30*time.Second, time.Until(deadline)-time.Second) / time.Second)
			length = min(length, max(0, rate*seconds))
		}
		if start+length < total {
			length = length / ChunkAlignment * ChunkAlignment
		}
		if length == 0 || reservation.Expired() || reservation.Context.Err() != nil {
			err := reservation.Finish(0)
			reservation.Cancel()
			if err != nil {
				return nil, start - 1, nil, err
			}
			if ctx.Err() != nil {
				return nil, start - 1, nil, ctx.Err()
			}
			return nil, start - 1, nil, transferbudget.ErrDenied
		}
		ctx = reservation.Context
	}
	end := start + length - 1
	body := resource.Reader(ctx, io.NewSectionReader(f, start, length), rate)
	headers := map[string]string{"Content-Type": kind, "Content-Range": fmt.Sprintf("bytes %d-%d/%d", start, end, total)}
	if reservation == nil {
		resp, err := c.request(ctx, http.MethodPut, session, body, length, headers)
		return resp, end, err, nil
	}
	payload := &uploadPayload{ctx: ctx, reader: body, reservation: reservation}
	resp, err := c.request(ctx, http.MethodPut, session, payload, length, headers)
	actual := payload.freeze()
	accountingErr := reservation.Finish(actual)
	if resp != nil && resp.Body != nil {
		// Keep the response context alive until the existing parser/discard
		// closes it. Never defer cancellation across multiple PUT attempts.
		resp.Body = &uploadBudgetResponse{ReadCloser: resp.Body, cancel: reservation.Cancel}
	} else {
		reservation.Cancel()
	}
	return resp, end, err, accountingErr
}

func (c *Client) confirmedVideo(v Video, wanted Privacy) (Video, error) {
	if v.ID == "" {
		return Video{}, ErrProtocol
	}
	if c.channelID != "" && (!videoIDPattern.MatchString(v.ID) || v.Snippet.ChannelID != c.channelID) {
		return v, ErrOwnershipMismatch
	}
	if v.Status.Privacy != wanted {
		return v, ErrPrivacyMismatch
	}
	return v, nil
}

func (c *Client) start(ctx context.Context, m Metadata, kind string, total int64) (string, error) {
	payload := struct {
		Snippet Snippet `json:"snippet"`
		Status  Status  `json:"status"`
	}{Snippet: Snippet{Title: m.Title, Description: m.Description, Tags: m.Tags, CategoryID: m.CategoryID},
		Status: Status{Privacy: m.Privacy, MadeForKids: m.MadeForKids}}
	b, err := json.Marshal(payload)
	if err != nil {
		return "", ErrProtocol
	}
	raw := endpoint(c.upload, "/videos", url.Values{"part": {"snippet,status"}, "uploadType": {"resumable"}, "notifySubscribers": {"false"}})
	headers := map[string]string{"Content-Type": "application/json; charset=UTF-8", "X-Upload-Content-Length": strconv.FormatInt(total, 10), "X-Upload-Content-Type": kind}
	resp, err := c.request(ctx, http.MethodPost, raw, bytes.NewReader(b), int64(len(b)), headers)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", apiError(resp, "start upload")
	}
	locations := resp.Header.Values("Location")
	discard(resp)
	if len(locations) != 1 {
		return "", ErrProtocol
	}
	return c.sessionURL(locations[0])
}

type uploadResult struct {
	offset     int64
	video      Video
	retryAfter []string
	retryDate  string
}

func (c *Client) probe(ctx context.Context, session string, total int64, recordRetryAfter func(*http.Response) error) (uploadResult, error) {
	validated, err := c.sessionURL(session)
	if err != nil || total <= 0 {
		return uploadResult{}, ErrProtocol
	}
	ctx = context.WithValue(ctx, uploadProbeKey{}, uploadProbe{session: validated, total: total})
	for attempt := 0; ; attempt++ {
		resp, err := c.request(ctx, http.MethodPut, validated, nil, 0, map[string]string{"Content-Range": fmt.Sprintf("bytes */%d", total)})
		if resp != nil && resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
			if recordErr := recordRetryAfter(resp); recordErr != nil {
				discard(resp)
				return uploadResult{}, recordErr
			}
		}
		if err != nil && (errors.Is(err, ErrMutationGuard) || !errors.Is(err, errTransport)) {
			return uploadResult{}, err
		}
		if err == nil && !retryable(resp.StatusCode) {
			return readUploadResult(resp, total)
		}
		var after []string
		date := ""
		if resp != nil {
			after = resp.Header.Values("Retry-After")
			date = resp.Header.Get("Date")
			discard(resp)
		}
		if attempt >= c.maxRetries {
			return uploadResult{}, ErrRetryExhausted
		}
		if err = waitRetry(ctx, after, date, attempt); err != nil {
			return uploadResult{}, err
		}
	}
}

func readUploadResult(resp *http.Response, total int64) (uploadResult, error) {
	switch resp.StatusCode {
	case http.StatusPermanentRedirect:
		ranges := resp.Header.Values("Range")
		after := resp.Header.Values("Retry-After")
		date := resp.Header.Get("Date")
		discard(resp)
		if len(ranges) > 1 {
			return uploadResult{}, ErrProtocol
		}
		rangeValue := ""
		if len(ranges) == 1 {
			rangeValue = ranges[0]
			if rangeValue == "" {
				return uploadResult{}, ErrProtocol
			}
		}
		offset, err := acknowledgedOffset(rangeValue, total)
		if err != nil {
			return uploadResult{}, err
		}
		return uploadResult{offset: offset, retryAfter: after, retryDate: date}, nil
	case http.StatusOK, http.StatusCreated:
		var v Video
		if err := decode(resp, &v); err != nil || v.ID == "" {
			return uploadResult{}, ErrProtocol
		}
		return uploadResult{video: v, offset: total}, nil
	case http.StatusNotFound, http.StatusGone:
		discard(resp)
		return uploadResult{}, ErrSessionExpired
	default:
		return uploadResult{}, apiError(resp, "upload video")
	}
}

func acknowledgedOffset(header string, total int64) (int64, error) {
	if header == "" {
		return 0, nil
	}
	if !strings.HasPrefix(header, "bytes=0-") {
		return 0, ErrProtocol
	}
	raw := strings.TrimPrefix(header, "bytes=0-")
	if raw == "" || strings.IndexFunc(raw, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
		return 0, ErrProtocol
	}
	last, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || last < 0 || last >= total-1 {
		return 0, ErrProtocol
	}
	return last + 1, nil
}
