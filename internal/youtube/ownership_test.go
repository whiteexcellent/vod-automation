package youtube

import (
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const ownedChannel = "UCaaaaaaaaaaaaaaaaaaaaaa"
const foreignChannel = "UCbbbbbbbbbbbbbbbbbbbbbb"
const ownedVideoID = "aaaaaaaaaaa"

func boundClient(t *testing.T, s *httptest.Server) *Client {
	t.Helper()
	c, err := NewClient(Config{BaseURL: s.URL + "/youtube/v3", UploadBaseURL: s.URL + "/upload/youtube/v3", HTTPClient: s.Client(), TokenSource: func(context.Context) (string, error) { return "mock-token", nil }, ExpectedChannelID: ownedChannel, ChunkSize: ChunkAlignment, MaxRetries: -1})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestBoundClientRejectsForeignResourceBeforeWrite(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "thumbnail.png")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = png.Encode(f, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	var channel = foreignChannel
	reads, writes := 0, 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			reads++
			if strings.HasSuffix(r.URL.Path, "/channels") {
				fmt.Fprintf(w, `{"items":[{"id":%q}]}`, channel)
				return
			}
			if r.URL.Query().Get("id") != ownedVideoID {
				t.Error("lookup not bound to exact video")
			}
			fmt.Fprintf(w, `{"items":[{"id":%q,"snippet":{"channelId":%q,"title":"Original","categoryId":"22"},"status":{"privacyStatus":"private"}}]}`, ownedVideoID, channel)
			return
		}
		writes++
		if strings.HasSuffix(r.URL.Path, "/thumbnails/set") {
			if r.URL.Query().Get("videoId") != ownedVideoID {
				t.Error("write not bound to exact video")
			}
			io.WriteString(w, `{"items":[]}`)
			return
		}
		fmt.Fprintf(w, `{"id":%q,"snippet":{"channelId":%q,"title":"Changed"}}`, ownedVideoID, channel)
	}))
	defer s.Close()
	c := boundClient(t, s)
	title := "Changed"
	if _, err := c.MyChannel(ctx); !errors.Is(err, ErrOwnershipMismatch) {
		t.Fatalf("foreign identity: %v", err)
	}
	if _, err := c.GetVideo(ctx, ownedVideoID); !errors.Is(err, ErrOwnershipMismatch) {
		t.Fatalf("foreign video: %v", err)
	}
	if _, err := c.UpdateMetadata(ctx, ownedVideoID, MetadataPatch{Title: &title}); !errors.Is(err, ErrOwnershipMismatch) {
		t.Fatalf("foreign metadata: %v", err)
	}
	if err := c.SetThumbnail(ctx, ownedVideoID, path); !errors.Is(err, ErrOwnershipMismatch) {
		t.Fatalf("foreign thumbnail: %v", err)
	}
	if writes != 0 || reads != 4 {
		t.Fatalf("unexpected calls: reads=%d writes=%d", reads, writes)
	}
	channel = ownedChannel
	if _, err := c.UpdateMetadata(ctx, ownedVideoID, MetadataPatch{Title: &title}); err != nil {
		t.Fatal(err)
	}
	if err := c.SetThumbnail(ctx, ownedVideoID, path); err != nil {
		t.Fatal(err)
	}
	if writes != 2 || reads != 7 {
		t.Fatalf("expected exact owned writes: reads=%d writes=%d", reads, writes)
	}
}

func TestAmbiguousFinalResponseResumesExistingSession(t *testing.T) {
	for _, delayed := range []bool{false, true} {
		t.Run(fmt.Sprintf("deferred_confirmation_%t", delayed), func(t *testing.T) {
			testAmbiguousCompletion(t, delayed)
		})
	}
}

func testAmbiguousCompletion(t *testing.T, delayed bool) {
	t.Helper()
	ctx := context.Background()
	path, data := fixture(t, 33)
	store := &memoryStore{data: map[string]Checkpoint{}}
	posts, puts, probes := 0, 0, 0
	var s *httptest.Server
	s = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/channels" {
			fmt.Fprintf(w, `{"items":[{"id":%q}]}`, ownedChannel)
			return
		}
		if r.Method == http.MethodPost {
			posts++
			w.Header().Set("Location", s.URL+"/upload/youtube/v3/videos?upload_id=mock-session")
			return
		}
		if strings.HasPrefix(r.Header.Get("Content-Range"), "bytes */") {
			probes++
			if r.URL.Query().Get("upload_id") != "mock-session" || r.ContentLength != 0 {
				t.Error("expected empty status request on the original session")
			}
			if delayed && probes == 1 {
				ack(w, 0)
				return
			}
			fmt.Fprintf(w, `{"id":%q,"snippet":{"channelId":%q},"status":{"privacyStatus":"private"}}`, ownedVideoID, ownedChannel)
			return
		}
		puts++
		verifyChunk(t, r, data, 0)
		// The remote commit happened, but the success body was truncated.
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"id":`)
	}))
	defer s.Close()
	c := boundClient(t, s)
	req := UploadRequest{Key: "job", Path: path, Metadata: Metadata{Title: "Synthetic"}}
	v, err := c.Upload(ctx, req, store)
	if delayed {
		if !errors.Is(err, ErrProtocol) || puts != 1 || probes != 1 {
			t.Fatalf("unconfirmed completion: err=%v puts=%d probes=%d", err, puts, probes)
		}
		if cp := store.data["job"]; cp.SessionURL == "" || cp.Video.ID != "" {
			t.Fatal("lost resumable checkpoint")
		}
		v, err = c.Upload(ctx, req, store)
	}
	if err != nil || v.ID != ownedVideoID {
		t.Fatalf("resume: %v", err)
	}
	if cp := store.data["job"]; cp.SessionURL != "" || cp.Video.ID != ownedVideoID || cp.Offset != int64(len(data)) {
		t.Fatal("completion not durable")
	}
	wantProbes := 1
	if delayed {
		wantProbes++
	}
	if posts != 1 || puts != 1 || probes != wantProbes {
		t.Fatalf("new or repeated upload: posts=%d puts=%d probes=%d", posts, puts, probes)
	}
}

func TestForeignUploadCompletionRetainsIdentityForReview(t *testing.T) {
	ctx := context.Background()
	path, _ := fixture(t, 33)
	store := &memoryStore{data: map[string]Checkpoint{}}
	posts, puts := 0, 0
	var s *httptest.Server
	s = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/channels" {
			fmt.Fprintf(w, `{"items":[{"id":%q}]}`, ownedChannel)
			return
		}
		if r.Method == http.MethodPost {
			posts++
			w.Header().Set("Location", s.URL+"/upload/youtube/v3/videos?upload_id=mock-session")
			return
		}
		puts++
		fmt.Fprintf(w, `{"id":%q,"snippet":{"channelId":%q},"status":{"privacyStatus":"private"}}`, ownedVideoID, foreignChannel)
	}))
	defer s.Close()
	c := boundClient(t, s)
	req := UploadRequest{Key: "job", Path: path, Metadata: Metadata{Title: "Synthetic"}}
	for i := 0; i < 2; i++ {
		v, err := c.Upload(ctx, req, store)
		if !errors.Is(err, ErrOwnershipMismatch) || v.ID != ownedVideoID || store.data["job"].Video.ID != ownedVideoID {
			t.Fatalf("foreign completion lost for review: %v", err)
		}
	}
	if posts != 1 || puts != 1 {
		t.Fatal("duplicate upload on ownership mismatch")
	}
}

func TestBoundUploadRejectsWrongAuthenticatedChannelBeforeSessionCreation(t *testing.T) {
	path, _ := fixture(t, 33)
	store := &memoryStore{data: map[string]Checkpoint{}}
	reads, writes := 0, 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/channels" {
			reads++
			fmt.Fprintf(w, `{"items":[{"id":%q}]}`, foreignChannel)
			return
		}
		writes++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer s.Close()
	c := boundClient(t, s)
	_, err := c.Upload(context.Background(), UploadRequest{Key: "job", Path: path, Metadata: Metadata{Title: "Synthetic"}}, store)
	if !errors.Is(err, ErrOwnershipMismatch) || reads != 1 || writes != 0 || len(store.data) != 0 {
		t.Fatalf("wrong account reached upload: reads=%d writes=%d checkpoints=%d err=%v", reads, writes, len(store.data), err)
	}
}
