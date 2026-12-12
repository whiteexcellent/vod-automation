package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// A real producer in a fresh SQLite database, with identical catalog bytes
// throughout the test. No media engine or filesystem publication is used.
func atomicRoleProducer(t *testing.T, s *Store) Asset {
	t.Helper()
	ctx := context.Background()
	created, _, err := s.Create(ctx, Request{Kind: "media_export", Key: "atomic-role-producer", Payload: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	j, err := s.Claim(ctx, time.Minute)
	if err != nil || j.ID != created.ID {
		t.Fatalf("producer claim: %v", err)
	}
	a, err := s.AddAssetForJob(ctx, j.ID, j.LeaseToken, Asset{ID: j.ID, Name: "source.mp4", Filename: j.ID + ".mp4", Bytes: 2000, SHA256: strings.Repeat("b", 64)})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, nil, ""); err != nil {
		t.Fatal(err)
	}
	return a
}

// Fault injection changes the producer provenance after Core's hypothetical
// exact source observation, but never changes the asset row or its digest.
func atomicRoleChange(t *testing.T, s *Store, a Asset, kind string, state State, canceled bool, want string) {
	t.Helper()
	ctx := context.Background()
	r, err := s.db.ExecContext(ctx, "UPDATE jobs SET kind=?,state=?,cancel_requested=? WHERE id=?", kind, state, canceled, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n, e := r.RowsAffected(); e != nil || n != 1 {
		t.Fatalf("role change %d %v", n, e)
	}
	got, err := s.CatalogAsset(ctx, a.ID)
	if err != nil || got.Role != want || !gcSameAsset(got.Asset, a) {
		t.Fatalf("unexpected identity/role after fault: %+v %v", got, err)
	}
}

func atomicRoleFullClaim(t *testing.T, s *Store, source Asset) Job {
	t.Helper()
	ctx := context.Background()
	p, err := s.CreateProject(ctx, "role pinned render", json.RawMessage(`{"kind":"multitrack-v3"}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{"project_id": p.ID, "project_revision": p.Revision, "name": p.Name, "source_pins": []map[string]any{{"asset_id": source.ID, "sha256": source.SHA256, "bytes": source.Bytes}}})
	if err != nil {
		t.Fatal(err)
	}
	created, _, err := s.Create(ctx, Request{Kind: "multitrack_full_export", Key: "role-pinned-full", Payload: raw})
	if err != nil {
		t.Fatal(err)
	}
	j, err := s.Claim(ctx, time.Minute)
	if err != nil || j.ID != created.ID {
		t.Fatalf("claim full: %v", err)
	}
	return j
}

func atomicRoleProxyClaim(t *testing.T, s *Store, source Asset, key string) (Job, json.RawMessage) {
	t.Helper()
	ctx := context.Background()
	raw, err := json.Marshal(map[string]any{"asset_id": source.ID, "height": 360, "start_ms": 0, "end_ms": 2000})
	if err != nil {
		t.Fatal(err)
	}
	created, _, err := s.Create(ctx, Request{Kind: "media_proxy", Key: key, Payload: raw})
	if err != nil {
		t.Fatal(err)
	}
	j, err := s.Claim(ctx, time.Minute)
	if err != nil || j.ID != created.ID {
		t.Fatalf("claim proxy: %v", err)
	}
	pin, err := json.Marshal(ProxyStagePin{Version: 1, JobID: j.ID, PayloadSHA256: proxyStageDigest(j.Payload), SourceID: source.ID, SourceSHA256: source.SHA256, SourceBytes: source.Bytes, SourceFilename: source.Filename, SourceName: source.Name, SourceCreatedMS: source.CreatedAt.UnixMilli(), ProfileVersion: "h264-aac-v1"})
	if err != nil {
		t.Fatal(err)
	}
	return j, pin
}

func atomicRoleCheckpointUnchanged(t *testing.T, s *Store, want RenderCheckpoint) {
	t.Helper()
	got, err := s.GetRenderCheckpoint(context.Background(), want.JobID)
	if err != nil {
		t.Fatal(err)
	}
	a, e := encodeRenderCheckpoint(got)
	b, f := encodeRenderCheckpoint(want)
	if e != nil || f != nil || !bytes.Equal(a, b) {
		t.Fatalf("checkpoint changed: %v %v", e, f)
	}
}

func TestP0AtomicFullRenderRoleFences(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	source := atomicRoleProducer(t, s)
	j := atomicRoleFullClaim(t, s, source)
	initial := fullRenderInitial(t, s, j, 2)
	// Init cannot commit a stale observation; no settings row is created.
	atomicRoleChange(t, s, source, "media_export", NeedsReview, false, "review")
	if _, err := s.InitRenderCheckpoint(ctx, j, initial); !errors.Is(err, ErrConflict) {
		t.Fatalf("review source init: %v", err)
	}
	if _, err := s.GetRenderCheckpoint(ctx, j.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unexpected checkpoint: %v", err)
	}
	atomicRoleChange(t, s, source, "media_export", Succeeded, false, "render")
	cp, err := s.InitRenderCheckpoint(ctx, j, initial)
	if err != nil {
		t.Fatal(err)
	}
	first := fullRenderReceipt(j, 0, 0, 1000, "section one", "mp4")
	for _, fault := range []struct {
		kind   string
		state  State
		cancel bool
		role   string
	}{
		{"media_proxy", Succeeded, false, "proxy"},
		{"multitrack_preview", Succeeded, false, "preview"},
		{"media_export", Succeeded, true, "review"},
		{"media_export", NeedsReview, false, "review"},
	} {
		t.Run("append-"+fault.kind+"-"+string(fault.state)+"-"+fault.role, func(t *testing.T) {
			atomicRoleChange(t, s, source, fault.kind, fault.state, fault.cancel, fault.role)
			if _, err := s.AppendRenderSection(ctx, j, cp, first); !errors.Is(err, ErrConflict) {
				t.Fatalf("ineligible section committed: %v", err)
			}
			atomicRoleCheckpointUnchanged(t, s, cp)
		})
	}
	atomicRoleChange(t, s, source, "media_download", Succeeded, false, "source")
	cp, err = s.AppendRenderSection(ctx, j, cp, first)
	if err != nil {
		t.Fatal(err)
	}
	// A partial resume must consume the current role, not only the old pin.
	review := fullRenderFinish(t, s, j, NeedsReview)
	atomicRoleChange(t, s, source, "media_proxy", Succeeded, false, "proxy")
	if _, err = s.ResumeRenderCheckpoint(ctx, review, cp, cp.PlanSHA256, cp.PinsSHA256, false, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("ineligible resume: %v", err)
	}
	atomicRoleCheckpointUnchanged(t, s, cp)
	current, err := s.Get(ctx, j.ID)
	if err != nil || !renderSnapshotEqual(current, review) {
		t.Fatalf("failed resume changed job: %+v %v", current, err)
	}
	atomicRoleChange(t, s, source, "media_export", Succeeded, false, "render")
	if _, err = s.ResumeRenderCheckpoint(ctx, review, cp, cp.PlanSHA256, cp.PinsSHA256, false, false); err != nil {
		t.Fatal(err)
	}
	j, err = s.Claim(ctx, time.Minute)
	if err != nil || j.ID != review.ID {
		t.Fatalf("reclaim: %v", err)
	}
	if replay, err := s.InitRenderCheckpoint(ctx, j, initial); err != nil || replay.Revision != cp.Revision || len(replay.Sections) != 1 || replay.Sections[0] != first {
		t.Fatalf("exact init replay lost proof: %+v %v", replay, err)
	}
	cp = fullRenderAppend(t, s, j, cp, 1, 1000, 2000)
	proof := fullRenderFinalProof(t, j)
	atomicRoleChange(t, s, source, "multitrack_preview", Succeeded, false, "preview")
	if _, err = s.SaveRenderFinalProof(ctx, j, cp, proof); !errors.Is(err, ErrConflict) {
		t.Fatalf("ineligible final receipt: %v", err)
	}
	atomicRoleCheckpointUnchanged(t, s, cp)
	atomicRoleChange(t, s, source, "media_export", Succeeded, false, "render")
	cp, err = s.SaveRenderFinalProof(ctx, j, cp, proof)
	if err != nil {
		t.Fatal(err)
	}
	// Role changes after the durable final proof must not make a catalog row
	// or successful job; the proof stays available for explicit reconciliation.
	a := Asset{ID: j.ID, Name: "role pinned render.mp4", Filename: j.ID + ".mp4", Bytes: proof.Bytes, SHA256: proof.SHA256}
	result, _ := json.Marshal(map[string]any{"asset": a, "quality": proof.Report})
	atomicRoleChange(t, s, source, "media_proxy", Succeeded, false, "proxy")
	state, err := s.finish(ctx, j.ID, j.LeaseToken, Succeeded, result, "", false)
	if err != nil || state != NeedsReview {
		t.Fatalf("ineligible terminal commit: %s %v", state, err)
	}
	if _, err = s.Asset(ctx, j.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ineligible final registered: %v", err)
	}
	atomicRoleCheckpointUnchanged(t, s, cp)
	review, err = s.Get(ctx, j.ID)
	if err != nil || len(review.Result) != 0 {
		t.Fatalf("unexpected result: %v", err)
	}
	if _, err = s.ReconcileFullRender(ctx, review, cp, a, result); !errors.Is(err, ErrConflict) {
		t.Fatalf("ineligible reconcile: %v", err)
	}
	atomicRoleChange(t, s, source, "media_export", Succeeded, false, "render")
	// Exact legacy already-registered output is currently review-role, not an
	// input; valid reconciliation must adopt it without changing its identity.
	registered, err := s.AddAsset(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if role, e := s.CatalogAsset(ctx, a.ID); e != nil || role.Role != "review" {
		t.Fatalf("unsettled output: %+v %v", role, e)
	}
	done, err := s.ReconcileFullRender(ctx, review, cp, registered, result)
	if err != nil || done.State != Succeeded {
		t.Fatalf("valid reconcile: %+v %v", done, err)
	}
	got, err := s.CatalogAsset(ctx, a.ID)
	if err != nil || got.Role != "render" || !gcSameAsset(got.Asset, registered) {
		t.Fatalf("output replaced: %+v %v", got, err)
	}
	if _, err = s.ReconcileFullRender(ctx, review, cp, registered, result); !errors.Is(err, ErrConflict) {
		t.Fatalf("terminal replay accepted: %v", err)
	}
	atomicRoleCheckpointUnchanged(t, s, cp)
}

func TestP0AtomicProxyRoleFences(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	source := atomicRoleProducer(t, s)
	j, pin := atomicRoleProxyClaim(t, s, source, "atomic-role-proxy")
	receipt, a, result := proxyStageProof(t, j, source)
	atomicRoleChange(t, s, source, "media_proxy", Succeeded, false, "proxy")
	if err := s.PrepareProxyStage(ctx, j.ID, j.LeaseToken, pin); !errors.Is(err, ErrConflict) {
		t.Fatalf("proxy source prepared: %v", err)
	}
	if _, _, err := s.ProxyStage(ctx, j.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stage written: %v", err)
	}
	atomicRoleChange(t, s, source, "media_export", Succeeded, false, "render")
	if err := s.PrepareProxyStage(ctx, j.ID, j.LeaseToken, pin); err != nil {
		t.Fatal(err)
	}
	atomicRoleChange(t, s, source, "multitrack_preview", Succeeded, false, "preview")
	if err := s.BeginProxyStage(ctx, j.ID, j.LeaseToken, pin); !errors.Is(err, ErrConflict) {
		t.Fatalf("preview source authorized: %v", err)
	}
	atomicRoleChange(t, s, source, "media_download", Succeeded, false, "source")
	if err := s.BeginProxyStage(ctx, j.ID, j.LeaseToken, pin); err != nil {
		t.Fatal(err)
	}
	atomicRoleChange(t, s, source, "media_export", Succeeded, true, "review")
	if err := s.SealProxyStage(ctx, j.ID, j.LeaseToken, pin, receipt); !errors.Is(err, ErrConflict) {
		t.Fatalf("canceled producer sealed: %v", err)
	}
	if _, r, err := s.ProxyStage(ctx, j.ID); err != nil || len(r) != 0 {
		t.Fatalf("invalid receipt written: %s %v", r, err)
	}
	atomicRoleChange(t, s, source, "media_export", Succeeded, false, "render")
	if err := s.SealProxyStage(ctx, j.ID, j.LeaseToken, pin, receipt); err != nil {
		t.Fatal(err)
	}
	// Legacy interrupted registration is not a source. Preserve exact row
	// identity when recovery eventually accepts the sealed receipt.
	registered, err := s.AddAssetForJob(ctx, j.ID, j.LeaseToken, a)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(result, &fields); err != nil {
		t.Fatal(err)
	}
	fields["asset"], _ = json.Marshal(registered)
	result, _ = json.Marshal(fields)
	if err = s.Finish(ctx, j.ID, j.LeaseToken, NeedsReview, nil, "interrupted"); err != nil {
		t.Fatal(err)
	}
	snapshot, err := s.Get(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	atomicRoleChange(t, s, source, "media_export", NeedsReview, false, "review")
	if _, err = s.ReconcileProxyStage(ctx, snapshot, pin, receipt, registered, result); !errors.Is(err, ErrConflict) {
		t.Fatalf("unsettled source reconciled: %v", err)
	}
	if got, e := s.CatalogAsset(ctx, a.ID); e != nil || got.Role != "review" || !gcSameAsset(got.Asset, registered) {
		t.Fatalf("review output changed: %+v %v", got, e)
	}
	got, err := s.Get(ctx, j.ID)
	if err != nil || !renderSnapshotEqual(got, snapshot) {
		t.Fatalf("snapshot changed: %+v %v", got, err)
	}
	atomicRoleChange(t, s, source, "media_export", Succeeded, false, "render")
	done, err := s.ReconcileProxyStage(ctx, snapshot, pin, receipt, registered, result)
	if err != nil || done.State != Succeeded {
		t.Fatalf("valid sealed recovery: %+v %v", done, err)
	}
	if got, e := s.CatalogAsset(ctx, a.ID); e != nil || got.Role != "proxy" || !gcSameAsset(got.Asset, registered) {
		t.Fatalf("proxy output changed: %+v %v", got, e)
	}
	if _, err = s.ReconcileProxyStage(ctx, snapshot, pin, receipt, registered, result); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale sealed replay: %v", err)
	}
	// Stage-less legacy space waits still require eligible current sources.
	j, pin = atomicRoleProxyClaim(t, s, source, "legacy-wait")
	if err = s.Finish(ctx, j.ID, j.LeaseToken, WaitingSpace, nil, "legacy wait"); err != nil {
		t.Fatal(err)
	}
	snapshot, err = s.Get(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	atomicRoleChange(t, s, source, "media_proxy", Succeeded, false, "proxy")
	if _, err = s.ResumeProxyFresh(ctx, snapshot, pin); !errors.Is(err, ErrConflict) {
		t.Fatalf("ineligible legacy wait resumed: %v", err)
	}
	if _, _, err = s.ProxyStage(ctx, j.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ineligible authorization persisted: %v", err)
	}
	atomicRoleChange(t, s, source, "media_export", Succeeded, false, "render")
	resumed, err := s.ResumeProxyFresh(ctx, snapshot, pin)
	if err != nil || resumed.State != Queued || resumed.ID != j.ID || resumed.Attempts != j.Attempts {
		t.Fatalf("eligible legacy wait: %+v %v", resumed, err)
	}
	if _, err = s.ResumeProxyFresh(ctx, snapshot, pin); !errors.Is(err, ErrConflict) {
		t.Fatalf("legacy replay: %v", err)
	}
}

func TestP0AtomicProxyOrdinaryPublicationSourceHelper(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	source := atomicRoleProducer(t, s)
	j, pin := atomicRoleProxyClaim(t, s, source, "ordinary-publication")
	check := func(want error) {
		t.Helper()
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		current, err := lockRunning(ctx, tx, j.ID, j.LeaseToken)
		if err != nil {
			t.Fatal(err)
		}
		if err = checkProxyPublicationSourceTx(ctx, tx, current); !errors.Is(err, want) {
			t.Fatalf("publication source: got %v want %v", err, want)
		}
	}
	check(nil) // valid legacy stage-less input
	atomicRoleChange(t, s, source, "media_proxy", Succeeded, false, "proxy")
	check(ErrConflict)
	atomicRoleChange(t, s, source, "media_export", Succeeded, false, "render")
	if err := s.PrepareProxyStage(ctx, j.ID, j.LeaseToken, pin); err != nil {
		t.Fatal(err)
	}
	check(nil) // cache hit needs prepared stage, not an output receipt
	atomicRoleChange(t, s, source, "multitrack_preview", Succeeded, false, "preview")
	check(ErrConflict)
	atomicRoleChange(t, s, source, "media_export", Succeeded, false, "render")
	if err := s.BeginProxyStage(ctx, j.ID, j.LeaseToken, pin); err != nil {
		t.Fatal(err)
	}
	check(ErrConflict) // unsealed encoder cannot publish success
	receipt, _, _ := proxyStageProof(t, j, source)
	if err := s.SealProxyStage(ctx, j.ID, j.LeaseToken, pin, receipt); err != nil {
		t.Fatal(err)
	}
	check(nil)
	if _, err := s.db.ExecContext(ctx, "UPDATE assets SET created_ms=created_ms+1 WHERE id=?", source.ID); err != nil {
		t.Fatal(err)
	}
	check(ErrConflict) // exact pin, not role-only identity
}
