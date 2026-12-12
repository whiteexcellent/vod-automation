package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/oauth"
	"github.com/whiteexcellent/vod-automation/internal/youtube"
)

type studioMockTransport func(*http.Request) (*http.Response, error)

func (f studioMockTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestYouTubeVerificationFreshnessAndChannelBinding(t *testing.T) {
	m, ctx := newYouTubeTestManager(t), context.Background()
	a := addTestYouTubeAccount(t, m, ctx)
	tokens, err := m.tokenStore(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = tokens.Save(ctx, oauth.Token{AccessToken: "fixture-token", RefreshToken: "fixture-refresh", TokenType: "Bearer", Expiry: time.Now().Add(time.Hour), Scope: oauth.ScopeYouTube}); err != nil {
		t.Fatal(err)
	}
	owner := a.ChannelID
	calls := 0
	m.httpClient = &http.Client{Transport: studioMockTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != "GET" || r.URL.Host != "www.googleapis.com" || r.URL.Path != "/youtube/v3/channels" || r.Header.Get("Authorization") != "Bearer fixture-token" {
			return nil, errors.New("unexpected mocked request")
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"items":[{"id":%q}]}`, owner)))}, nil
	})}
	status, err := m.Status(ctx, a.ID)
	if err != nil || status["status"] != "saved_token" || calls != 0 {
		t.Fatalf("local status: %v %v calls=%d", status, err, calls)
	}
	status, err = m.Verify(ctx, a.ID)
	if err != nil || status["status"] != "connected" || status["verified_at"] == nil || calls != 1 {
		t.Fatalf("verification: %v %v calls=%d", status, err, calls)
	}
	m.mu.Lock()
	m.verifiedAt[a.ID] = time.Now().Add(-youtubeVerificationTTL - time.Second)
	m.mu.Unlock()
	status, err = m.Status(ctx, a.ID)
	if err != nil || status["status"] != "saved_token" || status["verified_at"] != nil || calls != 1 {
		t.Fatalf("expired status: %v %v calls=%d", status, err, calls)
	}
	owner = "UC" + strings.Repeat("z", 22)
	if _, err = m.Verify(ctx, a.ID); !errors.Is(err, youtube.ErrOwnershipMismatch) {
		t.Fatalf("wrong owner: %v", err)
	}
	status, err = m.Status(ctx, a.ID)
	if err != nil || status["status"] != "verification_failed" || status["verified_at"] != nil || calls != 2 {
		t.Fatalf("wrong owner status: %v %v calls=%d", status, err, calls)
	}
}

func TestYouTubeFreshWaitingSpaceRetryAndGuardedCancellation(t *testing.T) {
	for _, cancelAfterStart := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel_after_start_%t", cancelAfterStart), func(t *testing.T) {
			m, ctx := newYouTubeTestManager(t), context.Background()
			a := addTestYouTubeAccount(t, m, ctx)
			data := []byte("synthetic upload bytes, not a real video")
			asset, err := m.library.Import(ctx, "fixture.mp4", int64(len(data)), bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			kids := false
			payload, _ := json.Marshal(uploadPayload{AccountID: a.ID, AssetID: asset.ID, Title: "Fixture", MadeForKids: &kids})
			created, _, err := m.store.Create(ctx, jobs.Request{Kind: "youtube_upload", Key: "fixture-waiting-space", Payload: payload})
			if err != nil {
				t.Fatal(err)
			}
			j, err := m.store.Claim(ctx, 30*time.Second)
			if err != nil || j.ID != created.ID {
				t.Fatalf("claim: %+v %v", j, err)
			}
			progress := func(n int) error { return m.store.Progress(ctx, j.ID, j.LeaseToken, n) }
			m.library.Reserve = math.MaxInt64
			out := m.runUpload(ctx, j, progress, func(context.Context, string) (jobs.YouTubeAccount, *youtube.Client, error) {
				t.Error("preflight reached provider")
				return a, nil, errors.New("not allowed")
			})
			if out.State != jobs.WaitingSpace {
				t.Fatalf("space preflight: %+v", out)
			}
			if err = m.store.Finish(ctx, j.ID, j.LeaseToken, out.State, out.Result, out.Message); err != nil {
				t.Fatal(err)
			}
			j, err = m.store.Get(ctx, j.ID)
			if err != nil || !j.FreshUploadRetry {
				t.Fatalf("fresh provenance: %+v %v", j, err)
			}
			if err = m.CanResume(ctx, j); err != nil {
				t.Fatal(err)
			}
			if _, err = m.store.Requeue(ctx, j.ID, j.State); err != nil {
				t.Fatal(err)
			}
			j, err = m.store.Claim(ctx, 30*time.Second)
			if err != nil || !j.FreshUploadRetry || j.Attempts != 2 {
				t.Fatalf("fresh retry: %+v %v", j, err)
			}
			m.library.Reserve = 0
			var posts, puts atomic.Int32
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodGet:
					if r.URL.Path != "/youtube/v3/channels" || r.URL.Query().Get("mine") != "true" {
						t.Error("unexpected channel preflight")
						w.WriteHeader(400)
						return
					}
					fmt.Fprintf(w, `{"items":[{"id":%q}]}`, a.ChannelID)
				case http.MethodPost:
					posts.Add(1)
					var body struct {
						Status youtube.Status `json:"status"`
					}
					if json.NewDecoder(r.Body).Decode(&body) != nil || body.Status.Privacy != youtube.Private {
						t.Error("nonprivate or invalid upload")
					}
					w.Header().Set("Location", server.URL+"/upload/youtube/v3/videos?upload_id=fixture-session")
					if cancelAfterStart {
						if _, e := m.store.Cancel(ctx, j.ID); e != nil {
							t.Error(e)
						}
					}
				case http.MethodPut:
					puts.Add(1)
					b, e := io.ReadAll(r.Body)
					if e != nil || !bytes.Equal(b, data) {
						t.Error("wrong media bytes")
					}
					fmt.Fprintf(w, `{"id":"MockVideo01","snippet":{"channelId":%q},"status":{"privacyStatus":"private"}}`, a.ChannelID)
				default:
					t.Error("unexpected provider request")
					w.WriteHeader(400)
				}
			}))
			defer server.Close()
			client, err := youtube.NewClient(youtube.Config{BaseURL: server.URL + "/youtube/v3", UploadBaseURL: server.URL + "/upload/youtube/v3", HTTPClient: server.Client(), ExpectedChannelID: a.ChannelID, TokenSource: func(context.Context) (string, error) { return "fixture-token", nil }})
			if err != nil {
				t.Fatal(err)
			}
			out = m.runUpload(ctx, j, progress, func(context.Context, string) (jobs.YouTubeAccount, *youtube.Client, error) { return a, client, nil })
			if cancelAfterStart {
				if out.State != jobs.NeedsReview || posts.Load() != 1 || puts.Load() != 0 {
					t.Fatalf("canceled upload: %+v POST=%d PUT=%d", out, posts.Load(), puts.Load())
				}
			} else if out.State != jobs.Succeeded || posts.Load() != 1 || puts.Load() != 1 {
				t.Fatalf("fresh retry: %+v POST=%d PUT=%d", out, posts.Load(), puts.Load())
			}
			if err = m.store.Finish(ctx, j.ID, j.LeaseToken, out.State, out.Result, out.Message); err != nil {
				t.Fatal(err)
			}
			final, err := m.store.Get(ctx, j.ID)
			if err != nil || final.FreshUploadRetry || final.State != out.State {
				t.Fatalf("final durable state: %+v %v", final, err)
			}
			cp, err := m.checkpoint(a.ID, j.ID, nil)
			if err != nil {
				t.Fatal(err)
			}
			saved, err := cp.Load(ctx, j.ID)
			if err != nil {
				t.Fatal(err)
			}
			if cancelAfterStart && saved.SessionURL == "" {
				t.Fatal("canceled session was discarded")
			}
			if !cancelAfterStart && saved.Video.ID != "MockVideo01" {
				t.Fatal("confirmed video not saved")
			}
		})
	}
}
