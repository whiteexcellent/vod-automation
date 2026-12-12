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
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestThumbnailPrivacyRechecksLatestOwnedVideoBeforeMutation(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	denied := errors.New("workflow evidence changed")
	for _, tc := range []struct {
		name           string
		privacy        Privacy
		channel, video string
		deny           bool
		want           error
	}{
		{"still_private", Private, ownedChannel, ownedVideoID, false, nil},
		{"public_drift", Public, ownedChannel, ownedVideoID, false, ErrPrivacyMismatch},
		{"unlisted_drift", Unlisted, ownedChannel, ownedVideoID, false, ErrPrivacyMismatch},
		{"missing_privacy", "", ownedChannel, ownedVideoID, false, ErrPrivacyMismatch},
		{"foreign_owner", Private, foreignChannel, ownedVideoID, false, ErrOwnershipMismatch},
		{"different_video", Private, ownedChannel, "bbbbbbbbbbb", false, ErrProtocol},
		{"local_guard_denies", Private, ownedChannel, ownedVideoID, true, denied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads, writes, guards atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/channels":
					fmt.Fprintf(w, `{"items":[{"id":%q}]}`, ownedChannel)
				case r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/videos":
					if r.URL.Query().Get("id") != ownedVideoID || r.URL.Query().Get("part") != "snippet,status" {
						t.Error("lookup must bind exact video, owner and status")
					}
					if reads.Add(1) == 1 {
						fmt.Fprintf(w, `{"items":[{"id":%q,"snippet":{"channelId":%q},"status":{"privacyStatus":"private"}}]}`, ownedVideoID, ownedChannel)
						return
					}
					fmt.Fprintf(w, `{"items":[{"id":%q,"snippet":{"channelId":%q},"status":{"privacyStatus":%q}}]}`, tc.video, tc.channel, tc.privacy)
				case r.Method == http.MethodPost && r.URL.Path == "/upload/youtube/v3/thumbnails/set":
					writes.Add(1)
					body, err := io.ReadAll(r.Body)
					if err != nil || !bytes.Equal(body, buf.Bytes()) || r.Header.Get("Content-Type") != "image/png" || r.URL.Query().Get("videoId") != ownedVideoID || r.URL.Query().Get("uploadType") != "media" || guards.Load() != 1 {
						t.Error("thumbnail mutation not bound to verified bytes, video and guard")
					}
					io.WriteString(w, `{"items":[]}`)
				default:
					t.Error("unexpected provider request")
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			defer s.Close()
			c := boundClient(t, s)
			prior, err := c.GetVideo(context.Background(), ownedVideoID)
			if err != nil || prior.Status.Privacy != Private {
				t.Fatalf("initial private confirmation: %v", err)
			}
			ctx := WithMutationGuard(context.Background(), func(context.Context) error {
				guards.Add(1)
				if tc.deny {
					return denied
				}
				return nil
			})
			err = c.SetThumbnailBytesForPrivacy(ctx, ownedVideoID, buf.Bytes(), Private)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			wantWrites, wantGuards := int32(0), int32(0)
			if tc.want == nil {
				wantWrites, wantGuards = 1, 1
			}
			if tc.deny {
				wantGuards = 1
			}
			if reads.Load() != 2 || writes.Load() != wantWrites || guards.Load() != wantGuards {
				t.Fatalf("reads=%d writes=%d guards=%d", reads.Load(), writes.Load(), guards.Load())
			}
		})
	}
}

func TestThumbnailPrivacyRequiresBoundChannelAndExplicitPolicy(t *testing.T) {
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer s.Close()
	c := boundClient(t, s)
	for _, wanted := range []Privacy{"", "unknown"} {
		if err := c.SetThumbnailBytesForPrivacy(context.Background(), ownedVideoID, nil, wanted); !errors.Is(err, ErrPrivacyMismatch) {
			t.Fatalf("invalid expected privacy: %v", err)
		}
	}
	unbound, err := NewClient(Config{BaseURL: s.URL + "/youtube/v3", UploadBaseURL: s.URL + "/upload/youtube/v3", HTTPClient: s.Client(), TokenSource: func(context.Context) (string, error) { return "mock-token", nil }})
	if err != nil {
		t.Fatal(err)
	}
	if err = unbound.SetThumbnailBytesForPrivacy(context.Background(), ownedVideoID, nil, Private); !errors.Is(err, ErrOwnershipMismatch) {
		t.Fatalf("unbound client: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatal("invalid authorization reached provider")
	}
}
