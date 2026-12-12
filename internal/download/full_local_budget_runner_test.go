package download

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/resource"
)

// Both real download implementations run under production queue claims and
// the full-local scoped authority. All HTTP bodies come from in-process
// fixtures; the ordinary transport cannot reach an external provider.
func TestFullLocalBudgetRunnerDirectAndHLS(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.sqlite")
	s, err := jobs.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err = s.MigrateResourceBudgetV1WithBackup(ctx, path, filepath.Join(dir, "before.sqlite"), filepath.Join(dir, "marker.json")); err != nil {
		t.Fatal(err)
	}
	if err = s.StartResourceBudgetCoverage(ctx); err != nil {
		t.Fatal(err)
	}
	if err = s.SetPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
	created := map[string]string{}
	for _, kind := range []string{"media_download", "media_hls_download"} {
		j, fresh, e := s.Create(ctx, jobs.Request{Kind: kind, Key: "full-local-" + kind})
		if e != nil || !fresh {
			t.Fatal(fresh, e)
		}
		created[j.ID] = kind
	}
	direct := fixture(9000)
	a, b := tsFixture(2, 0x31), tsFixture(4, 0x32)
	master := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000,RESOLUTION=1280x720,FRAME-RATE=60\nselected.m3u8\n"
	requests := map[string]Request{
		"media_download":     durableRequest(t, int64(len(direct)), false),
		"media_hls_download": durableRequest(t, int64(len(a)+len(b)), true),
	}
	for id, kind := range created {
		req := requests[kind]
		req.CheckpointID = id
		if kind == "media_hls_download" {
			req.QualityHeight = 720
		}
		requests[kind] = req
	}
	bus := jobs.NewBus()
	events, unsub := bus.Subscribe()
	defer unsub()
	handler := func(c context.Context, j jobs.Job, _ func(int) error) jobs.Outcome {
		fail := func(e error) jobs.Outcome { return jobs.Outcome{State: jobs.NeedsReview, Message: fmt.Sprint(e)} }
		req := requests[j.Kind]
		hooks, e := s.NewLocalTransferBudgetHooks(c, j, resource.Download, 0)
		if e != nil {
			return fail(e)
		}
		req.Accounting = hooks
		req.BeforeRequest = func(c context.Context) error { return s.CheckRunnerTransferAdmission(c, j) }
		if j.Kind == "media_download" {
			_, e := download(c, req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return directFixtureResponse(r, direct, checkpointTag, bytes.NewReader(direct)), nil
			}))
			if e != nil {
				return fail(e)
			}
		} else {
			_, e := downloadHLS(c, req, roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/v/master.m3u8":
					return playlistResponse(r, master), nil
				case "/v/selected.m3u8":
					return playlistResponse(r, mediaVOD), nil
				case "/v/a.ts":
					return tsResponse(r, a), nil
				case "/v/b.ts":
					return tsResponse(r, b), nil
				default:
					return nil, fmt.Errorf("unexpected mock path")
				}
			}))
			if e != nil {
				return fail(e)
			}
		}
		return jobs.Outcome{State: jobs.Succeeded}
	}
	runner := jobs.Runner{Store: s, Bus: bus, Handlers: map[string]jobs.Handler{"media_download": handler, "media_hls_download": handler}, LocalTransferBudgetOptIn: true}
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	done := make(chan struct{})
	go func() { defer close(done); runner.Run(runCtx) }()
	defer func() { cancel(); <-done }()
	for len(created) > 0 {
		select {
		case e := <-events:
			if _, ok := created[e.ID]; !ok || e.State == jobs.Running || e.State == jobs.Queued {
				continue
			}
			if e.State != jobs.Succeeded {
				j, _ := s.Get(ctx, e.ID)
				t.Fatalf("runner download failed: %s %s", e.State, j.Error)
			}
			delete(created, e.ID)
		case <-runCtx.Done():
			t.Fatal("runner did not finish downloads")
		}
	}
	requirePublished(t, requests["media_download"], false, direct)
	requirePublished(t, requests["media_hls_download"], true, append(bytes.Clone(a), b...))
	requireBudgetPayload(t, s, int64(len(direct)+len(master)+len(mediaVOD)+len(a)+len(b)), 0)
}
