package backupschedule

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/instance"
)

func journalFixture(t *testing.T) (*Journal, Config, string) {
	t.Helper()
	c := fixtureConfig(t)
	for _, p := range []string{c.SourceDir, c.DestinationDir} {
		if err := os.Mkdir(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(filepath.Dir(c.SourceDir), "schedule-journal")
	j, err := CreateJournal(context.Background(), dir, c, c.NextDueUTC.Add(-time.Minute))
	if err != nil {
		t.Fatal("create native journal", err)
	}
	return j, c, dir
}

func receiptFixture(o Occurrence) Receipt {
	return Receipt{OccurrenceID: o.ID, SourceDataID: o.DataID, CiphertextBytes: 12345, CiphertextSHA256: strings.Repeat("a", 64), ManifestSHA256: strings.Repeat("b", 64)}
}

func TestJournalNativeCASReplayAndReview(t *testing.T) {
	ctx := context.Background()
	j, c, dir := journalFixture(t)
	if _, err := OpenJournal(ctx, dir, "wrong-installation"); err == nil {
		t.Fatal("wrong installation accepted")
	}
	var completed RunRecord
	var escaped *Session
	if err := j.WithSession(ctx, func(s *Session) error {
		escaped = s
		if _, err := OpenJournal(ctx, dir, c.InstallationID); !errors.Is(err, instance.ErrLocked) {
			t.Fatalf("exclusive session: %v", err)
		}
		initial, err := s.Snapshot(ctx)
		if err != nil || initial.Sequence != 1 || initial.Config != c {
			t.Fatalf("initial: %+v %v", initial, err)
		}
		if _, err = s.Begin(ctx, 0, c.NextDueUTC); !errors.Is(err, ErrJournalConflict) {
			t.Fatal("stale begin accepted")
		}
		if _, err = s.Begin(ctx, 1, c.NextDueUTC.Add(-time.Second)); !errors.Is(err, ErrNotDue) {
			t.Fatal("early begin accepted")
		}
		state, err := s.Begin(ctx, 1, c.NextDueUTC)
		if err != nil {
			t.Fatal(err)
		}
		if state.Sequence != 2 || state.Current.Status != Running || !state.Config.NextDueUTC.Equal(c.NextDueUTC.Add(c.Interval)) {
			t.Fatal("cursor and run not atomic")
		}
		o := state.Current.Occurrence
		p := receiptFixture(o)
		if _, err = s.Begin(ctx, 2, c.NextDueUTC.Add(c.Interval)); !errors.Is(err, ErrJournalConflict) {
			t.Fatal("unresolved occurrence retried")
		}
		bad := p
		bad.SourceDataID = strings.Repeat("c", 32)
		if _, err = s.Prepare(ctx, 2, o.ID, bad, c.NextDueUTC); !errors.Is(err, ErrJournalConflict) {
			t.Fatal("wrong source proof accepted")
		}
		if _, err = s.Prepare(ctx, 2, "other", p, c.NextDueUTC); !errors.Is(err, ErrJournalConflict) {
			t.Fatal("wrong occurrence accepted")
		}
		if _, err = s.Prepare(ctx, 2, o.ID, p, c.NextDueUTC.Add(-time.Second)); !errors.Is(err, ErrJournalConflict) {
			t.Fatal("clock regression accepted")
		}
		state, err = s.Prepare(ctx, 2, o.ID, p, c.NextDueUTC.Add(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		if state.Sequence != 3 || state.Current.Status != Prepared || *state.Current.Receipt != p {
			t.Fatal("prepared receipt missing")
		}
		state.Current.Receipt.ManifestSHA256 = "mutated"
		bad = p
		bad.CiphertextSHA256 = strings.Repeat("d", 64)
		if _, err = s.Complete(ctx, 3, o.ID, bad, c.NextDueUTC.Add(2*time.Second)); !errors.Is(err, ErrJournalConflict) {
			t.Fatal("mismatched receipt completed")
		}
		state, err = s.MarkReview(ctx, 3, o.ID, ProofMismatch, c.NextDueUTC.Add(2*time.Second))
		if err != nil || state.Current.Status != NeedsReview || *state.Current.Receipt != p {
			t.Fatalf("review: %v", err)
		}
		state, err = s.Complete(ctx, 4, o.ID, p, c.NextDueUTC.Add(3*time.Second))
		if err != nil || state.Current != nil || len(state.History) != 1 || state.History[0].Status != Verified {
			t.Fatalf("complete: %v", err)
		}
		completed = state.History[0]
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := escaped.Snapshot(ctx); !errors.Is(err, ErrJournalInvalid) {
		t.Fatal("session usable after unlock")
	}
	reopened, err := OpenJournal(ctx, dir, c.InstallationID)
	if err != nil {
		t.Fatal(err)
	}
	if err = reopened.WithSession(ctx, func(s *Session) error {
		state, err := s.Snapshot(ctx)
		if err != nil || state.Sequence != 5 || len(state.History) != 1 || !reflect.DeepEqual(state.History[0], completed) {
			t.Fatalf("replay: %+v %v", state, err)
		}
		changed := state.Config
		changed.Enabled = false
		if _, err = s.Configure(ctx, 5, changed, c.NextDueUTC.Add(time.Minute)); !errors.Is(err, ErrJournalConflict) {
			t.Fatal("same schedule revision accepted")
		}
		changed.Revision++
		state, err = s.Configure(ctx, 5, changed, c.NextDueUTC.Add(time.Minute))
		if err != nil || state.Sequence != 6 {
			t.Fatalf("configuration CAS: %v", err)
		}
		if _, err = s.Begin(ctx, 6, changed.NextDueUTC); !errors.Is(err, ErrNotDue) {
			t.Fatal("disabled journal started")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestJournalUnsafePathsAndNoReplace(t *testing.T) {
	ctx := context.Background()
	j, c, dir := journalFixture(t)
	for _, p := range []string{filepath.Join(c.SourceDir, "journal"), filepath.Join(c.DestinationDir, "journal"), filepath.Join(filepath.Dir(dir), ".legacy-local", "journal"), "relative"} {
		if _, err := CreateJournal(ctx, p, c, c.NextDueUTC); err == nil {
			t.Fatal("unsafe journal created")
		}
	}
	if _, err := CreateJournal(ctx, dir, c, c.NextDueUTC); !errors.Is(err, ErrJournalExists) {
		t.Fatalf("existing journal: %v", err)
	}
	empty := filepath.Join(filepath.Dir(dir), "empty")
	if err := os.Mkdir(empty, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenJournal(ctx, empty, c.InstallationID); err == nil {
		t.Fatal("implicit initialization")
	}
	if _, err := os.Lstat(filepath.Join(empty, "core.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("open mutated an invalid directory")
	}
	first := filepath.Join(dir, recordName(1))
	before, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	if err = j.WithSession(ctx, func(*Session) error {
		if err := j.append(ctx, 1, []byte("would overwrite")); err == nil {
			t.Fatal("record replaced")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if after, err := os.ReadFile(first); err != nil || !bytes.Equal(before, after) {
		t.Fatal("existing record changed", err)
	}
	alias := filepath.Join(filepath.Dir(dir), "alias.json")
	if err = os.Link(first, alias); err != nil {
		t.Fatal("fixture hardlink unavailable", err)
	}
	if _, err = OpenJournal(ctx, dir, c.InstallationID); err == nil {
		t.Fatal("hardlinked journal record accepted")
	}
	if after, err := os.ReadFile(alias); err != nil || !bytes.Equal(before, after) {
		t.Fatal("aliased record modified", err)
	}
}

func TestJournalInterruptedStageAndCorruptHistory(t *testing.T) {
	ctx := context.Background()
	j, c, dir := journalFixture(t)
	stage, err := createJournalStage(dir, ".journal-stage-")
	if err != nil {
		t.Fatal(err)
	}
	name := stage.Name()
	if _, err = stage.Write([]byte("interrupted stage")); err != nil {
		t.Fatal(err)
	}
	stage.Close()
	if err = j.WithSession(ctx, func(s *Session) error { _, err := s.Begin(ctx, 1, c.NextDueUTC); return err }); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(name); err != nil || string(got) != "interrupted stage" {
		t.Fatal("stale stage modified", err)
	}
	second := filepath.Join(dir, recordName(2))
	raw, err := os.ReadFile(second)
	if err != nil {
		t.Fatal(err)
	}
	// Move an exact synthetic record to create a sequence hole. No repair.
	third := filepath.Join(dir, recordName(3))
	if err = os.Rename(second, third); err != nil {
		t.Fatal(err)
	}
	if _, err = OpenJournal(ctx, dir, c.InstallationID); err == nil {
		t.Fatal("sequence gap accepted")
	}
	if got, err := os.ReadFile(third); err != nil || !bytes.Equal(got, raw) {
		t.Fatal("corrupt history modified", err)
	}
}

func TestJournalFakeIOUncertainBeforeAndAfterCommit(t *testing.T) {
	for _, landed := range []bool{false, true} {
		t.Run(map[bool]string{false: "before", true: "after"}[landed], func(t *testing.T) {
			ctx := context.Background()
			c := fixtureConfig(t)
			var records [][]byte
			store := func(_ context.Context, _ uint64, b []byte) error {
				records = append(records, bytes.Clone(b))
				return nil
			}
			s := &Session{appendRecord: store}
			if _, err := s.commit(ctx, 0, c.NextDueUTC.Add(-time.Minute), journalEvent{Kind: "init", Config: &c}); err != nil {
				t.Fatal(err)
			}
			state, err := s.Begin(ctx, 1, c.NextDueUTC)
			if err != nil {
				t.Fatal(err)
			}
			o := state.Current.Occurrence
			p := receiptFixture(o)
			s.appendRecord = func(ctx context.Context, seq uint64, b []byte) error {
				if landed {
					_ = store(ctx, seq, b)
				}
				return ErrJournalIO
			}
			if _, err = s.Prepare(ctx, 2, o.ID, p, c.NextDueUTC); !errors.Is(err, ErrJournalUncertain) {
				t.Fatal("ambiguous write did not poison", err)
			}
			if _, err = s.Snapshot(ctx); !errors.Is(err, ErrJournalUncertain) {
				t.Fatal("poisoned session exposed state")
			}
			if _, err = s.Complete(ctx, 2, o.ID, p, c.NextDueUTC); !errors.Is(err, ErrJournalUncertain) {
				t.Fatal("poisoned session completed")
			}
			reopened := &Session{appendRecord: store}
			for _, raw := range records {
				e, err := decodeJournalEvent(raw)
				if err != nil {
					t.Fatal(err)
				}
				reopened.state, err = applyJournalEvent(reopened.state, reopened.previous, e)
				if err != nil {
					t.Fatal(err)
				}
				reopened.previous = eventDigest(raw)
			}
			state, err = reopened.Snapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			want := Running
			if landed {
				want = Prepared
			}
			if state.Current.Status != want {
				t.Fatalf("replayed %s, want %s", state.Current.Status, want)
			}
			if _, err = reopened.Begin(ctx, state.Sequence, c.NextDueUTC.Add(c.Interval)); !errors.Is(err, ErrJournalConflict) {
				t.Fatal("uncertain occurrence retried")
			}
		})
	}
}

func TestJournalHistoryLimitReservesRecoverySlots(t *testing.T) {
	ctx := context.Background()
	c := fixtureConfig(t)
	writes := 0
	s := &Session{state: JournalState{Sequence: MaxJournalRecords - 3, Config: c, LastUTC: c.NextDueUTC}, appendRecord: func(context.Context, uint64, []byte) error { writes++; return nil }}
	if _, err := s.Begin(ctx, s.state.Sequence, c.NextDueUTC); !errors.Is(err, ErrJournalLimit) || writes != 0 {
		t.Fatal("history limit did not reserve recovery slots", err)
	}
}
