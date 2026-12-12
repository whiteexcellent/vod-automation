package youtube

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestUploadRejectsBearerSwitchBeforeMutation(t *testing.T) {
	path, _ := fixture(t, 32)
	store := &memoryStore{data: map[string]Checkpoint{}}
	tokens, reads, writes, guards := 0, 0, 0, 0
	c := guardedTestClient(t, func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Path != "/youtube/v3/channels" {
			writes++
			return guardResponse(r, 500, ""), nil
		}
		reads++
		id := ownedChannel
		if r.Header.Get("Authorization") == "Bearer foreign" {
			id = foreignChannel
		}
		return guardResponse(r, 200, fmt.Sprintf(`{"items":[{"id":%q}]}`, id)), nil
	}, func(context.Context) (string, error) {
		tokens++
		if tokens == 1 {
			return "original", nil
		}
		return "foreign", nil
	}, func(context.Context) error { guards++; return nil })
	_, err := c.Upload(context.Background(), UploadRequest{Key: "job", Path: path, Metadata: Metadata{Title: "Fixture"}}, store)
	if !errors.Is(err, ErrOwnershipMismatch) || reads != 2 || tokens != 2 || writes != 0 || guards != 0 || len(store.data) != 0 {
		t.Fatalf("foreign refreshed bearer reached a mutation: err=%v reads=%d writes=%d guards=%d", err, reads, writes, guards)
	}
}

func TestPrematureUploadIdentityIsDurableReviewOnly(t *testing.T) {
	path, data := fixture(t, int(ChunkAlignment)+17)
	store := &memoryStore{data: map[string]Checkpoint{}}
	posts, chunks := 0, 0
	c := guardedTestClient(t, func(r *http.Request) (*http.Response, error) {
		switch r.Method {
		case http.MethodGet:
			return guardResponse(r, 200, fmt.Sprintf(`{"items":[{"id":%q}]}`, ownedChannel)), nil
		case http.MethodPost:
			posts++
			_ = r.Body.Close()
			resp := guardResponse(r, 200, "")
			resp.Header.Set("Location", "https://www.googleapis.com/upload/youtube/v3/videos?upload_id=fixture")
			return resp, nil
		case http.MethodPut:
			chunks++
			if r.ContentLength != ChunkAlignment {
				t.Fatal("unexpected replay or final chunk")
			}
			_ = r.Body.Close()
			return guardResponse(r, 201, fmt.Sprintf(`{"id":%q,"snippet":{"channelId":%q},"status":{"privacyStatus":"private"}}`, ownedVideoID, ownedChannel)), nil
		default:
			t.Fatal("unexpected request")
			return nil, nil
		}
	}, nil, nil)
	req := UploadRequest{Key: "job", Path: path, ExpectedSHA256: syntheticDigest(data), Metadata: Metadata{Title: "Fixture"}}
	v, err := c.Upload(context.Background(), req, store)
	cp := store.data["job"]
	if !errors.Is(err, ErrProtocol) || v.ID != ownedVideoID || cp.Video.ID != v.ID || !cp.SourceVerificationFailed || cp.ChannelID != ownedChannel || cp.SessionURL != "" {
		t.Fatalf("contradictory completion lost identity or accepted as success: %v", err)
	}
	if v, err = c.Upload(context.Background(), req, store); !errors.Is(err, ErrSourceChanged) || v.ID != ownedVideoID || posts != 1 || chunks != 1 {
		t.Fatalf("review-only completion resumed: %v", err)
	}
}

func TestCheckpointChannelBindingRejectsUnboundAndForeignResume(t *testing.T) {
	path, data := fixture(t, 33)
	store := &memoryStore{data: map[string]Checkpoint{}}
	const session = "https://www.googleapis.com/upload/youtube/v3/videos?upload_id=fixture"
	posts, chunks, probes := 0, 0, 0
	c := guardedTestClient(t, func(r *http.Request) (*http.Response, error) {
		switch r.Method {
		case http.MethodGet:
			return guardResponse(r, 200, fmt.Sprintf(`{"items":[{"id":%q}]}`, ownedChannel)), nil
		case http.MethodPost:
			posts++
			_ = r.Body.Close()
			resp := guardResponse(r, 200, "")
			resp.Header.Set("Location", session)
			return resp, nil
		case http.MethodPut:
			if strings.HasPrefix(r.Header.Get("Content-Range"), "bytes */") {
				probes++
				return guardResponse(r, 308, ""), nil
			}
			chunks++
			_ = r.Body.Close()
			return guardResponse(r, 201, fmt.Sprintf(`{"id":%q,"snippet":{"channelId":%q},"status":{"privacyStatus":"private"}}`, ownedVideoID, ownedChannel)), nil
		default:
			return guardResponse(r, 500, ""), nil
		}
	}, nil, nil)
	req := UploadRequest{Key: "job", Path: path, ExpectedSHA256: syntheticDigest(data), Metadata: Metadata{Title: "Fixture"}}
	guardCalls := 0
	ctx := WithMutationGuard(context.Background(), func(context.Context) error {
		guardCalls++
		if guardCalls == 2 {
			return errors.New("synthetic interruption")
		}
		return nil
	})
	if _, err := c.Upload(ctx, req, store); !errors.Is(err, ErrMutationGuard) {
		t.Fatal(err)
	}
	cp := store.data["job"]
	if !ValidResumableCheckpointForChannel(cp, ownedChannel) || ValidResumableCheckpointForChannel(cp, foreignChannel) {
		t.Fatal("new checkpoint lacks exact channel binding")
	}
	for _, bad := range []string{"", foreignChannel} {
		changed := cp
		changed.ChannelID = bad
		store.data["job"] = changed
		if _, err := c.Upload(context.Background(), req, store); !errors.Is(err, ErrOwnershipMismatch) {
			t.Fatalf("accepted unbound or foreign session: %v", err)
		}
	}
	if posts != 1 || chunks != 0 || probes != 0 {
		t.Fatal("invalid checkpoint reached a remote session")
	}
	store.data["job"] = cp
	if v, err := c.Upload(context.Background(), req, store); err != nil || v.ID != ownedVideoID || posts != 1 || probes != 1 || chunks != 1 {
		t.Fatalf("exact channel did not safely resume: %v", err)
	}
}

func TestMetadataResponseMustConfirmAndReadOnlyReconcile(t *testing.T) {
	title := "Requested"
	current := "Original"
	writes := 0
	c := guardedTestClient(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/youtube/v3/channels" {
			return guardResponse(r, 200, fmt.Sprintf(`{"items":[{"id":%q}]}`, ownedChannel)), nil
		}
		snippet := fmt.Sprintf(`{"channelId":%q,"title":%q,"categoryId":"22"}`, ownedChannel, current)
		if r.Method == http.MethodGet {
			return guardResponse(r, 200, fmt.Sprintf(`{"items":[{"id":%q,"snippet":%s,"status":{"privacyStatus":"private"}}]}`, ownedVideoID, snippet)), nil
		}
		writes++
		var body Video
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Snippet.Title != title {
			t.Fatal("wrong requested metadata")
		}
		_ = r.Body.Close()
		return guardResponse(r, 200, fmt.Sprintf(`{"id":%q,"snippet":%s}`, ownedVideoID, snippet)), nil
	}, nil, nil)
	ctx := context.Background()
	p := MetadataPatch{Title: &title}
	v, err := c.UpdateMetadata(ctx, ownedVideoID, p)
	if !errors.Is(err, ErrMutationUnconfirmed) || v.ID != ownedVideoID || v.Snippet.Title != "Original" {
		t.Fatalf("unchanged response reported success: %v", err)
	}
	if _, match, err := c.CheckMetadata(ctx, ownedVideoID, p); err != nil || match {
		t.Fatalf("false proof of effect: %t %v", match, err)
	}
	current = title
	if _, match, err := c.CheckMetadata(ctx, ownedVideoID, p); err != nil || !match || writes != 1 {
		t.Fatalf("read-only reconciliation replayed or failed: %t %v", match, err)
	}
}

func TestPlaylistAmbiguousResponseReadOnlyReconciliation(t *testing.T) {
	present, wrong := false, false
	writes := 0
	c := guardedTestClient(t, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/youtube/v3/channels":
			return guardResponse(r, 200, fmt.Sprintf(`{"items":[{"id":%q}]}`, ownedChannel)), nil
		case "/youtube/v3/videos":
			return guardResponse(r, 200, fmt.Sprintf(`{"items":[{"id":%q,"snippet":{"channelId":%q}}]}`, ownedVideoID, ownedChannel)), nil
		case "/youtube/v3/playlists":
			return guardResponse(r, 200, fmt.Sprintf(`{"items":[{"id":"PLfixture","snippet":{"channelId":%q}}]}`, ownedChannel)), nil
		case "/youtube/v3/playlistItems":
			if r.Method == http.MethodPost {
				writes++
				present = true
				_ = r.Body.Close()
				return guardResponse(r, 200, "{"), nil
			}
			if r.URL.Query().Get("playlistId") != "PLfixture" || r.URL.Query().Get("videoId") != ownedVideoID {
				t.Fatal("unbound playlist membership read")
			}
			if !present {
				return guardResponse(r, 200, `{"items":[]}`), nil
			}
			playlist := "PLfixture"
			if wrong {
				playlist = "PLforeign"
			}
			return guardResponse(r, 200, fmt.Sprintf(`{"items":[{"id":"item1","snippet":{"playlistId":%q,"resourceId":{"kind":"youtube#video","videoId":%q}},"contentDetails":{"videoId":%q}}]}`, playlist, ownedVideoID, ownedVideoID)), nil
		default:
			return guardResponse(r, 500, ""), nil
		}
	}, nil, nil)
	ctx := context.Background()
	if _, err := c.AddOwnedPlaylistItem(ctx, ownedChannel, "PLfixture", ownedVideoID); !errors.Is(err, ErrMutationUnconfirmed) {
		t.Fatalf("ambiguous insert reported success: %v", err)
	}
	if match, err := c.CheckOwnedPlaylistItem(ctx, ownedChannel, "PLfixture", ownedVideoID); err != nil || !match {
		t.Fatalf("read-only proof failed: %t %v", match, err)
	}
	wrong = true
	if match, err := c.CheckOwnedPlaylistItem(ctx, ownedChannel, "PLfixture", ownedVideoID); !errors.Is(err, ErrProtocol) || match {
		t.Fatalf("foreign membership accepted: %t %v", match, err)
	}
	present = false
	if match, err := c.CheckOwnedPlaylistItem(ctx, ownedChannel, "PLfixture", ownedVideoID); err != nil || match || writes != 1 {
		t.Fatalf("absence replayed or was falsely confirmed: %t %v", match, err)
	}
}
