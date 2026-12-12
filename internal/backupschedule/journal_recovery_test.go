package backupschedule

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestJournalExplicitAbandonmentPreservesOccurrenceAndProof(t *testing.T) {
	for _, prepared := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing_receipt", true: "prepared_missing_archive"}[prepared], func(t *testing.T) {
			ctx := context.Background()
			j, c, dir := journalFixture(t)
			var terminal RunRecord
			var cursor time.Time
			if err := j.WithSession(ctx, func(s *Session) error {
				state, err := s.Begin(ctx, 1, c.NextDueUTC)
				if err != nil {
					return err
				}
				o := state.Current.Occurrence
				cursor = state.Config.NextDueUTC
				if _, err = s.AbandonReview(ctx, state.Sequence, o.ID, MissingReceipt, c.NextDueUTC); !errors.Is(err, ErrJournalConflict) {
					t.Fatalf("running abandonment: %v", err)
				}
				reason := MissingReceipt
				if prepared {
					state, err = s.Prepare(ctx, state.Sequence, o.ID, receiptFixture(o), c.NextDueUTC)
					if err != nil {
						return err
					}
					reason = MissingArchive
				}
				state, err = s.MarkReview(ctx, state.Sequence, o.ID, reason, c.NextDueUTC)
				if err != nil {
					return err
				}
				if _, err = s.AbandonReview(ctx, state.Sequence-1, o.ID, reason, c.NextDueUTC); !errors.Is(err, ErrJournalConflict) {
					t.Fatalf("stale abandonment: %v", err)
				}
				if _, err = s.AbandonReview(ctx, state.Sequence, o.ID, ProofMismatch, c.NextDueUTC); !errors.Is(err, ErrJournalConflict) {
					t.Fatalf("wrong reason: %v", err)
				}
				before := state.Current.clone()
				state, err = s.AbandonReview(ctx, state.Sequence, o.ID, reason, c.NextDueUTC.Add(time.Second))
				if err != nil {
					return err
				}
				if state.Current != nil || len(state.History) != 1 || state.History[0].Status != Abandoned || !state.Config.NextDueUTC.Equal(cursor) {
					t.Fatal("abandonment lost cursor or history")
				}
				terminal = state.History[0]
				if terminal.Occurrence != before.Occurrence || terminal.Reason != before.Reason || !reflect.DeepEqual(terminal.Receipt, before.Receipt) {
					t.Fatal("abandonment altered evidence")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			reopened, err := OpenJournal(ctx, dir, c.InstallationID)
			if err != nil {
				t.Fatal(err)
			}
			if err = reopened.WithSession(ctx, func(s *Session) error {
				state, err := s.Snapshot(ctx)
				if err != nil {
					return err
				}
				if state.Current != nil || len(state.History) != 1 || !reflect.DeepEqual(state.History[0], terminal) || !state.Config.NextDueUTC.Equal(cursor) {
					t.Fatal("reopen lost terminal decision")
				}
				if _, err = s.Begin(ctx, state.Sequence, c.NextDueUTC.Add(time.Second)); !errors.Is(err, ErrNotDue) {
					t.Fatalf("abandoned slot retried: %v", err)
				}
				if _, err = s.Complete(ctx, state.Sequence, terminal.Occurrence.ID, receiptFixture(terminal.Occurrence), cursor); !errors.Is(err, ErrJournalConflict) {
					t.Fatalf("abandoned occurrence completed: %v", err)
				}
				state, err = s.Begin(ctx, state.Sequence, cursor)
				if err != nil {
					return err
				}
				if state.Current.Occurrence.ID == terminal.Occurrence.ID || state.Current.Occurrence.ArchivePath == terminal.Occurrence.ArchivePath {
					t.Fatal("later slot reused identity")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestJournalReservedRecoverySlotsPermitReviewedAbandonment(t *testing.T) {
	ctx := context.Background()
	c := fixtureConfig(t)
	writes := 0
	s := &Session{state: JournalState{Sequence: MaxJournalRecords - 4, Config: c, LastUTC: c.NextDueUTC}, appendRecord: func(context.Context, uint64, []byte) error { writes++; return nil }}
	state, err := s.Begin(ctx, s.state.Sequence, c.NextDueUTC)
	if err != nil {
		t.Fatal(err)
	}
	o := state.Current.Occurrence
	state, err = s.Prepare(ctx, state.Sequence, o.ID, receiptFixture(o), c.NextDueUTC)
	if err != nil {
		t.Fatal(err)
	}
	state, err = s.MarkReview(ctx, state.Sequence, o.ID, MissingArchive, c.NextDueUTC)
	if err != nil {
		t.Fatal(err)
	}
	state, err = s.AbandonReview(ctx, state.Sequence, o.ID, MissingArchive, c.NextDueUTC)
	if err != nil || state.Sequence != MaxJournalRecords || state.Current != nil || len(state.History) != 1 || state.History[0].Status != Abandoned || writes != 4 {
		t.Fatal(state, err, writes)
	}
	if _, err = s.Begin(ctx, state.Sequence, c.NextDueUTC.Add(c.Interval)); !errors.Is(err, ErrJournalLimit) {
		t.Fatal(err)
	}
}
