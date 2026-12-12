package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func workflowArchiveSpec(t *testing.T, s *Store, ch Channel, optIn bool) WorkflowSpec {
	t.Helper()
	ctx := context.Background()
	old, err := s.WorkflowProfile(ctx, ch.Slug)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.SetWorkflowProfile(ctx, ch.Slug, WorkflowProfile{Mode: "archive", Revision: old.Revision, ArchiveCopy: optIn})
	if err != nil {
		t.Fatal(err)
	}
	spec := workflowFixture()
	spec.Channel, spec.AccountID, spec.UploadTitle, spec.MadeForKids = ch.Slug, "", "", nil
	spec.ProfileRevision, spec.ArchiveCopy = p.Revision, p.ArchiveCopy
	return spec
}

func workflowArchiveComplete(t *testing.T, s *Store, w Workflow, corrupt bool) Job {
	t.Helper()
	ctx := context.Background()
	j, err := s.Claim(ctx, time.Minute)
	if err != nil || j.ID != w.DownloadJobID {
		t.Fatalf("claim %+v %v", j, err)
	}
	a, err := s.AddAssetForJob(ctx, j.ID, j.LeaseToken, Asset{ID: j.ID, Name: w.Spec.Name, Filename: j.ID + ".mp4", Bytes: 123, SHA256: strings.Repeat("a", 64)})
	if err != nil {
		t.Fatal(err)
	}
	if corrupt {
		a.SHA256 = strings.Repeat("b", 64)
	}
	result, _ := json.Marshal(map[string]any{"asset": a, "source": map[string]any{"path": "", "durationSeconds": 1, "sizeBytes": 123, "streams": []map[string]string{{"type": "video"}}}, "reencoded": false})
	if err = s.Finish(ctx, j.ID, j.LeaseToken, Succeeded, result, ""); err != nil {
		t.Fatal(err)
	}
	return j
}

func TestWorkflowArchiveFrozenOptInPauseRollbackAndCancellation(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	ch, err := s.CreateChannel(ctx, "kick", "example")
	if err != nil {
		t.Fatal(err)
	}
	spec := workflowArchiveSpec(t, s, ch, true)
	mismatch := spec
	mismatch.ArchiveCopy = false
	if _, _, err = s.CreateWorkflow(ctx, mismatch); !errors.Is(err, ErrConflict) {
		t.Fatalf("omitted opted-in policy: %v", err)
	}
	mismatch = spec
	mismatch.ProfileRevision = 0
	if _, _, err = s.CreateWorkflow(ctx, mismatch); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unpinned opt-in: %v", err)
	}
	w, created, err := s.CreateWorkflow(ctx, spec)
	if err != nil || !created {
		t.Fatalf("create %+v %v %v", w, created, err)
	}
	if n, err := s.AdvanceWorkflowArchives(ctx, true); err != nil || n != 0 {
		t.Fatalf("premature %d %v", n, err)
	}
	// The saved policy may be changed without rewriting any frozen job.
	legacy := workflowArchiveSpec(t, s, ch, false)
	if replay, created, err := s.CreateWorkflow(ctx, spec); err != nil || created || replay.ID != w.ID || !replay.Spec.ArchiveCopy {
		t.Fatalf("replay %+v %v %v", replay, created, err)
	}
	mismatch = spec
	mismatch.SourceID = "stale-new"
	if _, _, err = s.CreateWorkflow(ctx, mismatch); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale new workflow: %v", err)
	}
	j := workflowArchiveComplete(t, s, w, false)
	if n, err := s.AdvanceWorkflowArchives(ctx, false); err != nil || n != 0 {
		t.Fatalf("capability disabled %d %v", n, err)
	}
	if err = s.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	if n, err := s.AdvanceWorkflowArchives(ctx, true); err != nil || n != 0 {
		t.Fatalf("global pause %d %v", n, err)
	}
	if err = s.SetPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
	if _, err = s.SetChannelQueuePaused(ctx, ch.ID, true); err != nil {
		t.Fatal(err)
	}
	if n, err := s.AdvanceWorkflowArchives(ctx, true); err != nil || n != 0 {
		t.Fatalf("channel pause %d %v", n, err)
	}
	if _, err = s.SetChannelQueuePaused(ctx, ch.ID, false); err != nil {
		t.Fatal(err)
	}
	// A fault after insertion but before association must roll back the job
	// and its dependency, not leave an orphan to dispatch on restart.
	if _, err = s.db.ExecContext(ctx, "CREATE TRIGGER workflow_archive_fault BEFORE INSERT ON settings WHEN NEW.key LIKE 'workflow_archive_job_v1:%' BEGIN SELECT RAISE(ABORT,'test link fault'); END"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.AdvanceWorkflowArchives(ctx, true); err == nil || n != 0 {
		t.Fatalf("fault not surfaced %d %v", n, err)
	}
	var children int
	if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM jobs WHERE kind=?", ChannelArchiveKind).Scan(&children); err != nil || children != 0 {
		t.Fatalf("partial transaction %d %v", children, err)
	}
	if _, err = s.db.ExecContext(ctx, "DROP TRIGGER workflow_archive_fault"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.AdvanceWorkflowArchives(ctx, true); err != nil || n != 1 {
		t.Fatalf("advance %d %v", n, err)
	}
	if n, err := s.AdvanceWorkflowArchives(ctx, true); err != nil || n != 0 {
		t.Fatalf("duplicate %d %v", n, err)
	}
	w, err = s.Workflow(ctx, w.ID)
	if err != nil || w.ArchiveState != Queued || w.ArchiveJobID == "" || w.UploadJobID != "" {
		t.Fatalf("workflow child %+v %v", w, err)
	}
	child, err := s.Get(ctx, w.ArchiveJobID)
	if err != nil || child.ChannelID != ch.ID || !sameDependencies(child.DependsOn, []string{j.ID}) {
		t.Fatalf("dependency %+v %v", child, err)
	}
	if owner, err := s.WorkflowByJob(ctx, child.ID); err != nil || owner.ID != w.ID {
		t.Fatalf("child association %+v %v", owner, err)
	}
	if w, err = s.CancelWorkflow(ctx, w.ID); err != nil || w.ArchiveState != Canceled || !w.Canceled {
		t.Fatalf("cancel %+v %v", w, err)
	}
	if _, err = s.Claim(ctx, time.Minute); !errors.Is(err, ErrNotFound) {
		t.Fatalf("canceled archive dispatched: %v", err)
	}
	// Legacy archive-only profile retains its original no-copy behavior.
	legacy.SourceID, legacy.URL = "legacy", "https://media.example.test/legacy.mp4"
	old, _, err := s.CreateWorkflow(ctx, legacy)
	if err != nil {
		t.Fatal(err)
	}
	workflowArchiveComplete(t, s, old, false)
	if n, err := s.AdvanceWorkflowArchives(ctx, true); err != nil || n != 0 {
		t.Fatalf("legacy archive silently enabled %d %v", n, err)
	}
}

func TestWorkflowArchiveRejectsMismatchedProofAndInvalidProfile(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	ch, err := s.CreateChannel(ctx, "kick", "example")
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"off", "private_upload"} {
		if _, err := s.SetWorkflowProfile(ctx, ch.Slug, WorkflowProfile{Mode: mode, ArchiveCopy: true}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid opt-in mode %s: %v", mode, err)
		}
	}
	spec := workflowArchiveSpec(t, s, ch, true)
	w, _, err := s.CreateWorkflow(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	workflowArchiveComplete(t, s, w, true)
	if n, err := s.AdvanceWorkflowArchives(ctx, true); err != nil || n != 1 {
		t.Fatalf("mismatched proof should refresh review state %d %v", n, err)
	}
	if w, err := s.Workflow(ctx, w.ID); err != nil || w.ArchiveJobID != "" || w.Error == "" {
		t.Fatalf("missing review %+v %v", w, err)
	}
}

func TestWorkflowArchiveManualReplayAndReviewCancellation(t *testing.T) {
	for _, cancelBeforeLink := range []bool{true, false} {
		name := "manual-before-advance"
		if cancelBeforeLink {
			name = "manual-after-workflow-cancel"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := testStore(t)
			ch, err := s.CreateChannel(ctx, "kick", "example")
			if err != nil {
				t.Fatal(err)
			}
			spec := workflowArchiveSpec(t, s, ch, true)
			w, _, err := s.CreateWorkflow(ctx, spec)
			if err != nil {
				t.Fatal(err)
			}
			j := workflowArchiveComplete(t, s, w, false)
			if cancelBeforeLink {
				if w, err = s.CancelWorkflow(ctx, w.ID); err != nil || !w.Canceled {
					t.Fatalf("cancel %+v %v", w, err)
				}
			}
			proof, err := s.ChannelArchiveSource(ctx, ch.ID, j.ID)
			if err != nil {
				t.Fatal(err)
			}
			p := ChannelArchivePayload{ChannelID: ch.ID, SourceJobID: j.ID, AssetID: proof.Asset.ID, SourceSHA256: proof.Asset.SHA256, SourceBytes: proof.Asset.Bytes, Name: proof.Asset.Name}
			raw, _ := json.Marshal(p)
			manual, created, err := s.Create(ctx, Request{Kind: ChannelArchiveKind, Key: ChannelArchiveIdempotencyKey(ch.ID, j.ID), ChannelID: ch.ID, DependsOn: []string{j.ID}, Payload: raw})
			if err != nil || !created {
				t.Fatalf("manual job %+v %v %v", manual, created, err)
			}
			want := 1
			if cancelBeforeLink {
				want = 0
			}
			if n, err := s.AdvanceWorkflowArchives(ctx, true); err != nil || n != want {
				t.Fatalf("advance %d expected %d %v", n, want, err)
			}
			var count int
			if err = s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM jobs WHERE kind=?", ChannelArchiveKind).Scan(&count); err != nil || count != 1 {
				t.Fatalf("duplicate physical copy jobs %d %v", count, err)
			}
			linked, err := s.WorkflowByJob(ctx, manual.ID)
			if cancelBeforeLink {
				if !errors.Is(err, ErrNotFound) {
					t.Fatalf("standalone archive linked to canceled workflow %+v %v", linked, err)
				}
				if w, err := s.Workflow(ctx, w.ID); err != nil || w.ArchiveJobID != "" {
					t.Fatalf("standalone archive became a child %+v %v", w, err)
				}
				return
			}
			if err != nil || linked.ID != w.ID || linked.ArchiveJobID != manual.ID {
				t.Fatalf("existing exact manual job not linked %+v %v", linked, err)
			}
			claimed, err := s.Claim(ctx, time.Minute)
			if err != nil || claimed.ID != manual.ID {
				t.Fatalf("claim %+v %v", claimed, err)
			}
			if err = s.Finish(ctx, claimed.ID, claimed.LeaseToken, NeedsReview, nil, "retained partial"); err != nil {
				t.Fatal(err)
			}
			before, err := s.Get(ctx, claimed.ID)
			if err != nil || before.State != NeedsReview {
				t.Fatalf("review %+v %v", before, err)
			}
			if w, err = s.CancelWorkflow(ctx, w.ID); err != nil || !w.Canceled || w.ArchiveState != NeedsReview {
				t.Fatalf("cancel review %+v %v", w, err)
			}
			after, err := s.Get(ctx, claimed.ID)
			if err != nil || !after.CancelRequested || after.State != NeedsReview {
				t.Fatalf("review evidence not preserved %+v %v", after, err)
			}
			if _, err := s.ResumeChannelArchive(ctx, before); !errors.Is(err, ErrConflict) {
				t.Fatalf("stale pre-cancel resume allowed: %v", err)
			}
			if _, err := s.ResumeChannelArchive(ctx, after); !errors.Is(err, ErrConflict) {
				t.Fatalf("canceled review resume allowed: %v", err)
			}
		})
	}
}

func TestRunnerAdvancesWorkflowArchiveWithoutUploadHandler(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	s := testStore(t)
	ch, err := s.CreateChannel(ctx, "kick", "example")
	if err != nil {
		t.Fatal(err)
	}
	w, _, err := s.CreateWorkflow(ctx, workflowArchiveSpec(t, s, ch, true))
	if err != nil {
		t.Fatal(err)
	}
	source := workflowArchiveComplete(t, s, w, false)
	called := 0
	r := Runner{Store: s, Bus: NewBus(), Handlers: map[string]Handler{
		ChannelArchiveKind: func(ctx context.Context, j Job, progress func(int) error) Outcome {
			called++
			if j.ChannelID != ch.ID || !sameDependencies(j.DependsOn, []string{source.ID}) {
				t.Errorf("invalid archive child: %+v", j)
			}
			p, err := ParseChannelArchivePayload(j.Payload)
			if err != nil || p.SourceJobID != source.ID || p.AssetID != source.ID {
				t.Errorf("invalid archive payload: %+v %v", p, err)
			}
			if err = progress(50); err != nil {
				t.Error(err)
			}
			stop()
			return Outcome{State: NeedsReview, Message: "isolated runner fixture"}
		},
	}}
	events, unsubscribe := r.Bus.Subscribe()
	defer unsubscribe()
	r.Run(ctx)
	w, err = s.Workflow(context.Background(), w.ID)
	if err != nil || called != 1 || w.ArchiveState != NeedsReview || w.ArchiveJobID == "" || w.UploadJobID != "" {
		t.Fatalf("runner workflow %+v called=%d err=%v", w, called, err)
	}
	select {
	case event := <-events:
		if event.Type != "refresh" {
			t.Fatalf("archive linkage refresh missing: %+v", event)
		}
	default:
		t.Fatal("archive linkage refresh missing")
	}
}
