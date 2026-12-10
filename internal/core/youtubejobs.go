package core

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/oauth"
	"github.com/whiteexcellent/vod-automation/internal/securestore"
	"github.com/whiteexcellent/vod-automation/internal/youtube"
)

var ytChannelID = regexp.MustCompile(`^UC[A-Za-z0-9_-]{22}$`)
var ytVideoID = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)
var localID = regexp.MustCompile(`^[0-9a-f]{32}$`)
var categoryID = regexp.MustCompile(`^[0-9]{1,4}$`)

type YouTubeManager struct {
	root       string
	ctx        context.Context
	store      *jobs.Store
	library    *assets.Library
	httpClient *http.Client
	mu         sync.Mutex
	busy       map[string]bool
	auth       map[string]string
	verifiedAt map[string]time.Time
	protected  func(string) (oauth.BytesStore, error)
}

const youtubeVerificationTTL = 5 * time.Minute

func NewYouTubeManager(ctx context.Context, root string, store *jobs.Store, library *assets.Library) (*YouTubeManager, error) {
	return NewYouTubeManagerWithKey(ctx, root, store, library, "")
}

// NewYouTubeManagerWithKey preserves Windows DPAPI and explicitly opts Linux
// into encrypted storage. Neither platform falls back to plaintext.
func NewYouTubeManagerWithKey(ctx context.Context, root string, store *jobs.Store, library *assets.Library, keyFile string) (*YouTubeManager, error) {
	base := filepath.Join(root, "youtube")
	protected := oauth.NewDPAPIBytesStore
	if runtime.GOOS == "linux" {
		if keyFile == "" {
			return nil, securestore.ErrKeyUnavailable
		}
		var err error
		keyFile, err = filepath.Abs(keyFile)
		if err != nil {
			return nil, securestore.ErrInvalidConfig
		}
		for _, dir := range []string{base, filepath.Join(base, "checkpoints")} {
			if err = os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
				return nil, err
			}
			st, e := os.Lstat(dir)
			if e != nil || !st.IsDir() || st.Mode().Perm() != 0700 {
				return nil, securestore.ErrUnsafePath
			}
		}
		protected = func(path string) (oauth.BytesStore, error) {
			path = strings.TrimSuffix(path, ".dpapi") + ".aesgcm"
			b, e := securestore.Open(securestore.Config{KeyFile: keyFile, File: path, Account: filepath.Base(path)})
			if e != nil {
				return nil, e
			}
			return linuxProtected{b}, nil
		}
	} else if keyFile != "" {
		return nil, securestore.ErrUnsupported
	}
	if _, err := protected(filepath.Join(base, "capability.dpapi")); err != nil {
		return nil, err
	}
	return &YouTubeManager{root: base, ctx: ctx, store: store, library: library, busy: map[string]bool{}, auth: map[string]string{}, verifiedAt: map[string]time.Time{}, protected: protected}, nil
}

type linuxProtected struct{ *securestore.Store }

func (s linuxProtected) Load(ctx context.Context) ([]byte, error) {
	b, e := s.Store.Load(ctx)
	if errors.Is(e, securestore.ErrNoProtectedData) {
		e = oauth.ErrNoProtectedData
	}
	return b, e
}

type ytCredentials struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
}
type accountInput struct {
	Label         string          `json:"label"`
	ChannelID     string          `json:"channel_id"`
	ClientID      string          `json:"client_id"`
	ClientSecret  string          `json:"client_secret"`
	DesktopClient json.RawMessage `json:"desktop_client,omitempty"`
}

func (m *YouTubeManager) file(id, suffix string) (oauth.BytesStore, error) {
	if !localID.MatchString(id) {
		return nil, jobs.ErrInvalid
	}
	return m.protected(filepath.Join(m.root, id+suffix+".dpapi"))
}
func (m *YouTubeManager) Create(ctx context.Context, p accountInput) (jobs.YouTubeAccount, error) {
	if len(p.DesktopClient) != 0 {
		defer clear(p.DesktopClient)
		if p.ClientID != "" || p.ClientSecret != "" {
			return jobs.YouTubeAccount{}, jobs.ErrInvalid
		}
		c, err := youtube.ParseDesktopClientJSON(p.DesktopClient)
		if err != nil {
			return jobs.YouTubeAccount{}, jobs.ErrInvalid
		}
		p.ClientID, p.ClientSecret = c.ClientID, c.ClientSecret
	}
	p.Label = strings.TrimSpace(p.Label)
	p.ClientID = strings.TrimSpace(p.ClientID)
	p.ClientSecret = strings.TrimSpace(p.ClientSecret)
	if _, err := youtube.ValidateDesktopClient(p.ClientID, p.ClientSecret); err != nil || p.Label == "" || len(p.Label) > 128 || !ytChannelID.MatchString(p.ChannelID) {
		return jobs.YouTubeAccount{}, jobs.ErrInvalid
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return jobs.YouTubeAccount{}, err
	}
	a := jobs.YouTubeAccount{ID: hex.EncodeToString(b[:]), Label: p.Label, ChannelID: p.ChannelID}
	s, err := m.file(a.ID, ".client")
	if err != nil {
		return a, err
	}
	data, err := json.Marshal(ytCredentials{p.ClientID, p.ClientSecret})
	if err != nil {
		return a, err
	}
	defer clear(data)
	if err = s.Save(ctx, data); err != nil {
		return a, err
	}
	// On an ambiguous database error preserve protected data for reconciliation.
	if err = m.store.AddYouTubeAccount(ctx, a); err != nil {
		return a, err
	}
	return m.store.YouTubeAccount(ctx, a.ID)
}
func (m *YouTubeManager) credential(ctx context.Context, id string) (ytCredentials, error) {
	var c ytCredentials
	s, err := m.file(id, ".client")
	if err != nil {
		return c, err
	}
	b, err := s.Load(ctx)
	if err != nil {
		return c, err
	}
	defer clear(b)
	if err = json.Unmarshal(b, &c); err != nil || c.ClientID == "" {
		return c, errors.New("invalid protected client configuration")
	}
	return c, nil
}
func (m *YouTubeManager) tokenStore(id string) (oauth.Store, error) {
	if !localID.MatchString(id) {
		return nil, jobs.ErrInvalid
	}
	b, err := m.file(id, ".token")
	if err != nil {
		return nil, err
	}
	return oauth.NewProtectedStore(b)
}
func (m *YouTubeManager) acquire(id string) (func(), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.busy[id] {
		return nil, jobs.ErrConflict
	}
	m.busy[id] = true
	return func() { m.mu.Lock(); delete(m.busy, id); m.mu.Unlock() }, nil
}

// A durable job may be claimed before its creation response releases the
// account lock, or while a bounded account verification is in progress.
// Wait with the job's cancellation context rather than failing that job.
func (m *YouTubeManager) acquireJob(ctx context.Context, id string) (func(), error) {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		release, err := m.acquire(id)
		if err == nil || !errors.Is(err, jobs.ErrConflict) {
			return release, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-tick.C:
		}
	}
}
func (m *YouTubeManager) setAuth(id, status string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.auth == nil {
		m.auth = map[string]string{}
	}
	if m.verifiedAt == nil {
		m.verifiedAt = map[string]time.Time{}
	}
	m.auth[id] = status
	if status == "connected" {
		m.verifiedAt[id] = time.Now().UTC()
	} else {
		delete(m.verifiedAt, id)
	}
}
func (m *YouTubeManager) Status(ctx context.Context, id string) (map[string]any, error) {
	a, err := m.store.YouTubeAccount(ctx, id)
	if err != nil {
		return nil, err
	}
	s, err := m.tokenStore(id)
	if err != nil {
		return nil, err
	}
	_, err = s.Load(ctx)
	status := "not_connected"
	if err == nil {
		status = "saved_token"
		// A token without its client configuration is not usable.
		if _, e := m.credential(ctx, id); e != nil {
			status = "credential_error"
		}
	} else if !errors.Is(err, oauth.ErrNoToken) && !protectedDeleteMissing(err) {
		status = "credential_error"
	}
	m.mu.Lock()
	x := m.auth[id]
	verifiedAt := m.verifiedAt[id]
	if x == "connected" {
		age := time.Since(verifiedAt)
		if status == "saved_token" && !verifiedAt.IsZero() && age >= 0 && age <= youtubeVerificationTTL {
			status = "connected"
		} else {
			delete(m.auth, id)
			delete(m.verifiedAt, id)
			verifiedAt = time.Time{}
		}
	} else if x == "authorizing" || x == "authorization_failed" || x == "channel_verification_failed" || x == "verification_failed" {
		if status != "credential_error" {
			status = x
		}
	} else if x == "credential_error" {
		status = "credential_error"
	}
	busy := m.busy[id]
	m.mu.Unlock()
	var verified any
	if status == "connected" && !verifiedAt.IsZero() {
		verified = verifiedAt.UTC().Format(time.RFC3339Nano)
	}
	return map[string]any{"account": a, "status": status, "busy": busy, "verified_at": verified}, nil
}

// Temporary credentials ensure a wrong Google login never replaces a working account.
type pendingToken struct {
	token oauth.Token
	has   bool
}

func (t *pendingToken) Load(context.Context) (oauth.Token, error) {
	if !t.has {
		return oauth.Token{}, oauth.ErrNoToken
	}
	return t.token, nil
}
func (t *pendingToken) Save(_ context.Context, v oauth.Token) error {
	t.token = v
	t.has = true
	return nil
}
func (t *pendingToken) Delete(context.Context) error {
	t.token = oauth.Token{}
	t.has = false
	return nil
}
func (m *YouTubeManager) Authorize(ctx context.Context, id string) (string, error) {
	a, err := m.store.YouTubeAccount(ctx, id)
	if err != nil {
		return "", err
	}
	release, err := m.acquire(id)
	if err != nil {
		return "", err
	}
	c, err := m.credential(ctx, id)
	if err != nil {
		release()
		return "", err
	}
	dest, err := m.tokenStore(id)
	if err != nil {
		release()
		return "", err
	}
	tmp := &pendingToken{}
	auth, err := oauth.NewClient(oauth.Config{ClientID: c.ClientID, ClientSecret: c.ClientSecret, Store: tmp, HTTPClient: m.httpClient})
	if err != nil {
		release()
		return "", err
	}
	yt, err := youtube.NewClient(youtube.Config{TokenSource: auth.AccessToken, HTTPClient: m.httpClient, ExpectedChannelID: a.ChannelID})
	if err != nil {
		release()
		return "", err
	}
	type start struct {
		URL string
		Err error
	}
	started := make(chan start, 1)
	sessionCtx, cancel := context.WithTimeout(m.ctx, 5*time.Minute)
	m.setAuth(id, "authorizing")
	go func() {
		defer release()
		defer cancel()
		defer tmp.Delete(context.Background())
		emitted := false
		e := auth.Authorize(sessionCtx, func(u string) error { emitted = true; started <- start{URL: u}; return nil })
		if !emitted {
			started <- start{Err: e}
		}
		if e != nil {
			m.setAuth(id, "authorization_failed")
			return
		}
		channel, e := yt.MyChannel(sessionCtx)
		if e != nil || channel.ID != a.ChannelID {
			m.setAuth(id, "channel_verification_failed")
			return
		}
		token, e := tmp.Load(sessionCtx)
		if e != nil || dest.Save(sessionCtx, token) != nil {
			m.setAuth(id, "credential_error")
			return
		}
		m.setAuth(id, "connected")
	}()
	select {
	case r := <-started:
		return r.URL, r.Err
	case <-ctx.Done():
		cancel()
		return "", ctx.Err()
	case <-time.After(10 * time.Second):
		cancel()
		return "", errors.New("could not start authorization")
	}
}
func (m *YouTubeManager) client(ctx context.Context, id string) (a jobs.YouTubeAccount, result *youtube.Client, err error) {
	a, err = m.store.YouTubeAccount(ctx, id)
	if err != nil {
		return a, nil, err
	}
	// All callers hold the account lock. Revalidation failure invalidates
	// a previously fresh status rather than leaving a false connected badge.
	defer func() {
		if err != nil {
			m.setAuth(id, "verification_failed")
		} else {
			m.setAuth(id, "connected")
		}
	}()
	c, err := m.credential(ctx, id)
	if err != nil {
		return a, nil, err
	}
	ts, err := m.tokenStore(id)
	if err != nil {
		return a, nil, err
	}
	auth, err := oauth.NewClient(oauth.Config{ClientID: c.ClientID, ClientSecret: c.ClientSecret, Store: ts, HTTPClient: m.httpClient})
	if err != nil {
		return a, nil, err
	}
	yt, err := youtube.NewClient(youtube.Config{TokenSource: auth.AccessToken, HTTPClient: m.httpClient, ExpectedChannelID: a.ChannelID})
	if err != nil {
		return a, nil, err
	}
	channel, err := yt.MyChannel(ctx)
	if err != nil {
		return a, nil, err
	}
	if channel.ID != a.ChannelID {
		return a, nil, errors.New("authorized channel differs from configured channel")
	}
	return a, yt, nil
}

// Verify checks the saved token against the exact configured channel. A
// locally present token is not treated as connected until this check succeeds.
func (m *YouTubeManager) Verify(ctx context.Context, id string) (map[string]any, error) {
	if !localID.MatchString(id) {
		return nil, jobs.ErrInvalid
	}
	release, err := m.acquire(id)
	if err != nil {
		return nil, err
	}
	_, _, err = m.client(ctx, id)
	if err != nil {
		m.setAuth(id, "verification_failed")
		release()
		return nil, err
	}
	m.setAuth(id, "connected")
	release()
	return m.Status(ctx, id)
}

func protectedDeleteMissing(err error) bool {
	return errors.Is(err, oauth.ErrNoProtectedData) || errors.Is(err, securestore.ErrNoProtectedData) || errors.Is(err, os.ErrNotExist)
}

// Delete removes the local account only after every associated upload and
// workflow is terminal. The account lock serializes this with authorization,
// provider mutations, and new job/workflow creation.
func (m *YouTubeManager) Delete(ctx context.Context, id string) error {
	if !localID.MatchString(id) {
		return jobs.ErrInvalid
	}
	release, err := m.acquire(id)
	if err != nil {
		return err
	}
	defer release()
	if err = m.store.CheckYouTubeAccountDeletion(ctx, id); err != nil {
		return err
	}
	jobIDs, err := m.store.YouTubeUploadJobIDs(ctx, id)
	if err != nil {
		return err
	}
	// Check every protected checkpoint BEFORE removing any secret. Old
	// versions could terminal-cancel an ambiguous resumed upload. A canceled
	// or failed row is not evidence that its checkpoint is disposable.
	checkpointBlobs := make([]oauth.BytesStore, 0, len(jobIDs))
	for _, jobID := range jobIDs {
		j, getErr := m.store.Get(ctx, jobID)
		if getErr != nil {
			return getErr
		}
		blob, openErr := m.protected(filepath.Join(m.root, "checkpoints", id+"-"+jobID+".dpapi"))
		if openErr != nil {
			return openErr
		}
		if j.State != jobs.Succeeded {
			data, loadErr := blob.Load(ctx)
			clear(data)
			if !protectedDeleteMissing(loadErr) {
				return jobs.ErrConflict
			}
			var report struct {
				Video youtube.Video `json:"video"`
			}
			if len(j.Result) != 0 && (json.Unmarshal(j.Result, &report) != nil || report.Video.ID != "") {
				return jobs.ErrConflict
			}
		}
		checkpointBlobs = append(checkpointBlobs, blob)
	}
	// Pre-open all stores before the deletion phase. If filesystem cleanup
	// fails, keep the account row so the local deletion can be retried.
	credentialBlobs := make([]oauth.BytesStore, 0, 2)
	for _, suffix := range []string{".client", ".token"} {
		blob, openErr := m.file(id, suffix)
		if openErr != nil {
			return openErr
		}
		credentialBlobs = append(credentialBlobs, blob)
	}
	m.setAuth(id, "credential_error")
	for _, blob := range append(checkpointBlobs, credentialBlobs...) {
		if deleteErr := blob.Delete(ctx); deleteErr != nil && !protectedDeleteMissing(deleteErr) {
			return deleteErr
		}
	}
	if err = m.store.DeleteYouTubeAccount(ctx, id); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.auth, id)
	delete(m.verifiedAt, id)
	m.mu.Unlock()
	return nil
}

type uploadPayload struct {
	AccountID        string          `json:"account_id"`
	AssetID          string          `json:"asset_id"`
	ThumbnailAssetID string          `json:"thumbnail_asset_id,omitempty"`
	Title            string          `json:"title"`
	Description      string          `json:"description,omitempty"`
	Tags             []string        `json:"tags,omitempty"`
	CategoryID       string          `json:"category_id,omitempty"`
	Privacy          youtube.Privacy `json:"privacy,omitempty"`
	ConfirmPublic    bool            `json:"confirm_public,omitempty"`
	MadeForKids      *bool           `json:"made_for_kids,omitempty"`
}
type videoEditPayload struct {
	AccountID        string    `json:"account_id"`
	VideoID          string    `json:"video_id"`
	Title            *string   `json:"title,omitempty"`
	Description      *string   `json:"description,omitempty"`
	Tags             *[]string `json:"tags,omitempty"`
	CategoryID       *string   `json:"category_id,omitempty"`
	ThumbnailAssetID string    `json:"thumbnail_asset_id,omitempty"`
}

func validTitle(t string) bool {
	return strings.TrimSpace(t) != "" && utf8.RuneCountInString(t) <= 100 && !strings.ContainsAny(t, "<>")
}
func validDescription(t string) bool { return len(t) <= 5000 && !strings.ContainsAny(t, "<>") }
func validTags(tags []string) bool {
	n := 0
	for _, t := range tags {
		n += utf8.RuneCountInString(t) + 3
		if strings.TrimSpace(t) == "" {
			return false
		}
	}
	return n <= 500
}
func (m *YouTubeManager) thumbnail(ctx context.Context, id string) (string, error) {
	if id == "" {
		return "", nil
	}
	a, _, err := m.thumbnailSnapshot(ctx, id)
	if err != nil {
		return "", err
	}
	return filepath.Join(m.library.Path, a.Filename), nil
}

func (m *YouTubeManager) thumbnailSnapshot(ctx context.Context, id string) (jobs.Asset, []byte, error) {
	if id == "" {
		return jobs.Asset{}, nil, nil
	}
	a, file, err := m.library.OpenAsset(ctx, id)
	if err != nil {
		return jobs.Asset{}, nil, err
	}
	defer file.Close()
	kind := assets.MediaType(a.Name)
	if a.Bytes < 4 || a.Bytes > youtube.MaxThumbnailSize || (kind != "image/png" && kind != "image/jpeg") {
		return jobs.Asset{}, nil, jobs.ErrInvalid
	}
	path := filepath.Join(m.library.Path, a.Filename)
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || opened.Size() != a.Bytes {
		return jobs.Asset{}, nil, jobs.ErrConflict
	}
	pathInfo, err := os.Lstat(path)
	if err != nil || !pathInfo.Mode().IsRegular() || !os.SameFile(opened, pathInfo) {
		return jobs.Asset{}, nil, jobs.ErrConflict
	}
	data, err := io.ReadAll(io.LimitReader(file, youtube.MaxThumbnailSize+1))
	if err != nil || int64(len(data)) != a.Bytes || int64(len(data)) > youtube.MaxThumbnailSize {
		return jobs.Asset{}, nil, jobs.ErrConflict
	}
	digest := sha256.Sum256(data)
	if hex.EncodeToString(digest[:]) != a.SHA256 {
		return jobs.Asset{}, nil, jobs.ErrConflict
	}
	pathInfo, err = os.Lstat(path)
	if err != nil || !pathInfo.Mode().IsRegular() || !os.SameFile(opened, pathInfo) {
		return jobs.Asset{}, nil, jobs.ErrConflict
	}
	return a, data, nil
}
func (m *YouTubeManager) Validate(ctx context.Context, r jobs.Request) error {
	switch r.Kind {
	case "youtube_playlist_add":
		return m.validatePlaylist(ctx, r)
	case "youtube_upload":
		var p uploadPayload
		if strictJSON(r.Payload, &p) != nil || !validTitle(p.Title) || !validDescription(p.Description) || !validTags(p.Tags) || p.MadeForKids == nil {
			return jobs.ErrInvalid
		}
		if p.CategoryID != "" && !categoryID.MatchString(p.CategoryID) {
			return jobs.ErrInvalid
		}
		if p.Privacy != "" && p.Privacy != youtube.Private && p.Privacy != youtube.Unlisted && !(p.Privacy == youtube.Public && p.ConfirmPublic) {
			return jobs.ErrInvalid
		}
		if _, err := m.store.YouTubeAccount(ctx, p.AccountID); err != nil {
			return err
		}
		a, err := m.store.Asset(ctx, p.AssetID)
		if err != nil {
			return err
		}
		if a.Bytes > youtube.MaxVideoSize || !strings.HasPrefix(assets.MediaType(a.Name), "video/") {
			return jobs.ErrInvalid
		}
		_, err = m.thumbnail(ctx, p.ThumbnailAssetID)
		return err
	case "youtube_metadata", "youtube_thumbnail":
		var p videoEditPayload
		if strictJSON(r.Payload, &p) != nil || !ytVideoID.MatchString(p.VideoID) {
			return jobs.ErrInvalid
		}
		if _, err := m.store.YouTubeAccount(ctx, p.AccountID); err != nil {
			return err
		}
		if r.Kind == "youtube_thumbnail" {
			if p.ThumbnailAssetID == "" || p.Title != nil || p.Description != nil || p.Tags != nil || p.CategoryID != nil {
				return jobs.ErrInvalid
			}
			_, err := m.thumbnail(ctx, p.ThumbnailAssetID)
			return err
		}
		if p.ThumbnailAssetID != "" || (p.Title == nil && p.Description == nil && p.Tags == nil && p.CategoryID == nil) {
			return jobs.ErrInvalid
		}
		if (p.Title != nil && !validTitle(*p.Title)) || (p.Description != nil && !validDescription(*p.Description)) || (p.Tags != nil && !validTags(*p.Tags)) || (p.CategoryID != nil && !categoryID.MatchString(*p.CategoryID)) {
			return jobs.ErrInvalid
		}
		return nil
	default:
		return jobs.ErrInvalid
	}
}
func (m *YouTubeManager) Handlers() map[string]jobs.Handler {
	return map[string]jobs.Handler{"youtube_upload": m.upload, "youtube_metadata": m.edit, "youtube_thumbnail": m.edit, "youtube_playlist_add": m.addPlaylist}
}

func (m *YouTubeManager) beginEffect(ctx context.Context, j jobs.Job) error {
	if j.LeaseToken == "" {
		return jobs.ErrLeaseLost
	}
	return m.store.BeginEffect(ctx, j.ID, j.LeaseToken)
}

func canceledBeforeEffect(err error) jobs.Outcome {
	if errors.Is(err, jobs.ErrCancelRequested) {
		return jobs.Outcome{State: jobs.Canceled, Message: "Canceled before the YouTube change began."}
	}
	return jobs.Outcome{State: jobs.NeedsReview, Message: "Could not confirm the job lease before a YouTube change."}
}

type checkpointStore struct {
	blob            oauth.BytesStore
	key             string
	progress        func(int) error
	requireExisting bool
}

func (s checkpointStore) Load(ctx context.Context, key string) (youtube.Checkpoint, error) {
	var cp youtube.Checkpoint
	if key != s.key {
		return cp, jobs.ErrInvalid
	}
	b, err := s.blob.Load(ctx)
	if errors.Is(err, oauth.ErrNoProtectedData) {
		if s.requireExisting {
			return cp, errors.New("existing upload checkpoint missing; new upload forbidden")
		}
		return cp, youtube.ErrCheckpointNotFound
	}
	if err != nil {
		return cp, err
	}
	defer clear(b)
	err = json.Unmarshal(b, &cp)
	return cp, err
}
func (s checkpointStore) Save(ctx context.Context, key string, cp youtube.Checkpoint) error {
	if key != s.key {
		return jobs.ErrInvalid
	}
	b, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	defer clear(b)
	if err = s.blob.Save(ctx, b); err != nil {
		return err
	}
	if s.progress != nil && cp.SourceSize > 0 {
		p := int(5 + 94*cp.Offset/cp.SourceSize)
		if p > 99 {
			p = 99
		}
		err = s.progress(p)
		// Once the provider identity is durably saved, progress/cancel is
		// not part of the checkpoint's commit. Do not discard known success.
		if cp.Video.ID != "" {
			return nil
		}
		return err
	}
	return nil
}
func (m *YouTubeManager) checkpoint(account, id string, progress func(int) error) (checkpointStore, error) {
	if !localID.MatchString(account) || !localID.MatchString(id) {
		return checkpointStore{}, jobs.ErrInvalid
	}
	b, err := m.protected(filepath.Join(m.root, "checkpoints", account+"-"+id+".dpapi"))
	return checkpointStore{blob: b, key: id, progress: progress}, err
}
func (m *YouTubeManager) CanResume(ctx context.Context, j jobs.Job) error {
	var p uploadPayload
	if j.Kind != "youtube_upload" || (j.State != jobs.NeedsReview && j.State != jobs.WaitingSpace) || strictJSON(j.Payload, &p) != nil {
		return jobs.ErrConflict
	}
	if j.State == jobs.WaitingSpace && !j.FreshUploadRetry {
		return jobs.ErrConflict
	}
	cp, err := m.checkpoint(p.AccountID, j.ID, nil)
	if err != nil {
		return err
	}
	saved, err := cp.Load(ctx, j.ID)
	if errors.Is(err, youtube.ErrCheckpointNotFound) && j.State == jobs.WaitingSpace && j.FreshUploadRetry {
		return nil
	}
	if err != nil || saved.SourceVerificationFailed || (saved.Video.ID != "" && !validCompletedCheckpoint(saved)) || (saved.Video.ID == "" && !youtube.ValidResumableCheckpoint(saved)) {
		return jobs.ErrConflict
	}
	return nil
}

func validCompletedCheckpoint(cp youtube.Checkpoint) bool {
	return !cp.SourceVerificationFailed && ytVideoID.MatchString(cp.Video.ID) && cp.SourceSize > 0 && cp.Offset == cp.SourceSize && cp.SessionURL == ""
}

// A completed protected checkpoint is a durable remote video identity. On an
// explicit resume, do not open the original media or call videos.insert again.
// Recheck ownership and the requested visibility before any thumbnail mutation.
func (m *YouTubeManager) resumeCompletedUpload(ctx context.Context, j jobs.Job, a jobs.YouTubeAccount, yt *youtube.Client, p uploadPayload, cp youtube.Checkpoint, thumbnail []byte, progress func(int) error) jobs.Outcome {
	if !validCompletedCheckpoint(cp) {
		return reviewVideo(cp.Video, errors.New("completed upload checkpoint is invalid; review required"))
	}
	v, err := yt.GetVideo(ctx, cp.Video.ID)
	if err != nil {
		return reviewVideo(cp.Video, err)
	}
	if v.Snippet.ChannelID != a.ChannelID {
		return reviewVideo(v, errors.New("uploaded video channel is unverified"))
	}
	wanted := p.Privacy
	if wanted == "" {
		wanted = youtube.Private
	}
	if v.Status.Privacy != wanted || (wanted == youtube.Public && !p.ConfirmPublic) {
		return reviewVideo(v, youtube.ErrPrivacyMismatch)
	}
	if err = progress(99); err != nil && p.ThumbnailAssetID != "" {
		return reviewVideo(v, err)
	}
	return m.completeUpload(ctx, j, yt, p, v, thumbnail)
}

// Send only the digest-verified image snapshot chosen before the upload.
// The transport guard runs after provider ownership reads, not before them.
func (m *YouTubeManager) completeUpload(ctx context.Context, j jobs.Job, yt *youtube.Client, p uploadPayload, v youtube.Video, thumbnail []byte) jobs.Outcome {
	if p.ThumbnailAssetID != "" {
		var err error
		if len(thumbnail) == 0 {
			err = jobs.ErrConflict
		} else {
			guarded := youtube.WithMutationGuard(ctx, func(effectCtx context.Context) error { return m.beginEffect(effectCtx, j) })
			err = yt.SetThumbnailBytes(guarded, v.ID, thumbnail)
		}
		if err != nil {
			data, _ := json.Marshal(map[string]any{"video": v, "thumbnail_set": false, "review_stage": "thumbnail"})
			return jobs.Outcome{State: jobs.NeedsReview, Result: data, Message: "video uploaded; thumbnail failed: " + err.Error()}
		}
	}
	data, _ := json.Marshal(map[string]any{"video": v, "thumbnail_set": p.ThumbnailAssetID != ""})
	return jobs.Outcome{State: jobs.Succeeded, Result: data}
}

func (m *YouTubeManager) upload(ctx context.Context, j jobs.Job, progress func(int) error) jobs.Outcome {
	return m.runUpload(ctx, j, progress, m.client)
}

func (m *YouTubeManager) runUpload(ctx context.Context, j jobs.Job, progress func(int) error, client func(context.Context, string) (jobs.YouTubeAccount, *youtube.Client, error)) jobs.Outcome {
	var priorVideo youtube.Video
	hasHistory := j.Attempts > 1 && !j.FreshUploadRetry
	preflight := func(err error) jobs.Outcome {
		if hasHistory {
			return reviewVideo(priorVideo, err)
		}
		return fail(err)
	}
	var p uploadPayload
	if strictJSON(j.Payload, &p) != nil {
		return preflight(jobs.ErrInvalid)
	}
	release, err := m.acquireJob(ctx, p.AccountID)
	if err != nil {
		return preflight(err)
	}
	defer release()
	cp, err := m.checkpoint(p.AccountID, j.ID, progress)
	if err != nil {
		return preflight(err)
	}
	saved, err := cp.Load(ctx, j.ID)
	switch {
	case errors.Is(err, youtube.ErrCheckpointNotFound):
		if hasHistory {
			return preflight(errors.New("existing upload checkpoint missing; new upload forbidden"))
		}
	case err != nil:
		return reviewVideo(priorVideo, err)
	default:
		hasHistory = true
		cp.requireExisting = true
		priorVideo = saved.Video
		if saved.SourceVerificationFailed || (saved.Video.ID != "" && !validCompletedCheckpoint(saved)) || (saved.Video.ID == "" && !youtube.ValidResumableCheckpoint(saved)) {
			return preflight(errors.New("upload checkpoint is invalid; review required"))
		}
	}
	if saved.Video.ID != "" {
		_, thumbnail, thumbErr := m.thumbnailSnapshot(ctx, p.ThumbnailAssetID)
		if thumbErr != nil {
			return reviewVideo(saved.Video, thumbErr)
		}
		a, yt, clientErr := client(ctx, p.AccountID)
		if clientErr != nil {
			return preflight(clientErr)
		}
		return m.resumeCompletedUpload(ctx, j, a, yt, p, saved, thumbnail, progress)
	}
	settings, err := m.store.Resources(ctx)
	if err != nil {
		return preflight(err)
	}
	free, err := m.library.FreeBytes()
	if err != nil {
		return preflight(err)
	}
	if free <= uint64(m.library.Reserve) {
		if hasHistory {
			return reviewVideo(priorVideo, assets.ErrSpace)
		}
		return jobs.Outcome{State: jobs.WaitingSpace, Message: "Insufficient free disk space before upload."}
	}
	asset, fileHandle, err := m.library.OpenAsset(ctx, p.AssetID)
	if err != nil {
		return preflight(err)
	}
	defer fileHandle.Close()
	if asset.Bytes < 1 || asset.Bytes > youtube.MaxVideoSize || !strings.HasPrefix(assets.MediaType(asset.Name), "video/") {
		return preflight(jobs.ErrInvalid)
	}
	file := filepath.Join(m.library.Path, asset.Filename)
	fileInfo, err := fileHandle.Stat()
	pathInfo, pathErr := os.Lstat(file)
	if err != nil || pathErr != nil || !fileInfo.Mode().IsRegular() || fileInfo.Size() != asset.Bytes || !pathInfo.Mode().IsRegular() || !os.SameFile(fileInfo, pathInfo) {
		return preflight(jobs.ErrConflict)
	}
	size := fileInfo.Size()
	digest := asset.SHA256
	if size != asset.Bytes || len(digest) != 64 {
		return preflight(jobs.ErrConflict)
	}
	absolute, err := filepath.Abs(file)
	if err != nil {
		return preflight(err)
	}
	if cp.requireExisting && (saved.SourcePath != absolute || saved.SourceSize != size || saved.SourceModifiedUnixNano != fileInfo.ModTime().UnixNano() || saved.SourceSHA256 != digest) {
		return preflight(youtube.ErrSourceChanged)
	}
	_, thumbnail, err := m.thumbnailSnapshot(ctx, p.ThumbnailAssetID)
	if err != nil {
		return preflight(err)
	}
	a, yt, err := client(ctx, p.AccountID)
	if err != nil {
		return preflight(err)
	}
	if err = progress(5); err != nil {
		if errors.Is(err, jobs.ErrCancelRequested) {
			return canceledBeforeEffect(err)
		}
		return preflight(err)
	}
	effectStarted := false
	guarded := youtube.WithMutationGuard(ctx, func(effectCtx context.Context) error {
		err := m.beginEffect(effectCtx, j)
		if err == nil {
			effectStarted = true
		}
		return err
	})
	v, err := yt.Upload(guarded, youtube.UploadRequest{Key: j.ID, Path: absolute, File: fileHandle, ExpectedSHA256: asset.SHA256, BytesPerSecond: settings.UploadBytesPerSecond, Metadata: youtube.Metadata{Title: p.Title, Description: p.Description, Tags: p.Tags, CategoryID: p.CategoryID, Privacy: p.Privacy, AllowPublic: p.ConfirmPublic, MadeForKids: p.MadeForKids}}, cp)
	// Never create a fresh upload automatically after possible remote effects.
	if err != nil {
		if errors.Is(err, jobs.ErrCancelRequested) && !effectStarted && !hasHistory {
			return canceledBeforeEffect(err)
		}
		return reviewVideo(v, err)
	}
	if !ytVideoID.MatchString(v.ID) || v.Snippet.ChannelID != a.ChannelID {
		return reviewVideo(v, errors.New("uploaded video channel is unverified"))
	}
	if err = progress(99); err != nil && p.ThumbnailAssetID != "" {
		return reviewVideo(v, err)
	}
	return m.completeUpload(ctx, j, yt, p, v, thumbnail)
}
func reviewVideo(v youtube.Video, err error) jobs.Outcome {
	var data json.RawMessage
	if v.ID != "" {
		data, _ = json.Marshal(map[string]any{"video": v})
	}
	return jobs.Outcome{State: jobs.NeedsReview, Result: data, Message: err.Error()}
}
func (m *YouTubeManager) edit(ctx context.Context, j jobs.Job, progress func(int) error) jobs.Outcome {
	var p videoEditPayload
	if strictJSON(j.Payload, &p) != nil {
		return fail(jobs.ErrInvalid)
	}
	release, err := m.acquireJob(ctx, p.AccountID)
	if err != nil {
		return fail(err)
	}
	defer release()
	var thumbnail []byte
	if j.Kind == "youtube_thumbnail" {
		_, thumbnail, err = m.thumbnailSnapshot(ctx, p.ThumbnailAssetID)
		if err != nil {
			return fail(err)
		}
	}
	a, yt, err := m.client(ctx, p.AccountID)
	if err != nil {
		return fail(err)
	}
	v, err := yt.GetVideo(ctx, p.VideoID)
	if err != nil {
		return fail(err)
	}
	if v.Snippet.ChannelID != a.ChannelID {
		return fail(errors.New("video does not belong to verified channel"))
	}
	guarded := youtube.WithMutationGuard(ctx, func(effectCtx context.Context) error { return m.beginEffect(effectCtx, j) })
	if j.Kind == "youtube_thumbnail" {
		if err = yt.SetThumbnailBytes(guarded, p.VideoID, thumbnail); err != nil {
			if errors.Is(err, jobs.ErrCancelRequested) {
				return canceledBeforeEffect(err)
			}
			return reviewVideo(v, err)
		}
	} else {
		v, err = yt.UpdateMetadata(guarded, p.VideoID, youtube.MetadataPatch{Title: p.Title, Description: p.Description, Tags: p.Tags, CategoryID: p.CategoryID})
		if err != nil {
			if errors.Is(err, jobs.ErrCancelRequested) {
				return canceledBeforeEffect(err)
			}
			return reviewVideo(v, err)
		}
	}
	data, _ := json.Marshal(map[string]any{"video": v})
	return jobs.Outcome{State: jobs.Succeeded, Result: data}
}
func (s *Server) youtubeAccounts(w http.ResponseWriter, r *http.Request) {
	a, err := s.Store.YouTubeAccounts(r.Context())
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 200, map[string]any{"items": a})
}
func (s *Server) createYouTubeAccount(w http.ResponseWriter, r *http.Request) {
	var p accountInput
	if err := readJSON(w, r, &p); err != nil {
		s.failure(w, err)
		return
	}
	a, err := s.YouTube.Create(r.Context(), p)
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 201, a)
}
func (s *Server) deleteYouTubeAccount(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	if err := s.YouTube.Delete(ctx, r.PathValue("id")); err != nil {
		s.failure(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
func (s *Server) authorizeYouTube(w http.ResponseWriter, r *http.Request) {
	u, err := s.YouTube.Authorize(r.Context(), r.PathValue("id"))
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 202, map[string]string{"authorization_url": u, "status": "authorizing"})
}
func (s *Server) verifyYouTube(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	status, err := s.YouTube.Verify(ctx, r.PathValue("id"))
	if err != nil {
		if errors.Is(err, jobs.ErrInvalid) || errors.Is(err, jobs.ErrNotFound) || errors.Is(err, jobs.ErrConflict) {
			s.failure(w, err)
		} else {
			jsonResponse(w, http.StatusBadGateway, map[string]string{"error": "YouTube account verification failed; reconnect or check the configured channel."})
		}
		return
	}
	jsonResponse(w, http.StatusOK, status)
}
func (s *Server) youtubeStatus(w http.ResponseWriter, r *http.Request) {
	x, err := s.YouTube.Status(r.Context(), r.PathValue("id"))
	if err != nil {
		s.failure(w, err)
		return
	}
	jsonResponse(w, 200, x)
}
