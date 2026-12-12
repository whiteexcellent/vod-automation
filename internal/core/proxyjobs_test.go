package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

func proxyLibrary(t *testing.T) (*assets.Library, *jobs.Store) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	store, err := jobs.Open(ctx, filepath.Join(dir, "jobs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	lib, err := assets.Open(filepath.Join(dir, "media"), store, 0, 8*assets.MiB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lib.Close() })
	return lib, store
}

func proxyImport(t *testing.T, lib *assets.Library, b []byte) jobs.Asset {
	t.Helper()
	a, err := lib.Import(context.Background(), "source.mp4", int64(len(b)), bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func claimProxy(t *testing.T, store *jobs.Store, assetID, key string) jobs.Job {
	t.Helper()
	ctx := context.Background()
	raw := json.RawMessage(fmt.Sprintf(`{"asset_id":%q,"height":360}`, assetID))
	created, fresh, err := store.Create(ctx, jobs.Request{Kind: "media_proxy", Key: key, Payload: raw})
	if err != nil || !fresh {
		t.Fatalf("create: %+v %v %v", created, fresh, err)
	}
	j, err := store.Claim(ctx, 30*time.Second)
	if err != nil || j.ID != created.ID {
		t.Fatalf("claim: %+v %v", j, err)
	}
	return j
}

func TestProxyJobValidationAndReserve(t *testing.T) {
	ctx := context.Background()
	lib, store := proxyLibrary(t)
	source := proxyImport(t, lib, []byte("bounded source"))
	m := ProxyJobs{Library: lib}
	for _, raw := range []string{
		fmt.Sprintf(`{"asset_id":%q,"height":720}`, source.ID),
		fmt.Sprintf(`{"asset_id":%q,"height":360,"start_ms":10,"end_ms":80}`, source.ID),
		fmt.Sprintf(`{"asset_id":%q,"height":360,"start_ms":10,"end_ms":600011}`, source.ID),
		fmt.Sprintf(`{"asset_id":%q,"height":360,"input":"C:/secret"}`, source.ID),
		`{"asset_id":"../escape","height":360}`,
	} {
		if err := m.Validate(ctx, jobs.Request{Kind: "media_proxy", Payload: json.RawMessage(raw)}); !errors.Is(err, jobs.ErrInvalid) {
			t.Fatalf("invalid payload %s: %v", raw, err)
		}
	}
	j := claimProxy(t, store, source.ID, "reserve")
	if err := m.Validate(ctx, jobs.Request{Kind: j.Kind, Payload: j.Payload}); err != nil {
		t.Fatal(err)
	}
	free, err := lib.FreeBytes()
	if err != nil || free > 1<<62 {
		t.Fatal("could not determine reserve fixture", err)
	}
	lib.Reserve = int64(free) + 2*assets.MiB
	out := m.Render(ctx, j, func(int) error { t.Fatal("reserve failed before progress"); return nil })
	if out.State != jobs.WaitingSpace {
		t.Fatalf("reserve: %+v", out)
	}
	if _, err := lib.Root.Lstat(j.ID + ".mp4"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("reserve failure published output", err)
	}
	if err := lib.VerifyIntegrity(ctx, source.ID); err != nil {
		t.Fatal(err)
	}
	if err = store.Finish(ctx, j.ID, j.LeaseToken, out.State, out.Result, out.Message); err != nil {
		t.Fatal(err)
	}
}

func TestProxyJobArtifactIdentityAndLease(t *testing.T) {
	ctx := context.Background()
	lib, store := proxyLibrary(t)
	source := proxyImport(t, lib, []byte("original"))
	m := ProxyJobs{Library: lib}
	j := claimProxy(t, store, source.ID, "prior")
	prior := []byte("old derivative")
	if err := os.WriteFile(filepath.Join(lib.Path, j.ID+".mp4"), prior, 0600); err != nil {
		t.Fatal(err)
	}
	out := m.Render(ctx, j, func(int) error { t.Fatal("ambiguous replay progressed"); return nil })
	if out.State != jobs.NeedsReview {
		t.Fatalf("replay: %+v", out)
	}
	got, err := os.ReadFile(filepath.Join(lib.Path, j.ID+".mp4"))
	if err != nil || !bytes.Equal(got, prior) {
		t.Fatal("prior output replaced", err)
	}
	if err = store.Finish(ctx, j.ID, j.LeaseToken, out.State, out.Result, out.Message); err != nil {
		t.Fatal(err)
	}

	j = claimProxy(t, store, source.ID, "cancel-registration")
	body := []byte("verified derivative")
	if err := os.WriteFile(filepath.Join(lib.Path, j.ID+".mp4"), body, 0600); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(body)
	report := media.ProxyReport{OutputSHA256: hex.EncodeToString(digest[:]), Output: media.MediaInfo{SizeBytes: int64(len(body))}}
	if _, err := store.Cancel(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.register(ctx, j, report); !errors.Is(err, jobs.ErrCancelRequested) {
		t.Fatalf("canceled registration: %v", err)
	}
	if _, err := store.AddAssetForJob(ctx, j.ID, j.LeaseToken, jobs.Asset{
		ID: j.ID, Name: "Preview.mp4", Filename: j.ID + ".mp4", Bytes: int64(len(body)), SHA256: report.OutputSHA256,
	}); !errors.Is(err, jobs.ErrCancelRequested) {
		t.Fatalf("database lease fence: %v", err)
	}
	if _, err := store.Asset(ctx, j.ID); !errors.Is(err, jobs.ErrNotFound) {
		t.Fatal("canceled job registered a derivative", err)
	}
	if got, err := os.ReadFile(filepath.Join(lib.Path, j.ID+".mp4")); err != nil || !bytes.Equal(got, body) {
		t.Fatal("ambiguous published output was removed", err)
	}
}

func TestProxyJobRealRegistration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	engine, err := media.New(media.Config{ProbeTimeout: 15 * time.Second, ProcessTimeout: 30 * time.Second})
	if err != nil {
		t.Skipf("FFmpeg unavailable: %v", err)
	}
	binary, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(t.TempDir(), "source.mp4")
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-n", "-filter_threads", "1",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=60:duration=2",
		"-f", "lavfi", "-i", "sine=sample_rate=48000:duration=2",
		"-c:v", "libx264", "-threads:v", "1", "-preset", "veryfast", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-threads:a", "1", "-metadata", "comment=fixture-token", "-fs", "4194304", fixture}
	if b, err := exec.CommandContext(ctx, binary, args...).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v: %s", err, b)
	}
	body, err := os.ReadFile(fixture)
	if err != nil || len(body) >= 4<<20 {
		t.Fatalf("bounded fixture: %v (%d bytes)", err, len(body))
	}
	lib, store := proxyLibrary(t)
	source := proxyImport(t, lib, body)
	j := claimProxy(t, store, source.ID, "real")
	m := ProxyJobs{Library: lib, Engine: engine}
	out := m.Render(ctx, j, func(p int) error { return store.Progress(ctx, j.ID, j.LeaseToken, p) })
	if out.State != jobs.Succeeded {
		t.Fatalf("render: %+v", out)
	}
	var result proxyJobResult
	if err := json.Unmarshal(out.Result, &result); err != nil {
		t.Fatal(err)
	}
	if result.Asset.ID != j.ID || result.Asset.ID == source.ID || result.Asset.SHA256 != result.Quality.OutputSHA256 ||
		result.SourceAssetID != source.ID || result.SourceSHA256 != source.SHA256 || result.Height != 360 || result.EndMS != 2000 ||
		result.Quality.Input.Path != "" || result.Quality.Output.Path != "" || strings.Contains(string(out.Result), lib.Path) {
		t.Fatalf("wrong result: %s", out.Result)
	}
	if err := lib.VerifyIntegrity(ctx, result.Asset.ID); err != nil {
		t.Fatal(err)
	}
	if err := lib.VerifyIntegrity(ctx, source.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.Finish(ctx, j.ID, j.LeaseToken, out.State, out.Result, out.Message); err != nil {
		t.Fatal(err)
	}
	persisted, err := store.Get(ctx, j.ID)
	if err != nil || persisted.State != jobs.Succeeded || !bytes.Equal(persisted.Result, out.Result) {
		t.Fatalf("durable result: %+v %v", persisted, err)
	}
	// A duplicate request must use the same durable identity rather than
	// generating a second derivative.
	same, created, err := store.Create(ctx, jobs.Request{Kind: j.Kind, Key: "real", Payload: j.Payload})
	if err != nil || created || same.ID != j.ID {
		t.Fatalf("idempotency: %+v %v %v", same, created, err)
	}
	t.Logf("registered %s preview %d bytes; source SHA256 unchanged %s", result.Asset.ID, result.Asset.Bytes, source.SHA256)
	// Simulate a same-size source substitution between pre-render integrity
	// verification and FFmpeg. The altered comment leaves media decodable;
	// only the post-encode digest gate should prevent publication.
	modified := bytes.Replace(body, []byte("fixture-token"), []byte("fixture-tokeN"), 1)
	if bytes.Equal(body, modified) || len(modified) != len(body) {
		t.Fatal("metadata substitution fixture is invalid")
	}
	j = claimProxy(t, store, source.ID, "source-substitution")
	path, err := lib.LocalPath(ctx, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	out = m.Render(ctx, j, func(p int) error {
		if p == 5 {
			if e := os.WriteFile(path, modified, 0600); e != nil {
				return e
			}
		}
		return store.Progress(ctx, j.ID, j.LeaseToken, p)
	})
	if out.State != jobs.Failed || !strings.Contains(out.Message, "asset integrity check failed") {
		t.Fatalf("post-render integrity: %+v", out)
	}
	if _, err := lib.Root.Lstat(j.ID + ".mp4"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("source substitution published a preview", err)
	}
	if _, err := lib.Root.Lstat(media.ProxyWorkspaceName(j.ID + ".mp4")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("source substitution left staging bytes", err)
	}
	if _, err := store.Asset(ctx, j.ID); !errors.Is(err, jobs.ErrNotFound) {
		t.Fatal("source substitution registered a preview", err)
	}
}
