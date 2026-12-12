package youtube

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

type guardRoundTripper func(*http.Request) (*http.Response, error)

func (f guardRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func guardResponse(r *http.Request, code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}
}

func guardedTestClient(t *testing.T, transport guardRoundTripper, token TokenSource, guard func(context.Context) error) *Client {
	t.Helper()
	if token == nil {
		token = func(context.Context) (string, error) { return "mock-token", nil }
	}
	c, err := NewClient(Config{HTTPClient: &http.Client{Transport: transport}, TokenSource: token, BeforeMutation: guard, ExpectedChannelID: ownedChannel, ChunkSize: ChunkAlignment, MaxRetries: 1})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestMutationGuardAfterOwnershipAndToken(t *testing.T) {
	var pngBytes bytes.Buffer
	if err := png.Encode(&pngBytes, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	title := "Changed"
	for _, tc := range []struct {
		name, method, path string
		reads              int
		operation          func(context.Context, *Client) error
	}{
		{"metadata", http.MethodPut, "/youtube/v3/videos", 1, func(ctx context.Context, c *Client) error {
			_, err := c.UpdateMetadata(ctx, ownedVideoID, MetadataPatch{Title: &title})
			return err
		}},
		{"thumbnail", http.MethodPost, "/upload/youtube/v3/thumbnails/set", 1, func(ctx context.Context, c *Client) error {
			return c.SetThumbnailBytes(ctx, ownedVideoID, pngBytes.Bytes())
		}},
		{"playlist", http.MethodPost, "/youtube/v3/playlistItems", 4, func(ctx context.Context, c *Client) error {
			_, err := c.AddOwnedPlaylistItem(ctx, ownedChannel, "PLmock", ownedVideoID)
			return err
		}},
	} {
		for _, deny := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/denied=%t", tc.name, deny), func(t *testing.T) {
				var events []string
				cause := errors.New("synthetic lease lost")
				transport := guardRoundTripper(func(r *http.Request) (*http.Response, error) {
					if r.Header.Get("Authorization") != "Bearer mock-token" {
						t.Fatal("request not authenticated")
					}
					if r.Method == http.MethodGet {
						events = append(events, "read")
						var body string
						switch r.URL.Path {
						case "/youtube/v3/channels":
							body = fmt.Sprintf(`{"items":[{"id":%q,"contentDetails":{"relatedPlaylists":{"uploads":"UUmock"}}}]}`, ownedChannel)
						case "/youtube/v3/videos":
							body = fmt.Sprintf(`{"items":[{"id":%q,"snippet":{"channelId":%q,"title":"Original","categoryId":"22"},"status":{"privacyStatus":"private"}}]}`, ownedVideoID, ownedChannel)
						case "/youtube/v3/playlists":
							body = fmt.Sprintf(`{"items":[{"id":"PLmock","snippet":{"channelId":%q}}]}`, ownedChannel)
						case "/youtube/v3/playlistItems":
							body = `{"items":[]}`
						default:
							t.Fatal("unexpected ownership read")
						}
						return guardResponse(r, 200, body), nil
					}
					events = append(events, "write")
					if deny || r.Method != tc.method || r.URL.Path != tc.path || r.GetBody != nil {
						t.Fatal("unexpected or replayable mutation")
					}
					if _, err := io.Copy(io.Discard, r.Body); err != nil {
						t.Fatal(err)
					}
					_ = r.Body.Close()
					body := fmt.Sprintf(`{"id":%q,"snippet":{"channelId":%q,"title":"Changed"}}`, ownedVideoID, ownedChannel)
					if tc.name == "playlist" {
						body = fmt.Sprintf(`{"id":"item","snippet":{"playlistId":"PLmock","resourceId":{"videoId":%q}}}`, ownedVideoID)
					}
					return guardResponse(r, 200, body), nil
				})
				c := guardedTestClient(t, transport, func(context.Context) (string, error) {
					events = append(events, "token")
					return "mock-token", nil
				}, func(context.Context) error { events = append(events, "config-guard"); return nil })
				ctx := WithMutationGuard(context.Background(), func(context.Context) error {
					events = append(events, "job-guard")
					if deny {
						return cause
					}
					return nil
				})
				err := tc.operation(ctx, c)
				var want []string
				for i := 0; i < tc.reads; i++ {
					want = append(want, "token", "read")
					if i == 0 && tc.name != "playlist" {
						// The first authenticated resource read now verifies
						// the exact bearer against the channel beforehand.
						want = append(want, "read")
					}
				}
				want = append(want, "token", "config-guard", "job-guard")
				if deny {
					if !errors.Is(err, ErrMutationGuard) || !errors.Is(err, cause) || errors.Is(err, errTransport) {
						t.Fatalf("guard denial lost: %v", err)
					}
				} else {
					want = append(want, "write")
					if err != nil {
						t.Fatal(err)
					}
				}
				if !reflect.DeepEqual(events, want) {
					t.Fatalf("request order %v; want %v", events, want)
				}
			})
		}
	}
}

func TestMutationGuardDeniesStartAndUnmarkedZeroBodyPut(t *testing.T) {
	path, _ := fixture(t, 21)
	store := &memoryStore{data: map[string]Checkpoint{}}
	tokens, guards := 0, 0
	cause := errors.New("synthetic denied")
	c := guardedTestClient(t, func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/channels" {
			return guardResponse(r, 200, fmt.Sprintf(`{"items":[{"id":%q}]}`, ownedChannel)), nil
		}
		t.Fatal("denied mutation reached transport")
		return nil, nil
	}, func(context.Context) (string, error) { tokens++; return "mock-token", nil }, func(context.Context) error { guards++; return cause })
	_, err := c.Upload(context.Background(), UploadRequest{Key: "job", Path: path, Metadata: Metadata{Title: "Fixture"}}, store)
	if !errors.Is(err, ErrMutationGuard) || !errors.Is(err, cause) || tokens != 2 || guards != 1 || len(store.data) != 0 {
		t.Fatalf("start denial not preserved: %v", err)
	}
	// A zero-byte PUT with a probe-looking range is not enough for exemption.
	_, err = c.request(context.Background(), http.MethodPut, "https://www.googleapis.com/upload/youtube/v3/videos?upload_id=synthetic", nil, 0, map[string]string{"Content-Range": "bytes */21"})
	if !errors.Is(err, ErrMutationGuard) || tokens != 3 || guards != 2 {
		t.Fatalf("unmarked PUT bypassed guard: %v", err)
	}
}

func TestMutationGuardEveryChunkAndResume(t *testing.T) {
	path, data := fixture(t, int(ChunkAlignment)+19)
	store := &memoryStore{data: map[string]Checkpoint{}}
	const session = "https://www.googleapis.com/upload/youtube/v3/videos?upload_id=synthetic"
	posts, chunks, probes, guards := 0, 0, 0, 0
	c := guardedTestClient(t, func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/channels" {
			return guardResponse(r, 200, fmt.Sprintf(`{"items":[{"id":%q}]}`, ownedChannel)), nil
		}
		if r.Method == http.MethodPost {
			posts++
			if guards != 1 || r.GetBody != nil {
				t.Fatal("session start not gated")
			}
			_ = r.Body.Close()
			resp := guardResponse(r, 200, "")
			resp.Header.Set("Location", session)
			return resp, nil
		}
		if strings.HasPrefix(r.Header.Get("Content-Range"), "bytes */") {
			probes++
			if guards != 3 || r.ContentLength != 0 || (r.Body != nil && r.Body != http.NoBody) {
				t.Fatal("status-only probe was gated or contained data")
			}
			resp := guardResponse(r, 308, "")
			resp.Header.Set("Range", fmt.Sprintf("bytes=0-%d", ChunkAlignment-1))
			return resp, nil
		}
		chunks++
		body, err := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if err != nil || r.GetBody != nil {
			t.Fatal("bad chunk body")
		}
		if chunks == 1 {
			if guards != 2 || !bytes.Equal(body, data[:ChunkAlignment]) {
				t.Fatal("first chunk not gated or wrong bytes")
			}
			resp := guardResponse(r, 308, "")
			resp.Header.Set("Range", fmt.Sprintf("bytes=0-%d", ChunkAlignment-1))
			return resp, nil
		}
		if guards != 4 || !bytes.Equal(body, data[ChunkAlignment:]) {
			t.Fatal("remaining chunk not gated or wrong bytes")
		}
		return guardResponse(r, 201, fmt.Sprintf(`{"id":%q,"snippet":{"channelId":%q},"status":{"privacyStatus":"private"}}`, ownedVideoID, ownedChannel)), nil
	}, nil, nil)
	cause := errors.New("synthetic cancel between chunks")
	ctx := WithMutationGuard(context.Background(), func(context.Context) error {
		guards++
		if guards == 3 {
			return cause
		}
		return nil
	})
	req := UploadRequest{Key: "job", Path: path, Metadata: Metadata{Title: "Fixture"}}
	if _, err := c.Upload(ctx, req, store); !errors.Is(err, ErrMutationGuard) || !errors.Is(err, cause) || posts != 1 || chunks != 1 || probes != 0 || store.data["job"].Offset != ChunkAlignment {
		t.Fatalf("second chunk denial not safe: %v", err)
	}
	v, err := c.Upload(ctx, req, store)
	if err != nil || v.ID != ownedVideoID || posts != 1 || chunks != 2 || probes != 1 || guards != 4 || store.data["job"].Video.ID != ownedVideoID {
		t.Fatalf("resume did not reuse checkpoint: %v", err)
	}
}

func TestMutationGuardDenialDoesNotEnterRetry(t *testing.T) {
	path, _ := fixture(t, 29)
	for _, denyRetry := range []bool{true, false} {
		t.Run(fmt.Sprintf("denied=%t", denyRetry), func(t *testing.T) {
			store := &memoryStore{data: map[string]Checkpoint{}}
			guards, posts, chunks, probes := 0, 0, 0, 0
			// Even a callback error wrapping the internal transport sentinel must
			// not be interpreted as a retryable transport failure.
			cause := fmt.Errorf("synthetic guard error: %w", errTransport)
			c := guardedTestClient(t, func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/channels" {
					return guardResponse(r, 200, fmt.Sprintf(`{"items":[{"id":%q}]}`, ownedChannel)), nil
				}
				if r.Method == http.MethodPost {
					posts++
					_ = r.Body.Close()
					resp := guardResponse(r, 200, "")
					resp.Header.Set("Location", "https://www.googleapis.com/upload/youtube/v3/videos?upload_id=synthetic-secret")
					return resp, nil
				}
				if strings.HasPrefix(r.Header.Get("Content-Range"), "bytes */") {
					probes++
					if guards != 2 {
						t.Fatal("read-only probe incorrectly guarded")
					}
					return guardResponse(r, 308, ""), nil
				}
				chunks++
				_ = r.Body.Close()
				if chunks == 1 {
					resp := guardResponse(r, 503, "")
					resp.Header.Set("Retry-After", "0")
					return resp, nil
				}
				if denyRetry || guards != 3 {
					t.Fatal("retry bypassed guard")
				}
				return guardResponse(r, 201, fmt.Sprintf(`{"id":%q,"snippet":{"channelId":%q},"status":{"privacyStatus":"private"}}`, ownedVideoID, ownedChannel)), nil
			}, nil, func(context.Context) error {
				guards++
				if denyRetry && guards == 3 {
					return cause
				}
				return nil
			})
			v, err := c.Upload(context.Background(), UploadRequest{Key: "job", Path: path, Metadata: Metadata{Title: "Fixture"}}, store)
			if guards != 3 || posts != 1 || probes != 1 {
				t.Fatalf("incorrect retry sequence: guards=%d posts=%d probes=%d", guards, posts, probes)
			}
			if denyRetry {
				if !errors.Is(err, ErrMutationGuard) || !errors.Is(err, cause) || strings.Contains(err.Error(), "synthetic-secret") || chunks != 1 || store.data["job"].Video.ID != "" {
					t.Fatalf("retry denial not preserved: %v", err)
				}
			} else if err != nil || v.ID != ownedVideoID || chunks != 2 {
				t.Fatalf("authorized retry failed: %v", err)
			}
		})
	}
}

type cancelAwareCheckpointStore struct{ memoryStore }

func (s *cancelAwareCheckpointStore) Save(ctx context.Context, key string, cp Checkpoint) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.memoryStore.Save(ctx, key, cp)
}

func TestMutationGuardLateCancelPreservesNewSession(t *testing.T) {
	path, data := fixture(t, 37)
	store := &cancelAwareCheckpointStore{memoryStore{data: map[string]Checkpoint{}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const session = "https://www.googleapis.com/upload/youtube/v3/videos?upload_id=synthetic"
	posts, probes, chunks, guards := 0, 0, 0, 0
	c := guardedTestClient(t, func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/channels" {
			return guardResponse(r, 200, fmt.Sprintf(`{"items":[{"id":%q}]}`, ownedChannel)), nil
		}
		if r.Method == http.MethodPost {
			posts++
			if r.Body != nil {
				_ = r.Body.Close()
			}
			resp := guardResponse(r, 200, "")
			resp.Header.Set("Location", session)
			// Cancel immediately after Google returns a known session URI.
			// A store honoring its context must still receive a usable one.
			cancel()
			return resp, nil
		}
		if r.URL.String() != session {
			t.Fatal("unexpected session")
		}
		if strings.HasPrefix(r.Header.Get("Content-Range"), "bytes */") {
			probes++
			return guardResponse(r, 308, ""), nil
		}
		chunks++
		body, err := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if err != nil || !bytes.Equal(body, data) {
			t.Fatal("incorrect resumed media")
		}
		return guardResponse(r, 201, fmt.Sprintf(`{"id":%q,"snippet":{"channelId":%q},"status":{"privacyStatus":"private"}}`, ownedVideoID, ownedChannel)), nil
	}, nil, func(ctx context.Context) error { guards++; return ctx.Err() })
	req := UploadRequest{Key: "job", Path: path, ExpectedSHA256: syntheticDigest(data), Metadata: Metadata{Title: "Fixture"}}
	v, err := c.Upload(ctx, req, store)
	saved := store.data["job"]
	if !errors.Is(err, context.Canceled) || v.ID != "" || posts != 1 || probes != 0 || chunks != 0 || guards != 1 || saved.SessionURL != session || saved.Offset != 0 || !ValidResumableCheckpoint(saved) {
		t.Fatalf("known session lost or used after cancel: %v", err)
	}
	v, err = c.Upload(context.Background(), req, store)
	if err != nil || v.ID != ownedVideoID || posts != 1 || probes != 1 || chunks != 1 || guards != 2 || store.data["job"].Video.ID != ownedVideoID {
		t.Fatalf("resume did not reuse preserved session: %v", err)
	}
}

func TestMutationGuardLateCancelPreservesCompletedCheckpoint(t *testing.T) {
	path, data := fixture(t, 23)
	store := &cancelAwareCheckpointStore{memoryStore{data: map[string]Checkpoint{}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	guards := 0
	c := guardedTestClient(t, func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/channels" {
			return guardResponse(r, 200, fmt.Sprintf(`{"items":[{"id":%q}]}`, ownedChannel)), nil
		}
		_ = r.Body.Close()
		if r.Method == http.MethodPost {
			resp := guardResponse(r, 200, "")
			resp.Header.Set("Location", "https://www.googleapis.com/upload/youtube/v3/videos?upload_id=synthetic")
			return resp, nil
		}
		if guards != 2 {
			t.Fatal("final mutation was not authorized")
		}
		// The provider has already committed. A late local cancellation must
		// not prevent the known remote identity from being saved for review.
		cancel()
		return guardResponse(r, 201, fmt.Sprintf(`{"id":%q,"snippet":{"channelId":%q},"status":{"privacyStatus":"private"}}`, ownedVideoID, ownedChannel)), nil
	}, nil, func(ctx context.Context) error { guards++; return ctx.Err() })
	v, err := c.Upload(ctx, UploadRequest{Key: "job", Path: path, ExpectedSHA256: syntheticDigest(data), Metadata: Metadata{Title: "Fixture"}}, store)
	cp := store.data["job"]
	if !errors.Is(err, ErrSourceChanged) || !errors.Is(err, context.Canceled) || errors.Is(err, ErrMutationGuard) || v.ID != ownedVideoID || cp.Video.ID != ownedVideoID || cp.SessionURL != "" || cp.Offset != int64(len(data)) || !cp.SourceVerificationFailed {
		t.Fatalf("known completion lost after cancel: %v", err)
	}
}
