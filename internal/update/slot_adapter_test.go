package update

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

type slotTestRuntime struct {
	running bool
	live    ActivationIdentity
	probe   error
	migrate func(string) error
}

func (r *slotTestRuntime) Lease(context.Context) error { return nil }
func (r *slotTestRuntime) ProcessIdentity(context.Context, ActivationPlan) (ActivationIdentity, bool, error) {
	return r.live, r.running, nil
}
func (r *slotTestRuntime) Stop(context.Context, ActivationPlan) error { r.running = false; return nil }
func (r *slotTestRuntime) StartSlot(_ context.Context, _ ActivationPlan, id ActivationIdentity, b, d string) error {
	for _, p := range []string{b, d} {
		if _, e := os.Stat(p); e != nil {
			return e
		}
	}
	r.live = id
	r.running = true
	return nil
}
func (r *slotTestRuntime) Probe(_ context.Context, p ActivationPlan, id ActivationIdentity) error {
	if id == p.Next {
		return r.probe
	}
	return nil
}
func (r *slotTestRuntime) MigrateCopy(_ context.Context, path string, _ ActivationIdentity) error {
	return r.migrate(path)
}
func openSlotsDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, e := sql.Open("sqlite", filepath.ToSlash(path))
	if e != nil {
		t.Fatal(e)
	}
	db.SetMaxOpenConns(1)
	return db
}
func createJobsSlot(t *testing.T, path string) string {
	t.Helper()
	s, e := jobs.Open(t.Context(), path)
	if e != nil {
		t.Fatal(e)
	}
	id, e := s.DataID(t.Context())
	if e != nil {
		t.Fatal(e)
	}
	if e = s.Close(); e != nil {
		t.Fatal(e)
	}
	return id
}
func TestV2WALCommittedSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.sqlite")
	id := createJobsSlot(t, path)
	live := openSlotsDB(t, path)
	defer live.Close()
	if _, e := live.Exec("PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; INSERT INTO settings(key,value) VALUES('test_wal','committed')"); e != nil {
		t.Fatal(e)
	}
	wal, e := os.Stat(path + "-wal")
	if e != nil || wal.Size() == 0 {
		t.Fatal("missing WAL fixture", e)
	}
	writer := openSlotsDB(t, path)
	defer writer.Close()
	tx, e := writer.Begin()
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback()
	if _, e = tx.Exec("UPDATE settings SET value='pending' WHERE key='test_wal'"); e != nil {
		t.Fatal(e)
	}
	dir := t.TempDir()
	digest, e := CaptureJobsSnapshot(t.Context(), live, dir, id, 5)
	if e != nil || !isSHA(digest) {
		t.Fatal(e)
	}
	db := openSlotsDB(t, filepath.Join(dir, "original.sqlite"))
	defer db.Close()
	var value string
	if e = db.QueryRow("SELECT value FROM settings WHERE key='test_wal'").Scan(&value); e != nil || value != "committed" {
		t.Fatal(value, e)
	}
	if _, e = CaptureJobsSnapshot(t.Context(), live, dir, id, 5); !errors.Is(e, ErrReview) {
		t.Fatal(e)
	}
	wrongDir := t.TempDir()
	if _, e = CaptureJobsSnapshot(t.Context(), live, wrongDir, "other", 5); !errors.Is(e, ErrIntegrity) {
		t.Fatal(e)
	}
	if entries, err := os.ReadDir(wrongDir); err != nil || len(entries) != 0 {
		t.Fatal("wrong identity wrote files", entries, err)
	}
}
func TestV2SlotActivation(t *testing.T) {
	for _, mode := range []string{"negative", "ambiguous", "full", "partial-marker", "lost-marker", "wrong-process", "crash", "changed-data"} {
		t.Run(mode, func(t *testing.T) {
			p, key, _ := activationFixture(t)
			oldB, oldD := slotPaths(p, false)
			id := createJobsSlot(t, oldD)
			writeFixture(t, oldB, fixtureOldBin)
			candidate := filepath.Join(t.TempDir(), "candidate.exe")
			writeFixture(t, candidate, fixtureNewBin)
			digest := func(path string) string {
				v, e := slotDigest(t.Context(), path)
				if e != nil {
					t.Fatal(e)
				}
				return v
			}
			migrate := func(path string) error {
				db := openSlotsDB(t, path)
				defer db.Close()
				tx, e := db.Begin()
				if e != nil {
					return e
				}
				defer tx.Rollback()
				if e = jobs.MigrateResourceBudgetV1(t.Context(), tx); e != nil {
					return e
				}
				return tx.Commit()
			}
			reference := filepath.Join(t.TempDir(), "expected.sqlite")
			if e := fixtureCopyNew(oldD, reference); e != nil {
				t.Fatal(e)
			}
			if e := migrate(reference); e != nil {
				t.Fatal(e)
			}
			p.Old.DataID = id
			p.Next.DataID = id
			p.Old.Schema = 5
			p.Next.Schema = 5
			p.Old.DataSHA256 = digest(oldD)
			p.Next.DataSHA256 = digest(reference)
			var e error
			p, e = BindActivation(p)
			if e != nil {
				t.Fatal(e)
			}
			r := &slotTestRuntime{running: true, live: p.Old, migrate: migrate}
			switch mode {
			case "negative":
				r.probe = ErrCandidateUnhealthy
			case "ambiguous":
				r.probe = context.DeadlineExceeded
			case "full":
				r.migrate = func(path string) error {
					db := openSlotsDB(t, path)
					defer db.Close()
					_, e := db.Exec("PRAGMA max_page_count=1; CREATE TABLE grow AS SELECT zeroblob(8388608)")
					if e == nil {
						t.Fatal("expected SQLITE_FULL")
					}
					return e
				}
			}
			a, e := NewSlotAdapter(p, r, candidate, 32<<20)
			if e != nil {
				t.Fatal(e)
			}
			if mode == "crash" {
				desc := filepath.Join(t.TempDir(), "activation.json")
				raw, err := json.Marshal(slotCrashDescriptor{p, key, candidate})
				if err != nil {
					t.Fatal(err)
				}
				writeFixture(t, desc, raw)
				exe, err := os.Executable()
				if err != nil {
					t.Fatal(err)
				}
				cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestV2SlotCrashChild$")
				cmd.Env = append(os.Environ(), "VOD_SLOT_CRASH_DESCRIPTOR="+desc)
				var exit *exec.ExitError
				if out, err := cmd.CombinedOutput(); !errors.As(err, &exit) || exit.ExitCode() != 39 {
					t.Fatalf("unexpected child result %v %s", err, out)
				}
				if digest(oldD) != p.Old.DataSHA256 {
					t.Fatal("original was modified")
				}
				if _, _, err := a.ResolveReceiptSlot(t.Context(), p, key); err == nil {
					t.Fatal("cold started interrupted transaction")
				}
				if _, err := ActivateOffline(t.Context(), p, key, "activate:"+p.ID, a); err == nil {
					t.Fatal("replayed interrupted transaction")
				}
				return
			}
			res, e := ActivateWithHealthRollback(t.Context(), p, key, "activate:"+p.ID, "rollback:"+p.ID, a)
			if digest(oldD) != p.Old.DataSHA256 {
				t.Fatal("original changed")
			}
			switch mode {
			case "negative":
				if b, d, err := a.ResolveReceiptSlot(t.Context(), p, key); err != nil || b != oldB || d != oldD {
					t.Fatal(b, d, err)
				}
				if !errors.Is(e, ErrCandidateUnhealthy) || res.State != ActivationRolledBack {
					t.Fatal(res, e)
				}
			case "ambiguous":
				if !errors.Is(e, context.DeadlineExceeded) {
					t.Fatal(e)
				}
				res, e = InspectActivation(t.Context(), p, key)
				assertActivation(t, res, e, ActivationPending)
			case "full":
				if e == nil {
					t.Fatal("disk full committed")
				}
				res, e = RollbackActivation(t.Context(), p, key, "rollback:"+p.ID, a)
				assertActivation(t, res, e, ActivationRolledBack)
			case "wrong-process":
				if _, _, err := a.ResolveReceiptSlot(t.Context(), p, key); err != nil {
					t.Fatal(err)
				}
				assertActivation(t, res, e, ActivationCommitted)
				r.live = p.Old
				if _, err := a.Observe(t.Context(), p); !errors.Is(err, ErrReview) {
					t.Fatal(err)
				}
			case "lost-marker":
				assertActivation(t, res, e, ActivationCommitted)
				if err := os.Remove(filepath.Join(p.InstallRoot, p.ID+".selected")); err != nil {
					t.Fatal(err)
				}
				if got, err := InspectReceiptSlot(t.Context(), p, key); !errors.Is(err, ErrReview) || got.State != ActivationReview {
					t.Fatal("missing selection accepted", got, err)
				}
				if _, err := a.Observe(t.Context(), p); !errors.Is(err, ErrReview) {
					t.Fatal(err)
				}
			case "partial-marker":
				assertActivation(t, res, e, ActivationCommitted)
				writeFixture(t, filepath.Join(p.InstallRoot, p.ID+".selected"), []byte("partial"))
				if _, e = a.Observe(t.Context(), p); !errors.Is(e, ErrReview) {
					t.Fatal(e)
				}
			case "changed-data":
				assertActivation(t, res, e, ActivationCommitted)
				_, d := slotPaths(p, true)
				db := openSlotsDB(t, d)
				_, e = db.Exec("INSERT INTO settings(key,value) VALUES('post_start','keep')")
				db.Close()
				if e != nil {
					t.Fatal(e)
				}
				before := digest(d)
				if got, err := InspectReceiptSlot(t.Context(), p, key); !errors.Is(err, ErrIntegrity) || got.State != ActivationReview {
					t.Fatal("modified data accepted", got, err)
				}
				_, e = RollbackActivation(t.Context(), p, key, "rollback:"+p.ID, a)
				if e == nil || digest(d) != before {
					t.Fatal("rollback discarded candidate data", e)
				}
			}
		})
	}
}

type slotCrashDescriptor struct {
	Plan        ActivationPlan
	Key, Binary string
}

func TestV2SlotCrashChild(t *testing.T) {
	file := os.Getenv("VOD_SLOT_CRASH_DESCRIPTOR")
	if file == "" {
		t.Skip("child helper exercised by crash subtest")
	}
	var desc slotCrashDescriptor
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &desc); err != nil {
		t.Fatal(err)
	}
	p := desc.Plan
	r := &slotTestRuntime{running: true, live: p.Old, migrate: func(path string) error {
		db := openSlotsDB(t, path)
		if _, err := db.Exec("PRAGMA journal_mode=WAL;BEGIN IMMEDIATE;INSERT INTO settings(key,value) VALUES('uncommitted','partial')"); err != nil {
			t.Fatal(err)
		}
		os.Exit(39)
		return nil
	}}
	a, err := NewSlotAdapter(p, r, desc.Binary, 32<<20)
	if err != nil {
		t.Fatal(err)
	}
	_, err = ActivateWithHealthRollback(t.Context(), p, desc.Key, "activate:"+p.ID, "rollback:"+p.ID, a)
	t.Fatal("missing interruption", err)
}
