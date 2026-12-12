package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func fullRenderClaim(t *testing.T, s *Store, key string) Job {
	t.Helper()
	ctx := context.Background()
	project, err := s.CreateProject(ctx, "immutable full render fixture", json.RawMessage(`{"kind":"multitrack-v3"}`))
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{"project_id": project.ID, "project_revision": project.Revision, "name": project.Name, "source_pins": []any{}})
	if err != nil {
		t.Fatal(err)
	}
	created, fresh, err := s.Create(ctx, Request{
		Kind: "multitrack_full_export", Key: key,
		Payload: payload,
	})
	if err != nil || !fresh {
		t.Fatalf("create full render: %+v %t %v", created, fresh, err)
	}
	claimed, err := s.Claim(ctx, time.Minute)
	if err != nil || claimed.ID != created.ID || claimed.Kind != "multitrack_full_export" {
		t.Fatalf("claim full render: %+v %v", claimed, err)
	}
	return claimed
}

func fullRenderInitial(t *testing.T, s *Store, j Job, sections int) RenderCheckpoint {
	t.Helper()
	id, err := s.DataID(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return RenderCheckpoint{
		Version: RenderCheckpointVersion, DataID: id, JobID: j.ID,
		PlanSHA256: "1111111111111111111111111111111111111111111111111111111111111111",
		PinsSHA256: "2222222222222222222222222222222222222222222222222222222222222222",
		StartMS:    0, EndMS: 2000, SectionCount: sections,
	}
}

func fullRenderStart(t *testing.T, s *Store, j Job, sections int) RenderCheckpoint {
	t.Helper()
	cp, err := s.InitRenderCheckpoint(context.Background(), j, fullRenderInitial(t, s, j, sections))
	if err != nil {
		t.Fatalf("init checkpoint: %+v %v", cp, err)
	}
	return cp
}

func fullRenderReceipt(j Job, index int, start, end int64, body string, extension string) RenderSectionReceipt {
	sum := sha256.Sum256([]byte(body))
	filename := RenderSectionFilename(index, j.LeaseToken, extension)
	return RenderSectionReceipt{Index: index, StartMS: start, EndMS: end, Bytes: int64(len(body)), SHA256: hex.EncodeToString(sum[:]), Filename: filename}
}

func fullRenderAppend(t *testing.T, s *Store, j Job, cp RenderCheckpoint, index int, start, end int64) RenderCheckpoint {
	t.Helper()
	next, err := s.AppendRenderSection(context.Background(), j, cp, fullRenderReceipt(j, index, start, end, "section-"+string(rune('a'+index)), "mp4"))
	if err != nil {
		t.Fatalf("append section %d: %+v %v", index, next, err)
	}
	return next
}

func fullRenderFinish(t *testing.T, s *Store, j Job, state State) Job {
	t.Helper()
	if err := s.Finish(context.Background(), j.ID, j.LeaseToken, state, nil, "synthetic full render interruption"); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(context.Background(), j.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func fullRenderFinalProof(t *testing.T, j Job) RenderFinalProof {
	t.Helper()
	report := json.RawMessage(`{"output":{"width":1280,"height":720},"duration_ms":2000}`)
	sum := sha256.Sum256(report)
	return RenderFinalProof{
		Filename: RenderFinalFilename(j.LeaseToken), OutputFilename: j.ID + ".mp4",
		Bytes: 4096, SHA256: "3333333333333333333333333333333333333333333333333333333333333333",
		ReportSHA256: hex.EncodeToString(sum[:]), Report: report,
	}
}

func TestRenderCheckpointAppendCASAndRestartAcrossStores(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "render.sqlite")
	a, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	j := fullRenderClaim(t, a, "render-checkpoint-two-stores")
	initial := fullRenderInitial(t, a, j, 2)
	cp, err := a.InitRenderCheckpoint(ctx, j, initial)
	if err != nil || cp.Revision != 1 || len(cp.Sections) != 0 {
		t.Fatalf("initial checkpoint %+v %v", cp, err)
	}
	// Idempotent initialization returns existing progress and cannot reset it.
	first := fullRenderReceipt(j, 0, 0, 1000, "first-section", "mp4")
	cp, err = a.AppendRenderSection(ctx, j, cp, first)
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := b.InitRenderCheckpoint(ctx, j, initial)
	if err != nil || replayed.Revision != cp.Revision || len(replayed.Sections) != 1 || replayed.Sections[0] != first {
		t.Fatalf("idempotent init replaced checkpoint %+v %v", replayed, err)
	}
	// Two independent Store handles race from the same exact revision. Only
	// one append may commit; the other must observe the stale CAS.
	second := fullRenderReceipt(j, 1, 1000, 2000, "second-section", "mkv")
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, store := range []*Store{a, b} {
		wg.Add(1)
		go func(store *Store) {
			defer wg.Done()
			_, e := store.AppendRenderSection(ctx, j, cp, second)
			results <- e
		}(store)
	}
	wg.Wait()
	close(results)
	success, conflict := 0, 0
	for e := range results {
		switch {
		case e == nil:
			success++
		case errors.Is(e, ErrConflict):
			conflict++
		default:
			t.Fatalf("unexpected competing append error: %v", e)
		}
	}
	if success != 1 || conflict != 1 {
		t.Fatalf("append CAS outcomes success=%d conflict=%d", success, conflict)
	}
	got, err := b.GetRenderCheckpoint(ctx, j.ID)
	if err != nil || got.Revision != 3 || len(got.Sections) != 2 || got.Sections[0] != first || got.Sections[1] != second {
		t.Fatalf("durable contiguous receipts %+v %v", got, err)
	}
	if err = a.Close(); err != nil {
		t.Fatal(err)
	}
	if err = b.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	afterRestart, err := reopened.GetRenderCheckpoint(ctx, j.ID)
	if err != nil || afterRestart.Revision != got.Revision || len(afterRestart.Sections) != 2 {
		t.Fatalf("restart lost receipts %+v %v", afterRestart, err)
	}
}

func TestRenderCheckpointRejectsGapsOverlapStaleAndMalformedReceipts(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	j := fullRenderClaim(t, s, "render-checkpoint-validation")
	cp := fullRenderStart(t, s, j, 2)
	for name, receipt := range map[string]RenderSectionReceipt{
		"gap":         fullRenderReceipt(j, 0, 1, 1000, "gap", "mp4"),
		"wrong idx":   fullRenderReceipt(j, 1, 0, 1000, "wrong index", "mp4"),
		"bad name":    {Index: 0, StartMS: 0, EndMS: 1000, Bytes: 2, SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Filename: "../section.mp4"},
		"bad hash":    {Index: 0, StartMS: 0, EndMS: 1000, Bytes: 2, SHA256: "bad", Filename: RenderSectionFilename(0, j.LeaseToken, "mp4")},
		"wrong lease": fullRenderReceipt(Job{LeaseToken: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}, 0, 0, 1000, "wrong lease", "mp4"),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := s.AppendRenderSection(ctx, j, cp, receipt); !errors.Is(err, ErrConflict) {
				t.Fatalf("unsafe receipt accepted: %+v %v", receipt, err)
			}
		})
	}
	cp = fullRenderAppend(t, s, j, cp, 0, 0, 1000)
	stale := cp
	stale.Revision--
	if _, err := s.AppendRenderSection(ctx, j, stale, fullRenderReceipt(j, 1, 1000, 2000, "stale", "mp4")); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale checkpoint revision accepted: %v", err)
	}
	if _, err := s.AppendRenderSection(ctx, j, cp, fullRenderReceipt(j, 1, 999, 2000, "overlap", "mp4")); !errors.Is(err, ErrConflict) {
		t.Fatalf("overlap accepted: %v", err)
	}
	if _, err := s.AppendRenderSection(ctx, j, cp, fullRenderReceipt(j, 1, 1000, 2000, "valid", "mp4")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendRenderSection(ctx, j, cp, fullRenderReceipt(j, 1, 1000, 2000, "duplicate", "mp4")); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate append accepted: %v", err)
	}
}

func TestRenderCheckpointStaleLeaseCannotAppendButExplicitResumeCan(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "render-restart.sqlite")
	a, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	j := fullRenderClaim(t, a, "render-checkpoint-recover")
	cp := fullRenderStart(t, a, j, 2)
	cp = fullRenderAppend(t, a, j, cp, 0, 0, 1000)
	if _, err = a.db.ExecContext(ctx, "UPDATE jobs SET lease_until_ms=0 WHERE id=?", j.ID); err != nil {
		t.Fatal(err)
	}
	if n, e := a.RecoverExpired(ctx); e != nil || n != 1 {
		t.Fatalf("recover expired: %d %v", n, e)
	}
	review, err := a.Get(ctx, j.ID)
	if err != nil || review.State != NeedsReview || review.LeaseToken != "" {
		t.Fatalf("review snapshot %+v %v", review, err)
	}
	if _, err = a.Requeue(ctx, j.ID, NeedsReview); !errors.Is(err, ErrConflict) {
		t.Fatalf("generic requeue bypassed render checkpoint: %v", err)
	}
	if _, err = a.AppendRenderSection(ctx, j, cp, fullRenderReceipt(j, 1, 1000, 2000, "stale lease", "mp4")); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expired lease appended: %v", err)
	}
	staleReview := review
	if _, err = a.db.ExecContext(ctx, "UPDATE jobs SET updated_ms=updated_ms+1 WHERE id=?", j.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = a.ResumeRenderCheckpoint(ctx, staleReview, cp, cp.PlanSHA256, cp.PinsSHA256, false, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale job snapshot resumed: %v", err)
	}
	review, err = a.Get(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = a.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	durable, err := b.GetRenderCheckpoint(ctx, j.ID)
	if err != nil || durable.Revision != cp.Revision || len(durable.Sections) != 1 {
		t.Fatalf("restart checkpoint %+v %v", durable, err)
	}
	if _, err = b.ResumeRenderCheckpoint(ctx, review, durable, durable.PlanSHA256, durable.PinsSHA256, false, false); err != nil {
		t.Fatalf("explicit checkpoint resume: %v", err)
	}
	resumed, err := b.Claim(ctx, time.Minute)
	if err != nil || resumed.ID != j.ID || resumed.LeaseToken == j.LeaseToken || resumed.Attempts != j.Attempts+1 {
		t.Fatalf("new lease %+v %v", resumed, err)
	}
	next := fullRenderReceipt(resumed, 1, 1000, 2000, "new owner section", "mkv")
	if _, err = b.AppendRenderSection(ctx, resumed, durable, next); err != nil {
		t.Fatalf("new lease could not continue: %v", err)
	}
}

func TestRenderCheckpointCancellationRequiresExplicitResume(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	j := fullRenderClaim(t, s, "render-checkpoint-cancel")
	cp := fullRenderStart(t, s, j, 2)
	cp = fullRenderAppend(t, s, j, cp, 0, 0, 1000)
	if _, err := s.Cancel(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendRenderSection(ctx, j, cp, fullRenderReceipt(j, 1, 1000, 2000, "after cancel", "mp4")); !errors.Is(err, ErrCancelRequested) {
		t.Fatalf("canceled lease appended: %v", err)
	}
	canceled := fullRenderFinish(t, s, j, Canceled)
	if _, err := s.ResumeRenderCheckpoint(ctx, canceled, cp, cp.PlanSHA256, cp.PinsSHA256, false, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("canceled job resumed without explicit opt-in: %v", err)
	}
	if _, err := s.ResumeRenderCheckpoint(ctx, canceled, cp, cp.PlanSHA256, cp.PinsSHA256, false, true); err != nil {
		t.Fatalf("explicit canceled resume: %v", err)
	}
	queued, err := s.Get(ctx, j.ID)
	if err != nil || queued.State != Queued || queued.CancelRequested {
		t.Fatalf("cancel flag not explicitly cleared %+v %v", queued, err)
	}
}

func TestRenderCheckpointFreshResumeRequiresExplicitEmptyProof(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	j := fullRenderClaim(t, s, "render-checkpoint-fresh")
	identity := fullRenderInitial(t, s, j, 2)
	waiting := fullRenderFinish(t, s, j, WaitingSpace)
	if _, err := s.ResumeRenderCheckpoint(ctx, waiting, identity, identity.PlanSHA256, identity.PinsSHA256, false, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("fresh resume without proof accepted: %v", err)
	}
	if _, err := s.ResumeRenderCheckpoint(ctx, waiting, identity, identity.PlanSHA256, identity.PinsSHA256, true, false); err != nil {
		t.Fatalf("explicit empty workspace resume: %v", err)
	}
	cp, err := s.GetRenderCheckpoint(ctx, j.ID)
	if err != nil || cp.Revision != 1 || len(cp.Sections) != 0 {
		t.Fatalf("fresh checkpoint not created atomically %+v %v", cp, err)
	}
}

func TestRenderCheckpointFinalProofReconcileAndConflicts(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	j := fullRenderClaim(t, s, "render-checkpoint-final")
	cp := fullRenderStart(t, s, j, 2)
	cp = fullRenderAppend(t, s, j, cp, 0, 0, 1000)
	cp = fullRenderAppend(t, s, j, cp, 1, 1000, 2000)
	proof := fullRenderFinalProof(t, j)
	badProof := proof
	badProof.ReportSHA256 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if _, err := s.SaveRenderFinalProof(ctx, j, cp, badProof); !errors.Is(err, ErrConflict) {
		t.Fatalf("incorrect final report digest accepted: %v", err)
	}
	final, err := s.SaveRenderFinalProof(ctx, j, cp, proof)
	if err != nil || final.Final == nil || final.Revision != cp.Revision+1 {
		t.Fatalf("final proof %+v %v", final, err)
	}
	if _, err = s.ResumeRenderCheckpoint(ctx, fullRenderFinish(t, s, j, NeedsReview), final, final.PlanSHA256, final.PinsSHA256, false, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("final output proof was treated as rerenderable: %v", err)
	}
	review, err := s.Get(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Requeue(ctx, j.ID, NeedsReview); !errors.Is(err, ErrConflict) {
		t.Fatalf("generic requeue bypassed final proof: %v", err)
	}
	asset := Asset{ID: j.ID, Name: "Full timeline.mp4", Filename: j.ID + ".mp4", Bytes: proof.Bytes, SHA256: proof.SHA256}
	result, err := json.Marshal(map[string]any{"asset": asset, "quality": json.RawMessage(proof.Report)})
	if err != nil {
		t.Fatal(err)
	}
	// A report mismatch must not create the registration or complete the job.
	bad := json.RawMessage(`{"asset":{},"quality":{"different":true}}`)
	if _, err = s.ReconcileFullRender(ctx, review, final, asset, bad); !errors.Is(err, ErrConflict) {
		t.Fatalf("mismatched report reconciled: %v", err)
	}
	if _, err = s.Asset(ctx, j.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("failed reconciliation inserted asset: %v", err)
	}
	completed, err := s.ReconcileFullRender(ctx, review, final, asset, result)
	if err != nil || completed.State != Succeeded || completed.Progress != 100 || len(completed.Result) == 0 {
		t.Fatalf("reconcile final output %+v %v", completed, err)
	}
	registered, err := s.Asset(ctx, j.ID)
	if err != nil || registered.Filename != asset.Filename || registered.SHA256 != proof.SHA256 || registered.Bytes != proof.Bytes || registered.CreatedAt.IsZero() {
		t.Fatalf("reconciled asset %+v %v", registered, err)
	}
	var finalResult map[string]json.RawMessage
	if json.Unmarshal(completed.Result, &finalResult) != nil || len(finalResult["asset"]) == 0 {
		t.Fatal("reconciliation did not persist normalized asset result")
	}
	if _, err = s.ReconcileFullRender(ctx, review, final, asset, result); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale review snapshot reconciled twice: %v", err)
	}
	stored, err := s.GetRenderCheckpoint(ctx, j.ID)
	if err != nil || stored.Final == nil || stored.Final.SHA256 != proof.SHA256 {
		t.Fatalf("final proof not durable %+v %v", stored, err)
	}
}

func TestRenderCheckpointReconcileNeverOverwritesConflictingAsset(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	j := fullRenderClaim(t, s, "render-checkpoint-conflicting-asset")
	cp := fullRenderStart(t, s, j, 1)
	cp = fullRenderAppend(t, s, j, cp, 0, 0, 2000)
	proof := fullRenderFinalProof(t, j)
	final, err := s.SaveRenderFinalProof(ctx, j, cp, proof)
	if err != nil {
		t.Fatal(err)
	}
	conflicting := Asset{ID: j.ID, Name: "some other file", Filename: j.ID + ".mp4", Bytes: 17, SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	if _, err = s.AddAsset(ctx, conflicting); err != nil {
		t.Fatal(err)
	}
	review := fullRenderFinish(t, s, j, NeedsReview)
	desired := Asset{ID: j.ID, Name: "Full timeline.mp4", Filename: j.ID + ".mp4", Bytes: proof.Bytes, SHA256: proof.SHA256}
	result, err := json.Marshal(map[string]any{"asset": desired, "quality": json.RawMessage(proof.Report)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.ReconcileFullRender(ctx, review, final, desired, result); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflicting registered asset overwritten: %v", err)
	}
	after, err := s.Asset(ctx, j.ID)
	if err != nil || after.Name != conflicting.Name || after.Bytes != conflicting.Bytes || after.SHA256 != conflicting.SHA256 {
		t.Fatalf("conflicting asset changed: %+v %v", after, err)
	}
	latest, err := s.Get(ctx, j.ID)
	if err != nil || latest.State != NeedsReview || len(latest.Result) != 0 {
		t.Fatalf("conflicting reconciliation changed job: %+v %v", latest, err)
	}
}

func TestRenderCheckpointDoesNotResumeRegisteredOrResultBearingJob(t *testing.T) {
	for _, mode := range []string{"asset", "result", "plan", "pins"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			s := testStore(t)
			j := fullRenderClaim(t, s, "render-checkpoint-protected-"+mode)
			cp := fullRenderStart(t, s, j, 2)
			cp = fullRenderAppend(t, s, j, cp, 0, 0, 1000)
			if mode == "asset" {
				// Model a legacy pre-atomic registration. New full-render
				// workers are forbidden to register a standalone asset.
				if _, err := s.AddAsset(ctx, Asset{ID: j.ID, Name: "output", Filename: j.ID + ".mp4", Bytes: 10, SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}); err != nil {
					t.Fatal(err)
				}
			}
			result := json.RawMessage(nil)
			if mode == "result" {
				result = json.RawMessage(`{"partial":true}`)
			}
			review := fullRenderFinish(t, s, j, NeedsReview)
			if len(result) != 0 {
				// Set a result after the terminal transition to model an
				// ambiguous durable effect; resume must reject it.
				if _, err := s.db.ExecContext(ctx, "UPDATE jobs SET result=? WHERE id=?", string(result), j.ID); err != nil {
					t.Fatal(err)
				}
				review, _ = s.Get(ctx, j.ID)
			}
			plan, pins := cp.PlanSHA256, cp.PinsSHA256
			if mode == "plan" {
				plan = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			}
			if mode == "pins" {
				pins = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
			}
			if _, err := s.ResumeRenderCheckpoint(ctx, review, cp, plan, pins, false, false); !errors.Is(err, ErrConflict) {
				t.Fatalf("unsafe resume accepted: %v", err)
			}
			latest, err := s.Get(ctx, j.ID)
			if err != nil || latest.State != NeedsReview {
				t.Fatalf("failed resume changed job %+v %v", latest, err)
			}
		})
	}
}

func TestRenderCheckpointRejectsCorruptOrUnknownStoredData(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	j := fullRenderClaim(t, s, "render-checkpoint-corrupt")
	cp := fullRenderStart(t, s, j, 2)
	if _, err := s.db.ExecContext(ctx, "UPDATE settings SET value=? WHERE key=?", `{"version":1,"revision":1,"revision":2}`, renderCheckpointKey(j.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetRenderCheckpoint(ctx, j.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate checkpoint fields accepted: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE settings SET value=? WHERE key=?", `{"version":1,"revision":1,"data_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","job_id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","plan_sha256":"1111111111111111111111111111111111111111111111111111111111111111","pins_sha256":"2222222222222222222222222222222222222222222222222222222222222222","start_ms":0,"end_ms":2000,"section_count":2,"sections":[],"future_field":true}`, renderCheckpointKey(j.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetRenderCheckpoint(ctx, j.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("unknown checkpoint field accepted: %v", err)
	}
	_ = cp
}

func TestRenderCheckpointChatProvenanceIsImmutableAndRequiredForCommit(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	p, err := s.CreateProject(ctx, "chat fixture", json.RawMessage(`{"kind":"multitrack-v3"}`))
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{"project_id": p.ID, "project_revision": p.Revision, "name": p.Name, "source_pins": []any{}, "chat": map[string]any{"channel": "fixture"}})
	if err != nil {
		t.Fatal(err)
	}
	created, _, err := s.Create(ctx, Request{Kind: "multitrack_full_export", Key: "chat-proof", Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	j, err := s.Claim(ctx, time.Minute)
	if err != nil || j.ID != created.ID {
		t.Fatalf("claim %s %v", j.ID, err)
	}
	initial := fullRenderInitial(t, s, j, 1)
	if _, err = s.InitRenderCheckpoint(ctx, j, initial); !errors.Is(err, ErrInvalid) {
		t.Fatalf("chat checkpoint without snapshot accepted: %v", err)
	}
	initial.ChatSnapshotSHA256 = strings.Repeat("a", 64)
	initial.RendererProfile = strings.Repeat("b", 64) + ":" + strings.Repeat("c", 64)
	cp, err := s.InitRenderCheckpoint(ctx, j, initial)
	if err != nil {
		t.Fatal(err)
	}
	changed := initial
	changed.ChatSnapshotSHA256 = strings.Repeat("d", 64)
	if _, err = s.InitRenderCheckpoint(ctx, j, changed); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed snapshot accepted: %v", err)
	}
	cp = fullRenderAppend(t, s, j, cp, 0, 0, 2000)
	proof := fullRenderFinalProof(t, j)
	// Model the canonical bytes of a pre-provenance partial checkpoint.
	// The next live lease can bind the proven identity without changing receipts.
	legacy := cp
	legacy.ChatSnapshotSHA256, legacy.RendererProfile = "", ""
	legacyRaw, err := encodeRenderCheckpoint(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE settings SET value=? WHERE key=?", string(legacyRaw), renderCheckpointKey(j.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err = s.SaveRenderFinalProof(ctx, j, legacy, proof); !errors.Is(err, ErrConflict) {
		t.Fatalf("legacy partial published without provenance: %v", err)
	}
	changedPlan := initial
	changedPlan.PlanSHA256 = strings.Repeat("f", 64)
	if _, err = s.InitRenderCheckpoint(ctx, j, changedPlan); !errors.Is(err, ErrConflict) {
		t.Fatalf("legacy partial rebound to different plan: %v", err)
	}
	cp, err = s.InitRenderCheckpoint(ctx, j, initial)
	if err != nil || cp.Revision != legacy.Revision+1 || len(cp.Sections) != 1 || cp.Sections[0] != legacy.Sections[0] {
		t.Fatalf("legacy partial upgrade lost receipts: %+v %v", cp, err)
	}
	cp, err = s.SaveRenderFinalProof(ctx, j, cp, proof)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := s.GetRenderCheckpoint(ctx, j.ID)
	if err != nil || stored.ChatSnapshotSHA256 != initial.ChatSnapshotSHA256 || stored.RendererProfile != initial.RendererProfile {
		t.Fatalf("lost immutable chat provenance: %v", err)
	}
	asset := Asset{ID: j.ID, Name: "chat fixture.mp4", Filename: j.ID + ".mp4", Bytes: proof.Bytes, SHA256: proof.SHA256}
	fields := map[string]any{"asset": asset, "quality": proof.Report, "coverage_complete": false}
	bad, _ := json.Marshal(fields)
	if err = s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, bad, ""); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Asset(ctx, j.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("invalid commit registered asset: %v", err)
	}
	review, err := s.Get(ctx, j.ID)
	if err != nil || review.State != NeedsReview || len(review.Result) != 0 {
		t.Fatalf("terminal commit without snapshot accepted: %s %v", review.State, err)
	}
	for _, snapshot := range []string{"", strings.Repeat("d", 64)} {
		fields["chat_snapshot_sha256"] = snapshot
		bad, _ = json.Marshal(fields)
		if _, err = s.ReconcileFullRender(ctx, review, cp, asset, bad); !errors.Is(err, ErrConflict) {
			t.Fatalf("bad snapshot reconciled: %v", err)
		}
	}
	fields["chat_snapshot_sha256"] = cp.ChatSnapshotSHA256
	fields["coverage_complete"] = true
	bad, _ = json.Marshal(fields)
	if _, err = s.ReconcileFullRender(ctx, review, cp, asset, bad); !errors.Is(err, ErrConflict) {
		t.Fatalf("false coverage claim reconciled: %v", err)
	}
	fields["coverage_complete"] = false
	good, _ := json.Marshal(fields)
	legacyFinal := cp
	legacyFinal.ChatSnapshotSHA256, legacyFinal.RendererProfile = "", ""
	legacyFinalRaw, err := encodeRenderCheckpoint(legacyFinal)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE settings SET value=? WHERE key=?", string(legacyFinalRaw), renderCheckpointKey(j.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ReconcileFullRender(ctx, review, legacyFinal, asset, good); !errors.Is(err, ErrConflict) {
		t.Fatalf("legacy final accepted unprovable snapshot: %v", err)
	}
	newRaw, err := encodeRenderCheckpoint(cp)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, "UPDATE settings SET value=? WHERE key=?", string(newRaw), renderCheckpointKey(j.ID)); err != nil {
		t.Fatal(err)
	}
	completed, err := s.ReconcileFullRender(ctx, review, cp, asset, good)
	if err != nil || completed.State != Succeeded {
		t.Fatalf("exact proof rejected: %v", err)
	}
}

func TestRenderCheckpointSemanticGraphicsReceipts(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	project, err := s.CreateProject(ctx, "semantic graphics", json.RawMessage(`{"kind":"multitrack-v3"}`))
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]any{"project_id": project.ID, "project_revision": project.Revision, "name": project.Name, "source_pins": []any{}, "chat": map[string]any{"graphics": map[string]any{"version": 1}}})
	created, _, err := s.Create(ctx, Request{Kind: "multitrack_full_export", Key: "semantic-graphics", Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	j, err := s.Claim(ctx, time.Minute)
	if err != nil || j.ID != created.ID {
		t.Fatalf("claim: %s %v", j.ID, err)
	}
	initial := fullRenderInitial(t, s, j, 2)
	initial.ChatSnapshotSHA256 = strings.Repeat("a", 64)
	initial.RendererProfile = strings.Repeat("b", 64) + ":" + strings.Repeat("c", 64)
	initial.ChatPlanVersion = RenderChatSemanticPlanVersion
	initial.ChatWindows = []RenderChatWindowPlan{
		{StartMS: 0, EndMS: 1000, ASSBytes: 100, ASSSHA256: strings.Repeat("d", 64), PlacementBytes: 80, PlacementSHA256: strings.Repeat("e", 64), Placements: 2, Frames: 30},
		{StartMS: 1000, EndMS: 2000, ASSBytes: 50, ASSSHA256: strings.Repeat("f", 64)},
	}
	initial.PlanSHA256, err = BindRenderChatWindowPlan(initial.PlanSHA256, initial.ChatWindows)
	if err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*RenderCheckpoint){
		"bad-version":            func(c *RenderCheckpoint) { c.ChatPlanVersion = 3 },
		"missing-window":         func(c *RenderCheckpoint) { c.ChatWindows = c.ChatWindows[:1] },
		"missing-placement-hash": func(c *RenderCheckpoint) { c.ChatWindows[0].PlacementSHA256 = "" },
		"wrong-frame-count":      func(c *RenderCheckpoint) { c.ChatWindows[0].Frames = 31 },
		"gap":                    func(c *RenderCheckpoint) { c.ChatWindows[1].StartMS++ },
		"empty-with-placement":   func(c *RenderCheckpoint) { c.ChatWindows[1].PlacementBytes = 1 },
		"oversized-ass":          func(c *RenderCheckpoint) { c.ChatWindows[0].ASSBytes = (32 << 20) + 1 },
	} {
		t.Run(name, func(t *testing.T) {
			bad := initial
			bad.ChatWindows = append([]RenderChatWindowPlan(nil), initial.ChatWindows...)
			mutate(&bad)
			if _, e := s.InitRenderCheckpoint(ctx, j, bad); e == nil {
				t.Fatal("invalid semantic plan accepted")
			}
		})
	}
	cp, err := s.InitRenderCheckpoint(ctx, j, initial)
	if err != nil {
		t.Fatal(err)
	}
	changed := initial
	changed.ChatWindows = append([]RenderChatWindowPlan(nil), initial.ChatWindows...)
	changed.ChatWindows[0].ASSSHA256 = strings.Repeat("0", 64)
	if _, err = s.InitRenderCheckpoint(ctx, j, changed); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed immutable window accepted: %v", err)
	}
	first := fullRenderReceipt(j, 0, 0, 1000, "rendered first section", "mp4")
	first.ChatWindowSHA256 = cp.ChatWindows[0].Digest()
	first.OverlaySHA256 = strings.Repeat("1", 64)
	first.OverlayBytes = 4096
	for name, mutate := range map[string]func(*RenderSectionReceipt){
		"missing-window":    func(r *RenderSectionReceipt) { r.ChatWindowSHA256 = "" },
		"wrong-window":      func(r *RenderSectionReceipt) { r.ChatWindowSHA256 = cp.ChatWindows[1].Digest() },
		"no-overlay":        func(r *RenderSectionReceipt) { r.OverlaySHA256 = ""; r.OverlayBytes = 0 },
		"oversized-overlay": func(r *RenderSectionReceipt) { r.OverlayBytes = (32 << 20) + 1 },
	} {
		t.Run(name, func(t *testing.T) {
			bad := first
			mutate(&bad)
			if _, e := s.AppendRenderSection(ctx, j, cp, bad); !errors.Is(e, ErrConflict) {
				t.Fatalf("unsafe receipt accepted: %v", e)
			}
		})
	}
	cp, err = s.AppendRenderSection(ctx, j, cp, first)
	if err != nil {
		t.Fatal(err)
	}
	second := fullRenderReceipt(j, 1, 1000, 2000, "rendered second section", "mp4")
	second.ChatWindowSHA256 = cp.ChatWindows[1].Digest()
	badSecond := second
	badSecond.OverlayBytes = first.OverlayBytes
	badSecond.OverlaySHA256 = first.OverlaySHA256
	if _, err = s.AppendRenderSection(ctx, j, cp, badSecond); !errors.Is(err, ErrConflict) {
		t.Fatalf("overlay falsely claimed for empty window: %v", err)
	}
	// Simulate restart/reclaim at the section boundary without replacing
	// the exact immutable first receipt or semantic plan.
	review := fullRenderFinish(t, s, j, NeedsReview)
	if _, err = s.ResumeRenderCheckpoint(ctx, review, cp, cp.PlanSHA256, cp.PinsSHA256, false, false); err != nil {
		t.Fatal(err)
	}
	claim, err := s.Claim(ctx, time.Minute)
	if err != nil || claim.ID != j.ID || claim.LeaseToken == j.LeaseToken {
		t.Fatalf("reclaim %s %v", claim.ID, err)
	}
	if _, err = s.AppendRenderSection(ctx, j, cp, second); !errors.Is(err, ErrLeaseLost) && !errors.Is(err, ErrConflict) {
		t.Fatalf("stale owner committed: %v", err)
	}
	resumed, err := s.InitRenderCheckpoint(ctx, claim, initial)
	if err != nil || len(resumed.Sections) != 1 || resumed.Sections[0] != first {
		t.Fatalf("lost exact first proof: %v", err)
	}
	second.Filename = RenderSectionFilename(1, claim.LeaseToken, "mp4")
	cp, err = s.AppendRenderSection(ctx, claim, resumed, second)
	if err != nil {
		t.Fatal(err)
	}
	proof := fullRenderFinalProof(t, claim)
	cp, err = s.SaveRenderFinalProof(ctx, claim, cp, proof)
	if err != nil {
		t.Fatal(err)
	}
	review = fullRenderFinish(t, s, claim, NeedsReview)
	asset := Asset{ID: j.ID, Name: "semantic graphics.mp4", Filename: j.ID + ".mp4", Bytes: proof.Bytes, SHA256: proof.SHA256}
	fields := map[string]any{"asset": asset, "quality": proof.Report, "chat_snapshot_sha256": cp.ChatSnapshotSHA256, "coverage_complete": false, "full_render": map[string]any{"plan_sha256": cp.PlanSHA256, "section_count": 2}}
	// A semantic result may not masquerade as the old MOV-inclusive digest.
	raw, _ := json.Marshal(fields)
	if _, err = s.ReconcileFullRender(ctx, review, cp, asset, raw); !errors.Is(err, ErrConflict) {
		t.Fatalf("missing plan version accepted: %v", err)
	}
	fields["chat_plan_version"] = 2
	fields["full_render"] = map[string]any{"plan_sha256": strings.Repeat("9", 64), "section_count": 2}
	raw, _ = json.Marshal(fields)
	if _, err = s.ReconcileFullRender(ctx, review, cp, asset, raw); !errors.Is(err, ErrConflict) {
		t.Fatalf("wrong final plan accepted: %v", err)
	}
	fields["full_render"] = map[string]any{"plan_sha256": cp.PlanSHA256, "section_count": 2}
	raw, _ = json.Marshal(fields)
	done, err := s.ReconcileFullRender(ctx, review, cp, asset, raw)
	if err != nil || done.State != Succeeded {
		t.Fatalf("exact semantic proof rejected: %v", err)
	}
}

func TestRenderCheckpointLegacyCanonicalCompatibility(t *testing.T) {
	// Exact historical v1 bytes: adding optional semantic fields must not
	// rewrite old checkpoint data (strict canonical readback depends on it).
	raw := []byte(`{"version":1,"revision":1,"data_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","job_id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","plan_sha256":"1111111111111111111111111111111111111111111111111111111111111111","pins_sha256":"2222222222222222222222222222222222222222222222222222222222222222","start_ms":0,"end_ms":1000,"section_count":1,"sections":[]}`)
	cp, err := decodeRenderCheckpoint(raw)
	if err != nil || cp.ChatPlanVersion != 0 || len(cp.ChatWindows) != 0 {
		t.Fatalf("legacy decode: %v", err)
	}
	got, err := encodeRenderCheckpoint(cp)
	if err != nil || string(got) != string(raw) {
		t.Fatalf("legacy bytes changed: %s %v", got, err)
	}
}
