package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

func claimRangeProxy(t *testing.T, store *jobs.Store, p proxyPayload, key string) jobs.Job {
	t.Helper()
	ctx := context.Background()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	created, fresh, err := store.Create(ctx, jobs.Request{Kind: "media_proxy", Key: key, Payload: raw})
	if err != nil || !fresh {
		t.Fatalf("create %+v %v %v", created, fresh, err)
	}
	j, err := store.Claim(ctx, 30*time.Second)
	if err != nil || j.ID != created.ID {
		t.Fatalf("claim %+v %v", j, err)
	}
	return j
}

// A synthetic, committed producer proof lets these tests exercise the exact
// persistent catalog, filesystem digest, lease and quota behavior without
// invoking FFmpeg. A separate local FFmpeg test covers a real producer.
func proxyProducerFixture(t *testing.T, m ProxyJobs, source jobs.Asset, p proxyPayload, key string, mutate func(*proxyJobResult), state jobs.State, canceled bool) (jobs.Job, proxyJobResult) {
	t.Helper()
	ctx := context.Background()
	j := claimRangeProxy(t, m.Library.Store, p, key)
	body := []byte("synthetic preview bytes " + key)
	if err := m.Library.Root.WriteFile(j.ID+".mp4", body, 0600); err != nil {
		t.Fatal(err)
	}
	input := media.MediaInfo{SizeBytes: source.Bytes, DurationSeconds: 8, Streams: []media.Stream{{Type: "video", Codec: "h264", Width: 640, Height: 360, PixelFormat: "yuv420p", AverageFrameRate: "60/1"}}}
	end, duration, ok := proxyResolvedRange(p, input)
	if !ok {
		t.Fatal("bad fixture interval")
	}
	q := media.ProxyReport{ProfileHeight: p.Height, StartMS: p.StartMS, EndMS: end, ExpectedDurationSeconds: duration, Input: input, Output: media.MediaInfo{SizeBytes: int64(len(body)), DurationSeconds: duration, Streams: input.Streams}, OutputSHA256: coreFixtureDigest(body), Reencoded: true, CadenceMode: "passthrough", Threads: 2}
	a, err := m.register(ctx, j, q)
	if err != nil {
		t.Fatal(err)
	}
	r := proxyJobResult{Asset: a, SourceAssetID: source.ID, SourceSHA256: source.SHA256, Height: p.Height, StartMS: p.StartMS, EndMS: end, Quality: q, ProfileVersion: ProxyProfileVersion, RequestedStartMS: p.StartMS, RequestedEndMS: p.EndMS}
	if mutate != nil {
		mutate(&r)
	}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if canceled {
		if _, err = m.Library.Store.Cancel(ctx, j.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err = m.Library.Store.Finish(ctx, j.ID, j.LeaseToken, state, raw, ""); err != nil {
		t.Fatal(err)
	}
	j, err = m.Library.Store.Get(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	return j, r
}

func readProxyResult(t *testing.T, raw json.RawMessage) proxyJobResult {
	t.Helper()
	var r proxyJobResult
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestProxyReuseExactRangePersistsAcrossRestartAndFullQuota(t *testing.T) {
	ctx := context.Background()
	lib, store := proxyLibrary(t)
	source := proxyImport(t, lib, []byte("source bytes"))
	p := proxyPayload{AssetID: source.ID, Height: 360, StartMS: 1000, EndMS: 2500}
	producer, want := proxyProducerFixture(t, ProxyJobs{Library: lib}, source, p, "original", nil, jobs.Succeeded, false)
	path, maxBytes := lib.Path, lib.MaxBytes
	if err := lib.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := jobs.Open(ctx, filepath.Join(filepath.Dir(path), "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	lib, err = assets.Open(path, store, 0, maxBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer lib.Close()
	m := ProxyJobs{Library: lib, QuotaBytes: want.Asset.Bytes}
	raw, err := m.FindReusableProxy(ctx, p.AssetID, p.Height, p.StartMS, p.EndMS)
	if err != nil || raw == nil {
		t.Fatalf("restarted lookup %s %v", raw, err)
	}
	r := readProxyResult(t, raw)
	if !r.Reused || r.ReusedFromJobID != producer.ID || r.Asset.ID != producer.ID || r.Asset.SHA256 != want.Asset.SHA256 || r.StartMS != p.StartMS || r.EndMS != p.EndMS {
		t.Fatalf("wrong reused result %+v", r)
	}
	j := claimRangeProxy(t, store, p, "reuse-full-quota")
	// Reuse does not require an encoder or new disk space.
	free, err := lib.FreeBytes()
	if err != nil || free > 1<<62 {
		t.Fatal(err)
	}
	lib.Reserve = int64(free) + assets.MiB
	out := m.Render(ctx, j, func(progress int) error { return store.Progress(ctx, j.ID, j.LeaseToken, progress) })
	if out.State != jobs.Succeeded {
		t.Fatalf("reuse failed at full quota/reserve %+v", out)
	}
	r = readProxyResult(t, out.Result)
	if r.Asset.ID != producer.ID || !r.Reused {
		t.Fatalf("unexpected result %+v", r)
	}
	if _, err = store.Asset(ctx, j.ID); !errors.Is(err, jobs.ErrNotFound) {
		t.Fatal("reuse created asset row", err)
	}
	if _, err = lib.Root.Lstat(j.ID + ".mp4"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("reuse created file", err)
	}
	if err = store.Finish(ctx, j.ID, j.LeaseToken, out.State, out.Result, ""); err != nil {
		t.Fatal(err)
	}
	preview, err := m.StoragePreview(ctx)
	if err != nil || preview.AccountedBytes != want.Asset.Bytes || preview.RegisteredBytes != want.Asset.Bytes || preview.AvailableBytes != 0 || preview.CandidateCount != 0 || preview.ProtectedCount != 1 || !preview.ReadOnly || len(preview.Entries) != 1 || !slices.Contains(preview.Entries[0].Reasons, "job_result_reference") {
		t.Fatalf("reuse storage %+v %v", preview, err)
	}
	// A nonmatching interval cannot take advantage of the no-write path.
	p.StartMS++
	j = claimRangeProxy(t, store, p, "quota-miss")
	out = m.Render(ctx, j, func(int) error { t.Fatal("quota miss started render"); return nil })
	if out.State != jobs.WaitingSpace {
		t.Fatalf("quota miss %+v", out)
	}
}

func TestProxyReuseRejectsDifferentIdentityAndUnprovenProducer(t *testing.T) {
	for _, mode := range []string{"height", "range", "EOF sentinel", "identical bytes different asset", "profile", "source digest", "legacy", "wrong asset", "canceled", "review", "tampered proxy", "tampered source", "missing output"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			lib, store := proxyLibrary(t)
			source := proxyImport(t, lib, []byte("source bytes"))
			m := ProxyJobs{Library: lib}
			p := proxyPayload{AssetID: source.ID, Height: 360, StartMS: 1000, EndMS: 2500}
			if mode == "EOF sentinel" {
				p.EndMS = 0
			}
			state := jobs.Succeeded
			if mode == "review" {
				state = jobs.NeedsReview
			}
			producer, r := proxyProducerFixture(t, m, source, p, "producer", func(r *proxyJobResult) {
				switch mode {
				case "profile":
					r.ProfileVersion = "different-profile"
				case "legacy":
					r.ProfileVersion = ""
				case "source digest":
					r.SourceSHA256 = coreFixtureDigest([]byte("wrong"))
				case "wrong asset":
					r.Asset.ID = source.ID
				}
			}, state, mode == "canceled")
			switch mode {
			case "height":
				p.Height = 540
			case "range":
				p.StartMS++
			case "EOF sentinel":
				p.EndMS = 8000
			case "identical bytes different asset":
				p.AssetID = proxyImport(t, lib, []byte("source bytes")).ID
			case "tampered proxy":
				if err := lib.Root.WriteFile(producer.ID+".mp4", bytes.Repeat([]byte{'x'}, int(r.Asset.Bytes)), 0600); err != nil {
					t.Fatal(err)
				}
			case "tampered source":
				if err := lib.Root.WriteFile(source.Filename, bytes.Repeat([]byte{'x'}, int(source.Bytes)), 0600); err != nil {
					t.Fatal(err)
				}
			case "missing output":
				if err := lib.Root.Remove(producer.ID + ".mp4"); err != nil {
					t.Fatal(err)
				}
			}
			raw, err := m.FindReusableProxy(ctx, p.AssetID, p.Height, p.StartMS, p.EndMS)
			if mode == "tampered source" {
				if err == nil {
					t.Fatal("changed original accepted")
				}
				return
			}
			if err != nil || raw != nil {
				t.Fatalf("unsafe hit %s %v", raw, err)
			}
			// All misses are read-only and do not mutate the producer state.
			latest, err := store.Get(ctx, producer.ID)
			if err != nil || latest.State != producer.State || !bytes.Equal(latest.Result, producer.Result) {
				t.Fatalf("producer modified %+v %v", latest, err)
			}
		})
	}
}

func TestProxyReuseCancellationAndSubstitutionAtProgress(t *testing.T) {
	for _, mode := range []string{"cancel", "source changed", "proxy changed"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			lib, store := proxyLibrary(t)
			source := proxyImport(t, lib, []byte("source bytes"))
			p := proxyPayload{AssetID: source.ID, Height: 360, StartMS: 1000, EndMS: 2500}
			m := ProxyJobs{Library: lib}
			producer, r := proxyProducerFixture(t, m, source, p, "producer", nil, jobs.Succeeded, false)
			j := claimRangeProxy(t, store, p, "reuse")
			out := m.Render(ctx, j, func(int) error {
				switch mode {
				case "cancel":
					_, err := store.Cancel(ctx, j.ID)
					return err
				case "source changed":
					return lib.Root.WriteFile(source.Filename, bytes.Repeat([]byte{'x'}, int(source.Bytes)), 0600)
				default:
					return lib.Root.WriteFile(producer.ID+".mp4", bytes.Repeat([]byte{'x'}, int(r.Asset.Bytes)), 0600)
				}
			})
			if mode == "cancel" {
				if out.State != jobs.Canceled {
					t.Fatalf("cancel outcome %+v", out)
				}
			} else if out.State != jobs.Failed {
				t.Fatalf("substitution outcome %+v", out)
			}
			if len(out.Result) != 0 {
				t.Fatal("unverified result returned")
			}
			if _, err := store.Asset(ctx, j.ID); !errors.Is(err, jobs.ErrNotFound) {
				t.Fatal("reuse registered new asset", err)
			}
			if _, err := lib.Root.Lstat(j.ID + ".mp4"); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("reuse wrote file", err)
			}
		})
	}
}

func TestProxyStoragePreviewReferenceProtectionAndAccounting(t *testing.T) {
	ctx := context.Background()
	lib, store := proxyLibrary(t)
	source := proxyImport(t, lib, []byte("source bytes"))
	m := ProxyJobs{Library: lib, QuotaBytes: 10000}
	p := proxyPayload{AssetID: source.ID, Height: 360, StartMS: 1000, EndMS: 2500}
	created := map[string]proxyJobResult{}
	var total int64
	for _, key := range []string{"candidate", "project", "dependency", "pending", "workflow", "tampered"} {
		_, r := proxyProducerFixture(t, m, source, p, key, nil, jobs.Succeeded, false)
		created[key] = r
		total += r.Asset.Bytes
	}
	projectDoc := json.RawMessage(fmt.Sprintf(`{"kind":"multitrack-v2","document":{"version":2,"canvas":{"width":320,"height":180},"fps":30,"durationMS":1000,"tracks":[{"id":"video","kind":"video","layers":[{"id":"nested","assetId":%q,"width":320,"height":180,"startMS":0,"durationMS":1000}]}]}}`, created["project"].Asset.ID))
	if _, err := store.CreateProject(ctx, "Nested layers", projectDoc); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Create(ctx, jobs.Request{Kind: "media_probe", Key: "depends", Payload: json.RawMessage(`{}`), DependsOn: []string{created["dependency"].Asset.ID}}); err != nil {
		t.Fatal(err)
	}
	pendingDoc := json.RawMessage(fmt.Sprintf(`{"future_nested":{"asset_id":%q}}`, created["pending"].Asset.ID))
	if _, _, err := store.Create(ctx, jobs.Request{Kind: "media_probe", Key: "pending-reference", Payload: pendingDoc}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	workflow := created["workflow"].Asset
	// The raw Store fixture deliberately includes a workflow reference in a
	// non-executed workflow; normal Core validation need not allow a proxy as
	// an original input or thumbnail. The preview still protects legacy refs.
	if _, _, err := store.CreateWorkflow(ctx, jobs.WorkflowSpec{Channel: "fixture", SourceID: "fixture-source", Start: now.Add(-time.Minute), End: now, URL: "https://fixture.invalid/vod.mp4", ThumbnailAssetID: workflow.ID, Name: "fixture.mp4"}); err != nil {
		t.Fatal(err)
	}
	tampered := created["tampered"].Asset
	if err := lib.Root.WriteFile(tampered.ID+".mp4", bytes.Repeat([]byte{'z'}, int(tampered.Bytes)), 0600); err != nil {
		t.Fatal(err)
	}
	// Known unpublished job/workspace bytes are charged, never candidates.
	raw, _ := json.Marshal(p)
	orphan, _, err := store.Create(ctx, jobs.Request{Kind: "media_proxy", Key: "unpublished", Payload: raw})
	if err != nil {
		t.Fatal(err)
	}
	if err = lib.Root.WriteFile(orphan.ID+".mp4", []byte("unregistered"), 0600); err != nil {
		t.Fatal(err)
	}
	workspace := media.ProxyWorkspaceName(orphan.ID + ".mp4")
	if err = lib.Root.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	if err = lib.Root.WriteFile(filepath.Join(workspace, "output.mp4"), []byte("staging"), 0600); err != nil {
		t.Fatal(err)
	}
	preview, err := m.StoragePreview(ctx)
	if err != nil || !preview.AccountingComplete || !preview.ReferencesComplete || preview.AccountedBytes != total+19 || preview.UnregisteredBytes != 19 || preview.RegisteredBytes != total || preview.CandidateCount != 1 || preview.CandidateBytes != created["candidate"].Asset.Bytes || preview.ProtectedCount != 6 || !preview.ReadOnly {
		t.Fatalf("preview %+v %v", preview, err)
	}
	entries := map[string]ProxyStorageEntry{}
	for _, e := range preview.Entries {
		entries[e.JobID] = e
	}
	for key, reason := range map[string]string{"project": "project_reference", "dependency": "job_dependency", "pending": "job_reference", "workflow": "workflow_reference", "tampered": "file_integrity_unverified"} {
		e := entries[created[key].Asset.ID]
		if e.Status != "protected" || !slices.Contains(e.Reasons, reason) {
			t.Fatalf("unprotected %s %+v", key, e)
		}
	}
	if entries[created["candidate"].Asset.ID].Status != "candidate" || entries[orphan.ID].Status != "protected" {
		t.Fatal("wrong candidate classification", entries)
	}
	// Unknown project schema cannot establish absence of references. Protect
	// every producer, even if it contains no literal ID.
	if _, err = store.CreateProject(ctx, "Future format", json.RawMessage(`{"kind":"unknown-v9","encoded":"opaque"}`)); err != nil {
		t.Fatal(err)
	}
	preview, err = m.StoragePreview(ctx)
	if err != nil || preview.ReferencesComplete || preview.CandidateCount != 0 {
		t.Fatalf("unknown project not fail closed %+v %v", preview, err)
	}
	unknown := ".vod-media-proxy-unknown.mp4"
	if err = lib.Root.Mkdir(unknown, 0700); err != nil {
		t.Fatal(err)
	}
	preview, err = m.StoragePreview(ctx)
	if err != nil || preview.AccountingComplete || preview.UnknownWorkspaces != 1 || preview.AvailableBytes != 0 || preview.CandidateCount != 0 {
		t.Fatalf("unknown workspace %+v %v", preview, err)
	}
	for _, r := range created {
		if _, err = lib.Root.Lstat(r.Asset.ID + ".mp4"); err != nil {
			t.Fatal("preview removed asset", err)
		}
	}
	for _, name := range []string{source.Filename, orphan.ID + ".mp4", workspace, unknown} {
		if _, err = lib.Root.Lstat(name); err != nil {
			t.Fatal("preview changed evidence", err)
		}
	}
}

func TestProxyReuseRealLocalFFmpeg(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	engine, err := media.New(media.Config{ProbeTimeout: 10 * time.Second, ProcessTimeout: 20 * time.Second})
	if err != nil {
		t.Skipf("FFmpeg unavailable: %v", err)
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skipf("FFmpeg unavailable: %v", err)
	}
	path := filepath.Join(t.TempDir(), "source.mp4")
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-n", "-filter_threads", "1", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=60:duration=2", "-c:v", "libx264", "-threads:v", "1", "-preset", "veryfast", "-pix_fmt", "yuv420p", "-fs", "2097152", path}
	if b, e := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput(); e != nil {
		t.Fatalf("fixture %v %s", e, b)
	}
	b, err := os.ReadFile(path)
	if err != nil || len(b) >= 2<<20 {
		t.Fatalf("bounded fixture %d %v", len(b), err)
	}
	lib, store := proxyLibrary(t)
	source := proxyImport(t, lib, b)
	p := proxyPayload{AssetID: source.ID, Height: 360, StartMS: 500, EndMS: 1500}
	m := ProxyJobs{Library: lib, Engine: engine}
	j := claimRangeProxy(t, store, p, "real-producer")
	out := m.Render(ctx, j, func(n int) error { return store.Progress(ctx, j.ID, j.LeaseToken, n) })
	if out.State != jobs.Succeeded {
		t.Fatalf("real producer %+v", out)
	}
	first := readProxyResult(t, out.Result)
	if first.ProfileVersion != ProxyProfileVersion || first.Reused || first.Asset.ID != j.ID {
		t.Fatalf("real proof %+v", first)
	}
	if err = store.Finish(ctx, j.ID, j.LeaseToken, out.State, out.Result, ""); err != nil {
		t.Fatal(err)
	}
	j = claimRangeProxy(t, store, p, "real-reuse")
	m.Engine = nil
	out = m.Render(ctx, j, func(n int) error { return store.Progress(ctx, j.ID, j.LeaseToken, n) })
	if out.State != jobs.Succeeded {
		t.Fatalf("real reuse %+v", out)
	}
	r := readProxyResult(t, out.Result)
	if !r.Reused || r.Asset.ID != first.Asset.ID || r.Asset.SHA256 != first.Asset.SHA256 {
		t.Fatalf("real cache mismatch %+v", r)
	}
	t.Logf("actual local 60fps preview reused %d bytes, original SHA unchanged", r.Asset.Bytes)
}
