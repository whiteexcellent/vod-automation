package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/download"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

type coreDownloadFixture struct {
	store   *jobs.Store
	library *assets.Library
	job     jobs.Job
	payload downloadPayload
	hls     bool
}

func newCoreDownloadFixture(t *testing.T, kind string, lease ...time.Duration) *coreDownloadFixture {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	store, err := jobs.Open(ctx, filepath.Join(root, "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	library, err := assets.Open(filepath.Join(root, "assets"), store, 0, 4*assets.MiB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = library.Close() })
	p := downloadPayload{URL: "https://media.example.test/vod.mp4", Name: "vod.mp4"}
	hls := kind == "media_hls_download"
	if hls {
		p = downloadPayload{URL: "https://media.example.test/master.m3u8", Name: "vod.ts", QualityHeight: 720}
	}
	payload, _ := json.Marshal(p)
	j, _, err := store.Create(ctx, jobs.Request{Kind: kind, Key: "core-download-integration", Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	duration := 30 * time.Second
	if len(lease) != 0 {
		duration = lease[0]
	}
	claimed, err := store.Claim(ctx, duration)
	if err != nil || claimed.ID != j.ID {
		t.Fatalf("claim %+v %v", claimed, err)
	}
	return &coreDownloadFixture{store: store, library: library, job: claimed, payload: p, hls: hls}
}

func (f *coreDownloadFixture) finish(t *testing.T, state jobs.State, result json.RawMessage) {
	t.Helper()
	ctx := context.Background()
	if err := f.store.Finish(ctx, f.job.ID, f.job.LeaseToken, state, result, "fixture transition"); err != nil {
		t.Fatal(err)
	}
	j, err := f.store.Get(ctx, f.job.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.job = j
}

func (f *coreDownloadFixture) req(t *testing.T) download.Request {
	t.Helper()
	r, err := downloadRequestForJob(f.library, f.job, f.payload, 0)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (f *coreDownloadFixture) server(probe func(context.Context, string) (media.MediaInfo, error)) *Server {
	return &Server{Store: f.store, Library: f.library, ReconcileDownload: NewDownloadReconciler(f.library, probe)}
}

func coreFixtureDigest(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }
func coreFixtureStringDigest(values ...string) string {
	b, _ := json.Marshal(values)
	return coreFixtureDigest(b)
}

// Test-only mirror of the persisted v1 record. This is deliberately not a
// production transport seam or a way to mint receipts through the HTTP API.
// Every generated fixture is first validated by the actual downloader's
// network-free inspector; complete receipts are linked by its real publish path.
type coreFixtureDirect struct {
	Final       string `json:"final"`
	Validator   string `json:"validator,omitempty"`
	Expected    int64  `json:"expected"`
	ContentType string `json:"content_type"`
}
type coreFixtureSegment struct {
	URI       string `json:"uri"`
	Final     string `json:"final"`
	FinalKey  string `json:"final_key"`
	Validator string `json:"validator,omitempty"`
	Bytes     int64  `json:"bytes"`
	SHA256    string `json:"sha256"`
}
type coreFixtureReceipt struct {
	Version      int                  `json:"version"`
	Binding      string               `json:"binding"`
	Committed    int64                `json:"committed"`
	PrefixSHA256 string               `json:"prefix_sha256"`
	Direct       *coreFixtureDirect   `json:"direct,omitempty"`
	Manifest     string               `json:"manifest,omitempty"`
	SegmentCount int                  `json:"segment_count,omitempty"`
	Segments     []coreFixtureSegment `json:"segments,omitempty"`
	Complete     bool                 `json:"complete,omitempty"`
	Result       download.Result      `json:"result"`
	HLS          download.HLSResult   `json:"hls"`
}

func (f *coreDownloadFixture) writeReceipt(t *testing.T, state download.CheckpointState, zero bool) []byte {
	t.Helper()
	ctx := context.Background()
	req := f.req(t)
	dest, err := filepath.Abs(req.Destination)
	if err != nil {
		t.Fatal(err)
	}
	binding, _ := json.Marshal(struct {
		ID, Destination, URL string
		HLS, AllowQuery      bool
		MaxBytes             int64
		QualityHeight        int
	}{req.CheckpointID, dest, req.URL, f.hls, req.AllowQuery, req.MaxBytes, req.QualityHeight})
	complete := state == download.CheckpointReady || state == download.CheckpointPublished
	cp := coreFixtureReceipt{Version: 1, Binding: coreFixtureDigest(binding), Complete: complete}
	data := bytes.Repeat([]byte{0x42}, 2048)
	copy(data, []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm'})
	kind := "video/mp4"
	if f.hls {
		kind = "video/mp2t"
		data = nil
		master := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000,RESOLUTION=1280x720,FRAME-RATE=60\nselected.m3u8\n"
		playlist := "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6,\na.ts\n#EXTINF:6,\nb.ts\n#EXT-X-ENDLIST\n"
		selected := "https://media.example.test/selected.m3u8"
		cp.Manifest = coreFixtureStringDigest(coreFixtureStringDigest(req.URL, coreFixtureDigest([]byte(master))), selected, coreFixtureStringDigest(selected, coreFixtureDigest([]byte(playlist))))
		cp.SegmentCount = 2
		n := 1
		if complete {
			n = 2
		}
		if zero {
			n = 0
		}
		for i := 0; i < n; i++ {
			name := []string{"a.ts", "b.ts"}[i]
			seg := bytes.Repeat([]byte{byte(0x30 + i)}, 188*2)
			for off := 0; off < len(seg); off += 188 {
				copy(seg[off:], []byte{0x47, 0x01, 0x00, 0x10})
			}
			uri := coreFixtureStringDigest("https://media.example.test/" + name)
			cp.Segments = append(cp.Segments, coreFixtureSegment{URI: uri, Final: uri, FinalKey: coreFixtureStringDigest("media.example.test\x00/" + name), Validator: coreFixtureStringDigest(`"fixture"`), Bytes: int64(len(seg)), SHA256: coreFixtureDigest(seg)})
			data = append(data, seg...)
		}
	} else {
		if zero {
			data = nil
		}
		expected := int64(4096)
		if complete {
			expected = int64(len(data))
		}
		cp.Direct = &coreFixtureDirect{Final: coreFixtureStringDigest(req.URL), Validator: coreFixtureStringDigest(`"fixture"`), Expected: expected, ContentType: kind}
	}
	cp.Committed = int64(len(data))
	cp.PrefixSHA256 = coreFixtureDigest(data)
	if complete {
		cp.Result = download.Result{Bytes: cp.Committed, ContentType: kind, SHA256: cp.PrefixSHA256}
		if f.hls {
			cp.HLS = download.HLSResult{Result: cp.Result, Width: 1280, Height: 720, FPS: 60, Bandwidth: 1000, DurationMS: 12000, Segments: 2}
		}
	}
	prefix := filepath.Join(f.library.Path, ".vod-"+f.job.ID)
	raw, err := json.Marshal(cp)
	if err != nil {
		t.Fatal(err)
	}
	for path, b := range map[string][]byte{prefix + ".part": data, prefix + ".checkpoint.json": raw, prefix + ".lock": nil} {
		if err = os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	proof, err := download.InspectCheckpoint(ctx, req, f.hls)
	initial := state
	if initial == download.CheckpointPublished {
		initial = download.CheckpointReady
	}
	if err != nil || proof.State != initial || proof.CommittedBytes != int64(len(data)) {
		t.Fatalf("invalid test-only fixture %+v %v", proof, err)
	}
	if state == download.CheckpointPublished {
		// Ready publication performs no provider request. RequireCheckpoint
		// guarantees missing/invalid fixture state cannot start a fresh GET.
		req.RequireCheckpoint = true
		if f.hls {
			_, err = download.DownloadHLS(ctx, req)
		} else {
			_, err = download.Download(ctx, req)
		}
		if err != nil {
			t.Fatal(err)
		}
		proof, err = download.InspectCheckpoint(ctx, req, f.hls)
		if err != nil || proof.State != download.CheckpointPublished {
			t.Fatalf("published proof %+v %v", proof, err)
		}
	}
	return data
}

func fixtureProbe(_ context.Context, path string) (media.MediaInfo, error) {
	st, err := os.Stat(path)
	if err != nil {
		return media.MediaInfo{}, err
	}
	return media.MediaInfo{Path: path, SizeBytes: st.Size(), DurationSeconds: 12, Streams: []media.Stream{{Type: "video", Width: 1280, Height: 720, AverageFrameRate: "60/1"}}}, nil
}

func requireNoAsset(t *testing.T, f *coreDownloadFixture) {
	t.Helper()
	if _, err := f.store.Asset(context.Background(), f.job.ID); !errors.Is(err, jobs.ErrNotFound) {
		t.Fatalf("unexpected asset registration: %v", err)
	}
}

func TestCoreDownloadResumeEvidenceAndSameJob(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		state                 jobs.State
		proof                 download.CheckpointState
		zero, allow, required bool
	}{
		{"review absent", jobs.NeedsReview, download.CheckpointAbsent, false, false, false},
		{"waiting absent", jobs.WaitingSpace, download.CheckpointAbsent, false, true, false},
		{"review partial", jobs.NeedsReview, download.CheckpointPartial, false, true, true},
		{"waiting empty partial", jobs.WaitingSpace, download.CheckpointPartial, true, false, false},
		{"review ready", jobs.NeedsReview, download.CheckpointReady, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newCoreDownloadFixture(t, "media_download")
			f.finish(t, tc.state, nil)
			if tc.proof != download.CheckpointAbsent {
				f.writeReceipt(t, tc.proof, tc.zero)
			}
			s := f.server(func(context.Context, string) (media.MediaInfo, error) {
				t.Fatal("resume of incomplete transfer probed media")
				return media.MediaInfo{}, nil
			})
			j, err := s.resumeDownload(ctx, f.job)
			if !tc.allow {
				if !errors.Is(err, jobs.ErrConflict) {
					t.Fatalf("unsafe resume %+v %v", j, err)
				}
				return
			}
			if err != nil || j.ID != f.job.ID || j.State != jobs.Queued || j.Attempts != f.job.Attempts || j.DownloadResumeRequired != tc.required || !bytes.Equal(j.Payload, f.job.Payload) {
				t.Fatalf("incorrect same-job resume %+v %v", j, err)
			}
			claimed, err := f.store.Claim(ctx, 30*time.Second)
			if err != nil || claimed.ID != j.ID || claimed.Attempts != j.Attempts+1 {
				t.Fatalf("new claim %+v %v", claimed, err)
			}
			if tc.proof == download.CheckpointPartial {
				// Losing the validated checkpoint after requeue must never
				// authorize a fresh network transfer, even with valid lease.
				if err = os.Remove(filepath.Join(f.library.Path, ".vod-"+j.ID+".part")); err != nil {
					t.Fatal(err)
				}
				out := (MediaJobs{Library: f.library}).runDownload(ctx, claimed, func(int) error { return nil }, func(context.Context, string) (media.MediaInfo, error) {
					t.Fatal("missing proof reached probe")
					return media.MediaInfo{}, nil
				})
				if out.State != jobs.NeedsReview || !out.RequireCheckpoint || out.Retry != nil {
					t.Fatalf("unsafe missing-proof outcome %+v", out)
				}
				requireNoAsset(t, f)
			}
		})
	}
}

func TestCoreDownloadReceiptRetainedThroughFinishAndManualReconcile(t *testing.T) {
	ctx := context.Background()
	f := newCoreDownloadFixture(t, "media_hls_download")
	f.finish(t, jobs.NeedsReview, nil)
	data := f.writeReceipt(t, download.CheckpointReady, false)
	s := f.server(fixtureProbe)
	queued, err := s.resumeDownload(ctx, f.job)
	if err != nil || !queued.DownloadResumeRequired {
		t.Fatalf("ready resume %+v %v", queued, err)
	}
	f.job, err = f.store.Claim(ctx, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	out := (MediaJobs{Library: f.library}).runDownload(ctx, f.job, func(p int) error { return f.store.Progress(ctx, f.job.ID, f.job.LeaseToken, p) }, fixtureProbe)
	if out.State != jobs.Succeeded || len(out.Result) == 0 {
		t.Fatalf("ready handler outcome %+v", out)
	}
	req := f.req(t)
	proof, err := download.InspectCheckpoint(ctx, req, true)
	if err != nil || proof.State != download.CheckpointPublished || proof.Result.SHA256 != coreFixtureDigest(data) || proof.HLS.Height != 720 || proof.HLS.FPS != 60 {
		t.Fatalf("receipt lost before fenced finish %+v %v", proof, err)
	}
	asset, err := f.store.Asset(ctx, f.job.ID)
	if err != nil || asset.SHA256 != proof.Result.SHA256 {
		t.Fatalf("asset %+v %v", asset, err)
	}
	// Model a crash after asset INSERT and before durable success: the job
	// is recovered as review, with its registered asset and receipt intact.
	f.finish(t, jobs.NeedsReview, nil)
	updated, err := s.resumeDownload(ctx, f.job)
	if err != nil || updated.State != jobs.Succeeded || updated.Progress != 100 {
		t.Fatalf("reconciliation %+v %v", updated, err)
	}
	var report struct {
		HLS struct {
			Height   int     `json:"advertised_height"`
			FPS      float64 `json:"advertised_fps"`
			Segments int     `json:"segments"`
		} `json:"hls"`
		Source media.MediaInfo `json:"source"`
		Asset  jobs.Asset      `json:"asset"`
	}
	if err = json.Unmarshal(updated.Result, &report); err != nil || report.HLS.Height != 720 || report.HLS.FPS != 60 || report.HLS.Segments != 2 || report.Source.Path != "" || report.Asset.SHA256 != asset.SHA256 {
		t.Fatalf("lost HLS evidence %+v %v", report, err)
	}
	for _, suffix := range []string{".part", ".checkpoint.json"} {
		if _, err = os.Stat(filepath.Join(f.library.Path, ".vod-"+f.job.ID+suffix)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("receipt not cleaned after durable reconcile", err)
		}
	}
	actual, err := os.ReadFile(req.Destination)
	if err != nil || !bytes.Equal(actual, data) {
		t.Fatal("cleanup removed or changed final", err)
	}
}

func TestCoreDownloadUnregisteredPublicationReconcileGuards(t *testing.T) {
	for _, mode := range []string{"valid", "quality mismatch", "mutated during probe", "canceled during probe", "invalid duration"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			f := newCoreDownloadFixture(t, "media_hls_download")
			f.finish(t, jobs.NeedsReview, nil)
			f.writeReceipt(t, download.CheckpointPublished, false)
			s := f.server(func(c context.Context, path string) (media.MediaInfo, error) {
				info, err := fixtureProbe(c, path)
				if err != nil {
					return info, err
				}
				switch mode {
				case "quality mismatch":
					info.Streams[0].AverageFrameRate = "30/1"
				case "mutated during probe":
					file, e := os.OpenFile(path, os.O_WRONLY, 0600)
					if e != nil {
						t.Fatal(e)
					}
					_, e = file.WriteAt([]byte{0x99}, 20)
					file.Close()
					if e != nil {
						t.Fatal(e)
					}
				case "canceled during probe":
					if _, e := f.store.Cancel(c, f.job.ID); e != nil {
						t.Fatal(e)
					}
				case "invalid duration":
					info.DurationSeconds = math.NaN()
				}
				return info, nil
			})
			updated, err := s.resumeDownload(ctx, f.job)
			if mode == "valid" {
				if err != nil || updated.State != jobs.Succeeded {
					t.Fatalf("published reconciliation %+v %v", updated, err)
				}
				return
			}
			if !errors.Is(err, jobs.ErrConflict) {
				t.Fatalf("unsafe reconciliation %+v %v", updated, err)
			}
			requireNoAsset(t, f)
			if _, err = os.Stat(filepath.Join(f.library.Path, ".vod-"+f.job.ID+".checkpoint.json")); err != nil {
				t.Fatal("failed reconcile erased evidence", err)
			}
		})
	}
}

func TestCoreDownloadLeaseAndRegisteredGuards(t *testing.T) {
	for _, mode := range []string{"stale token", "cancel before publication", "cancel during probe", "registered before transfer"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			f := newCoreDownloadFixture(t, "media_download")
			f.finish(t, jobs.NeedsReview, nil)
			data := f.writeReceipt(t, download.CheckpointReady, false)
			queued, err := f.server(fixtureProbe).resumeDownload(ctx, f.job)
			if err != nil || !queued.DownloadResumeRequired {
				t.Fatal(err)
			}
			f.job, err = f.store.Claim(ctx, 30*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "stale token" {
				f.job.LeaseToken = "stale"
			}
			if mode == "registered before transfer" {
				// A registered row without an authoritative final file must
				// still block transfer, not be overwritten/recreated.
				if _, err = f.store.AddAsset(ctx, jobs.Asset{ID: f.job.ID, Name: f.payload.Name, Filename: f.job.ID + ".mp4", Bytes: int64(len(data)), SHA256: coreFixtureDigest(data)}); err != nil {
					t.Fatal(err)
				}
			}
			out := (MediaJobs{Library: f.library}).runDownload(ctx, f.job, func(int) error {
				if mode == "stale token" || mode == "registered before transfer" {
					t.Fatal("denied job reached progress")
				}
				if mode == "cancel before publication" {
					_, e := f.store.Cancel(ctx, f.job.ID)
					return e
				}
				return nil
			}, func(c context.Context, path string) (media.MediaInfo, error) {
				if mode != "cancel during probe" {
					t.Fatal("denied job reached probe")
				}
				if _, e := f.store.Cancel(c, f.job.ID); e != nil {
					t.Fatal(e)
				}
				return fixtureProbe(c, path)
			})
			if out.State != jobs.NeedsReview || !out.RequireCheckpoint || out.Retry != nil {
				t.Fatalf("unsafe lease outcome %+v", out)
			}
			if mode != "registered before transfer" {
				requireNoAsset(t, f)
			}
			proof, err := download.InspectCheckpoint(ctx, f.req(t), false)
			want := download.CheckpointReady
			if mode == "cancel during probe" {
				want = download.CheckpointPublished
			}
			if err != nil || proof.State != want {
				t.Fatalf("lost receipt %+v %v", proof, err)
			}
		})
	}
}

func TestCoreDownloadDiskClassification(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		proof    download.CheckpointState
		zero     bool
		state    jobs.State
		required bool
	}{
		{download.CheckpointAbsent, false, jobs.WaitingSpace, false},
		{download.CheckpointPartial, false, jobs.WaitingSpace, true},
		{download.CheckpointPartial, true, jobs.NeedsReview, true},
		{download.CheckpointReady, false, jobs.WaitingSpace, true},
		{download.CheckpointPublished, false, jobs.NeedsReview, true},
	} {
		t.Run(string(tc.proof)+map[bool]string{true: " empty"}[tc.zero], func(t *testing.T) {
			f := newCoreDownloadFixture(t, "media_download")
			if tc.proof != download.CheckpointAbsent {
				f.writeReceipt(t, tc.proof, tc.zero)
			}
			out := downloadFailure(ctx, f.req(t), false, download.ErrSpace)
			if out.State != tc.state || out.RequireCheckpoint != tc.required || out.Retry != nil {
				t.Fatalf("disk classification %+v", out)
			}
		})
	}
	check := downloadSpaceCheck(100, func() (uint64, error) { return 125, nil })
	if err := check(ctx, 25); err != nil {
		t.Fatal(err)
	}
	if err := check(ctx, 26); !errors.Is(err, download.ErrSpace) {
		t.Fatal(err)
	}
	if err := check(ctx, -1); !errors.Is(err, download.ErrIO) {
		t.Fatal(err)
	}
	if err := downloadSpaceCheck(100, func() (uint64, error) { return 0, errors.New("fixture disk failure") })(ctx, 1); !errors.Is(err, download.ErrIO) {
		t.Fatal(err)
	}
}

func TestCoreDownloadRegistrationTransactionFence(t *testing.T) {
	for _, mode := range []string{"valid", "wrong token", "wrong job ID", "wrong kind", "canceled", "expired"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			kind := "media_download"
			if mode == "wrong kind" {
				kind = "media_probe"
			}
			lease := 30 * time.Second
			if mode == "expired" {
				lease = time.Second
			}
			f := newCoreDownloadFixture(t, kind, lease)
			a := jobs.Asset{ID: f.job.ID, Name: "vod.mp4", Filename: f.job.ID + ".mp4", Bytes: 4, SHA256: coreFixtureDigest([]byte("data"))}
			token := f.job.LeaseToken
			if mode == "wrong token" {
				token = "wrong"
			}
			if mode == "wrong job ID" {
				a.ID = "other"
			}
			if mode == "canceled" {
				if _, err := f.store.Cancel(ctx, f.job.ID); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "expired" {
				// Exercise the actual SQLite expiry predicate, not just a
				// changed state or deliberately incorrect token.
				time.Sleep(1100 * time.Millisecond)
				if e := f.store.CheckLease(ctx, f.job.ID, token); !errors.Is(e, jobs.ErrLeaseLost) {
					t.Fatalf("fixture lease did not expire: %v", e)
				}
			}
			registered, err := f.store.AddAssetForJob(ctx, f.job.ID, token, a)
			if mode == "valid" {
				if err != nil || registered.ID != a.ID || registered.SHA256 != a.SHA256 {
					t.Fatalf("registration %+v %v", registered, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("stale registration accepted %+v", registered)
			}
			requireNoAsset(t, f)
		})
	}
}

func TestCoreDownloadReviewRegistrationSnapshotFence(t *testing.T) {
	for _, mode := range []string{"valid", "canceled", "changed snapshot"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			f := newCoreDownloadFixture(t, "media_download")
			f.finish(t, jobs.NeedsReview, nil)
			a := jobs.Asset{ID: f.job.ID, Name: f.payload.Name, Filename: f.job.ID + ".mp4", Bytes: 4, SHA256: coreFixtureDigest([]byte("data"))}
			if mode == "canceled" {
				if _, err := f.store.Cancel(ctx, f.job.ID); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "changed snapshot" {
				f.job.UpdatedAt = f.job.UpdatedAt.Add(-time.Second)
			}
			registered, err := f.store.AddAssetForDownloadReview(ctx, f.job, a)
			if mode == "valid" {
				if err != nil || registered.ID != a.ID {
					t.Fatalf("registration %+v %v", registered, err)
				}
				return
			}
			if !errors.Is(err, jobs.ErrConflict) {
				t.Fatalf("unsafe review registration %+v %v", registered, err)
			}
			requireNoAsset(t, f)
		})
	}
}
