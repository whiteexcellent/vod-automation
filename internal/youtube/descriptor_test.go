package youtube

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func syntheticDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestDescriptorUploadValidatesPathAndDigestBeforeRemote(t *testing.T) {
	ctx := context.Background()
	path, data := fixture(t, 41)
	other, _ := fixture(t, 41) // same bytes, different file identity
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	store := &memoryStore{data: map[string]Checkpoint{}}
	posts, puts := 0, 0
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts++
			w.Header().Set("Location", server.URL+"/upload/youtube/v3/videos?upload_id=mock-descriptor")
			return
		}
		puts++
		verifyChunk(t, r, data, 0)
		completion(w, "private")
	}))
	defer server.Close()
	c := testClient(t, server, -1)
	request := UploadRequest{Key: "job", Path: other, File: f, ExpectedSHA256: syntheticDigest(data), Metadata: Metadata{Title: "Fixture"}}
	if _, err = c.Upload(ctx, request, store); !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("different descriptor path: %v", err)
	}
	request.Path = path
	request.ExpectedSHA256 = strings.Repeat("0", 64)
	if _, err = c.Upload(ctx, request, store); !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("wrong source digest: %v", err)
	}
	request.ExpectedSHA256 = ""
	if _, err = c.Upload(ctx, request, store); !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("missing source digest: %v", err)
	}
	if posts != 0 || puts != 0 || len(store.data) != 0 {
		t.Fatal("unverified source caused remote or checkpoint state")
	}
	request.ExpectedSHA256 = syntheticDigest(data)
	if _, err = c.Upload(ctx, request, store); err != nil {
		t.Fatal(err)
	}
	if cp := store.data["job"]; cp.SourceSHA256 != request.ExpectedSHA256 || cp.SourceVerificationFailed || cp.Video.ID == "" {
		t.Fatal("digest not bound to completed checkpoint")
	}
	if _, err = f.Stat(); err != nil {
		t.Fatal("Upload closed caller-owned descriptor")
	}
	if posts != 1 || puts != 1 {
		t.Fatal("unexpected upload requests")
	}
}

func TestDescriptorMutationAfterRemoteCommitRetainsReviewOnlyCheckpoint(t *testing.T) {
	ctx := context.Background()
	path, data := fixture(t, 41)
	f, err := os.OpenFile(path, os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	initial, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	store := &memoryStore{data: map[string]Checkpoint{}}
	posts, puts := 0, 0
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts++
			w.Header().Set("Location", server.URL+"/upload/youtube/v3/videos?upload_id=mock-mutation")
			return
		}
		puts++
		verifyChunk(t, r, data, 0)
		changed := bytes.Clone(data)
		changed[0] ^= 0xff
		if _, err := f.WriteAt(changed, 0); err != nil {
			t.Error("could not mutate synthetic source")
			w.WriteHeader(500)
			return
		}
		if err := f.Sync(); err != nil {
			t.Error(err)
		}
		if err := os.Chtimes(path, initial.ModTime(), initial.ModTime()); err != nil {
			t.Error(err)
		}
		completion(w, "private")
	}))
	defer server.Close()
	c := testClient(t, server, -1)
	req := UploadRequest{Key: "job", Path: path, File: f, ExpectedSHA256: syntheticDigest(data), Metadata: Metadata{Title: "Fixture"}}
	v, err := c.Upload(ctx, req, store)
	if !errors.Is(err, ErrSourceChanged) || v.ID != "video-test" {
		t.Fatalf("mutated completion not flagged: %v", err)
	}
	cp := store.data["job"]
	if cp.Video.ID != v.ID || !cp.SourceVerificationFailed || cp.Offset != int64(len(data)) || cp.SessionURL != "" {
		t.Fatal("remote ID not retained in review-only checkpoint")
	}
	// Even if the source is later repaired, the previous upload cannot be
	// turned into success or a second upload just by retrying its checkpoint.
	if _, err = f.WriteAt(data, 0); err != nil {
		t.Fatal(err)
	}
	if err = f.Sync(); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(path, initial.ModTime(), initial.ModTime()); err != nil {
		t.Fatal(err)
	}
	if _, err = c.Upload(ctx, req, store); !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("review-only checkpoint resumed: %v", err)
	}
	if posts != 1 || puts != 1 {
		t.Fatal("review created a duplicate or retried media")
	}
}

func TestDigestBoundResumeRefusesUnboundLegacyCheckpoint(t *testing.T) {
	ctx := context.Background()
	path, data := fixture(t, 41)
	store := &memoryStore{data: map[string]Checkpoint{}}
	posts, puts := 0, 0
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts++
			w.Header().Set("Location", server.URL+"/upload/youtube/v3/videos?upload_id=mock-legacy")
			return
		}
		puts++
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	c := testClient(t, server, -1)
	req := UploadRequest{Key: "job", Path: path, Metadata: Metadata{Title: "Fixture"}}
	if _, err := c.Upload(ctx, req, store); !errors.Is(err, ErrRetryExhausted) {
		t.Fatalf("legacy interrupted upload: %v", err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	req.File = f
	req.ExpectedSHA256 = syntheticDigest(data)
	if _, err = c.Upload(ctx, req, store); !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("unbound legacy session accepted: %v", err)
	}
	if posts != 1 || puts != 1 {
		t.Fatal("unverified legacy checkpoint made remote requests")
	}
}

func TestThumbnailBytesSnapshotCannotBeChangedBeforeMutation(t *testing.T) {
	var pngBytes bytes.Buffer
	if err := png.Encode(&pngBytes, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	want := bytes.Clone(pngBytes.Bytes())
	input := bytes.Clone(want)
	reads, writes, tokenCalls := 0, 0, 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			reads++
			if strings.HasSuffix(r.URL.Path, "/channels") {
				fmt.Fprintf(w, `{"items":[{"id":%q}]}`, ownedChannel)
				return
			}
			fmt.Fprintf(w, `{"items":[{"id":%q,"snippet":{"channelId":%q}}]}`, ownedVideoID, ownedChannel)
			return
		}
		writes++
		body, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(body, want) || r.URL.Query().Get("videoId") != ownedVideoID || r.Header.Get("Content-Type") != "image/png" {
			t.Error("thumbnail snapshot or target changed")
		}
		io.WriteString(w, `{"items":[]}`)
	}))
	defer s.Close()
	c, err := NewClient(Config{BaseURL: s.URL + "/youtube/v3", UploadBaseURL: s.URL + "/upload/youtube/v3", HTTPClient: s.Client(), ExpectedChannelID: ownedChannel, TokenSource: func(context.Context) (string, error) {
		tokenCalls++
		if tokenCalls == 1 {
			clear(input)
		} // after snapshot, before pre-write read
		return "mock-token", nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err = c.SetThumbnailBytes(context.Background(), ownedVideoID, input); err != nil {
		t.Fatal(err)
	}
	if reads != 2 || writes != 1 || tokenCalls != 2 {
		t.Fatal("unexpected thumbnail request flow")
	}
	if err = c.SetThumbnailBytes(context.Background(), ownedVideoID, make([]byte, MaxThumbnailSize+1)); err == nil || writes != 1 || reads != 2 {
		t.Fatal("oversized byte snapshot reached provider")
	}
}
