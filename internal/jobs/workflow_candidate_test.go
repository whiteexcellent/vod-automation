package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func candidateStoreFixture(t *testing.T, s *Store, slug string) (Channel, WorkflowSpec) {
	t.Helper()
	ctx := context.Background()
	ch, err := s.CreateChannel(ctx, "kick", slug)
	if err != nil {
		t.Fatal(err)
	}
	ch, err = s.BindKickObservation(ctx, ch.ID, "9007199254740993", ch.Slug, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Millisecond).Add(789 * time.Nanosecond)
	spec := WorkflowSpec{Channel: ch.Slug, SourceID: "candidate-1", SourceTitle: "Synthetic", Start: start, End: start.Add(time.Hour), URL: "https://media.example.test/candidate.mp4", Name: "candidate.mp4", StreamBroadcasterID: ch.BroadcasterID}
	return ch, spec
}

func TestWorkflowCandidateDurableCASAndPause(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if s != nil {
			_ = s.Close()
		}
	}()
	ch, spec := candidateStoreFixture(t, s, "candidate")
	if err = s.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	c, created, err := s.EnsureWorkflowCandidate(ctx, ch.ID, ch.BroadcasterID, spec.Start, spec.End)
	if err != nil || !created || c.State != WorkflowCandidateWaiting || c.Revision != 1 || c.WorkflowID != "" {
		t.Fatalf("candidate %+v %t %v", c, created, err)
	}
	if again, fresh, e := s.EnsureWorkflowCandidate(ctx, ch.ID, ch.BroadcasterID, spec.Start, spec.End); e != nil || fresh || again != c {
		t.Fatalf("duplicate %+v %t %v", again, fresh, e)
	}
	if rows, _, e := s.Workflows(ctx, "", 10); e != nil || len(rows) != 0 {
		t.Fatalf("candidate created workflow %+v %v", rows, e)
	}
	if _, e := s.Claim(ctx, time.Minute); !errors.Is(e, ErrNotFound) {
		t.Fatalf("candidate queued work %v", e)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if got, e := s.WorkflowCandidateByInterval(ctx, ch.ID, ch.BroadcasterID, spec.Start, spec.End); e != nil || got != c {
		t.Fatalf("reopen %+v %v", got, e)
	}
	ref := WorkflowCandidateRef{ID: c.ID, Revision: c.Revision}
	if _, e := s.WorkflowCandidateReplay(ctx, ref, spec); !errors.Is(e, ErrNotFound) {
		t.Fatalf("waiting candidate replay %v", e)
	}
	for _, bad := range []WorkflowCandidateRef{{ID: c.ID, Revision: 2}, {ID: strings.Repeat("b", 64), Revision: 1}} {
		if _, _, e := s.CreateWorkflowFromCandidate(ctx, spec, bad); !errors.Is(e, ErrConflict) {
			t.Fatalf("bad CAS %v", e)
		}
	}
	different := spec
	different.Start = different.Start.Add(time.Nanosecond)
	if _, _, e := s.CreateWorkflowFromCandidate(ctx, different, ref); !errors.Is(e, ErrConflict) {
		t.Fatalf("different interval %v", e)
	}
	// A failed source reservation must leave the candidate unchanged.
	raw, _ := json.Marshal(map[string]any{"url": spec.URL, "name": spec.Name})
	blocked, _, err := s.Create(ctx, Request{Kind: "media_download", Key: "existing-candidate-source", Payload: raw})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, e := s.CreateWorkflowFromCandidate(ctx, spec, ref); !errors.Is(e, ErrDuplicateTransfer) {
		t.Fatalf("duplicate source %v", e)
	}
	if got, e := s.WorkflowCandidateByInterval(ctx, ch.ID, ch.BroadcasterID, spec.Start, spec.End); e != nil || got != c {
		t.Fatalf("failed attach changed candidate %+v %v", got, e)
	}
	if _, err = s.Cancel(ctx, blocked.ID); err != nil {
		t.Fatal(err)
	}
	w, fresh, err := s.CreateWorkflowFromCandidate(ctx, spec, ref)
	if err != nil || !fresh || w.ChannelID != ch.ID {
		t.Fatalf("attach %+v %t %v", w, fresh, err)
	}
	if got, e := s.WorkflowCandidateByInterval(ctx, ch.ID, ch.BroadcasterID, spec.Start, spec.End); e != nil || got.Revision != 2 || got.State != WorkflowCandidateAttached || got.WorkflowID != w.ID {
		t.Fatalf("attached %+v %v", got, e)
	}
	if _, e := s.Claim(ctx, time.Minute); !errors.Is(e, ErrNotFound) {
		t.Fatalf("paused attach dispatched %v", e)
	}
	if n, e := s.AdvanceWorkflows(ctx, true); e != nil || n != 0 {
		t.Fatalf("candidate advanced %d %v", n, e)
	}
	if replay, e := s.WorkflowCandidateReplay(ctx, ref, spec); e != nil || replay.ID != w.ID {
		t.Fatalf("replay %+v %v", replay, e)
	}
	if replay, created, e := s.CreateWorkflowFromCandidate(ctx, spec, ref); e != nil || created || replay.ID != w.ID {
		t.Fatalf("transaction replay %+v %t %v", replay, created, e)
	}
	other := spec
	other.SourceID, other.URL = "alias", "https://media.example.test/alias.mp4"
	if _, _, e := s.CreateWorkflowFromCandidate(ctx, other, ref); !errors.Is(e, ErrConflict) {
		t.Fatalf("alias attached %v", e)
	}
	if _, _, e := s.CreateWorkflow(ctx, other); !errors.Is(e, ErrDuplicateTransfer) {
		t.Fatalf("legacy alias attached %v", e)
	}
	if err = s.SetPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
	if _, err = s.SetChannelQueuePaused(ctx, ch.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, e := s.Claim(ctx, time.Minute); !errors.Is(e, ErrNotFound) {
		t.Fatalf("channel-paused attach dispatched %v", e)
	}
	if _, err = s.SetChannelQueuePaused(ctx, ch.ID, false); err != nil {
		t.Fatal(err)
	}
	j, err := s.Claim(ctx, time.Minute)
	if err != nil || j.ID != w.DownloadJobID || j.ChannelID != ch.ID {
		t.Fatalf("claim %+v %v", j, err)
	}
}

func TestWorkflowCandidateLegacyAndStrictLocalIdentity(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	ch, spec := candidateStoreFixture(t, s, "legacycandidate")
	// A legacy offset-formatted signed interval must still be the exact
	// same instant. A later signed delivery links that historical receipt.
	offset := time.FixedZone("fixture", 3*60*60)
	legacy := spec
	legacy.Start, legacy.End = spec.Start.In(offset), spec.End.In(offset)
	w, fresh, err := s.CreateWorkflow(ctx, legacy)
	if err != nil || !fresh {
		t.Fatalf("legacy create %+v %t %v", w, fresh, err)
	}
	c, fresh, err := s.EnsureWorkflowCandidate(ctx, ch.ID, ch.BroadcasterID, spec.Start, spec.End)
	if err != nil || !fresh || c.State != WorkflowCandidateAttached || c.WorkflowID != w.ID {
		t.Fatalf("historical link %+v %t %v", c, fresh, err)
	}
	second := spec
	second.Start = spec.End.Add(time.Second)
	second.End = second.Start.Add(time.Minute)
	second.SourceID, second.URL = "second", "https://media.example.test/second.mp4"
	c2, _, err := s.EnsureWorkflowCandidate(ctx, ch.ID, ch.BroadcasterID, second.Start, second.End)
	if err != nil {
		t.Fatal(err)
	}
	w2, fresh, err := s.CreateWorkflow(ctx, second)
	if err != nil || !fresh {
		t.Fatalf("legacy attach %+v %t %v", w2, fresh, err)
	}
	if got, e := s.WorkflowCandidateByInterval(ctx, ch.ID, ch.BroadcasterID, second.Start, second.End); e != nil || got.WorkflowID != w2.ID || got.State != WorkflowCandidateAttached {
		t.Fatalf("legacy link %+v %v", got, e)
	}
	if _, _, e := s.EnsureWorkflowCandidate(ctx, ch.ID, "9007199254740994", second.Start, second.End); !errors.Is(e, ErrConflict) {
		t.Fatalf("foreign identity %v", e)
	}
	// Noncanonical or overlong JSON is never accepted as authority.
	var original string
	if err = s.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key=?", workflowCandidatePrefix+c2.ID).Scan(&original); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{original + " ", strings.Repeat("x", maxWorkflowCandidateBytes+1)} {
		if _, err = s.db.ExecContext(ctx, "UPDATE settings SET value=? WHERE key=?", bad, workflowCandidatePrefix+c2.ID); err != nil {
			t.Fatal(err)
		}
		if _, e := s.WorkflowCandidateByInterval(ctx, ch.ID, ch.BroadcasterID, second.Start, second.End); !errors.Is(e, ErrConflict) {
			t.Fatalf("invalid persisted candidate %v", e)
		}
		if _, _, e := s.CreateWorkflowFromCandidate(ctx, second, WorkflowCandidateRef{ID: c2.ID, Revision: 1}); !errors.Is(e, ErrConflict) {
			t.Fatalf("corrupt candidate replay %v", e)
		}
	}
	// Model the data identity change of a portable restore. Even an old
	// retained key cannot match the current local database's candidate CAS.
	if _, err = s.db.ExecContext(ctx, "UPDATE settings SET value=? WHERE key='data_id_v1'", strings.Repeat("c", 32)); err != nil {
		t.Fatal(err)
	}
	if _, e := s.WorkflowCandidateReplay(ctx, WorkflowCandidateRef{ID: c.ID, Revision: 1}, legacy); !errors.Is(e, ErrConflict) {
		t.Fatalf("pre-restore candidate revived %v", e)
	}
	if _, e := s.WorkflowCandidateByInterval(ctx, ch.ID, ch.BroadcasterID, spec.Start, spec.End); !errors.Is(e, ErrNotFound) {
		t.Fatalf("old candidate under new identity %v", e)
	}
}

func TestWorkflowCandidateConcurrentAttachOneCommit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ch, spec := candidateStoreFixture(t, s, "concurrentcandidate")
	c, _, err := s.EnsureWorkflowCandidate(ctx, ch.ID, ch.BroadcasterID, spec.Start, spec.End)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	ref := WorkflowCandidateRef{ID: c.ID, Revision: 1}
	other := spec
	other.SourceID, other.URL = "other", "https://media.example.test/other.mp4"
	type result struct {
		w       Workflow
		created bool
		err     error
	}
	ready := make(chan struct{})
	results := make(chan result, 2)
	attach := func(s *Store, p WorkflowSpec) {
		<-ready
		w, fresh, e := s.CreateWorkflowFromCandidate(ctx, p, ref)
		results <- result{w, fresh, e}
	}
	go attach(s, spec)
	go attach(s2, other)
	close(ready)
	a, b := <-results, <-results
	if a.err != nil {
		a, b = b, a
	}
	if a.err != nil || !a.created || !errors.Is(b.err, ErrConflict) || b.created {
		t.Fatalf("concurrent attachment: %+v %+v", a, b)
	}
	if got, e := s.WorkflowCandidateByInterval(ctx, ch.ID, ch.BroadcasterID, spec.Start, spec.End); e != nil || got.WorkflowID != a.w.ID || got.Revision != 2 {
		t.Fatalf("winner %+v %v", got, e)
	}
	if list, _, e := s.Workflows(ctx, "", 10); e != nil || len(list) != 1 || list[0].ID != a.w.ID {
		t.Fatalf("duplicate workflows %+v %v", list, e)
	}
}

func TestWorkflowCandidateCapacityDoesNotEvictExistingAuthority(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s := testStore(t)
	ch, spec := candidateStoreFixture(t, s, "candidate-capacity")
	c, _, err := s.EnsureWorkflowCandidate(ctx, ch.ID, ch.BroadcasterID, spec.Start, spec.End)
	if err != nil {
		t.Fatal(err)
	}
	// Fill the bounded namespace with test-only invalid placeholders. They
	// count toward capacity but are never read or promoted as candidates.
	if _, err = s.db.ExecContext(ctx, `WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<?) INSERT INTO settings(key,value) SELECT ? || printf('%064x',x),'invalid' FROM n`, maxWorkflowCandidates-1, workflowCandidatePrefix); err != nil {
		t.Fatal(err)
	}
	if again, fresh, e := s.EnsureWorkflowCandidate(ctx, ch.ID, ch.BroadcasterID, spec.Start, spec.End); e != nil || fresh || again != c {
		t.Fatalf("capacity blocked exact replay %+v %t %v", again, fresh, e)
	}
	start := spec.End.Add(time.Second)
	if _, fresh, e := s.EnsureWorkflowCandidate(ctx, ch.ID, ch.BroadcasterID, start, start.Add(time.Minute)); e == nil || fresh {
		t.Fatalf("capacity allowed additional candidate %t %v", fresh, e)
	}
	var count int
	if err = s.db.QueryRowContext(ctx, "SELECT count(*) FROM settings WHERE key>=? AND key<?", workflowCandidatePrefix, "workflow_candidate_v1;").Scan(&count); err != nil || count != maxWorkflowCandidates {
		t.Fatalf("capacity changed namespace count %d %v", count, err)
	}
	if got, e := s.WorkflowCandidateByInterval(ctx, ch.ID, ch.BroadcasterID, spec.Start, spec.End); e != nil || got != c {
		t.Fatalf("capacity evicted candidate %+v %v", got, e)
	}
	if list, _, e := s.Workflows(ctx, "", 10); e != nil || len(list) != 0 {
		t.Fatalf("capacity invented workflow %+v %v", list, e)
	}
}
