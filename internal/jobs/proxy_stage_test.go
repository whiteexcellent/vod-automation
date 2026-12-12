package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func proxyStageFixture(t *testing.T, s *Store, key string) (Job, Asset, json.RawMessage) {
	t.Helper()
	ctx := context.Background()
	id := strings.Repeat("a", 32)
	a, err := s.Asset(ctx, id)
	if errors.Is(err, ErrNotFound) {
		a, err = s.AddAsset(ctx, Asset{ID: id, Name: "source.mp4", Filename: id + ".mp4", Bytes: 2000, SHA256: strings.Repeat("b", 64)})
	}
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{"asset_id": a.ID, "height": 360, "start_ms": 0, "end_ms": 2000})
	if err != nil {
		t.Fatal(err)
	}
	created, fresh, err := s.Create(ctx, Request{Kind: "media_proxy", Key: key, Payload: payload})
	if err != nil || !fresh {
		t.Fatalf("create %+v %t %v", created, fresh, err)
	}
	j, err := s.Claim(ctx, time.Minute)
	if err != nil || j.ID != created.ID {
		t.Fatalf("claim %+v %v", j, err)
	}
	pin, err := json.Marshal(ProxyStagePin{Version: 1, JobID: j.ID, PayloadSHA256: proxyStageDigest(j.Payload),
		SourceID: a.ID, SourceSHA256: a.SHA256, SourceBytes: a.Bytes, SourceFilename: a.Filename,
		SourceName: a.Name, SourceCreatedMS: a.CreatedAt.UnixMilli(), ProfileVersion: "h264-aac-v1"})
	if err != nil {
		t.Fatal(err)
	}
	return j, a, pin
}

func proxyStageProof(t *testing.T, j Job, source Asset) (json.RawMessage, Asset, json.RawMessage) {
	t.Helper()
	a := Asset{ID: j.ID, Name: "Preview " + j.ID[:8] + ".mp4", Filename: j.ID + ".mp4", Bytes: 512, SHA256: strings.Repeat("d", 64)}
	streams := []map[string]any{{"index": 0, "type": "video", "codec": "h264", "width": 320, "height": 180, "pixelFormat": "yuv420p", "startSeconds": 0, "durationSeconds": 2, "averageFrameRate": "30/1"}}
	receipt, err := json.Marshal(map[string]any{
		"profileHeight": 360, "startMS": 0, "endMS": 2000, "outputSha256": a.SHA256,
		"expectedDurationSeconds": 2, "reencoded": true, "cadenceMode": "passthrough", "threads": 1,
		"input":  map[string]any{"path": "", "sizeBytes": source.Bytes, "format": "mov", "durationSeconds": 2, "streams": streams},
		"output": map[string]any{"path": "", "sizeBytes": a.Bytes, "format": "mov", "durationSeconds": 2, "streams": streams},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := json.Marshal(map[string]any{"asset": a, "source_asset_id": source.ID, "source_sha256": source.SHA256,
		"profile_version": "h264-aac-v1", "height": 360, "start_ms": 0, "end_ms": 2000,
		"requested_start_ms": 0, "requested_end_ms": 2000, "quality": json.RawMessage(receipt), "reused": false})
	if err != nil {
		t.Fatal(err)
	}
	return receipt, a, result
}

func TestProxyStageExactLeaseAndAtomicReconcile(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	j, source, pin := proxyStageFixture(t, s, "sealed")
	receipt, a, result := proxyStageProof(t, j, source)
	if err := s.PrepareProxyStage(ctx, j.ID, strings.Repeat("c", 32), pin); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("foreign lease prepared stage: %v", err)
	}
	if err := s.PrepareProxyStage(ctx, j.ID, j.LeaseToken, pin); err != nil {
		t.Fatal(err)
	}
	if err := s.SealProxyStage(ctx, j.ID, j.LeaseToken, pin, receipt); !errors.Is(err, ErrConflict) {
		t.Fatalf("unstarted encoder sealed stage: %v", err)
	}
	if err := s.BeginProxyStage(ctx, j.ID, j.LeaseToken, pin); err != nil {
		t.Fatal(err)
	}
	wrong := bytes.Replace(receipt, []byte(source.SHA256), []byte(strings.Repeat("e", 64)), 1)
	// This receipt deliberately carries a different output hash and is not
	// allowed to replace the original after sealing.
	wrong = bytes.Replace(wrong, []byte(a.SHA256), []byte(strings.Repeat("e", 64)), 1)
	if err := s.SealProxyStage(ctx, j.ID, j.LeaseToken, pin, receipt); err != nil {
		t.Fatal(err)
	}
	if err := s.SealProxyStage(ctx, j.ID, j.LeaseToken, pin, wrong); !errors.Is(err, ErrConflict) {
		t.Fatalf("sealed receipt replaced: %v", err)
	}
	storedPin, storedReceipt, err := s.ProxyStage(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantPin, _ := proxyStageObject(pin, 4096)
	wantReceipt, _ := proxyStageObject(receipt, proxyStageReceiptLimit)
	if !bytes.Equal(storedPin, wantPin) || !bytes.Equal(storedReceipt, wantReceipt) {
		t.Fatal("persisted evidence differs")
	}
	var raw string
	if err = s.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key=?", ProxyStagePrefix+j.ID).Scan(&raw); err != nil || strings.Contains(raw, j.LeaseToken) {
		t.Fatalf("raw bearer stored: %v", err)
	}
	if err = s.Finish(ctx, j.ID, j.LeaseToken, NeedsReview, nil, "interrupted"); err != nil {
		t.Fatal(err)
	}
	snapshot, err := s.Get(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SealProxyStage(ctx, j.ID, j.LeaseToken, pin, receipt); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expired owner sealed output: %v", err)
	}
	if _, err = s.ReconcileProxyStage(ctx, snapshot, pin, wrong, a, result); !errors.Is(err, ErrConflict) {
		t.Fatalf("mismatched receipt accepted: %v", err)
	}
	stale := snapshot
	stale.UpdatedAt = stale.UpdatedAt.Add(-time.Millisecond)
	if _, err = s.ReconcileProxyStage(ctx, stale, pin, receipt, a, result); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale snapshot accepted: %v", err)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE assets SET sha256=? WHERE id=?", strings.Repeat("f", 64), source.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ReconcileProxyStage(ctx, snapshot, pin, receipt, a, result); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed source pin accepted: %v", err)
	}
	if _, err = s.Asset(ctx, j.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rejected proof inserted asset: %v", err)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE assets SET sha256=? WHERE id=?", source.SHA256, source.ID); err != nil {
		t.Fatal(err)
	}
	// Only one concurrent explicit approval can commit the same exact proof.
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, err := s.ReconcileProxyStage(ctx, snapshot, pin, receipt, a, result)
			if err == nil && (out.State != Succeeded || out.ID != j.ID || out.Attempts != j.Attempts) {
				err = errors.New("reconciliation changed job identity")
			}
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	success, conflicts := 0, 0
	for err := range results {
		switch {
		case err == nil:
			success++
		case errors.Is(err, ErrConflict):
			t.Logf("concurrent conflict: %v", err)
			conflicts++
		default:
			t.Fatal(err)
		}
	}
	if success != 1 || conflicts != 1 {
		t.Fatalf("concurrent reconcile success=%d conflicts=%d", success, conflicts)
	}
	got, err := s.Asset(ctx, j.ID)
	if err != nil || got.SHA256 != a.SHA256 || got.Bytes != a.Bytes || got.Filename != a.Filename {
		t.Fatalf("committed asset %+v %v", got, err)
	}
	producer, err := s.Get(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if own, e := ValidateProxyStageGCSetting(ProxyStagePrefix+j.ID, raw, producer, got, source); e != nil || !own {
		t.Fatalf("valid own GC proof %t %v", own, e)
	}
	if _, e := ValidateProxyStageGCSetting(ProxyStagePrefix+j.ID, strings.Replace(raw, source.SHA256, strings.Repeat("9", 64), 1), producer, got, source); !errors.Is(e, ErrConflict) {
		t.Fatalf("changed GC source pin accepted: %v", e)
	}
	if _, e := ValidateProxyStageGCSetting(ProxyStagePrefix+strings.Repeat("9", 32), `{"version":1}`, producer, got, source); !errors.Is(e, ErrConflict) {
		t.Fatalf("malformed nonself recovery setting accepted: %v", e)
	}
	otherID := strings.Repeat("9", 32)
	otherPin, e := json.Marshal(ProxyStagePin{Version: 1, JobID: otherID, PayloadSHA256: strings.Repeat("8", 64),
		SourceID: got.ID, SourceSHA256: got.SHA256, SourceBytes: got.Bytes, SourceFilename: got.Filename,
		SourceName: got.Name, SourceCreatedMS: got.CreatedAt.UnixMilli(), ProfileVersion: "h264-aac-v1"})
	if e != nil {
		t.Fatal(e)
	}
	otherRaw, e := json.Marshal(proxyStageRecord{Version: 1, Phase: "prepared", Attempt: 1, LeaseSHA256: strings.Repeat("7", 64), Pin: otherPin})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = ValidateProxyStageGCSetting(ProxyStagePrefix+otherID, string(otherRaw), producer, got, source); !errors.Is(e, ErrConflict) {
		t.Fatalf("nonself recovery source reference ignored: %v", e)
	}
}

func TestProxyStageCanceledAndExpiredEncoderCannotRestart(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	j, source, pin := proxyStageFixture(t, s, "canceled")
	receipt, a, result := proxyStageProof(t, j, source)
	if err := s.PrepareProxyStage(ctx, j.ID, j.LeaseToken, pin); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginProxyStage(ctx, j.ID, j.LeaseToken, pin); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Cancel(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.SealProxyStage(ctx, j.ID, j.LeaseToken, pin, receipt); !errors.Is(err, ErrCancelRequested) {
		t.Fatalf("canceled encoder sealed: %v", err)
	}
	if err := s.Finish(ctx, j.ID, j.LeaseToken, NeedsReview, nil, "canceled"); err != nil {
		t.Fatal(err)
	}
	snapshot, err := s.Get(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.ReconcileProxyStage(ctx, snapshot, pin, receipt, a, result); !errors.Is(err, ErrConflict) {
		t.Fatalf("canceled job reconciled: %v", err)
	}

	j, _, pin = proxyStageFixture(t, s, "expired")
	if err = s.PrepareProxyStage(ctx, j.ID, j.LeaseToken, pin); err != nil {
		t.Fatal(err)
	}
	if err = s.BeginProxyStage(ctx, j.ID, j.LeaseToken, pin); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE jobs SET lease_until_ms=0 WHERE id=?", j.ID); err != nil {
		t.Fatal(err)
	}
	if n, e := s.RecoverExpired(ctx); e != nil || n != 1 {
		t.Fatalf("recover expired %d %v", n, e)
	}
	snapshot, err = s.Get(ctx, j.ID)
	if err != nil || snapshot.State != NeedsReview {
		t.Fatalf("expired state %+v %v", snapshot, err)
	}
	if _, err = s.ResumeProxyFresh(ctx, snapshot, pin); !errors.Is(err, ErrConflict) {
		t.Fatalf("expired encoder authorized fresh attempt: %v", err)
	}
}

func TestProxyStageReconcileRegisteredAssetCAS(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	j, source, pin := proxyStageFixture(t, s, "registered")
	receipt, a, result := proxyStageProof(t, j, source)
	if err := s.PrepareProxyStage(ctx, j.ID, j.LeaseToken, pin); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginProxyStage(ctx, j.ID, j.LeaseToken, pin); err != nil {
		t.Fatal(err)
	}
	if err := s.SealProxyStage(ctx, j.ID, j.LeaseToken, pin, receipt); err != nil {
		t.Fatal(err)
	}
	registered, err := s.AddAssetForJob(ctx, j.ID, j.LeaseToken, a)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Finish(ctx, j.ID, j.LeaseToken, NeedsReview, nil, "interrupted after registration"); err != nil {
		t.Fatal(err)
	}
	snapshot, err := s.Get(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The missing-row observation is no longer valid even if the unexpected
	// registration has identical bytes. Recovery must inspect its exact row.
	if _, err = s.ReconcileProxyStage(ctx, snapshot, pin, receipt, a, result); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale absent registration accepted: %v", err)
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(result, &fields); err != nil {
		t.Fatal(err)
	}
	fields["asset"], err = json.Marshal(registered)
	if err != nil {
		t.Fatal(err)
	}
	result, err = json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE assets SET created_ms=created_ms+1 WHERE id=?", j.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ReconcileProxyStage(ctx, snapshot, pin, receipt, registered, result); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed registered identity accepted: %v", err)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE assets SET created_ms=? WHERE id=?", registered.CreatedAt.UnixMilli(), j.ID); err != nil {
		t.Fatal(err)
	}
	out, err := s.ReconcileProxyStage(ctx, snapshot, pin, receipt, registered, result)
	if err != nil || out.State != Succeeded || out.ID != j.ID {
		t.Fatalf("exact existing registration reconciliation %+v %v", out, err)
	}
	got, err := s.Asset(ctx, j.ID)
	if err != nil || !gcSameAsset(got, registered) {
		t.Fatalf("reconciliation replaced registered row %+v %v", got, err)
	}
}
