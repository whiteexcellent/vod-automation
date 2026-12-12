package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/oauth"
	"github.com/whiteexcellent/vod-automation/internal/youtube"
)

// The fixture replaces protected storage with isolated memory. No Google
// account, credentials, real media or production storage is used.
type youtubeTestBlob struct{ data []byte }

func (b *youtubeTestBlob) Load(context.Context) ([]byte, error) {
	if b.data == nil {
		return nil, oauth.ErrNoProtectedData
	}
	return bytes.Clone(b.data), nil
}
func (b *youtubeTestBlob) Save(_ context.Context, data []byte) error {
	b.data = bytes.Clone(data)
	return nil
}
func (b *youtubeTestBlob) Delete(context.Context) error { b.data = nil; return nil }

func newYouTubeTestManager(t *testing.T) *YouTubeManager {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	store, err := jobs.Open(ctx, filepath.Join(dir, "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	library, err := assets.Open(filepath.Join(dir, "media"), store, 0, 4*assets.MiB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { library.Close() })
	blobs := map[string]*youtubeTestBlob{}
	return &YouTubeManager{root: filepath.Join(dir, "youtube"), ctx: ctx, store: store, library: library,
		busy: map[string]bool{}, auth: map[string]string{}, protected: func(path string) (oauth.BytesStore, error) {
			if blobs[path] == nil {
				blobs[path] = &youtubeTestBlob{}
			}
			return blobs[path], nil
		}}
}

func TestYouTubeDesktopImportAPI(t *testing.T) {
	m := newYouTubeTestManager(t)
	ctx := context.Background()
	s := &Server{Store: m.store, YouTube: m, Logger: slog.Default()}
	const id = "1234567890-test.apps.googleusercontent.com"
	const secret = "fake-secret-for-test"
	channel := "UC" + strings.Repeat("A", 22)
	base := `{"label":"Example","channel_id":"` + channel + `",`
	installed := `{"installed":{"client_id":"` + id + `","client_secret":"` + secret + `","redirect_uris":["http://localhost"],"token_uri":"https://example.invalid/token"}}`
	request := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/youtube/accounts", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.createYouTubeAccount(w, r)
		if strings.Contains(w.Body.String(), secret) || strings.Contains(w.Body.String(), id) {
			t.Fatal("client credentials exposed in response")
		}
		return w
	}
	for _, body := range []string{
		base + `"desktop_client":` + strings.Replace(installed, `"installed"`, `"web"`, 1) + `}`,
		base + `"desktop_client":` + installed + `,"client_id":"manual"}`,
		base + `"desktop_client":null}`,
	} {
		if w := request(body); w.Code != http.StatusBadRequest {
			t.Fatalf("invalid account accepted: status %d", w.Code)
		}
	}
	if list, err := m.store.YouTubeAccounts(ctx); err != nil || len(list) != 0 {
		t.Fatal("invalid input created an account")
	}
	w := request(base + `"desktop_client":` + installed + `}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("import rejected: status %d", w.Code)
	}
	var account jobs.YouTubeAccount
	if err := json.Unmarshal(w.Body.Bytes(), &account); err != nil || account.ChannelID != channel || account.Label != "Example" {
		t.Fatal("wrong imported account metadata")
	}
	c, err := m.credential(ctx, account.ID)
	if err != nil || c.ClientID != id || c.ClientSecret != secret {
		t.Fatal("imported credentials missing from protected storage")
	}
	status, err := m.Status(ctx, account.ID)
	if err != nil || status["status"] != "not_connected" {
		t.Fatal("configuration import incorrectly reported a connected account")
	}
	manualBase := strings.Replace(base, channel, "UC"+strings.Repeat("B", 22), 1)
	if w := request(manualBase + `"client_id":"manual-client","client_secret":"manual-secret"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid manual client accepted: status %d", w.Code)
	}
	if w := request(manualBase + `"client_id":"manual-client.apps.googleusercontent.com","client_secret":"manual-secret"}`); w.Code != http.StatusCreated {
		t.Fatalf("manual onboarding regressed: status %d", w.Code)
	}
}

func TestYouTubeCompletedCheckpointRetriesOnlyThumbnail(t *testing.T) {
	m := newYouTubeTestManager(t)
	ctx := context.Background()
	account := jobs.YouTubeAccount{ID: strings.Repeat("a", 32), Label: "Mock", ChannelID: "UC" + strings.Repeat("A", 22)}
	const videoID = "MockVideo01"
	var pngBytes bytes.Buffer
	if err := png.Encode(&pngBytes, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	thumbnail, err := m.library.Import(ctx, "cover.png", int64(pngBytes.Len()), bytes.NewReader(pngBytes.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.store.AddYouTubeAccount(ctx, account); err != nil {
		t.Fatal(err)
	}
	var thumbs, lookups, unexpected atomic.Int32
	var wrongOwner, wrongPrivacy, failThumb atomic.Bool
	failThumb.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer mock-token" {
			t.Error("missing mock token")
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/channels":
			if r.URL.Query().Get("mine") != "true" {
				t.Error("unexpected channel verification")
			}
			fmt.Fprintf(w, `{"items":[{"id":%q}]}`, account.ChannelID)
		case r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/videos":
			lookups.Add(1)
			if r.URL.Query().Get("id") != videoID {
				t.Error("unexpected video identity")
			}
			owner, privacy := account.ChannelID, "private"
			if wrongOwner.Load() {
				owner = "UC" + strings.Repeat("B", 22)
			}
			if wrongPrivacy.Load() {
				privacy = "public"
			}
			fmt.Fprintf(w, `{"items":[{"id":%q,"snippet":{"channelId":%q},"status":{"privacyStatus":%q}}]}`, videoID, owner, privacy)
		case r.Method == http.MethodPost && r.URL.Path == "/upload/youtube/v3/thumbnails/set":
			thumbs.Add(1)
			body, e := io.ReadAll(r.Body)
			if e != nil || !bytes.Equal(body, pngBytes.Bytes()) || r.URL.Query().Get("videoId") != videoID || r.Header.Get("Content-Type") != "image/png" {
				t.Error("incorrect thumbnail mutation")
			}
			if failThumb.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
			} else {
				w.WriteHeader(http.StatusOK)
			}
		default:
			unexpected.Add(1)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	client, err := youtube.NewClient(youtube.Config{BaseURL: server.URL + "/youtube/v3", UploadBaseURL: server.URL + "/upload/youtube/v3", HTTPClient: server.Client(), ExpectedChannelID: account.ChannelID, TokenSource: func(context.Context) (string, error) { return "mock-token", nil }})
	if err != nil {
		t.Fatal(err)
	}
	clientCalls := 0
	connect := func(_ context.Context, id string) (jobs.YouTubeAccount, *youtube.Client, error) {
		clientCalls++
		if id != account.ID {
			t.Fatal("checkpoint resolved the wrong account")
		}
		return account, client, nil
	}
	// No video asset exists, so a full-upload code path would fail before any
	// thumbnail request. The completed checkpoint alone permits the retry.
	kids := false
	p := uploadPayload{AccountID: account.ID, AssetID: strings.Repeat("f", 32), ThumbnailAssetID: thumbnail.ID, Title: "Example", MadeForKids: &kids}
	payload, _ := json.Marshal(p)
	created, _, err := m.store.Create(ctx, jobs.Request{Kind: "youtube_upload", Key: "completed-checkpoint-test-0001", Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	j, err := m.store.Claim(ctx, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if j.ID != created.ID {
		t.Fatal("claimed a different test job")
	}
	j.Attempts = 2
	cp, err := m.checkpoint(account.ID, j.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	completed := youtube.Checkpoint{SourceSize: 1024, Offset: 1024, SourcePath: filepath.Join(t.TempDir(), "missing.mp4"), Video: youtube.Video{ID: videoID, Snippet: youtube.Snippet{ChannelID: account.ChannelID}, Status: youtube.Status{Privacy: youtube.Private}}}
	if err := cp.Save(ctx, j.ID, completed); err != nil {
		t.Fatal(err)
	}
	retry := j
	retry.State = jobs.NeedsReview
	if err := m.CanResume(ctx, retry); err != nil {
		t.Fatal(err)
	}
	progress := func(int) error { return nil }
	first := m.runUpload(ctx, j, progress, connect)
	if first.State != jobs.NeedsReview || !strings.Contains(string(first.Result), `"review_stage":"thumbnail"`) || !strings.Contains(string(first.Result), videoID) || thumbs.Load() != 1 {
		t.Fatalf("thumbnail failure did not preserve the existing video: %+v", first)
	}
	failThumb.Store(false)
	j.Attempts++
	second := m.runUpload(ctx, j, progress, connect)
	if second.State != jobs.Succeeded || !strings.Contains(string(second.Result), `"thumbnail_set":true`) || thumbs.Load() != 2 || lookups.Load() != 4 {
		t.Fatalf("thumbnail retry failed: %+v", second)
	}
	wrongOwner.Store(true)
	if out := m.runUpload(ctx, j, progress, connect); out.State != jobs.NeedsReview || thumbs.Load() != 2 {
		t.Fatal("thumbnail mutation allowed for the wrong channel")
	}
	wrongOwner.Store(false)
	wrongPrivacy.Store(true)
	if out := m.runUpload(ctx, j, progress, connect); out.State != jobs.NeedsReview || thumbs.Load() != 2 {
		t.Fatal("thumbnail mutation allowed after visibility mismatch")
	}
	wrongPrivacy.Store(false)
	if out := m.runUpload(ctx, j, func(int) error { return jobs.ErrLeaseLost }, connect); out.State != jobs.NeedsReview || thumbs.Load() != 2 {
		t.Fatal("thumbnail mutation allowed after losing the job lease")
	}
	path, err := m.library.LocalPath(ctx, thumbnail.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte{'X'}, pngBytes.Len()), 0600); err != nil {
		t.Fatal(err)
	}
	if out := m.runUpload(ctx, j, progress, connect); out.State != jobs.NeedsReview || thumbs.Load() != 2 {
		t.Fatal("corrupted thumbnail was sent")
	}
	// A missing protected checkpoint may never be interpreted as a fresh upload.
	before := clientCalls
	j.ID = strings.Repeat("c", 32)
	if err := m.CanResume(ctx, j); !errors.Is(err, jobs.ErrConflict) {
		t.Fatal("resume accepted a missing checkpoint")
	}
	if out := m.runUpload(ctx, j, progress, connect); out.State != jobs.NeedsReview || clientCalls != before || unexpected.Load() != 0 {
		t.Fatal("missing checkpoint performed remote work, or retry sent a video upload request")
	}
}
