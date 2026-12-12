package youtube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Each invocation opens a fresh store/client. Only the checkpoint file
// survives, as it would after a process restart.
type retryDiskStore struct {
	path      string
	afterSave func(Checkpoint)
	failRetry bool
}

func (s retryDiskStore) Load(ctx context.Context, key string) (Checkpoint, error) {
	var cp Checkpoint
	if err := ctx.Err(); err != nil {
		return cp, err
	}
	if key != "job" {
		return cp, ErrProtocol
	}
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return cp, ErrCheckpointNotFound
	}
	if err != nil {
		return cp, err
	}
	err = json.Unmarshal(raw, &cp)
	return cp, err
}

func (s retryDiskStore) Save(ctx context.Context, key string, cp Checkpoint) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if key != "job" {
		return ErrProtocol
	}
	if s.failRetry && (cp.RetryNotBeforeUnixMilli != 0 || cp.RetryAfterUnverified) {
		return errors.New("simulated checkpoint write failure")
	}
	raw, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	if err = os.WriteFile(s.path+".tmp", raw, 0600); err != nil {
		return err
	}
	if err = os.Rename(s.path+".tmp", s.path); err != nil {
		return err
	}
	if s.afterSave != nil {
		s.afterSave(cp)
	}
	return nil
}

func TestUploadRetryAfterSurvivesRestartAndRecoversOriginalSession(t *testing.T) {
	ctx := context.Background()
	path, data := fixture(t, 37)
	storePath := filepath.Join(t.TempDir(), "checkpoint.json")
	var channels, posts, puts, probes atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer mock-token" {
			t.Error("unexpected mock identity")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/channels":
			channels.Add(1)
			fmt.Fprintf(w, `{"items":[{"id":%q}]}`, ownedChannel)
		case r.Method == http.MethodPost && r.URL.Path == "/upload/youtube/v3/videos":
			posts.Add(1)
			var body struct{ Status Status }
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Status.Privacy != Private ||
				r.URL.Query().Get("uploadType") != "resumable" || r.URL.Query().Get("notifySubscribers") != "false" {
				t.Error("unexpected upload settings")
			}
			w.Header().Set("Location", server.URL+"/upload/youtube/v3/videos?upload_id=retry-original")
		case r.Method == http.MethodPut && r.URL.Query().Get("upload_id") == "retry-original":
			if strings.HasPrefix(r.Header.Get("Content-Range"), "bytes */") {
				probes.Add(1)
				if r.ContentLength != 0 || r.Header.Get("Content-Range") != fmt.Sprintf("bytes */%d", len(data)) {
					t.Error("nonempty or misbound status probe")
				}
				fmt.Fprintf(w, `{"id":%q,"snippet":{"channelId":%q},"status":{"privacyStatus":"private"}}`, ownedVideoID, ownedChannel)
				return
			}
			puts.Add(1)
			got, err := io.ReadAll(r.Body)
			if err != nil || !bytes.Equal(got, data) || r.Header.Get("Content-Range") != fmt.Sprintf("bytes 0-%d/%d", len(data)-1, len(data)) {
				t.Error("incorrect final payload")
			}
			// The provider committed the video but the client received a
			// transient response instead of its identity.
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			t.Error("unexpected mock request")
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	req := UploadRequest{Key: "job", Path: path, ExpectedSHA256: syntheticDigest(data), Metadata: Metadata{Title: "Synthetic"}}
	if _, err := boundClient(t, server).Upload(ctx, req, retryDiskStore{path: storePath}); !errors.Is(err, ErrRetryExhausted) {
		t.Fatalf("expected interrupted final response: %v", err)
	}
	store := retryDiskStore{path: storePath}
	cp, err := store.Load(ctx, "job")
	if err != nil || cp.ChannelID != ownedChannel || cp.Video.ID != "" || cp.SessionURL != server.URL+"/upload/youtube/v3/videos?upload_id=retry-original" ||
		!errors.Is(cp.RetryReady(time.Now()), ErrRetryAfterPending) {
		t.Fatalf("missing durable retry evidence: %v", err)
	}
	if _, err = boundClient(t, server).Upload(ctx, req, store); !errors.Is(err, ErrRetryAfterPending) {
		t.Fatalf("early restart was not blocked: %v", err)
	}
	if channels.Load() != 1 || posts.Load() != 1 || puts.Load() != 1 || probes.Load() != 0 {
		t.Fatal("early restart contacted provider")
	}
	// Wait for the actual persisted deadline rather than changing the receipt.
	timer := time.NewTimer(time.Until(time.UnixMilli(cp.RetryNotBeforeUnixMilli)) + 10*time.Millisecond)
	defer timer.Stop()
	<-timer.C
	v, err := boundClient(t, server).Upload(ctx, req, retryDiskStore{path: storePath})
	if err != nil || v.ID != ownedVideoID || v.Status.Privacy != Private {
		t.Fatalf("same-session completion failed: %v", err)
	}
	done, err := store.Load(ctx, "job")
	if err != nil || done.Video.ID != ownedVideoID || done.Offset != int64(len(data)) || done.SessionURL != "" ||
		done.RetryNotBeforeUnixMilli != 0 || done.RetryAfterUnverified {
		t.Fatalf("completed checkpoint invalid: %v", err)
	}
	if channels.Load() != 2 || posts.Load() != 1 || puts.Load() != 1 || probes.Load() != 1 {
		t.Fatal("recovery replayed the upload or used a fresh session")
	}
}

func TestUploadRetryAfterFromProbePersistsLongDeadline(t *testing.T) {
	ctx := context.Background()
	path, data := fixture(t, 37)
	storePath := filepath.Join(t.TempDir(), "checkpoint.json")
	var posts, puts, probes atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/channels":
			fmt.Fprintf(w, `{"items":[{"id":%q}]}`, ownedChannel)
		case r.Method == http.MethodPost:
			posts.Add(1)
			w.Header().Set("Location", server.URL+"/upload/youtube/v3/videos?upload_id=probe-original")
		case r.Method == http.MethodPut && r.URL.Query().Get("upload_id") == "probe-original":
			if strings.HasPrefix(r.Header.Get("Content-Range"), "bytes */") {
				probes.Add(1)
				w.Header().Set("Retry-After", "121")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			puts.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			t.Error("unexpected mock request")
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	req := UploadRequest{Key: "job", Path: path, ExpectedSHA256: syntheticDigest(data), Metadata: Metadata{Title: "Synthetic"}}
	for i := 0; i < 2; i++ {
		if _, err := boundClient(t, server).Upload(ctx, req, retryDiskStore{path: storePath}); !errors.Is(err, ErrRetryExhausted) {
			t.Fatalf("attempt %d should require review: %v", i, err)
		}
	}
	store := retryDiskStore{path: storePath}
	cp, err := store.Load(ctx, "job")
	if err != nil || cp.RetryAfterUnverified || time.Until(time.UnixMilli(cp.RetryNotBeforeUnixMilli)) < 115*time.Second {
		t.Fatalf("long provider delay not durably recorded: %v", err)
	}
	if _, err = boundClient(t, server).Upload(ctx, req, store); !errors.Is(err, ErrRetryAfterPending) {
		t.Fatalf("early status query permitted: %v", err)
	}
	if posts.Load() != 1 || puts.Load() != 1 || probes.Load() != 1 {
		t.Fatal("retry deadline did not protect the existing session")
	}
}

func TestUploadRetryAfterCanceledWaitAndCheckpointFault(t *testing.T) {
	for _, fault := range []string{"cancel", "save_failure"} {
		t.Run(fault, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			path, data := fixture(t, 37)
			store := retryDiskStore{path: filepath.Join(t.TempDir(), "checkpoint.json"), failRetry: fault == "save_failure"}
			if fault == "cancel" {
				store.afterSave = func(cp Checkpoint) {
					if cp.RetryNotBeforeUnixMilli != 0 {
						cancel()
					}
				}
			}
			var posts, puts, probes atomic.Int32
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost:
					posts.Add(1)
					w.Header().Set("Location", server.URL+"/upload/youtube/v3/videos?upload_id=fault-original")
				case r.Method == http.MethodPut && r.URL.Query().Get("upload_id") == "fault-original":
					if strings.HasPrefix(r.Header.Get("Content-Range"), "bytes */") {
						probes.Add(1)
						ack(w, 0)
						return
					}
					puts.Add(1)
					w.Header().Set("Retry-After", "30")
					w.WriteHeader(http.StatusTooManyRequests)
				default:
					t.Error("unexpected mock request")
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer server.Close()
			req := UploadRequest{Key: "job", Path: path, ExpectedSHA256: syntheticDigest(data), Metadata: Metadata{Title: "Synthetic"}}
			_, err := testClient(t, server, 1).Upload(ctx, req, store)
			if fault == "save_failure" {
				if !errors.Is(err, ErrRetryCheckpointUnconfirmed) {
					t.Fatalf("missing independent review error: %v", err)
				}
			} else {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("retry wait ignored cancellation: %v", err)
				}
				_, err = testClient(t, server, 1).Upload(context.Background(), req, retryDiskStore{path: store.path})
				if !errors.Is(err, ErrRetryAfterPending) {
					t.Fatalf("canceled wait lost its durable deadline: %v", err)
				}
			}
			if posts.Load() != 1 || puts.Load() != 1 || probes.Load() != 0 {
				t.Fatal("request escaped the retry/cancellation fence")
			}
		})
	}
}
