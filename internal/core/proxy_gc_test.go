package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/instance"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

type gcFixture struct {
	dir, dataID string
	lib         *assets.Library
	store       *jobs.Store
	source      jobs.Asset
	producer    jobs.Job
	proof       proxyJobResult
}

func newGCFixture(t *testing.T) *gcFixture {
	t.Helper()
	ctx := context.Background()
	f := &gcFixture{dir: t.TempDir()}
	var err error
	f.store, err = jobs.Open(ctx, filepath.Join(f.dir, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	f.lib, err = assets.Open(filepath.Join(f.dir, "media"), f.store, 0, 8*assets.MiB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.close(t) })
	f.dataID, err = f.store.DataID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f.source = proxyImport(t, f.lib, []byte("original source bytes"))
	p := proxyPayload{AssetID: f.source.ID, Height: 360, StartMS: 1000, EndMS: 2500}
	f.producer, f.proof = proxyProducerFixture(t, ProxyJobs{Library: f.lib}, f.source, p, "gc-producer", nil, jobs.Succeeded, false)
	return f
}

func (f *gcFixture) close(t *testing.T) {
	t.Helper()
	if f.lib != nil {
		if err := f.lib.Close(); err != nil {
			t.Fatal(err)
		}
		f.lib = nil
	}
	if f.store != nil {
		if err := f.store.Close(); err != nil {
			t.Fatal(err)
		}
		f.store = nil
	}
}

func (f *gcFixture) request(confirm bool) ProxyGCRequest {
	return ProxyGCRequest{DataDir: f.dir, DataID: f.dataID, AssetID: f.producer.ID, ExpectedSHA256: f.proof.Asset.SHA256, Confirm: confirm}
}

func (f *gcFixture) file() string { return filepath.Join(f.dir, "media", f.producer.ID+".mp4") }

func (f *gcFixture) execDB(t *testing.T, query string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.ToSlash(filepath.Join(f.dir, "studio.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func (f *gcFixture) read(t *testing.T) (*jobs.Store, jobs.Job) {
	t.Helper()
	s, err := jobs.Open(context.Background(), filepath.Join(f.dir, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	j, err := s.Get(context.Background(), f.producer.ID)
	if err != nil {
		t.Fatal(err)
	}
	return s, j
}

func assertGCHistory(t *testing.T, before, after jobs.Job) {
	t.Helper()
	if before.ID != after.ID || before.State != after.State || before.Progress != after.Progress || before.Attempts != after.Attempts || !before.UpdatedAt.Equal(after.UpdatedAt) || !bytes.Equal(before.Payload, after.Payload) {
		t.Fatalf("historical producer changed: %+v", after)
	}
	var b, a map[string]json.RawMessage
	if json.Unmarshal(before.Result, &b) != nil || json.Unmarshal(after.Result, &a) != nil {
		t.Fatal("invalid result history")
	}
	delete(a, jobs.ProxyEvictionField)
	if len(b) != len(a) {
		t.Fatal("result fields changed")
	}
	for k, v := range b {
		if !bytes.Equal(v, a[k]) {
			t.Fatalf("result field %s changed: %s != %s", k, v, a[k])
		}
	}
}

func TestOfflineProxyGCSuccessAndRestart(t *testing.T) {
	ctx := context.Background()
	f := newGCFixture(t)
	f.close(t)
	preview, err := OfflineProxyGC(ctx, f.request(false))
	if err != nil || preview.Status != "candidate" || preview.Receipt != nil || preview.Confirmed || preview.Bytes != f.proof.Asset.Bytes {
		t.Fatalf("preview: %+v %v", preview, err)
	}
	if _, err = os.Stat(f.file()); err != nil {
		t.Fatal("preview removed file", err)
	}
	s, j := f.read(t)
	if _, err = s.Asset(ctx, f.producer.ID); err != nil || !bytes.Equal(j.Result, f.producer.Result) {
		t.Fatal("preview changed database", err)
	}
	s.Close()
	out, err := OfflineProxyGC(ctx, f.request(true))
	if err != nil || out.Status != "unlinked" || out.Receipt == nil || out.Receipt.Status != jobs.ProxyEvictionComplete {
		t.Fatalf("eviction: %+v %v", out, err)
	}
	if _, err = os.Stat(f.file()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("proxy still exists", err)
	}
	if b, err := os.ReadFile(filepath.Join(f.dir, "media", f.source.Filename)); err != nil || string(b) != "original source bytes" {
		t.Fatal("original changed", err)
	}
	s, j = f.read(t)
	assertGCHistory(t, f.producer, j)
	if _, err = s.Asset(ctx, f.producer.ID); !errors.Is(err, jobs.ErrNotFound) {
		t.Fatal("registration still exists", err)
	}
	receipt, err := jobs.ReadProxyEviction(j.Result)
	if err != nil || receipt == nil || receipt.Status != jobs.ProxyEvictionComplete || receipt.CompletedAt == nil || receipt.AssetID != f.producer.ID || receipt.SHA256 != f.proof.Asset.SHA256 {
		t.Fatalf("receipt %+v %v", receipt, err)
	}
	lib, err := assets.Open(filepath.Join(f.dir, "media"), s, 0, 8*assets.MiB)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := (ProxyJobs{Library: lib}).FindReusableProxy(ctx, f.source.ID, 360, 1000, 2500)
	if err != nil || len(raw) != 0 {
		t.Fatalf("evicted producer reused: %s %v", raw, err)
	}
	lib.Close()
	s.Close()
	again, err := OfflineProxyGC(ctx, f.request(true))
	if err != nil || again.Status != "unlinked" || again.Receipt == nil || !again.Receipt.StartedAt.Equal(receipt.StartedAt) {
		t.Fatalf("restart %+v %v", again, err)
	}
}

func TestOfflineProxyGCProtectsReferencesAndIdentity(t *testing.T) {
	for _, mode := range []string{"wrong data id", "wrong sha", "source", "lock", "active lease", "queued reference", "dependency", "alias", "project", "unknown project", "channel profile", "hard link", "linked database", "indirect data root", "remote db", "tampered", "missing", "source missing", "unknown workspace"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			f := newGCFixture(t)
			req := f.request(true)
			var lock *instance.Lock
			var err error
			switch mode {
			case "wrong data id":
				req.DataID = strings.Repeat("0", 32)
			case "wrong sha":
				req.ExpectedSHA256 = strings.Repeat("0", 64)
			case "source":
				req.AssetID = f.source.ID
				req.ExpectedSHA256 = f.source.SHA256
			case "active lease":
				_, _, err = f.store.Create(ctx, jobs.Request{Kind: "media_probe", Key: "other", Payload: json.RawMessage("{}")})
				if err == nil {
					_, err = f.store.Claim(ctx, time.Minute)
				}
			case "queued reference":
				_, _, err = f.store.Create(ctx, jobs.Request{Kind: "media_probe", Key: "ref", Payload: json.RawMessage(fmt.Sprintf(`{"nested":{"asset":%q}}`, f.producer.ID))})
			case "dependency":
				_, _, err = f.store.Create(ctx, jobs.Request{Kind: "media_probe", Key: "dep", DependsOn: []string{f.producer.ID}, Payload: json.RawMessage("{}")})
			case "alias":
				p := proxyPayload{AssetID: f.source.ID, Height: 360, StartMS: 1000, EndMS: 2500}
				j := claimRangeProxy(t, f.store, p, "reuse-alias")
				r := f.proof
				r.Reused = true
				r.ReusedFromJobID = f.producer.ID
				raw, _ := json.Marshal(r)
				err = f.store.Finish(ctx, j.ID, j.LeaseToken, jobs.Succeeded, raw, "")
			case "project":
				_, err = f.store.CreateProject(ctx, "Reference", json.RawMessage(fmt.Sprintf(`{"schema_version":1,"segments":[{"id":"clip","asset_id":%q,"start_ms":0,"end_ms":1000}],"export_mode":"auto"}`, f.producer.ID)))
			case "unknown project":
				_, err = f.store.CreateProject(ctx, "Unknown", json.RawMessage(`{"kind":"future-v99","opaque":true}`))
			case "channel profile":
				ch, e := f.store.CreateChannel(ctx, "kick", "fixture")
				if e != nil {
					t.Fatal(e)
				}
				a := jobs.YouTubeAccount{ID: "test-account", Label: "fixture", ChannelID: "UCfixture"}
				if e = f.store.AddYouTubeAccount(ctx, a); e != nil {
					t.Fatal(e)
				}
				kids := false
				_, err = f.store.SetWorkflowProfile(ctx, ch.Slug, jobs.WorkflowProfile{Mode: "private_upload", AccountID: a.ID, ThumbnailAssetID: f.producer.ID, MadeForKids: &kids})
				if err == nil {
					preview, e := (ProxyJobs{Library: f.lib}).StoragePreview(ctx)
					if e != nil || !preview.ReferencesComplete || preview.CandidateCount != 0 || len(preview.Entries) != 1 || !strings.Contains(strings.Join(preview.Entries[0].Reasons, ","), "channel_profile_reference") {
						t.Fatalf("channel profile not protected in preview: %+v %v", preview, e)
					}
				}
			case "hard link":
				err = os.Link(f.file(), filepath.Join(f.dir, "alias.mp4"))
			case "remote db":
				err = os.WriteFile(filepath.Join(f.dir, "remote.sqlite"), []byte("independent reference namespace"), 0600)
			case "tampered":
				err = os.WriteFile(f.file(), bytes.Repeat([]byte{'x'}, int(f.proof.Asset.Bytes)), 0600)
			case "missing":
				err = os.Remove(f.file())
			case "source missing":
				err = os.Remove(filepath.Join(f.dir, "media", f.source.Filename))
			case "unknown workspace":
				err = os.Mkdir(filepath.Join(f.dir, "media", ".vod-media-proxy-unknown.mp4"), 0700)
			}
			if err != nil {
				t.Fatal(err)
			}
			f.close(t)
			if mode == "linked database" {
				if err = os.Link(filepath.Join(f.dir, "studio.sqlite"), filepath.Join(f.dir, "db-alias.sqlite")); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "indirect data root" {
				alias := filepath.Join(t.TempDir(), "alias")
				if err = os.Symlink(f.dir, alias); err != nil {
					if runtime.GOOS != "windows" {
						t.Skipf("symlink unavailable: %v", err)
					}
					// A directory junction normally requires no symlink
					// privilege. Both paths are owned by this test.
					if b, e := exec.Command("cmd.exe", "/c", "mklink", "/J", alias, f.dir).CombinedOutput(); e != nil {
						t.Skipf("symlink and junction unavailable: %v; %v %s", err, e, b)
					}
				}
				t.Cleanup(func() { _ = os.Remove(alias) })
				req.DataDir = alias
			}
			if mode == "lock" {
				lock, err = instance.Acquire(f.dir)
				if err != nil {
					t.Fatal(err)
				}
				defer lock.Close()
			}
			out, err := OfflineProxyGC(ctx, req)
			if err == nil || out.Status != "blocked" || out.Receipt != nil {
				t.Fatalf("unsafe acceptance: %+v %v", out, err)
			}
			if mode == "lock" && !errors.Is(err, instance.ErrLocked) {
				t.Fatalf("expected core lock, got %v", err)
			}
			s, j := f.read(t)
			if _, err = s.Asset(ctx, f.producer.ID); err != nil || !bytes.Equal(j.Result, f.producer.Result) {
				t.Fatal("blocked GC modified registration or result", err)
			}
			if mode != "missing" {
				if _, err = os.Stat(f.file()); err != nil {
					t.Fatal("protected proxy removed", err)
				}
			}
		})
	}
}

func TestOfflineProxyGCRejectsRootReplacement(t *testing.T) {
	ctx := context.Background()
	f := newGCFixture(t)
	f.close(t)
	mediaDir := filepath.Join(f.dir, "media")
	moved := filepath.Join(f.dir, "media-moved")
	replaced := false
	hook := func() error {
		// If the platform denies directory rename while os.Root is open,
		// that itself prevents the substitution. Otherwise verify identity
		// revalidation protects the original directory after the DB commit.
		if err := os.Rename(mediaDir, moved); err != nil {
			t.Logf("open root denied rename: %v", err)
			return err
		}
		replaced = true
		return os.Mkdir(mediaDir, 0700)
	}
	out, err := offlineProxyGC(ctx, f.request(true), proxyGCHooks{afterPrepare: hook})
	if err == nil || out.Status != "needs_review" || out.Receipt == nil || out.Receipt.Status != jobs.ProxyEvictionPending {
		t.Fatalf("root replacement not protected: %+v %v", out, err)
	}
	proxyPath := f.file()
	if replaced {
		proxyPath = filepath.Join(moved, f.producer.ID+".mp4")
	}
	if b, err := os.ReadFile(proxyPath); err != nil || coreFixtureDigest(b) != f.proof.Asset.SHA256 {
		t.Fatalf("original target changed: %v", err)
	}
	s, j := f.read(t)
	defer s.Close()
	if _, err := s.Asset(ctx, f.producer.ID); !errors.Is(err, jobs.ErrNotFound) {
		t.Fatal("pending DB phase lost", err)
	}
	assertGCHistory(t, f.producer, j)
}

func TestOfflineProxyGCRechecksAfterPreview(t *testing.T) {
	ctx := context.Background()
	f := newGCFixture(t)
	f.close(t)
	out, err := OfflineProxyGC(ctx, f.request(false))
	if err != nil || out.Status != "candidate" {
		t.Fatalf("preview %+v %v", out, err)
	}
	s, _ := f.read(t)
	if _, _, err = s.Create(ctx, jobs.Request{Kind: "media_probe", Key: "late-reference", DependsOn: []string{f.producer.ID}, Payload: json.RawMessage("{}")}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	out, err = OfflineProxyGC(ctx, f.request(true))
	if err == nil || out.Status != "blocked" {
		t.Fatalf("stale preview authorized eviction: %+v %v", out, err)
	}
	if _, err = os.Stat(f.file()); err != nil {
		t.Fatal(err)
	}
}

func TestOfflineProxyGCScansRenderCheckpointSettings(t *testing.T) {
	ctx := context.Background()
	f := newGCFixture(t)
	otherJobID := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	f.execDB(t, "INSERT INTO settings(key,value) VALUES(?,?)",
		"render_checkpoint_v1:"+otherJobID,
		`{"version":1,"plan_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","pins_sha256":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","final":{"report":{"width":1280}}}`)
	f.close(t)
	preview, err := OfflineProxyGC(ctx, f.request(false))
	if err != nil || preview.Status != "candidate" {
		t.Fatalf("recognized checkpoint namespace treated as unknown: %+v %v", preview, err)
	}
	f.execDB(t, "UPDATE settings SET value=? WHERE key=?",
		`{"version":1,"plan_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","pins_sha256":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","final":{"report":{"asset_id":"`+f.producer.ID+`"}}}`,
		"render_checkpoint_v1:"+otherJobID)
	out, err := OfflineProxyGC(ctx, f.request(true))
	if err == nil || out.Status != "blocked" || out.Receipt != nil {
		t.Fatalf("proxy referenced by durable render checkpoint was evicted: %+v %v", out, err)
	}
	s, j := f.read(t)
	defer s.Close()
	if _, err = s.Asset(ctx, f.producer.ID); err != nil || !bytes.Equal(j.Result, f.producer.Result) {
		t.Fatalf("checkpoint reference protection mutated producer: %v", err)
	}
}

func TestOfflineProxyGCInterruptedPhases(t *testing.T) {
	for _, phase := range []string{"after DB", "after unlink", "tamper after DB", "same bytes replacement", "source removed after DB", "file reappears after unlink"} {
		t.Run(phase, func(t *testing.T) {
			ctx := context.Background()
			f := newGCFixture(t)
			f.close(t)
			stop := errors.New("simulated interruption")
			hooks := proxyGCHooks{}
			switch phase {
			case "after DB":
				hooks.afterPrepare = func() error { return stop }
			case "after unlink":
				hooks.afterUnlink = func() error { return stop }
			case "tamper after DB":
				hooks.afterPrepare = func() error { return os.WriteFile(f.file(), bytes.Repeat([]byte{'x'}, int(f.proof.Asset.Bytes)), 0600) }
			case "source removed after DB":
				hooks.afterPrepare = func() error { return os.Remove(filepath.Join(f.dir, "media", f.source.Filename)) }
			case "file reappears after unlink":
				hooks.afterUnlink = func() error { return os.WriteFile(f.file(), []byte("replacement after unlink"), 0600) }
			case "same bytes replacement":
				hooks.afterPrepare = func() error {
					body, err := os.ReadFile(f.file())
					if err != nil {
						return err
					}
					tmp := f.file() + ".replacement"
					if err = os.WriteFile(tmp, body, 0600); err != nil {
						return err
					}
					if err = os.Remove(f.file()); err != nil {
						return err
					}
					return os.Rename(tmp, f.file())
				}
			}
			out, err := offlineProxyGC(ctx, f.request(true), hooks)
			if err == nil || out.Status != "needs_review" || out.Receipt == nil || out.Receipt.Status != jobs.ProxyEvictionPending {
				t.Fatalf("interruption hidden: %+v %v", out, err)
			}
			s, j := f.read(t)
			assertGCHistory(t, f.producer, j)
			if _, err = s.Asset(ctx, f.producer.ID); !errors.Is(err, jobs.ErrNotFound) {
				t.Fatal("registration should already be removed", err)
			}
			r, err := jobs.ReadProxyEviction(j.Result)
			if err != nil || r == nil || r.Status != jobs.ProxyEvictionPending {
				t.Fatalf("missing durable pending receipt %+v %v", r, err)
			}
			s.Close()
			_, err = os.Stat(f.file())
			if phase == "after unlink" && !errors.Is(err, os.ErrNotExist) || phase != "after unlink" && err != nil {
				t.Fatalf("unexpected file phase %v", err)
			}
			again, err := OfflineProxyGC(ctx, f.request(true))
			if err == nil || again.Status != "needs_review" || again.Receipt == nil || !again.Receipt.StartedAt.Equal(r.StartedAt) {
				t.Fatalf("unexpected automatic continuation %+v %v", again, err)
			}
			if phase != "after unlink" {
				if _, err = os.Stat(f.file()); err != nil {
					t.Fatal("restart removed pending file", err)
				}
			}
		})
	}
}

func TestOfflineProxyGCRealLocalFFmpeg(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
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
	cmd := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-nostdin", "-loglevel", "error", "-n", "-filter_threads", "1", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=60:duration=2", "-c:v", "libx264", "-threads:v", "1", "-preset", "veryfast", "-pix_fmt", "yuv420p", "-fs", "2097152", path)
	if b, e := cmd.CombinedOutput(); e != nil {
		t.Fatalf("fixture %v %s", e, b)
	}
	body, err := os.ReadFile(path)
	if err != nil || len(body) >= 2<<20 {
		t.Fatal("invalid local fixture", err)
	}
	dir := t.TempDir()
	s, err := jobs.Open(ctx, filepath.Join(dir, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	lib, err := assets.Open(filepath.Join(dir, "media"), s, 0, 8*assets.MiB)
	if err != nil {
		t.Fatal(err)
	}
	defer lib.Close()
	source := proxyImport(t, lib, body)
	p := proxyPayload{AssetID: source.ID, Height: 360, StartMS: 500, EndMS: 1500}
	j := claimRangeProxy(t, s, p, "real-gc")
	m := ProxyJobs{Library: lib, Engine: engine}
	result := m.Render(ctx, j, func(n int) error { return s.Progress(ctx, j.ID, j.LeaseToken, n) })
	if result.State != jobs.Succeeded {
		t.Fatalf("real proxy failed %+v", result)
	}
	proof := readProxyResult(t, result.Result)
	if err = s.Finish(ctx, j.ID, j.LeaseToken, result.State, result.Result, ""); err != nil {
		t.Fatal(err)
	}
	id, err := s.DataID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	lib.Close()
	s.Close()
	out, err := OfflineProxyGC(ctx, ProxyGCRequest{DataDir: dir, DataID: id, AssetID: j.ID, ExpectedSHA256: proof.Asset.SHA256, Confirm: true})
	if err != nil || out.Status != "unlinked" {
		t.Fatalf("real eviction %+v %v", out, err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "media", source.Filename)); err != nil || !bytes.Equal(b, body) {
		t.Fatal("real source changed", err)
	}
	t.Logf("real local 60fps proxy %d bytes removed with historical receipt", proof.Asset.Bytes)
}
