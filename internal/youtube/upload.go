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
	"time"

	"github.com/whiteexcellent/vod-automation/internal/resource"
)

var ErrPrivacyMismatch = errors.New("youtube: upload completed but returned privacy does not match requested privacy")

// Checkpoint is persisted by the caller's durable store. SessionURL is sensitive.
// Save must be atomic. The caller must serialize concurrent Upload calls for a key.
// The source file must remain immutable while the upload is active or resumable.
type Checkpoint struct {
	SessionURL               string `json:"session_url,omitempty"`
	SourcePath               string `json:"source_path"`
	SourceSize               int64  `json:"source_size"`
	SourceModifiedUnixNano   int64  `json:"source_modified_unix_nano"`
	SourceSHA256             string `json:"source_sha256,omitempty"`
	SourceVerificationFailed bool   `json:"source_verification_failed,omitempty"`
	SettingsHash             string `json:"settings_hash"`
	Offset                   int64  `json:"offset"`
	Video                    Video  `json:"video"`
}

func (Checkpoint) String() string   { return "youtube.Checkpoint{redacted}" }
func (Checkpoint) GoString() string { return "youtube.Checkpoint{redacted}" }

// ValidResumableCheckpoint checks the shape of an incomplete, digest-bound
// production upload checkpoint, including the production session URL allowlist.
// It is pure: it performs no network, token, file or storage operations.
// A valid shape is not proof that the source or remote session still exists.
func ValidResumableCheckpoint(cp Checkpoint) bool {
	if cp.Video.ID != "" || cp.SourceVerificationFailed || cp.SourceSize <= 0 || cp.Offset < 0 || cp.Offset >= cp.SourceSize || len(cp.SourceSHA256) != sha256.Size*2 {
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
	total := info.Size()
	settings, err := json.Marshal(struct {
		Metadata    Metadata
		ContentType string
	}{m, kind})
	if err != nil {
		return Video{}, ErrProtocol
	}
	hash := sha256.Sum256(settings)
	cp := Checkpoint{SourcePath: absolute, SourceSize: total, SourceModifiedUnixNano: info.ModTime().UnixNano(), SourceSHA256: expected, SettingsHash: hex.EncodeToString(hash[:])}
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
	finish := func(v Video) (Video, error) {
		// The remote ID is known. Verify the same descriptor again, then retain
		// the ID even if verification failed. A flagged checkpoint is review-only.
		verificationErr := verifyUploadSource(ctx, f, info, expected)
		cp.Offset = total
		cp.Video = v
		cp.SessionURL = ""
		cp.SourceVerificationFailed = verificationErr != nil
		// A cancellation after the remote write must not discard its identity.
		saveErr := persistKnown()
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
		cp = old
		if cp.SourceVerificationFailed {
			return cp.Video, ErrSourceChanged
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
		result, err := c.probe(ctx, cp.SessionURL, total)
		if err != nil {
			return Video{}, err
		}
		if result.video.ID != "" {
			return finish(result.video)
		}
		if result.offset < cp.Offset {
			return Video{}, ErrProtocol
		}
		cp.Offset = result.offset
		if err = persist(); err != nil {
			return Video{}, err
		}
		if result.retryAfter != "" {
			if err = waitRetry(ctx, result.retryAfter, 0); err != nil {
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
		end := start + length - 1
		body := resource.Reader(ctx, io.NewSectionReader(f, start, length), req.BytesPerSecond)
		headers := map[string]string{"Content-Type": kind, "Content-Range": fmt.Sprintf("bytes %d-%d/%d", start, end, total)}
		resp, err := c.request(ctx, http.MethodPut, cp.SessionURL, body, length, headers)
		var result uploadResult
		if err != nil && (errors.Is(err, ErrMutationGuard) || !errors.Is(err, errTransport)) {
			return Video{}, err
		}
		recovered := err != nil || retryable(resp.StatusCode)
		if recovered {
			after := ""
			if resp != nil {
				after = resp.Header.Get("Retry-After")
				discard(resp)
			}
			if noProgress >= c.maxRetries {
				return Video{}, ErrRetryExhausted
			}
			if err = waitRetry(ctx, after, noProgress); err != nil {
				return Video{}, err
			}
			noProgress++
			// A transport error does not tell us whether any bytes were received.
			// Recheck the remote offset before resending anything.
			result, err = c.probe(ctx, cp.SessionURL, total)
		} else {
			result, err = readUploadResult(resp, total)
			if errors.Is(err, ErrProtocol) && end == total-1 && (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated) {
				// A truncated success body can hide a committed video. Ask this
				// session for its identity before handing the upload to review.
				result, err = c.probe(ctx, cp.SessionURL, total)
				if err == nil && result.video.ID == "" {
					return Video{}, ErrProtocol
				}
			}
		}
		if err != nil {
			return Video{}, err
		}
		if result.video.ID != "" {
			if end != total-1 {
				return Video{}, ErrProtocol
			}
			return finish(result.video)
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
			if result.retryAfter != "" {
				if err = waitRetry(ctx, result.retryAfter, 0); err != nil {
					return Video{}, err
				}
			}
		} else if recovered {
			// The backoff/probe above already consumed one retry. A probe
			// confirming no progress still permits that one retransmission.
			if result.retryAfter != "" {
				if err = waitRetry(ctx, result.retryAfter, 0); err != nil {
					return Video{}, err
				}
			}
		} else {
			if noProgress >= c.maxRetries {
				return Video{}, ErrRetryExhausted
			}
			if err = waitRetry(ctx, result.retryAfter, noProgress); err != nil {
				return Video{}, err
			}
			noProgress++
		}
	}
	return Video{}, ErrProtocol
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
	location := resp.Header.Get("Location")
	discard(resp)
	return c.sessionURL(location)
}

type uploadResult struct {
	offset     int64
	video      Video
	retryAfter string
}

func (c *Client) probe(ctx context.Context, session string, total int64) (uploadResult, error) {
	validated, err := c.sessionURL(session)
	if err != nil || total <= 0 {
		return uploadResult{}, ErrProtocol
	}
	ctx = context.WithValue(ctx, uploadProbeKey{}, uploadProbe{session: validated, total: total})
	for attempt := 0; ; attempt++ {
		resp, err := c.request(ctx, http.MethodPut, validated, nil, 0, map[string]string{"Content-Range": fmt.Sprintf("bytes */%d", total)})
		if err != nil && (errors.Is(err, ErrMutationGuard) || !errors.Is(err, errTransport)) {
			return uploadResult{}, err
		}
		if err == nil && !retryable(resp.StatusCode) {
			return readUploadResult(resp, total)
		}
		after := ""
		if resp != nil {
			after = resp.Header.Get("Retry-After")
			discard(resp)
		}
		if attempt >= c.maxRetries {
			return uploadResult{}, ErrRetryExhausted
		}
		if err = waitRetry(ctx, after, attempt); err != nil {
			return uploadResult{}, err
		}
	}
}

func readUploadResult(resp *http.Response, total int64) (uploadResult, error) {
	switch resp.StatusCode {
	case http.StatusPermanentRedirect:
		rangeValue := resp.Header.Get("Range")
		after := resp.Header.Get("Retry-After")
		discard(resp)
		offset, err := acknowledgedOffset(rangeValue, total)
		if err != nil {
			return uploadResult{}, err
		}
		return uploadResult{offset: offset, retryAfter: after}, nil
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
