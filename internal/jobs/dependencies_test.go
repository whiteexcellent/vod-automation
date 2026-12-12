package jobs

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/jobschema"
)

func createDependencyJob(t *testing.T, s *Store, key string, priority int, dependencies ...string) Job {
	t.Helper()
	r := request(key)
	r.Priority = priority
	r.DependsOn = dependencies
	j, created, err := s.Create(context.Background(), r)
	if err != nil || !created {
		t.Fatalf("create %s: created=%v err=%v", key, created, err)
	}
	return j
}

func finishDependencyJob(t *testing.T, s *Store, expected Job, state State) {
	t.Helper()
	ctx := context.Background()
	j, err := s.Claim(ctx, time.Minute)
	if err != nil || j.ID != expected.ID {
		t.Fatalf("claim: want %s got %s: %v", expected.ID, j.ID, err)
	}
	if err := s.Finish(ctx, j.ID, j.LeaseToken, state, nil, ""); err != nil {
		t.Fatal(err)
	}
}

func TestDependencyGraphRestartAndDispatch(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "dependencies.sqlite")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	root := createDependencyJob(t, s, "root", -1)
	left := createDependencyJob(t, s, "left", 1, root.ID)
	right := createDependencyJob(t, s, "right", 0, root.ID)
	leaf := createDependencyJob(t, s, "leaf", 1, right.ID, left.ID, right.ID)
	unrelated := createDependencyJob(t, s, "unrelated", 0)
	if leaf.State != Queued || leaf.DependencyStatus != DependenciesWaiting || len(leaf.DependsOn) != 2 {
		t.Fatalf("bad new dependency state: %+v", leaf)
	}
	finishDependencyJob(t, s, unrelated, Succeeded)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r := request("leaf")
	r.DependsOn = []string{left.ID, right.ID}
	replayed, fresh, err := s.Create(ctx, r)
	if err != nil || fresh || replayed.ID != leaf.ID || !slices.Equal(replayed.DependsOn, leaf.DependsOn) {
		t.Fatalf("replayed dependency set: %+v %v %v", replayed, fresh, err)
	}
	finishDependencyJob(t, s, root, Succeeded)
	finishDependencyJob(t, s, left, Succeeded)
	waiting, err := s.Get(ctx, leaf.ID)
	if err != nil || waiting.DependencyStatus != DependenciesWaiting {
		t.Fatalf("one of two prerequisites was sufficient: %+v %v", waiting, err)
	}
	finishDependencyJob(t, s, right, Succeeded)
	ready, err := s.Get(ctx, leaf.ID)
	if err != nil || ready.DependencyStatus != DependenciesReady {
		t.Fatalf("leaf not ready: %+v %v", ready, err)
	}
	finishDependencyJob(t, s, leaf, Succeeded)
	if _, err := s.Claim(ctx, time.Minute); !errors.Is(err, ErrNotFound) {
		t.Fatalf("duplicate dispatch: %v", err)
	}
}

func TestDependencyCreateValidationIsAtomic(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	parent := createDependencyJob(t, s, "parent", 0)
	child := createDependencyJob(t, s, "child", 0, parent.ID)
	for _, tc := range []struct {
		name string
		ids  []string
		err  error
	}{
		{"bad-id", []string{"bad"}, ErrInvalid},
		{"missing", []string{parent.ID, strings.Repeat("0", 32)}, ErrNotFound},
		{"oversized", make([]string, MaxJobDependencies+1), ErrInvalid},
		{"parent", []string{parent.ID}, ErrInvalid},
		{"parent", []string{child.ID}, ErrConflict},
		{"child", nil, ErrConflict},
	} {
		r := request(tc.name)
		r.DependsOn = tc.ids
		if _, _, err := s.Create(ctx, r); !errors.Is(err, tc.err) {
			t.Fatalf("create %s: want %v got %v", tc.name, tc.err, err)
		}
	}
	jobs, _, err := s.List(ctx, "", 20)
	if err != nil || len(jobs) != 2 {
		t.Fatalf("invalid create left a partial job: %+v %v", jobs, err)
	}
	var edges int
	if err := s.db.QueryRow("SELECT count(*) FROM job_dependencies").Scan(&edges); err != nil || edges != 1 {
		t.Fatalf("invalid create left partial edges: %d %v", edges, err)
	}
}

func TestDependencyConcurrentCreatePreservesWinningGraph(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "concurrent.sqlite")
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
	first := createDependencyJob(t, a, "first", 0)
	second := createDependencyJob(t, b, "second", 0)
	type response struct {
		job Job
		new bool
		err error
	}
	results := make(chan response, 2)
	var wg sync.WaitGroup
	for i, store := range []*Store{a, b} {
		wg.Add(1)
		go func(store *Store, dep string) {
			defer wg.Done()
			r := request("concurrent")
			r.DependsOn = []string{dep}
			j, created, e := store.Create(ctx, r)
			results <- response{j, created, e}
		}(store, []string{first.ID, second.ID}[i])
	}
	wg.Wait()
	close(results)
	var winner Job
	var conflicts int
	for r := range results {
		if r.err == nil && r.new {
			winner = r.job
		} else if errors.Is(r.err, ErrConflict) {
			conflicts++
		} else {
			t.Fatalf("unexpected create result: %+v", r)
		}
	}
	if winner.ID == "" || conflicts != 1 || len(winner.DependsOn) != 1 {
		t.Fatalf("winner %+v conflicts %d", winner, conflicts)
	}
	got, err := b.Get(ctx, winner.ID)
	if err != nil || !slices.Equal(got.DependsOn, winner.DependsOn) {
		t.Fatalf("winning edges changed: %+v %v", got, err)
	}
}

func TestDependencyTerminalFailureStopsAllUnstartedDescendants(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"failure", "queued-cancel", "running-cancel-late-success", "running-cancel-waiting-space"} {
		t.Run(mode, func(t *testing.T) {
			s := testStore(t)
			root := createDependencyJob(t, s, "root", 1)
			a := createDependencyJob(t, s, "a", 1, root.ID)
			b := createDependencyJob(t, s, "b", 1, root.ID)
			c := createDependencyJob(t, s, "c", 1, a.ID, b.ID)
			other := createDependencyJob(t, s, "other", -1)
			switch mode {
			case "failure":
				finishDependencyJob(t, s, root, Failed)
			case "queued-cancel":
				if _, err := s.Cancel(ctx, root.ID); err != nil {
					t.Fatal(err)
				}
			default:
				j, err := s.Claim(ctx, time.Minute)
				if err != nil || j.ID != root.ID {
					t.Fatalf("claim %+v %v", j, err)
				}
				if _, err := s.Cancel(ctx, j.ID); err != nil {
					t.Fatal(err)
				}
				state := Succeeded
				if mode == "running-cancel-waiting-space" {
					state = WaitingSpace
				}
				if err := s.Finish(ctx, j.ID, j.LeaseToken, state, nil, ""); err != nil {
					t.Fatal(err)
				}
			}
			for _, child := range []Job{a, b, c} {
				j, err := s.Get(ctx, child.ID)
				if err != nil || j.State != Failed || j.Attempts != 0 || j.DependencyStatus != DependenciesBlocked || j.Error != failedDependencyMessage {
					t.Fatalf("dependent was not safely stopped: %+v %v", j, err)
				}
			}
			late := createDependencyJob(t, s, "late", 1, root.ID)
			if late.State != Failed || late.Attempts != 0 || late.DependencyStatus != DependenciesBlocked {
				t.Fatalf("late dependent not blocked: %+v", late)
			}
			finishDependencyJob(t, s, other, Succeeded)
			if _, err := s.Claim(ctx, time.Minute); !errors.Is(err, ErrNotFound) {
				t.Fatalf("blocked dependent was dispatched: %v", err)
			}
		})
	}
}

func TestDependencyReviewWaitsForExplicitReconciliation(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	p := createDependencyJob(t, s, "parent", 0)
	c := createDependencyJob(t, s, "child", 1, p.ID)
	finishDependencyJob(t, s, p, NeedsReview)
	j, err := s.Get(ctx, c.ID)
	if err != nil || j.State != Queued || j.DependencyStatus != DependenciesWaiting {
		t.Fatalf("uncertain prerequisite: %+v %v", j, err)
	}
	if _, err := s.Claim(ctx, time.Minute); !errors.Is(err, ErrNotFound) {
		t.Fatalf("review prerequisite dispatched child: %v", err)
	}
	if _, err := s.Requeue(ctx, p.ID, NeedsReview); err != nil {
		t.Fatal(err)
	}
	finishDependencyJob(t, s, p, Succeeded)
	finishDependencyJob(t, s, c, Succeeded)
}

func TestDependencyFailurePropagationRollsBackParentOnWriteError(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	p := createDependencyJob(t, s, "parent", 1)
	c := createDependencyJob(t, s, "child", 1, p.ID)
	j, err := s.Claim(ctx, time.Minute)
	if err != nil || j.ID != p.ID {
		t.Fatalf("claim %+v %v", j, err)
	}
	// Fail the dependent write deliberately. The parent must retain its
	// running lease rather than commit a terminal state without its cascade.
	if _, err := s.db.Exec(`CREATE TRIGGER fail_dependency_write BEFORE UPDATE OF state ON jobs
		WHEN NEW.state='failed' AND NEW.id='` + c.ID + `'
		BEGIN SELECT RAISE(ABORT,'injected dependency write failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, j.ID, j.LeaseToken, Failed, nil, ""); err == nil {
		t.Fatal("parent completion succeeded despite dependent write failure")
	}
	parent, err := s.Get(ctx, p.ID)
	if err != nil || parent.State != Running || parent.LeaseToken != j.LeaseToken {
		t.Fatalf("parent write was not rolled back: %+v %v", parent, err)
	}
	child, err := s.Get(ctx, c.ID)
	if err != nil || child.State != Queued || child.DependencyStatus != DependenciesWaiting {
		t.Fatalf("child changed despite rollback: %+v %v", child, err)
	}
	if _, err := s.db.Exec("DROP TRIGGER fail_dependency_write"); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(ctx, j.ID, j.LeaseToken, Failed, nil, ""); err != nil {
		t.Fatal(err)
	}
	child, err = s.Get(ctx, c.ID)
	if err != nil || child.State != Failed || child.Attempts != 0 {
		t.Fatalf("retry of fenced completion did not cascade: %+v %v", child, err)
	}
}

func TestDependencySchema4MigrationBackfillsWorkflowAndRollsBackOnError(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy.sqlite")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	spec := workflowFixture()
	channel := queueChannel(t, s, spec.Channel)
	w, _, err := s.CreateWorkflow(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	upload := createDependencyJob(t, s, "legacy-upload", 0, w.DownloadJobID)
	if _, err := s.db.Exec("UPDATE workflows SET upload_job_id=? WHERE id=?", upload.ID, w.ID); err != nil {
		t.Fatal(err)
	}
	// Reconstruct the preceding version's schema while retaining existing
	// workflow identities, then inject a collision late in migration.
	for _, q := range []string{"DROP TABLE job_dependencies", "DROP TABLE kick_channel_tracking", "DROP INDEX jobs_dispatch", "DROP INDEX jobs_channel_history", "ALTER TABLE jobs DROP COLUMN channel_id", "ALTER TABLE jobs DROP COLUMN retry_not_before_ms", jobschema.DispatchIndex, "PRAGMA user_version=4", "CREATE TABLE kick_channel_tracking (collision INTEGER)"} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if broken, err := Open(ctx, path); err == nil {
		broken.Close()
		t.Fatal("migration with injected collision succeeded")
	}
	raw, err := sql.Open("sqlite", filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	var version, count int
	if err := raw.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 4 {
		t.Fatalf("migration version changed after rollback: %d %v", version, err)
	}
	if err := raw.QueryRow("SELECT count(*) FROM sqlite_master WHERE name='job_dependencies'").Scan(&count); err != nil || count != 0 {
		t.Fatalf("migration left a partial table: %d %v", count, err)
	}
	if _, err := raw.Exec("DROP TABLE kick_channel_tracking"); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.Get(ctx, upload.ID)
	if err != nil || !slices.Equal(got.DependsOn, []string{w.DownloadJobID}) || got.DependencyStatus != DependenciesWaiting {
		t.Fatalf("backfilled legacy upload: %+v %v", got, err)
	}
	if got.ChannelID != channel.ID {
		t.Fatalf("legacy upload channel not backfilled: %+v", got)
	}
	download, err := s.Get(ctx, w.DownloadJobID)
	if err != nil || download.ChannelID != channel.ID {
		t.Fatalf("legacy download channel not backfilled: %+v %v", download, err)
	}
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 5 {
		t.Fatalf("schema version %d %v", version, err)
	}
}
