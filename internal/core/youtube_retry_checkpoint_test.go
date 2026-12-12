package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/oauth"
	"github.com/whiteexcellent/vod-automation/internal/youtube"
)

func TestYouTubeRetryDeadlineResumePreflight(t *testing.T) {
	for _, scenario := range []string{"pending", "unknown", "unconfirmed_write"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			m := newYouTubeTestManager(t)
			a := addTestYouTubeAccount(t, m, ctx)
			kids := false
			p := uploadPayload{AccountID: a.ID, AssetID: strings.Repeat("f", 32), Title: "Fixture", Privacy: youtube.Private, MadeForKids: &kids}
			var prior json.RawMessage
			saved := youtube.Checkpoint{
				ChannelID: a.ChannelID, SessionURL: "https://www.googleapis.com/upload/youtube/v3/videos?upload_id=synthetic",
				SourceSize: 1024, SourceSHA256: strings.Repeat("ab", 32), Offset: 512,
			}
			switch scenario {
			case "pending":
				saved.RetryNotBeforeUnixMilli = time.Now().Add(time.Hour).UnixMilli()
			case "unknown":
				saved.RetryAfterUnverified = true
			case "unconfirmed_write":
				prior = json.RawMessage(`{"retry_after_checkpoint_unconfirmed":true}`)
			}
			j := effectReviewJob(t, m, "youtube_upload", p, false, prior)
			cp, err := m.checkpoint(a.ID, j.ID, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err = cp.Save(ctx, j.ID, saved); err != nil {
				t.Fatal(err)
			}
			if err = m.CanResume(ctx, j); !errors.Is(err, jobs.ErrConflict) {
				t.Fatalf("review checkpoint was authorized: %v", err)
			}
			if scenario == "pending" && !errors.Is(err, youtube.ErrRetryAfterPending) {
				t.Fatalf("pending deadline not identified: %v", err)
			}
			if scenario == "unknown" && !errors.Is(err, youtube.ErrRetryExhausted) {
				t.Fatalf("unknown deadline not identified: %v", err)
			}
			// Even if a stale queued job reaches the runner, repeat the
			// protected-checkpoint fence before opening media or acquiring a token.
			if _, err = m.store.Requeue(ctx, j.ID, j.State); err != nil {
				t.Fatal(err)
			}
			running, err := m.store.Claim(ctx, 30*time.Second)
			if err != nil || running.ID != j.ID {
				t.Fatalf("claim: %v", err)
			}
			clientCalls := 0
			out := m.runUpload(ctx, running, func(int) error {
				t.Error("blocked upload reported progress")
				return errors.New("unexpected progress")
			}, func(context.Context, string) (jobs.YouTubeAccount, *youtube.Client, error) {
				clientCalls++
				return jobs.YouTubeAccount{}, nil, errors.New("unexpected token access")
			})
			if out.State != jobs.NeedsReview || clientCalls != 0 || !bytes.Equal(out.Result, prior) {
				t.Fatalf("stale queue escaped review fence: state=%s calls=%d", out.State, clientCalls)
			}
			observed, err := cp.Load(ctx, j.ID)
			if err != nil || observed.SessionURL != saved.SessionURL || observed.RetryNotBeforeUnixMilli != saved.RetryNotBeforeUnixMilli ||
				observed.RetryAfterUnverified != saved.RetryAfterUnverified || observed.Offset != saved.Offset {
				t.Fatalf("blocked retry changed checkpoint: %v", err)
			}
		})
	}
}

type retryDeadlineFaultBlob struct{ oauth.BytesStore }

func (b retryDeadlineFaultBlob) Save(ctx context.Context, raw []byte) error {
	var cp youtube.Checkpoint
	if json.Unmarshal(raw, &cp) == nil && (cp.RetryNotBeforeUnixMilli != 0 || cp.RetryAfterUnverified) {
		return errors.New("synthetic durable retry receipt failure")
	}
	return b.BytesStore.Save(ctx, raw)
}

func TestYouTubeRetryDeadlineSaveFailureRetainsIndependentReview(t *testing.T) {
	ctx := context.Background()
	m := newYouTubeTestManager(t)
	a := addTestYouTubeAccount(t, m, ctx)
	data := []byte("synthetic video payload")
	asset, err := m.library.Import(ctx, "fixture.mp4", int64(len(data)), bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	kids := false
	payload, err := json.Marshal(uploadPayload{AccountID: a.ID, AssetID: asset.ID, Title: "Fixture", Privacy: youtube.Private, MadeForKids: &kids})
	if err != nil {
		t.Fatal(err)
	}
	created, _, err := m.store.Create(ctx, jobs.Request{Kind: "youtube_upload", Key: "retry-receipt-fault", Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	j, err := m.store.Claim(ctx, 30*time.Second)
	if err != nil || j.ID != created.ID {
		t.Fatalf("claim: %v", err)
	}
	base := m.protected
	m.protected = func(path string) (oauth.BytesStore, error) {
		blob, err := base(path)
		if err == nil && filepath.Base(filepath.Dir(path)) == "checkpoints" {
			return retryDeadlineFaultBlob{blob}, nil
		}
		return blob, err
	}
	var posts, puts, probes atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/channels":
			fmt.Fprintf(w, `{"items":[{"id":%q}]}`, a.ChannelID)
		case r.Method == http.MethodPost:
			posts.Add(1)
			var body struct{ Status youtube.Status }
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Status.Privacy != youtube.Private {
				t.Error("invalid private upload")
			}
			w.Header().Set("Location", server.URL+"/upload/youtube/v3/videos?upload_id=receipt-fault")
		case r.Method == http.MethodPut && r.URL.Query().Get("upload_id") == "receipt-fault":
			if strings.HasPrefix(r.Header.Get("Content-Range"), "bytes */") {
				probes.Add(1)
			} else {
				puts.Add(1)
			}
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			t.Error("unexpected mock request")
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	client, err := youtube.NewClient(youtube.Config{BaseURL: server.URL + "/youtube/v3", UploadBaseURL: server.URL + "/upload/youtube/v3",
		HTTPClient: server.Client(), ExpectedChannelID: a.ChannelID, TokenSource: func(context.Context) (string, error) { return "fixture-token", nil }, MaxRetries: 1})
	if err != nil {
		t.Fatal(err)
	}
	out := m.runUpload(ctx, j, func(n int) error { return m.store.Progress(ctx, j.ID, j.LeaseToken, n) },
		func(context.Context, string) (jobs.YouTubeAccount, *youtube.Client, error) { return a, client, nil })
	var evidence struct {
		Unconfirmed bool `json:"retry_after_checkpoint_unconfirmed"`
	}
	if out.State != jobs.NeedsReview || json.Unmarshal(out.Result, &evidence) != nil || !evidence.Unconfirmed ||
		posts.Load() != 1 || puts.Load() != 1 || probes.Load() != 0 {
		t.Fatalf("retry write fault did not preserve independent review: %s", out.State)
	}
	if err = m.store.Finish(ctx, j.ID, j.LeaseToken, out.State, out.Result, out.Message); err != nil {
		t.Fatal(err)
	}
	review, err := m.store.Get(ctx, j.ID)
	if err != nil || review.State != jobs.NeedsReview || !bytes.Equal(review.Result, out.Result) {
		t.Fatalf("independent result did not survive commit: %v", err)
	}
	cp, err := m.checkpoint(a.ID, j.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	old, err := cp.Load(ctx, j.ID)
	if err != nil || old.SessionURL == "" || old.RetryNotBeforeUnixMilli != 0 {
		t.Fatalf("test did not preserve the older session receipt: %v", err)
	}
}
