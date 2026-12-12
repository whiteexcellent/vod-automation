package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

func TestDownloadReconcilerRegistersOnlyVerifiedCompletedFile(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store, err := jobs.Open(ctx, filepath.Join(root, "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	library, err := assets.Open(filepath.Join(root, "assets"), store, 0, 4*assets.MiB)
	if err != nil {
		t.Fatal(err)
	}
	defer library.Root.Close()

	payload, _ := json.Marshal(downloadPayload{URL: "https://cdn.kick.com/vod.mp4", Name: "vod.mp4"})
	created, _, err := store.Create(ctx, jobs.Request{Kind: "media_download", Key: "download-reconcile-core-test", Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := store.Claim(ctx, 30*time.Second)
	if err != nil || claimed.ID != created.ID {
		t.Fatalf("claim=%+v err=%v", claimed, err)
	}
	if err = store.Finish(ctx, claimed.ID, claimed.LeaseToken, jobs.NeedsReview, nil, "interrupted after file write"); err != nil {
		t.Fatal(err)
	}
	claimed, err = store.Get(ctx, claimed.ID)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("synthetic completed media payload")
	path := filepath.Join(library.Path, claimed.ID+".mp4")
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	probe := func(_ context.Context, candidate string) (media.MediaInfo, error) {
		st, statErr := os.Stat(candidate)
		if statErr != nil {
			return media.MediaInfo{}, statErr
		}
		return media.MediaInfo{SizeBytes: st.Size(), DurationSeconds: 12, Streams: []media.Stream{{Type: "video", Width: 1280, Height: 720}}}, nil
	}
	reconciler := NewDownloadReconciler(library, probe)
	if reconciler == nil {
		t.Fatal("expected configured reconciler")
	}
	if _, err = reconciler(ctx, claimed); err != jobs.ErrConflict {
		t.Fatalf("unregistered proofless output accepted: %v", err)
	}
	sum := sha256.Sum256(data)
	if _, err = library.RegisterGenerated(ctx, claimed.ID, "vod.mp4", ".mp4", hex.EncodeToString(sum[:])); err != nil {
		t.Fatal(err)
	}
	result, err := reconciler(ctx, claimed)
	if err != nil {
		t.Fatalf("reconcile local file: %v", err)
	}
	updated, err := store.ReconcileDownloadedAssetChecked(ctx, claimed, result)
	if err != nil || updated.State != jobs.Succeeded || updated.Progress != 100 {
		t.Fatalf("updated=%+v err=%v", updated, err)
	}
	asset, err := store.Asset(ctx, claimed.ID)
	if err != nil || asset.Bytes != int64(len(data)) || asset.SHA256 == "" {
		t.Fatalf("asset=%+v err=%v", asset, err)
	}
}

func TestDownloadReconcilerFailsClosedForUnregisteredHLS(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store, err := jobs.Open(ctx, filepath.Join(root, "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	library, err := assets.Open(filepath.Join(root, "assets"), store, 0, 4*assets.MiB)
	if err != nil {
		t.Fatal(err)
	}
	defer library.Root.Close()
	payload, _ := json.Marshal(downloadPayload{URL: "https://example.com/vod.m3u8", Name: "vod.ts"})
	created, _, err := store.Create(ctx, jobs.Request{Kind: "media_hls_download", Key: "hls-reconcile-core-test", Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := store.Claim(ctx, 30*time.Second)
	if err != nil || claimed.ID != created.ID {
		t.Fatalf("claim=%+v err=%v", claimed, err)
	}
	if err = store.Finish(ctx, claimed.ID, claimed.LeaseToken, jobs.NeedsReview, nil, "interrupted before asset registration"); err != nil {
		t.Fatal(err)
	}
	claimed, err = store.Get(ctx, claimed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(library.Path, claimed.ID+".ts"), []byte("synthetic transport stream"), 0600); err != nil {
		t.Fatal(err)
	}
	reconciler := NewDownloadReconciler(library, func(context.Context, string) (media.MediaInfo, error) {
		return media.MediaInfo{SizeBytes: 26, DurationSeconds: 10, Streams: []media.Stream{{Type: "video", Width: 1280, Height: 720}}}, nil
	})
	if _, err = reconciler(ctx, claimed); err != jobs.ErrConflict {
		t.Fatalf("unregistered HLS reconciliation error=%v, want conflict", err)
	}
}

func TestResumeDownloadNeverRedownloadsWhenNoFinalArtifactExists(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store, err := jobs.Open(ctx, filepath.Join(root, "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	library, err := assets.Open(filepath.Join(root, "assets"), store, 0, 4*assets.MiB)
	if err != nil {
		t.Fatal(err)
	}
	defer library.Root.Close()
	payload, _ := json.Marshal(downloadPayload{URL: "https://cdn.kick.com/vod.mp4", Name: "vod.mp4"})
	created, _, err := store.Create(ctx, jobs.Request{Kind: "media_download", Key: "download-restart-no-artifact-test", Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := store.Claim(ctx, 30*time.Second)
	if err != nil || claimed.ID != created.ID {
		t.Fatalf("claim=%+v err=%v", claimed, err)
	}
	if err = store.Finish(ctx, claimed.ID, claimed.LeaseToken, jobs.NeedsReview, nil, "interrupted before final file"); err != nil {
		t.Fatal(err)
	}
	probe := func(context.Context, string) (media.MediaInfo, error) {
		t.Fatal("probe must not run when no final file exists")
		return media.MediaInfo{}, nil
	}
	s := &Server{Store: store, Library: library, Bus: jobs.NewBus(), Capabilities: map[string]Capability{"media_download": {Available: true}}, ReconcileDownload: NewDownloadReconciler(library, probe)}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/jobs/"+claimed.ID+"/resume", nil)
	req.SetPathValue("id", claimed.ID)
	rec := httptest.NewRecorder()
	s.resumeJob(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("resume status=%d body=%s", rec.Code, rec.Body.String())
	}
	updated, err := store.Get(ctx, claimed.ID)
	if err != nil || updated.State != jobs.NeedsReview {
		t.Fatalf("reconciliation unexpectedly changed job=%+v err=%v", updated, err)
	}
}
