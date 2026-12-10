package youtube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

type memoryStore struct {
	data         map[string]Checkpoint
	failComplete bool
}

func (s *memoryStore) Load(_ context.Context, key string) (Checkpoint, error) {
	p, ok := s.data[key]
	if !ok {
		return Checkpoint{}, ErrCheckpointNotFound
	}
	return p, nil
}
func (s *memoryStore) Save(_ context.Context, key string, p Checkpoint) error {
	if s.failComplete && p.Video.ID != "" {
		return errors.New("simulated disk failure")
	}
	s.data[key] = p
	return nil
}
func testClient(t *testing.T, server *httptest.Server, retries int) *Client {
	t.Helper()
	c, err := NewClient(Config{BaseURL: server.URL + "/youtube/v3", UploadBaseURL: server.URL + "/upload/youtube/v3", HTTPClient: server.Client(), TokenSource: func(context.Context) (string, error) { return "mock-token", nil }, ChunkSize: ChunkAlignment, MaxRetries: retries})
	if err != nil {
		t.Fatal(err)
	}
	return c
}
func fixture(t *testing.T, n int) (string, []byte) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "video.mp4")
	b := make([]byte, n)
	for i := range b {
		b[i] = byte((i*17 + i/251) % 256)
	}
	if err := os.WriteFile(p, b, 0600); err != nil {
		t.Fatal(err)
	}
	return p, b
}
func completion(w http.ResponseWriter, privacy string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_, _ = fmt.Fprintf(w, `{"id":"video-test","snippet":{"title":"Test","categoryId":"22"},"status":{"privacyStatus":%q}}`, privacy)
}
func ack(w http.ResponseWriter, n int) {
	if n > 0 {
		w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", n-1))
	}
	w.WriteHeader(http.StatusPermanentRedirect)
}
func verifyChunk(t *testing.T, r *http.Request, data []byte, start int) []byte {
	t.Helper()
	chunk, err := io.ReadAll(r.Body)
	if err != nil {
		t.Errorf("chunk read: %v", err)
		return nil
	}
	end := start + len(chunk)
	if start < 0 || end > len(data) || len(chunk) == 0 {
		t.Errorf("bad chunk size %d at %d", len(chunk), start)
		return nil
	}
	if !bytes.Equal(chunk, data[start:end]) {
		t.Errorf("wrong bytes at %d", start)
	}
	if got, want := r.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-%d/%d", start, end-1, len(data)); got != want {
		t.Errorf("range %q; want %q", got, want)
	}
	if r.ContentLength != int64(len(chunk)) {
		t.Errorf("wrong content length")
	}
	if end < len(data) && int64(len(chunk))%ChunkAlignment != 0 {
		t.Errorf("unaligned chunk")
	}
	return chunk
}

func TestUploadRestartUsesRemoteOffset(t *testing.T) {
	ctx := context.Background()
	path, data := fixture(t, int(2*ChunkAlignment+17))
	store := &memoryStore{data: map[string]Checkpoint{}}
	var server *httptest.Server
	offset, posts, puts, probes := 0, 0, 0, 0
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer mock-token" {
			t.Error("missing bearer token")
		}
		if r.Method == http.MethodPost {
			posts++
			if r.URL.Path != "/upload/youtube/v3/videos" || r.URL.Query().Get("uploadType") != "resumable" || r.URL.Query().Get("notifySubscribers") != "false" {
				t.Error("unexpected start request")
			}
			if r.Header.Get("X-Upload-Content-Length") != strconv.Itoa(len(data)) || r.Header.Get("X-Upload-Content-Type") != "video/mp4" {
				t.Error("missing upload metadata")
			}
			var v struct {
				Status  Status  `json:"status"`
				Snippet Snippet `json:"snippet"`
			}
			if err := json.NewDecoder(r.Body).Decode(&v); err != nil || v.Status.Privacy != Private || v.Snippet.Title != "Test" {
				t.Errorf("unexpected metadata %+v, %v", v, err)
			}
			w.Header().Set("Location", server.URL+"/upload/youtube/v3/videos?upload_id=secret-session")
			w.WriteHeader(http.StatusOK)
			return
		}
		if _, ok := store.data["job"]; !ok {
			t.Error("bytes sent before checkpoint persisted")
		}
		if r.URL.Query().Get("upload_id") != "secret-session" {
			t.Error("incorrect session")
		}
		if r.Header.Get("Content-Range") == fmt.Sprintf("bytes */%d", len(data)) {
			probes++
			if r.ContentLength != 0 {
				t.Error("probe has payload")
			}
			ack(w, offset)
			return
		}
		puts++
		chunk := verifyChunk(t, r, data, offset)
		if puts == 2 {
			offset += len(chunk) / 2
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		offset += len(chunk)
		if offset == len(data) {
			completion(w, "private")
			return
		}
		ack(w, offset)
	}))
	defer server.Close()
	req := UploadRequest{Key: "job", Path: path, Metadata: Metadata{Title: "Test"}}
	_, err := testClient(t, server, -1).Upload(ctx, req, store)
	if !errors.Is(err, ErrRetryExhausted) {
		t.Fatalf("first upload: %v", err)
	}
	if cp := store.data["job"]; cp.Offset != ChunkAlignment || cp.SessionURL == "" || cp.Video.ID != "" {
		t.Fatalf("incorrect checkpoint offset %d", cp.Offset)
	}
	v, err := testClient(t, server, -1).Upload(ctx, req, store)
	if err != nil || v.ID != "video-test" {
		t.Fatalf("resume: %+v %v", v, err)
	}
	cp := store.data["job"]
	if cp.Offset != int64(len(data)) || cp.SessionURL != "" || cp.Video.ID != v.ID {
		t.Fatal("completion not saved")
	}
	if posts != 1 || probes != 1 || puts != 3 {
		t.Fatalf("posts=%d probes=%d puts=%d", posts, probes, puts)
	}
	// Repeated invocation is idempotent after completion.
	if v, err = testClient(t, server, -1).Upload(ctx, req, store); err != nil || v.ID != "video-test" || posts != 1 || probes != 1 || puts != 3 {
		t.Fatalf("completed resume: %v", err)
	}
}

func TestUploadRecoversRemoteCompletionAfterSaveFailure(t *testing.T) {
	path, data := fixture(t, 29)
	store := &memoryStore{data: map[string]Checkpoint{}, failComplete: true}
	posts, puts, probes := 0, 0, 0
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts++
			w.Header().Set("Location", server.URL+"/upload/youtube/v3/videos?upload_id=abc")
			return
		}
		if strings.HasPrefix(r.Header.Get("Content-Range"), "bytes */") {
			probes++
			completion(w, "private")
			return
		}
		puts++
		verifyChunk(t, r, data, 0)
		completion(w, "private")
	}))
	defer server.Close()
	req := UploadRequest{Key: "job", Path: path, Metadata: Metadata{Title: "Test"}}
	v, err := testClient(t, server, -1).Upload(context.Background(), req, store)
	if err == nil || v.ID != "video-test" || store.data["job"].Video.ID != "" {
		t.Fatal("expected remote completion and local save failure")
	}
	store.failComplete = false
	v, err = testClient(t, server, -1).Upload(context.Background(), req, store)
	if err != nil || v.ID != "video-test" || store.data["job"].Video.ID != v.ID || posts != 1 || puts != 1 || probes != 1 {
		t.Fatalf("recovery failed: %v", err)
	}
}

func TestUploadExpiredSessionRequiresReview(t *testing.T) {
	path, _ := fixture(t, 32)
	store := &memoryStore{data: map[string]Checkpoint{}}
	var server *httptest.Server
	posts := 0
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts++
			w.Header().Set("Location", server.URL+"/upload/youtube/v3/videos?upload_id=abc")
			return
		}
		if strings.HasPrefix(r.Header.Get("Content-Range"), "bytes */") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	req := UploadRequest{Key: "job", Path: path, Metadata: Metadata{Title: "Test"}}
	c := testClient(t, server, -1)
	if _, err := c.Upload(context.Background(), req, store); !errors.Is(err, ErrRetryExhausted) {
		t.Fatalf("first: %v", err)
	}
	if _, err := c.Upload(context.Background(), req, store); !errors.Is(err, ErrSessionExpired) {
		t.Fatalf("expired: %v", err)
	}
	if posts != 1 {
		t.Fatal("expired session silently replaced")
	}
}

func TestUploadProbesAfterTransientFailure(t *testing.T) {
	path, data := fixture(t, int(ChunkAlignment+17))
	store := &memoryStore{data: map[string]Checkpoint{}}
	var server *httptest.Server
	offset, puts, probes := 0, 0, 0
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.Header().Set("Location", server.URL+"/upload/youtube/v3/videos?upload_id=abc")
			return
		}
		if strings.HasPrefix(r.Header.Get("Content-Range"), "bytes */") {
			probes++
			ack(w, offset)
			return
		}
		puts++
		offset += len(verifyChunk(t, r, data, offset))
		if puts == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		completion(w, "unlisted")
	}))
	defer server.Close()
	req := UploadRequest{Key: "job", Path: path, Metadata: Metadata{Title: "Test", Privacy: Unlisted}}
	if v, err := testClient(t, server, 1).Upload(context.Background(), req, store); err != nil || v.ID != "video-test" || puts != 2 || probes != 1 {
		t.Fatalf("resume after transient: %v; puts=%d probes=%d", err, puts, probes)
	}
}

func TestUploadRejectsSourceChangeAndUntrustedSession(t *testing.T) {
	path, _ := fixture(t, 32)
	store := &memoryStore{data: map[string]Checkpoint{}}
	externalCalls := 0
	external := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { externalCalls++ }))
	defer external.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", external.URL+"/upload/youtube/v3/videos?upload_id=abc")
	}))
	defer server.Close()
	req := UploadRequest{Key: "job", Path: path, Metadata: Metadata{Title: "Test"}}
	if _, err := testClient(t, server, -1).Upload(context.Background(), req, store); !errors.Is(err, ErrProtocol) {
		t.Fatalf("untrusted location: %v", err)
	}
	if externalCalls != 0 || len(store.data) != 0 {
		t.Fatal("untrusted session contacted or persisted")
	}
	// Build a prior checkpoint through a mock that interrupts before saving any bytes.
	var valid *httptest.Server
	valid = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.Header().Set("Location", valid.URL+"/upload/youtube/v3/videos?upload_id=abc")
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer valid.Close()
	c := testClient(t, valid, -1)
	if _, err := c.Upload(context.Background(), req, store); !errors.Is(err, ErrRetryExhausted) {
		t.Fatalf("first: %v", err)
	}
	req.Metadata.Title = "Changed"
	if _, err := c.Upload(context.Background(), req, store); !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("changed settings: %v", err)
	}
	req.Metadata.Title = "Test"
	if err := os.WriteFile(path, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Upload(context.Background(), req, store); !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("changed file: %v", err)
	}
}

func TestPrivacyMismatchPersistsVideoID(t *testing.T) {
	path, _ := fixture(t, 32)
	store := &memoryStore{data: map[string]Checkpoint{}}
	var server *httptest.Server
	posts := 0
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts++
			w.Header().Set("Location", server.URL+"/upload/youtube/v3/videos?upload_id=abc")
			return
		}
		completion(w, "public")
	}))
	defer server.Close()
	req := UploadRequest{Key: "job", Path: path, Metadata: Metadata{Title: "Test"}}
	c := testClient(t, server, -1)
	for i := 0; i < 2; i++ {
		v, err := c.Upload(context.Background(), req, store)
		if !errors.Is(err, ErrPrivacyMismatch) || v.ID != "video-test" || store.data["job"].Video.ID != v.ID {
			t.Fatalf("privacy mismatch lost completed video: %v", err)
		}
	}
	if posts != 1 {
		t.Fatal("duplicate upload")
	}
}

func TestPublicUploadRequiresPerRequestConfirmation(t *testing.T) {
	path, _ := fixture(t, 32)
	store := &memoryStore{data: map[string]Checkpoint{}}
	posts, puts := 0, 0
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts++
			var body struct {
				Status Status `json:"status"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Status.Privacy != Public {
				t.Error("confirmed public visibility not sent")
			}
			w.Header().Set("Location", server.URL+"/upload/youtube/v3/videos?upload_id=synthetic")
			return
		}
		puts++
		completion(w, "public")
	}))
	defer server.Close()
	c := testClient(t, server, -1)
	req := UploadRequest{Key: "public-job", Path: path, Metadata: Metadata{Title: "Synthetic", Privacy: Public}}
	if _, err := c.Upload(context.Background(), req, store); err == nil || posts != 0 || puts != 0 || len(store.data) != 0 {
		t.Fatal("unconfirmed public upload created remote or local state")
	}
	req.Metadata.AllowPublic = true
	if _, err := c.Upload(context.Background(), req, store); err != nil || posts != 1 || puts != 1 {
		t.Fatalf("confirmed synthetic public upload failed: %v", err)
	}
	req.Key = "another-job"
	req.Metadata.AllowPublic = false
	if _, err := c.Upload(context.Background(), req, store); err == nil || posts != 1 || puts != 1 {
		t.Fatal("confirmation was carried into another upload")
	}
}

func TestMetadataPatchPreservesExistingFields(t *testing.T) {
	updated := false
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_, _ = io.WriteString(w, `{"items":[{"id":"id1","snippet":{"title":"Old","categoryId":"22","description":"Keep me","tags":["x"],"defaultLanguage":"tr","channelId":"server-field"},"status":{"privacyStatus":"private"}}]}`)
		case http.MethodPut:
			var got struct {
				ID      string                     `json:"id"`
				Snippet map[string]json.RawMessage `json:"snippet"`
				Status  json.RawMessage            `json:"status"`
			}
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
				t.Error(err)
			}
			if got.ID != "id1" || r.URL.Query().Get("part") != "snippet" || got.Status != nil || got.Snippet["channelId"] != nil {
				t.Error("unexpected update fields")
			}
			for k, want := range map[string]string{"title": `"New"`, "categoryId": `"22"`, "description": `"Keep me"`, "tags": `["x"]`, "defaultLanguage": `"tr"`} {
				if string(got.Snippet[k]) != want {
					t.Errorf("%s=%s; want %s", k, got.Snippet[k], want)
				}
			}
			updated = true
			_, _ = io.WriteString(w, `{"id":"id1","snippet":{"title":"New"}}`)
		default:
			t.Errorf("unexpected method %s", r.Method)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer s.Close()
	title := "New"
	v, err := testClient(t, s, -1).UpdateMetadata(context.Background(), "id1", MetadataPatch{Title: &title})
	if err != nil || v.Snippet.Title != "New" || !updated {
		t.Fatalf("update: %v", err)
	}
}

func TestThumbnailRawPNGAndLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "thumb.png")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = png.Encode(f, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		b, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(b, want) || r.Method != http.MethodPost || r.Header.Get("Content-Type") != "image/png" || r.URL.Query().Get("videoId") != "id1" || r.URL.Query().Get("uploadType") != "media" {
			t.Error("invalid thumbnail request")
		}
		_, _ = io.WriteString(w, `{"items":[]}`)
	}))
	defer s.Close()
	c := testClient(t, s, -1)
	if err = c.SetThumbnail(context.Background(), "id1", path); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, make([]byte, MaxThumbnailSize+1), 0600); err != nil {
		t.Fatal(err)
	}
	if err = c.SetThumbnail(context.Background(), "id1", path); err == nil || calls != 1 {
		t.Fatal("oversized thumbnail sent")
	}
	if err = os.WriteFile(path, []byte("not an image"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = c.SetThumbnail(context.Background(), "id1", path); err == nil || calls != 1 {
		t.Fatal("invalid thumbnail sent")
	}
	if err = os.WriteFile(path, []byte("\x89PNG\r\n\x1a\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = c.SetThumbnail(context.Background(), "id1", path); err == nil || calls != 1 {
		t.Fatal("signature-only thumbnail sent")
	}
}

func TestRangeParsingRejectsInvalidOffsets(t *testing.T) {
	for _, s := range []string{"bytes=1-3", "bytes=0--2", "bytes=0-+2", "bytes=0-9", "bytes=0-10", "bytes=0-2,4-5", "invalid"} {
		if _, err := acknowledgedOffset(s, 10); !errors.Is(err, ErrProtocol) {
			t.Errorf("accepted %q", s)
		}
	}
	if n, err := acknowledgedOffset("bytes=0-4", 10); err != nil || n != 5 {
		t.Fatalf("range: %d %v", n, err)
	}
	if n, err := acknowledgedOffset("", 10); err != nil || n != 0 {
		t.Fatalf("empty range: %d %v", n, err)
	}
}
