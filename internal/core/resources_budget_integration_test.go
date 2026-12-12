package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/resource"
	"github.com/whiteexcellent/vod-automation/internal/youtube"
)

// Exercise the real runner, production YouTubeManager handlers, protected
// receipt store and actual SQLite ledger through a deny-by-default mock.
func TestCoreLocalTransferBudgetRunnerVideoAndThumbnails(t *testing.T) {
	ctx := context.Background()
	f := newThumbnailRecoveryFixture(t)
	m := f.m
	video := []byte("synthetic video payload for transfer accounting")
	asset, err := m.library.Import(ctx, "fixture.mp4", int64(len(video)), bytes.NewReader(video))
	if err != nil {
		t.Fatal(err)
	}
	if err = m.store.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	root := filepath.Dir(m.root)
	path := filepath.Join(root, "jobs.sqlite")
	if _, err = m.store.MigrateResourceBudgetV1WithBackup(ctx, path, filepath.Join(root, "before.sqlite"), filepath.Join(root, "marker.json")); err != nil {
		t.Fatal(err)
	}
	if err = m.store.StartResourceBudgetCoverage(ctx); err != nil {
		t.Fatal(err)
	}
	// Isolated fixture only: model a complete UTC calendar month. The real
	// activation API cannot backdate coverage or invent historical counters.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	_, err = db.ExecContext(ctx, "UPDATE resource_budget_meta SET coverage_started_ms=? WHERE id=1", start.UnixMilli())
	closeErr := db.Close()
	if err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	settings := resource.Default()
	settings.Transfer.DailyBytes = int64(len(video) + 2*len(f.image))
	settings.Transfer.MonthlyBytes = settings.Transfer.DailyBytes
	if err = m.store.SetResources(ctx, settings); err != nil {
		t.Fatal(err)
	}
	if err = m.store.SetPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
	var starts, chunks, thumbnails atomic.Int32
	var consumed atomic.Int64
	m.httpClient = &http.Client{Transport: studioMockTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "www.googleapis.com" || r.Header.Get("Authorization") != "Bearer fixture-access" {
			return nil, fmt.Errorf("unexpected mocked endpoint")
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/channels":
			return effectResponse(r, fmt.Sprintf(`{"items":[{"id":%q}]}`, f.account.ChannelID), 200), nil
		case r.Method == http.MethodGet && r.URL.Path == "/youtube/v3/videos":
			return effectResponse(r, fmt.Sprintf(`{"items":[{"id":%q,"snippet":{"channelId":%q},"status":{"privacyStatus":"private"}}]}`, recoveryVideoID, f.account.ChannelID), 200), nil
		case r.Method == http.MethodPost && r.URL.Path == "/upload/youtube/v3/videos":
			starts.Add(1)
			var body struct{ Status youtube.Status }
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Status.Privacy != youtube.Private {
				return nil, fmt.Errorf("invalid upload metadata")
			}
			resp := effectResponse(r, "", 200)
			resp.Header.Set("Location", "https://www.googleapis.com/upload/youtube/v3/videos?upload_id=local-budget-fixture")
			return resp, nil
		case r.Method == http.MethodPut && r.URL.Query().Get("upload_id") == "local-budget-fixture":
			chunks.Add(1)
			b, e := io.ReadAll(r.Body)
			if e != nil || !bytes.Equal(b, video) {
				return nil, fmt.Errorf("unexpected video payload")
			}
			consumed.Add(int64(len(b)))
			return effectResponse(r, fmt.Sprintf(`{"id":%q,"snippet":{"channelId":%q},"status":{"privacyStatus":"private"}}`, recoveryVideoID, f.account.ChannelID), 200), nil
		case r.Method == http.MethodPost && r.URL.Path == "/upload/youtube/v3/thumbnails/set":
			thumbnails.Add(1)
			b, e := io.ReadAll(r.Body)
			if e != nil || !bytes.Equal(b, f.image) || r.URL.Query().Get("videoId") != recoveryVideoID {
				return nil, fmt.Errorf("unexpected thumbnail payload")
			}
			consumed.Add(int64(len(b)))
			return effectResponse(r, "", 200), nil
		default:
			return nil, fmt.Errorf("unexpected mocked provider operation")
		}
	})}
	f.payload.AssetID = asset.ID
	create := func(kind, key string, p any) jobs.Job {
		t.Helper()
		raw, e := json.Marshal(p)
		if e != nil {
			t.Fatal(e)
		}
		j, fresh, e := m.store.Create(ctx, jobs.Request{Kind: kind, Key: key, Payload: raw})
		if e != nil || !fresh {
			t.Fatal(fresh, e)
		}
		return j
	}
	upload := create("youtube_upload", "budget-video", f.payload)
	standalonePayload := videoEditPayload{AccountID: f.account.ID, VideoID: recoveryVideoID, ThumbnailAssetID: f.payload.ThumbnailAssetID}
	standalone := create("youtube_thumbnail", "budget-image", standalonePayload)
	bus := jobs.NewBus()
	events, unsub := bus.Subscribe()
	defer unsub()
	runner := jobs.Runner{Store: m.store, Bus: bus, Handlers: m.Handlers(), LocalTransferBudgetOptIn: true}
	runCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	done := make(chan struct{})
	go func() { defer close(done); runner.Run(runCtx) }()
	defer func() { cancel(); <-done }()
	seen := map[string]bool{}
	for len(seen) < 2 {
		select {
		case e := <-events:
			if (e.ID == upload.ID || e.ID == standalone.ID) && e.State != jobs.Running && e.State != jobs.Queued {
				if e.State != jobs.Succeeded {
					got, _ := m.store.Get(ctx, e.ID)
					t.Fatalf("payload handler failed: %s %s", e.State, got.Error)
				}
				seen[e.ID] = true
			}
		case <-runCtx.Done():
			t.Fatal("runner did not finish both jobs")
		}
	}
	usage, err := m.store.ResourceBudgetUsage(ctx)
	status, statusErr := m.store.ResourceBudgetStatus(ctx)
	if err != nil || statusErr != nil || !usage.Daily.Complete || usage.Daily.MeasuredUploadBytes != settings.Transfer.DailyBytes ||
		usage.Daily.ChargeBytes != settings.Transfer.DailyBytes || usage.Daily.ReservedUploadBytes != 0 || status.Rows != 3 ||
		consumed.Load() != settings.Transfer.DailyBytes || starts.Load() != 1 || chunks.Load() != 1 || thumbnails.Load() != 2 {
		t.Fatalf("durable usage mismatch: %+v status=%+v calls=%d/%d/%d err=%v %v", usage.Daily, status, starts.Load(), chunks.Load(), thumbnails.Load(), err, statusErr)
	}
	_, view, err := m.store.ResourceRuntimeSnapshot(ctx, true)
	if err != nil || view.State != "local_payload_accounting" || view.Daily == nil || !view.Daily.Complete || view.UploadPolicyAllows || view.DownloadPolicyAllows {
		t.Fatalf("exhausted shared budget not visible: %+v %v", view, err)
	}
	blocked := create("youtube_thumbnail", "budget-exhausted", standalonePayload)
	deadline := time.NewTimer(4 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			got, e := m.store.Get(ctx, blocked.ID)
			if e != nil || got.State != jobs.Queued || got.Attempts != 0 {
				t.Fatalf("exhaustion consumed an attempt: %+v %v", got, e)
			}
			if strings.HasPrefix(got.Error, "Waiting for transfer policy:") {
				if thumbnails.Load() != 2 {
					t.Fatal("exhausted quota dispatched another payload")
				}
				return
			}
		case <-deadline.C:
			t.Fatal("runner did not durably report exhausted policy")
		}
	}
}
