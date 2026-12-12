package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/download"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

// Use the real ready-checkpoint publication and SQLite registration path;
// no HTTP transport seam, credentials, or remote media is involved.
func readyCleanupFixture(t *testing.T, kind string) (*coreDownloadFixture, []byte) {
	t.Helper()
	ctx := context.Background()
	f := newCoreDownloadFixture(t, kind)
	f.finish(t, jobs.NeedsReview, nil)
	data := f.writeReceipt(t, download.CheckpointReady, false)
	if _, err := f.server(fixtureProbe).resumeDownload(ctx, f.job); err != nil {
		t.Fatal(err)
	}
	return f, data
}

func completedCleanupFixture(t *testing.T, kind string) (*coreDownloadFixture, []byte, jobs.Outcome) {
	t.Helper()
	ctx := context.Background()
	f, data := readyCleanupFixture(t, kind)
	var err error
	f.job, err = f.store.Claim(ctx, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	out := (MediaJobs{Library: f.library}).runDownload(ctx, f.job, func(p int) error { return f.store.Progress(ctx, f.job.ID, f.job.LeaseToken, p) }, fixtureProbe)
	if out.State != jobs.Succeeded || len(out.Result) == 0 {
		t.Fatalf("fixture download %+v", out)
	}
	return f, data, out
}

func cleanupSidecars(t *testing.T, f *coreDownloadFixture, present bool) {
	t.Helper()
	for _, suffix := range []string{".part", ".checkpoint.json"} {
		_, err := os.Lstat(filepath.Join(f.library.Path, ".vod-"+f.job.ID+suffix))
		if present && err != nil || !present && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("sidecar %s present=%v error=%v", suffix, present, err)
		}
	}
}

func TestDownloadCleanupStartupRecoveryAfterSuccess(t *testing.T) {
	for _, mode := range []string{"normal missed cleanup", "part already removed"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			f, data, out := completedCleanupFixture(t, "media_hls_download")
			cleanupSidecars(t, f, true)
			// Job success is durable; simulate process exit before hook, or
			// after the first unlink but before complete receipt removal.
			f.finish(t, jobs.Succeeded, out.Result)
			prefix := filepath.Join(f.library.Path, ".vod-"+f.job.ID)
			if mode == "part already removed" {
				if err := os.Remove(prefix + ".part"); err != nil {
					t.Fatal(err)
				}
			}
			// Force multiple streaming ReadDir batches; unrelated files and
			// staging names must never be deleted as a side effect.
			for i := 0; i < downloadCleanupPage*2+3; i++ {
				if err := os.WriteFile(filepath.Join(f.library.Path, fmt.Sprintf("other-%04d.tmp", i)), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			staging := prefix + ".checkpoint.json-crash.tmp"
			if err := os.WriteFile(staging, []byte("ambiguous staging"), 0600); err != nil {
				t.Fatal(err)
			}
			orphan := filepath.Join(f.library.Path, ".vod-00000000000000000000000000000000.checkpoint.json")
			if err := os.WriteFile(orphan, []byte("orphan receipt"), 0600); err != nil {
				t.Fatal(err)
			}
			path, capBytes := f.library.Path, f.library.MaxBytes
			if err := f.library.Close(); err != nil {
				t.Fatal(err)
			}
			if err := f.store.Close(); err != nil {
				t.Fatal(err)
			}
			store, err := jobs.Open(ctx, filepath.Join(filepath.Dir(path), "jobs.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			lib, err := assets.Open(path, store, 0, capBytes)
			if err != nil {
				t.Fatal(err)
			}
			defer lib.Close()
			f.store = store
			f.library = lib
			m := MediaJobs{Library: lib}
			report, err := m.SweepCompletedDownloads(ctx)
			if err != nil || report.Cleaned != 1 || report.Candidates != 2 || report.Skipped != 1 || report.Failed != 0 || report.Deferred != 0 || report.Truncated || report.Scanned < 2*downloadCleanupPage {
				t.Fatalf("startup sweep %+v %v", report, err)
			}
			cleanupSidecars(t, f, false)
			for _, p := range []string{prefix + ".lock", staging, orphan} {
				if _, err = os.Stat(p); err != nil {
					t.Fatal("unowned or lock file removed", err)
				}
			}
			final, err := os.ReadFile(f.req(t).Destination)
			if err != nil || !bytes.Equal(final, data) {
				t.Fatal("final modified by sweep", err)
			}
			asset, err := store.Asset(ctx, f.job.ID)
			if err != nil || asset.SHA256 != coreFixtureDigest(data) {
				t.Fatalf("asset modified %+v %v", asset, err)
			}
			j, err := store.Get(ctx, f.job.ID)
			if err != nil || j.State != jobs.Succeeded || !bytes.Equal(j.Result, out.Result) {
				t.Fatalf("job modified %+v %v", j, err)
			}
			if err = m.CleanupCompletedDownload(ctx, f.job.ID); err != nil {
				t.Fatal("cleanup not idempotent", err)
			}
			report, err = m.SweepCompletedDownloads(ctx)
			if err != nil || report.Cleaned != 0 || report.Candidates != 1 || report.Skipped != 1 {
				t.Fatalf("second sweep %+v %v", report, err)
			}
		})
	}
}

func TestDownloadCleanupPreservesUnprovenEvidence(t *testing.T) {
	for _, mode := range []string{"running", "review", "canceled success", "tampered final", "mismatched result digest", "mismatched HLS proof", "duplicate result field", "orphan part", "changed cap"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			f, _, out := completedCleanupFixture(t, "media_hls_download")
			report := out.Result
			if mode == "mismatched result digest" || mode == "mismatched HLS proof" {
				var parsed map[string]any
				if err := json.Unmarshal(report, &parsed); err != nil {
					t.Fatal(err)
				}
				if mode == "mismatched result digest" {
					parsed["asset"].(map[string]any)["sha256"] = coreFixtureDigest([]byte("different"))
				} else {
					parsed["hls"].(map[string]any)["advertised_fps"] = 30
				}
				var err error
				report, err = json.Marshal(parsed)
				if err != nil {
					t.Fatal(err)
				}
			}
			if mode == "duplicate result field" {
				report = append([]byte(`{"content_type":"video/mp4",`), report[1:]...)
			}
			switch mode {
			case "running":
			case "review":
				f.finish(t, jobs.NeedsReview, nil)
			case "canceled success":
				if _, err := f.store.Cancel(ctx, f.job.ID); err != nil {
					t.Fatal(err)
				}
				f.finish(t, jobs.Succeeded, report)
			default:
				f.finish(t, jobs.Succeeded, report)
			}
			prefix := filepath.Join(f.library.Path, ".vod-"+f.job.ID)
			if mode == "tampered final" {
				file, err := os.OpenFile(f.req(t).Destination, os.O_WRONLY, 0600)
				if err != nil {
					t.Fatal(err)
				}
				_, err = file.WriteAt([]byte{0x9f}, 20)
				file.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
			if mode == "orphan part" {
				if err := os.Remove(prefix + ".checkpoint.json"); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "changed cap" {
				f.library.MaxBytes++
			}
			m := MediaJobs{Library: f.library}
			result, err := m.SweepCompletedDownloads(ctx)
			if err != nil || result.Cleaned != 0 {
				t.Fatalf("unsafe sweep %+v %v", result, err)
			}
			if mode == "running" || mode == "review" || mode == "canceled success" {
				if result.Skipped != 1 || result.Failed != 0 {
					t.Fatalf("nonterminal accounting %+v", result)
				}
			} else if mode != "orphan part" && result.Failed != 1 {
				t.Fatalf("conflict accounting %+v", result)
			}
			if mode == "orphan part" {
				if err = m.CleanupCompletedDownload(ctx, f.job.ID); !errors.Is(err, download.ErrCheckpoint) {
					t.Fatalf("orphan part not rejected %v", err)
				}
				if _, err = os.Stat(prefix + ".part"); err != nil {
					t.Fatal(err)
				}
			} else {
				cleanupSidecars(t, f, true)
			}
		})
	}
}

func TestDownloadCleanupHashBudgetDefersWithoutMutation(t *testing.T) {
	ctx := context.Background()
	f, data, out := completedCleanupFixture(t, "media_download")
	f.finish(t, jobs.Succeeded, out.Result)
	m := MediaJobs{Library: f.library}
	cleaned, attempted, deferred, err := m.cleanupCompletedDownload(ctx, f.job.ID, int64(len(data))-1)
	if err != nil || cleaned || !deferred || attempted != 0 {
		t.Fatalf("budget result %v %d %v %v", cleaned, attempted, deferred, err)
	}
	cleanupSidecars(t, f, true)
	if err = m.CleanupCompletedDownload(ctx, f.job.ID); err != nil {
		t.Fatal(err)
	}
	cleanupSidecars(t, f, false)
}

func TestDownloadCleanupRunnerPostCommitHook(t *testing.T) {
	for _, mode := range []string{"success", "hook error", "lease revoked"} {
		t.Run(mode, func(t *testing.T) {
			f, data := readyCleanupFixture(t, "media_download")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			m := MediaJobs{Library: f.library}
			hooks := make(chan error, 1)
			handled := make(chan error, 1)
			done := make(chan struct{})
			r := jobs.Runner{Store: f.store, Bus: jobs.NewBus(), Handlers: map[string]jobs.Handler{"media_download": func(c context.Context, j jobs.Job, p func(int) error) jobs.Outcome {
				out := m.runDownload(c, j, p, fixtureProbe)
				var e error
				if out.State != jobs.Succeeded {
					e = fmt.Errorf("handler state %s", out.State)
				}
				if mode == "lease revoked" && e == nil {
					e = f.store.Finish(c, j.ID, j.LeaseToken, jobs.NeedsReview, nil, "revoked before finish")
				}
				handled <- e
				return out
			}}, AfterSuccess: func(c context.Context, id string) error {
				j, e := f.store.Get(c, id)
				if e == nil && (j.State != jobs.Succeeded || j.Progress != 100 || j.LeaseToken != "" || len(j.Result) == 0) {
					e = errors.New("hook invoked before committed success")
				}
				if e == nil && mode == "hook error" {
					e = errors.New("fixture interrupted cleanup")
				}
				if e == nil {
					e = m.CleanupCompletedDownload(c, id)
				}
				hooks <- e
				cancel()
				return e
			}}
			go func() { defer close(done); r.Run(ctx) }()
			select {
			case e := <-handled:
				if e != nil {
					t.Fatal(e)
				}
			case <-ctx.Done():
				t.Fatal("handler not reached")
			}
			if mode == "lease revoked" {
				cancel()
			} else {
				select {
				case e := <-hooks:
					if (mode == "success") != (e == nil) {
						t.Fatalf("hook outcome %v", e)
					}
				case <-ctx.Done():
					t.Fatal("hook not reached")
				}
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("runner failed to stop")
			}
			j, err := f.store.Get(context.Background(), f.job.ID)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "lease revoked" {
				select {
				case e := <-hooks:
					t.Fatalf("hook invoked after failed finish %v", e)
				default:
				}
				if j.State != jobs.NeedsReview {
					t.Fatalf("revoked state %+v", j)
				}
				cleanupSidecars(t, f, true)
				return
			}
			if j.State != jobs.Succeeded {
				t.Fatalf("hook altered committed success %+v", j)
			}
			cleanupSidecars(t, f, mode == "hook error")
			if mode == "hook error" {
				report, e := m.SweepCompletedDownloads(context.Background())
				if e != nil || report.Cleaned != 1 {
					t.Fatalf("missed hook recovery %+v %v", report, e)
				}
				cleanupSidecars(t, f, false)
			}
			actual, e := os.ReadFile(f.req(t).Destination)
			if e != nil || !bytes.Equal(actual, data) {
				t.Fatal("hook changed registered output", e)
			}
		})
	}
}
