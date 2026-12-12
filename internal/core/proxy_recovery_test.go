package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/assets"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"github.com/whiteexcellent/vod-automation/internal/media"
)

func TestProxyRecoveryRealReceiptBeforeRegistration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	engine, err := media.New(media.Config{ProbeTimeout: 15 * time.Second, ProcessTimeout: 30 * time.Second})
	if err != nil {
		t.Skipf("FFmpeg unavailable: %v", err)
	}
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(t.TempDir(), "source.mp4")
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-n", "-filter_threads", "1",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=30:duration=2",
		"-c:v", "libx264", "-threads:v", "1", "-pix_fmt", "yuv420p", "-fs", "2097152", fixture}
	if b, e := exec.CommandContext(ctx, bin, args...).CombinedOutput(); e != nil {
		t.Fatalf("fixture %v %s", e, b)
	}
	body, err := os.ReadFile(fixture)
	if err != nil || len(body) >= 2<<20 {
		t.Fatalf("fixture %v (%d bytes)", err, len(body))
	}
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "studio.sqlite")
	libPath := filepath.Join(dir, "media")
	store, err := jobs.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	lib, err := assets.Open(libPath, store, 0, 8*assets.MiB)
	if err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	defer func() {
		if lib != nil {
			_ = lib.Close()
		}
		if store != nil {
			_ = store.Close()
		}
	}()
	source := proxyImport(t, lib, body)
	j := claimRangeProxy(t, store, proxySegmentPayload(source, 360, 0, 2000), "proxy-receipt")
	pin, err := proxyRecoveryPin(j, source)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.PrepareProxyStage(ctx, j.ID, j.LeaseToken, pin); err != nil {
		t.Fatal(err)
	}
	if err = store.BeginProxyStage(ctx, j.ID, j.LeaseToken, pin); err != nil {
		t.Fatal(err)
	}
	input, err := lib.LocalPath(ctx, source.ID)
	if err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(lib.Path, j.ID+".mp4")
	report, err := engine.Proxy(ctx, media.ProxyRequest{
		Input: input, Output: output, Height: 360, End: 2 * time.Second, Threads: 1, MaxOutputBytes: 2 << 20,
		BeforePublish: func(c context.Context) error { return store.CheckLease(c, j.ID, j.LeaseToken) },
	})
	if err != nil {
		t.Fatal(err)
	}
	report.Input.Path, report.Output.Path = "", ""
	m := ProxyJobs{Library: lib}
	if _, err = m.verifyProxyOutput(ctx, j.ID, report); err != nil {
		t.Fatal(err)
	}
	receipt, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.SealProxyStage(ctx, j.ID, j.LeaseToken, pin, receipt); err != nil {
		t.Fatal(err)
	}
	// Inject the crash window after the real encoder and durable receipt but
	// before registering any derivative or recording a successful job.
	if err = store.Finish(ctx, j.ID, j.LeaseToken, jobs.NeedsReview, nil, "simulated interrupted registration"); err != nil {
		t.Fatal(err)
	}
	if _, err = store.Asset(ctx, j.ID); !errors.Is(err, jobs.ErrNotFound) {
		t.Fatalf("fault fixture registered derivative: %v", err)
	}
	before, err := os.Stat(output)
	if err != nil {
		t.Fatal(err)
	}
	if err = lib.Close(); err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = jobs.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	lib, err = assets.Open(libPath, store, 0, 8*assets.MiB)
	if err != nil {
		t.Fatal(err)
	}
	// Deliberately no engine: recovery may not launch another process.
	m = ProxyJobs{Library: lib}
	snapshot, err := store.Get(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	bad := append([]byte(nil), original...)
	bad[len(bad)/2] ^= 1
	if err = os.WriteFile(output, bad, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = m.Resume(ctx, snapshot); err == nil {
		t.Fatal("same-size output substitution accepted")
	}
	if _, err = store.Asset(ctx, j.ID); !errors.Is(err, jobs.ErrNotFound) {
		t.Fatal("tampered derivative was registered", err)
	}
	if err = os.WriteFile(output, original, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(output, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	// A leftover encoder workspace blocks adoption even with a valid receipt.
	workspace := media.ProxyWorkspaceName(j.ID + ".mp4")
	if err = lib.Root.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err = m.Resume(ctx, snapshot); !errors.Is(err, jobs.ErrConflict) {
		t.Fatal("unverified workspace adopted", err)
	}
	if err = lib.Root.Remove(workspace); err != nil {
		t.Fatal(err)
	}
	modified := append([]byte(nil), body...)
	modified[len(modified)/2] ^= 1
	if err = os.WriteFile(input, modified, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = m.Resume(ctx, snapshot); err == nil {
		t.Fatal("same-size source substitution accepted")
	}
	if err = os.WriteFile(input, body, 0600); err != nil {
		t.Fatal(err)
	}
	resumed, err := m.Resume(ctx, snapshot)
	if err != nil || resumed.State != jobs.Succeeded || resumed.ID != j.ID || resumed.Attempts != j.Attempts {
		t.Fatalf("reconcile %+v %v", resumed, err)
	}
	result := readProxyResult(t, resumed.Result)
	if result.Asset.ID != j.ID || result.Asset.SHA256 != report.OutputSHA256 || result.SourceSHA256 != source.SHA256 || result.Reused || result.EndMS != 2000 {
		t.Fatalf("incorrect reconciled result %+v", result)
	}
	after, err := os.Stat(output)
	if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("recovery rewrote output", err)
	}
	if got, e := os.ReadFile(output); e != nil || !bytes.Equal(got, original) {
		t.Fatal("output changed after recovery", e)
	}
	if _, err = m.Resume(ctx, snapshot); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("stale recovery snapshot replayed: %v", err)
	}
	if err = lib.VerifyIntegrity(ctx, source.ID); err != nil {
		t.Fatal(err)
	}
	if err = lib.VerifyIntegrity(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	t.Logf("real FFmpeg receipt reconciled after reopen: job %s, %d bytes, unchanged output", j.ID, result.Asset.Bytes)

	// The candidate's own valid sealed receipt is provenance, not a
	// consumer reference. Other stages and malformed settings must protect
	// its bytes in both the online advisory and offline authoritative scan.
	preview, err := m.StoragePreview(ctx)
	if err != nil || !preview.ReferencesComplete || preview.CandidateCount != 1 {
		t.Fatalf("own sealed receipt blocked preview %+v %v", preview, err)
	}
	dataID, err := store.DataID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	registered, err := store.Asset(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	other := strings.Repeat("a", 32)
	otherPin, err := json.Marshal(jobs.ProxyStagePin{
		Version: 1, JobID: other, PayloadSHA256: strings.Repeat("b", 64),
		SourceID: registered.ID, SourceSHA256: registered.SHA256, SourceBytes: registered.Bytes,
		SourceFilename: registered.Filename, SourceName: registered.Name,
		SourceCreatedMS: registered.CreatedAt.UnixMilli(), ProfileVersion: ProxyProfileVersion,
	})
	if err != nil {
		t.Fatal(err)
	}
	otherStage, err := json.Marshal(map[string]any{
		"version": 1, "phase": "prepared", "attempt": 1,
		"lease_sha256": strings.Repeat("c", 64), "pin": json.RawMessage(otherPin),
	})
	if err != nil {
		t.Fatal(err)
	}
	f := &gcFixture{dir: dir}
	otherKey := jobs.ProxyStagePrefix + other
	f.execDB(t, "INSERT INTO settings(key,value) VALUES(?,?)", otherKey, string(otherStage))
	preview, err = m.StoragePreview(ctx)
	if err != nil || !preview.ReferencesComplete || preview.CandidateCount != 0 ||
		len(preview.Entries) != 1 || !slices.Contains(preview.Entries[0].Reasons, "proxy_stage_reference") {
		t.Fatalf("nonself stage did not protect derivative %+v %v", preview, err)
	}
	f.execDB(t, "UPDATE settings SET value=? WHERE key=?", `{"version":1}`, otherKey)
	preview, err = m.StoragePreview(ctx)
	if err != nil || preview.ReferencesComplete || preview.CandidateCount != 0 {
		t.Fatalf("malformed stage did not disable candidates %+v %v", preview, err)
	}
	if err = lib.Close(); err != nil {
		t.Fatal(err)
	}
	lib = nil
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	store = nil
	req := ProxyGCRequest{DataDir: dir, DataID: dataID, AssetID: j.ID, ExpectedSHA256: report.OutputSHA256}
	if _, err = OfflineProxyGC(ctx, req); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("offline GC accepted malformed stage: %v", err)
	}
	f.execDB(t, "UPDATE settings SET value=? WHERE key=?", string(otherStage), otherKey)
	if _, err = OfflineProxyGC(ctx, req); !errors.Is(err, jobs.ErrConflict) {
		t.Fatalf("offline GC ignored nonself stage: %v", err)
	}
	f.execDB(t, "DELETE FROM settings WHERE key=?", otherKey)
	gcPreview, err := OfflineProxyGC(ctx, req)
	if err != nil || gcPreview.Status != "candidate" {
		t.Fatalf("offline GC rejected own sealed proof %+v %v", gcPreview, err)
	}
	req.Confirm = true
	evicted, err := OfflineProxyGC(ctx, req)
	if err != nil || evicted.Status != "unlinked" || evicted.Receipt == nil {
		t.Fatalf("offline GC %+v %v", evicted, err)
	}
	if _, err = os.Lstat(output); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("verified derivative still present after isolated GC", err)
	}
	if got, e := os.ReadFile(input); e != nil || !bytes.Equal(got, body) {
		t.Fatal("GC changed original source", e)
	}
	store, err = jobs.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	storedPin, storedReceipt, err := store.ProxyStage(ctx, j.ID)
	if err != nil || len(storedPin) == 0 || len(storedReceipt) == 0 {
		t.Fatal("GC lost durable stage history", err)
	}
}

func TestProxyRecoveryFreshWaitAndUnverifiedEncoder(t *testing.T) {
	ctx := context.Background()
	lib, store := proxyLibrary(t)
	source := proxyImport(t, lib, []byte("immutable source"))
	m := ProxyJobs{Library: lib}
	j := claimProxy(t, store, source.ID, "fresh-space")
	free, err := lib.FreeBytes()
	if err != nil || free > 1<<62 {
		t.Fatal(err)
	}
	// Keep the injected reserve above all plausible free-space changes on
	// this volume throughout both claims. A measured free+1MiB reserve can
	// be crossed by an unrelated process deleting a temporary file.
	lib.Reserve = math.MaxInt64
	out := m.Render(ctx, j, func(int) error { t.Fatal("unexpected encoder"); return nil })
	if out.State != jobs.WaitingSpace {
		t.Fatalf("space wait %+v", out)
	}
	if err = store.Finish(ctx, j.ID, j.LeaseToken, out.State, out.Result, out.Message); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.Get(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := m.Resume(ctx, snapshot)
	if err != nil || resumed.State != jobs.Queued || resumed.ID != j.ID || resumed.Attempts != j.Attempts {
		t.Fatalf("fresh wait %+v %v", resumed, err)
	}
	if _, err = m.Resume(ctx, snapshot); !errors.Is(err, jobs.ErrConflict) {
		t.Fatal("stale space approval accepted", err)
	}
	newLease, err := store.Claim(ctx, time.Minute)
	if err != nil || newLease.ID != j.ID || newLease.Attempts != j.Attempts+1 {
		t.Fatalf("new claim %+v %v", newLease, err)
	}
	// A subsequent wait must consume the new authorization, retain the exact
	// source, and remain safe for another explicit approval.
	out = m.Render(ctx, newLease, func(int) error { t.Fatal("unexpected encoder"); return nil })
	if out.State != jobs.WaitingSpace {
		t.Fatalf("second wait %+v", out)
	}
	if err = store.Finish(ctx, newLease.ID, newLease.LeaseToken, out.State, nil, out.Message); err != nil {
		t.Fatal(err)
	}
	snapshot, err = store.Get(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.Resume(ctx, snapshot); err != nil {
		t.Fatal(err)
	}
	newLease, err = store.Claim(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	pin, err := proxyRecoveryPin(newLease, source)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.PrepareProxyStage(ctx, newLease.ID, newLease.LeaseToken, pin); err != nil {
		t.Fatal(err)
	}
	if err = store.BeginProxyStage(ctx, newLease.ID, newLease.LeaseToken, pin); err != nil {
		t.Fatal(err)
	}
	// No output or receipt after encoding started does not prove that a new
	// encoder can run. An unverified partial is never accepted as a receipt.
	if err = store.Finish(ctx, newLease.ID, newLease.LeaseToken, jobs.WaitingSpace, nil, "fault"); err != nil {
		t.Fatal(err)
	}
	snapshot, err = store.Get(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.Resume(ctx, snapshot); !errors.Is(err, jobs.ErrConflict) {
		t.Fatal("interrupted encoding authorized a fresh attempt", err)
	}
}
