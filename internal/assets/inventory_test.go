package assets

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

func newInventoryFixture(t *testing.T) (*Library, context.Context) {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	store, err := jobs.Open(ctx, filepath.Join(root, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	lib, err := Open(filepath.Join(root, "media"), store, 0, MiB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lib.Close() })
	return lib, ctx
}

func TestP0InventoryReportsWithoutDeletingFiles(t *testing.T) {
	l, ctx := newInventoryFixture(t)
	add := func(name, body string) jobs.Asset {
		t.Helper()
		a, err := l.Import(ctx, name, int64(len(body)), strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	a := add("one.mp4", "abc")
	b := add("two.mp4", "abc")
	c := add("three.png", "1234")
	if err := l.Root.Remove(a.Filename); err != nil {
		t.Fatal(err)
	}
	if err := l.Root.WriteFile(c.Filename, []byte("longer"), 0600); err != nil {
		t.Fatal(err)
	}
	orphan := strings.Repeat("a", 32) + ".ts"
	if err := l.Root.WriteFile(orphan, []byte("xyz"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := l.Root.WriteFile("private-note.partial", []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := l.Root.Mkdir("unscanned", 0700); err != nil {
		t.Fatal(err)
	}
	got, err := l.Inventory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got.Catalog != (Usage{Files: 3, Bytes: 10}) || got.RegisteredDisk != (Usage{Files: 2, Bytes: 9}) || got.Missing.Count != 1 || got.Missing.Examples[0] != a.ID || got.Changed.Count != 1 || got.Changed.Examples[0] != c.ID || got.Orphans.Count != 1 || got.Orphans.Examples[0] != orphan || got.OtherEntries != 2 || got.DuplicateCopies.Count != 1 || got.DuplicateCopies.Bytes != 3 {
		t.Fatalf("unexpected inventory: %+v", got)
	}
	if got.ByType["video/mp4"] != (Usage{Files: 2, Bytes: 6}) || got.ByType["image/png"] != (Usage{Files: 1, Bytes: 4}) {
		t.Fatalf("incorrect groups: %+v", got.ByType)
	}
	for _, name := range []string{b.Filename, c.Filename, orphan, "private-note.partial", "unscanned"} {
		if _, err := l.Root.Lstat(name); err != nil {
			t.Fatalf("inventory modified %s: %v", name, err)
		}
	}
	if _, err := l.Root.Lstat(a.Filename); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected recovery or error: %v", err)
	}
	if err := l.VerifyIntegrity(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if err := l.VerifyIntegrity(ctx, c.ID); err == nil {
		t.Fatal("changed asset accepted")
	}
}

func TestP0InventoryBusyCancelledAndInvalidCatalog(t *testing.T) {
	l, ctx := newInventoryFixture(t)
	release, err := l.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Inventory(ctx); !errors.Is(err, ErrBusy) {
		release()
		t.Fatalf("busy inventory: %v", err)
	}
	release()
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := l.Inventory(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled inventory: %v", err)
	}
	id := strings.Repeat("b", 32)
	if _, err := l.Store.AddAsset(ctx, jobs.Asset{ID: id, Name: "invalid.mp4", Filename: id + ".mp4", Bytes: 1, SHA256: strings.Repeat("z", 64)}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Inventory(ctx); err == nil {
		t.Fatal("invalid catalog digest accepted")
	}
}

func TestP0InventoryRecoveryArtifactLogicalSize(t *testing.T) {
	l, ctx := newInventoryFixture(t)
	prefix := ".vod-" + strings.Repeat("a", 32)
	for _, suffix := range []string{".part", ".checkpoint.json", ".lock"} {
		if err := l.Root.WriteFile(prefix+suffix, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Root.WriteFile(".vod-not-a-job.part", []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := l.Inventory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got.CheckpointArtifacts != (Usage{Files: 3, Bytes: 21}) || got.OtherEntries != 1 || got.Orphans.Count != 0 {
		t.Fatalf("inventory=%+v", got)
	}
	for _, suffix := range []string{".part", ".checkpoint.json", ".lock"} {
		if _, err := l.Root.Lstat(prefix + suffix); err != nil {
			t.Fatal(err)
		}
	}
}

func TestV1InventoryClassificationAndProducerChannel(t *testing.T) {
	l, ctx := newInventoryFixture(t)
	channel, err := l.Store.CreateChannel(ctx, "kick", "inventoryfixture")
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		t.Helper()
		if err := l.Root.WriteFile(name, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	produce := func(kind, key string, state jobs.State, source *jobs.Asset) jobs.Asset {
		t.Helper()
		payload := json.RawMessage(`{"private":"fixture-job-payload"}`)
		if kind == "media_proxy" {
			if source == nil {
				t.Fatal("proxy fixture requires a registered source")
			}
			var err error
			payload, err = json.Marshal(map[string]any{
				"asset_id": source.ID, "height": 360, "start_ms": 0, "end_ms": 2000,
				"source_sha256": source.SHA256, "source_bytes": source.Bytes,
				"profile_version": "h264-aac-v1", "range_version": "grid-60s-v1",
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		j, _, err := l.Store.Create(ctx, jobs.Request{Kind: kind, Key: key, ChannelID: channel.ID, Payload: payload})
		if err != nil {
			t.Fatal(err)
		}
		claimed, err := l.Store.Claim(ctx, 30*time.Second)
		if err != nil || claimed.ID != j.ID {
			t.Fatalf("claim: %+v %v", claimed, err)
		}
		body, name := "abc", "private-display.mp4"
		if kind == "media_proxy" {
			body, name = "xyz", "Preview "+j.ID[:8]+".mp4"
		}
		candidate := jobs.Asset{ID: j.ID, Name: name, Filename: j.ID + ".mp4", Bytes: int64(len(body)), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(body)))}
		var receipt json.RawMessage
		if kind == "media_proxy" {
			// Exercise the real durable stage transitions and source fence.
			// Stream metadata is synthetic; byte digests are computed from
			// actual fixture files, with no native media process.
			if err = l.VerifyIntegrity(ctx, source.ID); err != nil {
				t.Fatal(err)
			}
			pin, e := json.Marshal(jobs.ProxyStagePin{
				Version: 1, JobID: claimed.ID, PayloadSHA256: fmt.Sprintf("%x", sha256.Sum256(claimed.Payload)),
				SourceID: source.ID, SourceSHA256: source.SHA256, SourceBytes: source.Bytes,
				SourceFilename: source.Filename, SourceName: source.Name,
				SourceCreatedMS: source.CreatedAt.UnixMilli(), ProfileVersion: "h264-aac-v1",
			})
			if e != nil {
				t.Fatal(e)
			}
			streams := []media.Stream{{Type: "video", Codec: "h264", Width: 640, Height: 360, PixelFormat: "yuv420p", AverageFrameRate: "30/1"}}
			receipt, e = json.Marshal(media.ProxyReport{
				ProfileHeight: 360, StartMS: 0, EndMS: 2000, ExpectedDurationSeconds: 2,
				Input:        media.MediaInfo{SizeBytes: source.Bytes, DurationSeconds: 2, Streams: streams},
				Output:       media.MediaInfo{SizeBytes: candidate.Bytes, DurationSeconds: 2, Streams: streams},
				OutputSHA256: candidate.SHA256, Reencoded: true, CadenceMode: "passthrough", Threads: 1,
			})
			if e != nil {
				t.Fatal(e)
			}
			if err = l.Store.PrepareProxyStage(ctx, j.ID, claimed.LeaseToken, pin); err != nil {
				t.Fatal(err)
			}
			if err = l.Store.BeginProxyStage(ctx, j.ID, claimed.LeaseToken, pin); err != nil {
				t.Fatal(err)
			}
			write(candidate.Filename, body)
			if err = l.Store.SealProxyStage(ctx, j.ID, claimed.LeaseToken, pin, receipt); err != nil {
				t.Fatal(err)
			}
		} else {
			write(candidate.Filename, body)
		}
		a, err := l.Store.AddAssetForJob(ctx, j.ID, claimed.LeaseToken, candidate)
		if err != nil {
			t.Fatal(err)
		}
		result := json.RawMessage(`{}`)
		if kind == "media_proxy" {
			result, err = json.Marshal(map[string]any{
				"asset": a, "source_asset_id": source.ID, "source_sha256": source.SHA256,
				"profile_version": "h264-aac-v1", "height": 360, "start_ms": 0, "end_ms": 2000,
				"requested_start_ms": 0, "requested_end_ms": 2000, "quality": receipt, "reused": false,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err = l.VerifyIntegrity(ctx, a.ID); err != nil {
				t.Fatal(err)
			}
		}
		if err := l.Store.Finish(ctx, j.ID, claimed.LeaseToken, state, result, ""); err != nil {
			t.Fatal(err)
		}
		finished, err := l.Store.Get(ctx, j.ID)
		if err != nil || finished.State != state {
			t.Fatalf("fixture terminal state: %+v %v", finished, err)
		}
		return a
	}
	vod := produce("media_download", "vod", jobs.Succeeded, nil)
	proxy := produce("media_proxy", "proxy", jobs.Succeeded, &vod)
	export := produce("media_export", "export", jobs.Succeeded, nil)
	review := produce("media_download", "review", jobs.NeedsReview, nil)
	imported, err := l.Import(ctx, "private-display.png", 3, strings.NewReader("png"))
	if err != nil {
		t.Fatal(err)
	}
	pending, _, err := l.Store.Create(ctx, jobs.Request{Kind: "media_download", Key: "pending", ChannelID: channel.ID})
	if err != nil {
		t.Fatal(err)
	}
	jobCandidate := pending.ID + ".mp4"
	orphan := strings.Repeat("b", 32) + ".mp4"
	partial := strings.Repeat("c", 32) + ".partial"
	checkpoint := ".vod-" + pending.ID + ".part"
	write(jobCandidate, "xyz")
	write(orphan, "xyz")
	write(partial, "xyz")
	write(checkpoint, "xyz")
	write("private-token.json", "fixture-secret-value")
	if err := l.Root.Mkdir("private-directory", 0700); err != nil {
		t.Fatal(err)
	}
	got, err := l.Inventory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got.Scope != "media_root_direct_entries" || got.Accounting != "logical_metadata_only" || got.CleanupAuthorized || got.Catalog != (Usage{5, 15}) || got.RegisteredDisk != (Usage{5, 15}) || got.ByProducerChannel[channel.ID] != (Usage{4, 12}) || got.UnassignedCatalog != (Usage{1, 3}) || got.ChannelOverflowCatalog != (Usage{}) {
		t.Fatalf("scope/accounting: %+v", got)
	}
	for _, class := range []string{"registered_vod", "registered_proxy", "registered_export", "registered_review", "registered_source", "job_associated_media_candidate", "orphan_media_candidate", "import_partial_candidate", "download_part_candidate"} {
		if got.ObservedByClass[class] != (Usage{1, 3}) {
			t.Fatalf("%s: %+v", class, got.ObservedByClass)
		}
	}
	if got.Orphans.Count != 1 || got.Orphans.Examples[0] != orphan || got.JobAssociatedMedia.Count != 1 || got.JobAssociatedMedia.Examples[0] != jobCandidate || got.UnknownEntries != 2 || got.OtherEntries != 3 || got.NonRegularEntries != 1 || got.ObservedByClass["unknown"] != (Usage{1, int64(len("fixture-secret-value"))}) || got.ObservedLogical != (Usage{10, 27 + int64(len("fixture-secret-value"))}) {
		t.Fatalf("findings: %+v", got)
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"private-display", "private-token", "fixture-secret-value", "private-directory", "fixture-job-payload", l.Path} {
		if strings.Contains(string(encoded), private) {
			t.Fatalf("private inventory data disclosed: %q", private)
		}
	}
	for _, name := range []string{vod.Filename, proxy.Filename, export.Filename, review.Filename, imported.Filename, orphan, jobCandidate, partial, checkpoint, "private-token.json", "private-directory"} {
		if _, err := l.Root.Lstat(name); err != nil {
			t.Fatalf("inventory changed a fixture: %v", err)
		}
	}
}

func TestV1InventoryNonRegularAndBoundedExamples(t *testing.T) {
	l, ctx := newInventoryFixture(t)
	a, err := l.Import(ctx, "fixture.mp4", 3, strings.NewReader("abc"))
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Root.Remove(a.Filename); err != nil {
		t.Fatal(err)
	}
	if err := l.Root.Mkdir(a.Filename, 0700); err != nil {
		t.Fatal(err)
	}
	if err := l.Root.WriteFile(filepath.Join(a.Filename, "nested-secret"), []byte("unscanned"), 0600); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= inventoryExampleLimit+5; i++ {
		if err := l.Root.WriteFile(fmt.Sprintf("%032x.ts", i), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := l.Inventory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got.Changed.Count != 1 || got.Changed.Examples[0] != a.ID || got.Missing.Count != 0 || got.NonRegularEntries != 1 || got.RegisteredDisk != (Usage{}) || got.Orphans.Count != inventoryExampleLimit+5 || len(got.Orphans.Examples) != inventoryExampleLimit || got.ObservedLogical != (Usage{inventoryExampleLimit + 5, inventoryExampleLimit + 5}) {
		t.Fatalf("inventory: %+v", got)
	}
	if _, err := l.Root.Lstat(filepath.Join(a.Filename, "nested-secret")); err != nil {
		t.Fatal(err)
	}
}

func TestV1InventoryCatalogOverflowFailsClosed(t *testing.T) {
	l, ctx := newInventoryFixture(t)
	for i, size := range []int64{math.MaxInt64, 1} {
		id := fmt.Sprintf("%032x", i+1)
		if _, err := l.Store.AddAsset(ctx, jobs.Asset{ID: id, Name: "fixture.mp4", Filename: id + ".mp4", Bytes: size, SHA256: strings.Repeat("a", 64)}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := l.Inventory(ctx)
	if !errors.Is(err, ErrInventoryLimit) || got.Catalog != (Usage{}) || got.ObservedByClass != nil {
		t.Fatalf("partial inventory returned: %+v %v", got, err)
	}
}
