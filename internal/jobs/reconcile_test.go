package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestChannelExistsFindsEntriesBeyondUIPage(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	for i := 0; i < 225; i++ {
		if _, err := s.CreateChannel(ctx, "kick", fmt.Sprintf("streamer-%03d", i)); err != nil {
			t.Fatal(err)
		}
	}
	channels, err := s.Channels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(channels) != 200 {
		t.Fatalf("UI page size = %d, want 200", len(channels))
	}
	for _, slug := range []string{"streamer-000", "streamer-224"} {
		found, lookupErr := s.ChannelExists(ctx, "kick", slug)
		if lookupErr != nil || !found {
			t.Fatalf("exact lookup for %s found=%v err=%v", slug, found, lookupErr)
		}
	}
}

func TestYouTubeAccountDeletionBlocksQueuedAndAmbiguousWork(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	accountID := strings.Repeat("a", 32)
	if err := s.AddYouTubeAccount(ctx, YouTubeAccount{ID: accountID, Label: "Test", ChannelID: "UC" + strings.Repeat("a", 22)}); err != nil {
		t.Fatal(err)
	}
	payload := json.RawMessage(fmt.Sprintf(`{"account_id":%q}`, accountID))
	job, _, err := s.Create(ctx, Request{Kind: "youtube_upload", Key: "delete-account-queued-test", Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	ids, err := s.YouTubeUploadJobIDs(ctx, accountID)
	if err != nil || len(ids) != 1 || ids[0] != job.ID {
		t.Fatalf("upload job ids=%v err=%v", ids, err)
	}
	if err = s.CheckYouTubeAccountDeletion(ctx, accountID); !errors.Is(err, ErrConflict) {
		t.Fatalf("queued upload deletion error=%v, want conflict", err)
	}
	if err = s.DeleteYouTubeAccount(ctx, accountID); !errors.Is(err, ErrConflict) {
		t.Fatalf("delete queued upload error=%v, want conflict", err)
	}
	if _, err = s.Cancel(ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.DeleteYouTubeAccount(ctx, accountID); err != nil {
		t.Fatalf("delete after explicit cancel: %v", err)
	}
	if _, err = s.YouTubeAccount(ctx, accountID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("account still exists: %v", err)
	}
}

func TestYouTubeAccountDeletionBlocksWorkflowWithoutUploadChild(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	if _, err := s.CreateChannel(ctx, "kick", "jantoo"); err != nil {
		t.Fatal(err)
	}
	accountID := strings.Repeat("b", 32)
	if err := s.AddYouTubeAccount(ctx, YouTubeAccount{ID: accountID, Label: "Test", ChannelID: "UC" + strings.Repeat("a", 22)}); err != nil {
		t.Fatal(err)
	}
	kids := false
	spec := WorkflowSpec{
		Channel: "jantoo", SourceID: "123456789", SourceTitle: "Test VOD",
		Start: time.Now().Add(-2 * time.Hour).UTC(), End: time.Now().Add(-time.Hour).UTC(),
		URL: "https://cdn.kick.com/vod.mp4", Name: "vod.mp4", AccountID: accountID,
		UploadTitle: "Test VOD", MadeForKids: &kids,
	}
	if _, _, err := s.CreateWorkflow(ctx, spec); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckYouTubeAccountDeletion(ctx, accountID); !errors.Is(err, ErrConflict) {
		t.Fatalf("workflow without upload child deletion error=%v, want conflict", err)
	}
}

func TestReconcileDownloadedAssetRequiresExactVerifiedAssetAndNoCancel(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	id := strings.Repeat("c", 32)
	payload := json.RawMessage(`{"url":"https://cdn.kick.com/vod.mp4","name":"vod.mp4"}`)
	job, _, err := s.Create(ctx, Request{Kind: "media_download", Key: "reconcile-download-test", Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := s.Claim(ctx, 30*time.Second)
	if err != nil || claimed.ID != job.ID {
		t.Fatalf("claim job=%+v err=%v", claimed, err)
	}
	if err = s.Finish(ctx, claimed.ID, claimed.LeaseToken, NeedsReview, nil, "worker interrupted"); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("synthetic media bytes"))
	asset := Asset{ID: id, Name: "vod.mp4", Filename: id + ".mp4", Bytes: int64(len("synthetic media bytes")), SHA256: hex.EncodeToString(digest[:])}
	if _, err = s.AddAsset(ctx, asset); err != nil {
		t.Fatal(err)
	}
	result, _ := json.Marshal(map[string]any{"asset": asset, "source": map[string]any{"size_bytes": asset.Bytes, "duration_seconds": 60, "streams": []map[string]any{{"codec_type": "video", "width": 1280, "height": 720}}}})
	if _, err = s.ReconcileDownloadedAsset(ctx, claimed.ID, result); !errors.Is(err, ErrInvalid) {
		t.Fatalf("wrong asset id reconciliation error=%v, want invalid", err)
	}
	asset.ID = claimed.ID
	asset.Filename = claimed.ID + ".mp4"
	if _, err = s.AddAsset(ctx, asset); err != nil {
		t.Fatal(err)
	}
	result, _ = json.Marshal(map[string]any{"asset": asset, "source": map[string]any{"size_bytes": asset.Bytes, "duration_seconds": 60, "streams": []map[string]any{{"codec_type": "video", "width": 1280, "height": 720}}}})
	updated, err := s.ReconcileDownloadedAsset(ctx, claimed.ID, result)
	if err != nil || updated.State != Succeeded || updated.Progress != 100 {
		t.Fatalf("reconciled job=%+v err=%v", updated, err)
	}

	// A user cancellation wins over local-file reconciliation.
	job2, _, err := s.Create(ctx, Request{Kind: "media_download", Key: "reconcile-download-cancel-test", Payload: json.RawMessage(`{"url":"https://media.example.test/other.mp4","name":"vod.mp4"}`)})
	if err != nil {
		t.Fatal(err)
	}
	claimed2, err := s.Claim(ctx, 30*time.Second)
	if err != nil || claimed2.ID != job2.ID {
		t.Fatalf("second claim job=%+v err=%v", claimed2, err)
	}
	if _, err = s.Cancel(ctx, claimed2.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.Finish(ctx, claimed2.ID, claimed2.LeaseToken, NeedsReview, nil, "cancelled during download"); err != nil {
		t.Fatal(err)
	}
	asset2 := asset
	asset2.ID = claimed2.ID
	asset2.Filename = claimed2.ID + ".mp4"
	if _, err = s.AddAsset(ctx, asset2); err != nil {
		t.Fatal(err)
	}
	result2, _ := json.Marshal(map[string]any{"asset": asset2, "source": map[string]any{"size_bytes": asset2.Bytes, "duration_seconds": 60, "streams": []map[string]any{{"codec_type": "video", "width": 1280, "height": 720}}}})
	if _, err = s.ReconcileDownloadedAsset(ctx, claimed2.ID, result2); !errors.Is(err, ErrConflict) {
		t.Fatalf("canceled reconciliation error=%v, want conflict", err)
	}
}
