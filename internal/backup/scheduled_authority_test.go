package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/backupschedule"
	"github.com/whiteexcellent/vod-automation/internal/cover"
	"github.com/whiteexcellent/vod-automation/internal/instance"
	"github.com/whiteexcellent/vod-automation/internal/jobs"
)

func TestScheduledAuthorityPreflightNoOccurrenceOnDenial(t *testing.T) {
	ctx := context.Background()
	_, j, c, _ := scheduledFixture(t, backupschedule.Catalog, false)
	a := scheduleAuthority(c)
	key := syntheticBackupKey()
	calls := 0
	resolve := func(_ context.Context, ref string) ([]byte, error) {
		calls++
		if ref != c.KeyRef {
			t.Fatal("wrong reference")
		}
		return key, nil
	}
	for _, mutate := range []func(*ScheduledAuthority){
		func(v *ScheduledAuthority) { v.InstallationID = "wrong" }, func(v *ScheduledAuthority) { v.DataID = strings.Repeat("f", 32) },
		func(v *ScheduledAuthority) { v.Revision++ }, func(v *ScheduledAuthority) { v.SourceDir = filepath.Dir(c.SourceDir) },
		func(v *ScheduledAuthority) { v.DestinationDir = filepath.Dir(c.DestinationDir) }, func(v *ScheduledAuthority) { v.KeyRef = "other-key" },
		func(v *ScheduledAuthority) { v.Mode = backupschedule.Full },
	} {
		bad := a
		mutate(&bad)
		if _, err := RunScheduled(ctx, j, 1, bad, resolve, scheduledClock(c)); !errors.Is(err, ErrScheduledAuthority) {
			t.Fatal(err)
		}
	}
	if calls != 0 {
		t.Fatal("authority failure resolved key")
	}
	if _, err := RunScheduled(ctx, j, 1, a, nil, scheduledClock(c)); !errors.Is(err, ErrScheduledKeyUnavailable) {
		t.Fatal(err)
	}
	privateError := "synthetic-private-key-broker-detail"
	for _, broker := range []ScheduledKeyResolver{
		func(context.Context, string) ([]byte, error) { return nil, errors.New(privateError) },
		func(context.Context, string) ([]byte, error) { return []byte{1}, nil },
	} {
		if _, err := RunScheduled(ctx, j, 1, a, broker, scheduledClock(c)); !errors.Is(err, ErrScheduledKeyUnavailable) || strings.Contains(err.Error(), privateError) {
			t.Fatal(err)
		}
	}
	lock, err := instance.Acquire(c.SourceDir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = RunScheduled(ctx, j, 1, a, resolve, scheduledClock(c))
	lock.Close()
	if !errors.Is(err, instance.ErrLocked) || calls != 0 {
		t.Fatal("busy source consumed work", calls, err)
	}
	d, err := backupschedule.Plan(c, c.NextDueUTC, nil)
	if err != nil {
		t.Fatal(err)
	}
	marker := []byte("unrelated synthetic archive")
	mustWrite(t, d.Occurrence.ArchivePath, marker)
	if _, err = RunScheduled(ctx, j, 1, a, resolve, scheduledClock(c)); !errors.Is(err, ErrExists) || calls != 0 {
		t.Fatal("occupied destination admitted", calls, err)
	}
	state := scheduledState(t, j)
	if state.Sequence != 1 || state.Current != nil || !state.Config.NextDueUTC.Equal(c.NextDueUTC) || !bytes.Equal(marker, mustRead(t, d.Occurrence.ArchivePath)) {
		t.Fatal("preflight denial altered journal or file")
	}
}

func TestScheduledReconcileExplicitKeyAndLostSource(t *testing.T) {
	ctx := context.Background()
	f, j, c, dir := scheduledFixture(t, backupschedule.Catalog, false)
	a := scheduleAuthority(c)
	key := syntheticBackupKey()
	m, o, p := scheduledCrashAfterPublication(t, j, c, dir, key)
	before := mustRead(t, o.ArchivePath)
	bad := a
	bad.KeyRef = "different"
	if _, err := ReconcileScheduled(ctx, j, 3, bad, fixtureKeyResolver(c, key), scheduledClock(c)); !errors.Is(err, ErrScheduledAuthority) {
		t.Fatal(err)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if _, err := ReconcileScheduled(cancelCtx, j, 3, a, func(context.Context, string) ([]byte, error) { cancel(); return key, nil }, scheduledClock(c)); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if state := scheduledState(t, j); state.Sequence != 3 || state.Current.Status != backupschedule.Prepared {
		t.Fatal("cancel changed prepared receipt")
	}
	if _, err := ReconcileScheduled(ctx, j, 3, a, nil, scheduledClock(c)); !errors.Is(err, ErrScheduledKeyUnavailable) || !errors.Is(err, ErrScheduledReview) {
		t.Fatal(err)
	}
	state := scheduledState(t, j)
	if state.Sequence != 4 || state.Current.Status != backupschedule.NeedsReview || state.Current.Reason != backupschedule.KeyUnavailable || *state.Current.Receipt != p {
		t.Fatal("key loss discarded evidence")
	}
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(c.SourceDir, filepath.Join(f.root, "unavailable-source")); err != nil {
		t.Fatal(err)
	}
	reopened, err := backupschedule.OpenJournal(ctx, dir, c.InstallationID)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ReconcileScheduled(ctx, reopened, 4, a, fixtureKeyResolver(c, key), scheduledClock(c)); err != nil || !reflect.DeepEqual(m, got) {
		t.Fatal(err)
	}
	state = scheduledState(t, reopened)
	if state.Sequence != 5 || state.Current != nil || len(state.History) != 1 || state.History[0].Status != backupschedule.Verified || !bytes.Equal(before, mustRead(t, o.ArchivePath)) {
		t.Fatal("recovery rewrote archive or missed receipt")
	}
}

func TestScheduledReviewAcknowledgmentNoDeletionOrRetry(t *testing.T) {
	ctx := context.Background()
	_, j, c, dir := scheduledFixture(t, backupschedule.Catalog, false)
	a := scheduleAuthority(c)
	var o backupschedule.Occurrence
	if err := j.WithSession(ctx, func(s *backupschedule.Session) error {
		state, err := s.Begin(ctx, 1, c.NextDueUTC)
		if err == nil {
			o = state.Current.Occurrence
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	marker := []byte("unproven artifact must remain")
	mustWrite(t, o.ArchivePath, marker)
	if _, err := ReconcileScheduled(ctx, j, 2, a, nil, scheduledClock(c)); !errors.Is(err, ErrScheduledReview) {
		t.Fatal(err)
	}
	state := scheduledState(t, j)
	if state.Sequence != 3 || state.Current.Reason != backupschedule.MissingReceipt {
		t.Fatal(state)
	}
	bad := a
	bad.DestinationDir = filepath.Dir(c.DestinationDir)
	if err := AcknowledgeScheduledReview(ctx, j, 3, bad, o.ID, backupschedule.MissingReceipt, scheduledClock(c)); !errors.Is(err, ErrScheduledAuthority) {
		t.Fatal(err)
	}
	if err := AcknowledgeScheduledReview(ctx, j, 2, a, o.ID, backupschedule.MissingReceipt, scheduledClock(c)); !errors.Is(err, backupschedule.ErrJournalConflict) {
		t.Fatal(err)
	}
	if err := AcknowledgeScheduledReview(ctx, j, 3, a, o.ID, backupschedule.MissingArchive, scheduledClock(c)); !errors.Is(err, backupschedule.ErrJournalConflict) {
		t.Fatal(err)
	}
	if err := AcknowledgeScheduledReview(ctx, j, 3, a, o.ID, backupschedule.MissingReceipt, scheduledClock(c)); err != nil {
		t.Fatal(err)
	}
	reopened, err := backupschedule.OpenJournal(ctx, dir, c.InstallationID)
	if err != nil {
		t.Fatal(err)
	}
	state = scheduledState(t, reopened)
	if state.Sequence != 4 || state.Current != nil || len(state.History) != 1 || state.History[0].Status != backupschedule.Abandoned || state.History[0].Receipt != nil || !bytes.Equal(marker, mustRead(t, o.ArchivePath)) {
		t.Fatal("acknowledgment verified or removed artifact")
	}
	if _, err := RunScheduled(ctx, reopened, 4, a, fixtureKeyResolver(c, syntheticBackupKey()), scheduledClock(c)); !errors.Is(err, backupschedule.ErrNotDue) {
		t.Fatal(err)
	}
	d, err := backupschedule.Plan(state.Config, c.NextDueUTC.Add(c.Interval), nil)
	if err != nil || d.Kind != backupschedule.PlanRun || d.Occurrence.ID == o.ID || d.Occurrence.ArchivePath == o.ArchivePath {
		t.Fatal(d, err)
	}
}

func TestScheduledBudgetLedgerSurvivesEncryptedRestore(t *testing.T) {
	ctx := context.Background()
	f, j, c, _ := scheduledFixture(t, backupschedule.Catalog, false)
	seedBudgetSnapshot(t, f.db)
	// Include an actual validated cover draft in the same snapshot; the
	// independent ledger and cover setting allowlist must coexist unchanged.
	source, err := jobs.Open(ctx, filepath.Join(c.SourceDir, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	draftID := strings.Repeat("a", 32)
	draft, err := source.WriteCoverDraft(ctx, cover.DraftWrite{ID: draftID, Name: "scheduled-cover", Template: coverBackupTemplate, Locks: []bool{}})
	closeErr := source.Close()
	if err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	key := syntheticBackupKey()
	m, err := RunScheduled(ctx, j, 1, scheduleAuthority(c), fixtureKeyResolver(c, key), scheduledClock(c))
	if err != nil || m.Redactions.ResourceBudgetVersion != 1 || m.Redactions.ResourceBudgetChunks != 2 || m.Redactions.ResourceBudgetContinuity != jobs.ResourceBudgetRestoreUnverified {
		t.Fatal(m.Redactions, err)
	}
	state := scheduledState(t, j)
	dest := filepath.Join(f.root, "restored-budget-scheduled")
	if _, err = RestoreEncrypted(ctx, state.History[0].Occurrence.ArchivePath, dest, key); err != nil {
		t.Fatal(err)
	}
	s, err := jobs.Open(ctx, filepath.Join(dest, "studio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	u, err := s.ResourceBudgetUsage(ctx)
	if err != nil || !u.ContinuityUnverified || u.Daily.Complete || u.Monthly.Complete || u.Daily.ReservedUploadBytes != 100 || u.Monthly.ReservedUploadBytes != 100 {
		t.Fatal(u, err)
	}
	// Exact historical facts remain even if the test crosses a local
	// calendar boundary while creating the archive.
	measured, err := s.GetResourceBudgetChunk(ctx, fmt.Sprintf("%032x", 1), fmt.Sprintf("%032x", 9001))
	if err != nil || measured.ActualBytes == nil || *measured.ActualBytes != 73 {
		t.Fatal(measured, err)
	}
	unresolved, err := s.GetResourceBudgetChunk(ctx, fmt.Sprintf("%032x", 1), fmt.Sprintf("%032x", 9002))
	if err != nil || unresolved.ActualBytes != nil || unresolved.GrantedBytes != 100 {
		t.Fatal(unresolved, err)
	}
	got, err := s.CoverDraft(ctx, draftID)
	if err != nil || got.TemplateSHA256 != draft.TemplateSHA256 || got.Revision != draft.Revision {
		t.Fatal(got, err)
	}
}

func TestBackupOwnedTemporaryCleanupPreservesReplacement(t *testing.T) {
	for _, directory := range []bool{false, true} {
		t.Run(map[bool]string{false: "file", true: "directory"}[directory], func(t *testing.T) {
			root := t.TempDir()
			stage := filepath.Join(root, "stage")
			published := filepath.Join(root, "published")
			if directory {
				mustMkdir(t, stage)
				mustWrite(t, filepath.Join(stage, "original"), []byte("original"))
			} else {
				mustWrite(t, stage, []byte("original"))
			}
			f, err := os.Open(stage)
			if err != nil {
				t.Fatal(err)
			}
			info, err := f.Stat()
			f.Close()
			if err != nil {
				t.Fatal(err)
			}
			if err = os.Rename(stage, published); err != nil {
				t.Fatal(err)
			}
			path := stage
			if directory {
				mustMkdir(t, stage)
				path = filepath.Join(stage, "replacement")
			}
			mustWrite(t, path, []byte("replacement"))
			cleanupOwnedPath(stage, info, directory)
			if !bytes.Equal(mustRead(t, path), []byte("replacement")) {
				t.Fatal("replacement removed")
			}
			if _, err = os.Stat(published); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestScheduledRunCanceledBeforeAdmission(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, j, c, _ := scheduledFixture(t, backupschedule.Catalog, false)
	if _, err := RunScheduled(ctx, j, 1, scheduleAuthority(c), func(context.Context, string) ([]byte, error) { cancel(); return syntheticBackupKey(), nil }, func() time.Time { return c.NextDueUTC }); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if state := scheduledState(t, j); state.Sequence != 1 || state.Current != nil {
		t.Fatal("canceled key acquisition consumed occurrence")
	}
}
