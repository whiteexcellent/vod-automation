package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/backupkey"
	"github.com/whiteexcellent/vod-automation/internal/backupschedule"
	"github.com/whiteexcellent/vod-automation/internal/instance"
)

func installedBackupFixture(t *testing.T) (fixture, *backupschedule.Journal, backupschedule.Config, backupschedule.InstalledTarget, string, string, []byte) {
	t.Helper()
	f := makeFixture(t)
	var id string
	if err := f.db.QueryRow("SELECT value FROM settings WHERE key='data_id_v1'").Scan(&id); err != nil {
		t.Fatal(err)
	}
	key := syntheticBackupKey()
	ref, err := backupkey.Reference("fixture-stable-installation", id, key)
	if err != nil {
		t.Fatal(err)
	}
	dest, install := filepath.Join(f.root, "archives"), filepath.Join(f.root, "install")
	mustMkdir(t, dest)
	mustMkdir(t, install)
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	c := backupschedule.Config{Enabled: true, InstallationID: "fixture-stable-installation", DataID: id,
		Revision: 1, Interval: time.Minute, NextDueUTC: now, Mode: backupschedule.Catalog,
		SourceDir: f.data, DestinationDir: dest, KeyRef: ref, MaxVerified: 2}
	journal, keyDir := filepath.Join(f.root, "journal"), filepath.Join(f.root, "key")
	j, err := backupschedule.CreateJournal(context.Background(), journal, c, now.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	target := backupschedule.InstalledTarget{Directory: filepath.Join(f.root, "installed"), InstallationID: c.InstallationID,
		DataDir: f.data, InstallDir: install}
	return f, j, c, target, journal, keyDir, key
}

func TestInstalledBackupVerifiedRestartBusyAndKeyLoss(t *testing.T) {
	ctx := context.Background()
	_, j, c, target, journal, keyDir, key := installedBackupFixture(t)
	defer clear(key)
	loads := 0
	lost := false
	load := func(_ context.Context, b backupkey.Binding) ([]byte, error) {
		loads++
		if lost {
			return nil, backupkey.ErrUnavailable
		}
		if b.InstallationID != c.InstallationID || b.DataID != c.DataID || b.Directory != keyDir || b.KeyRef != c.KeyRef {
			t.Fatal("native loader received wrong binding")
		}
		return append([]byte(nil), key...), nil
	}
	clock := func() time.Time { return c.NextDueUTC.Add(-time.Second) }
	a := installedAuthority(c)
	if err := armInstalledBackup(ctx, target, journal, keyDir, a, 2, clock, load); !errors.Is(err, backupschedule.ErrJournalConflict) {
		t.Fatal("stale arm accepted", err)
	}
	if _, err := os.Lstat(target.Directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed arm created binding", err)
	}
	if err := armInstalledBackup(ctx, target, journal, keyDir, a, 1, clock, load); err != nil {
		t.Fatal(err)
	}
	if loads != 1 {
		t.Fatal("arm failed to check native key")
	}
	if err := armInstalledBackup(ctx, target, journal, keyDir, a, 1, clock, load); !errors.Is(err, backupschedule.ErrJournalExists) {
		t.Fatal("binding overwritten", err)
	}
	wrong := target
	wrong.InstallationID = "other-installation"
	if _, err := InspectInstalledBackup(ctx, wrong); err == nil {
		t.Fatal("wrong installation accepted")
	}
	r, err := tickInstalledBackup(ctx, target, clock, load)
	if err != nil || r.Status != "not_due" || r.BindingSequence != 1 || loads != 1 {
		t.Fatal("idle tick mutated state or loaded key", r, err)
	}
	lock, err := instance.Acquire(c.SourceDir)
	if err != nil {
		t.Fatal(err)
	}
	due := func() time.Time { return c.NextDueUTC }
	r, err = tickInstalledBackup(ctx, target, due, load)
	lock.Close()
	if err != nil || r.Status != "source_or_journal_busy" || r.BindingSequence != 1 || loads != 1 {
		t.Fatal("busy Core was not safely deferred", r, err)
	}
	r, err = tickInstalledBackup(ctx, target, due, load)
	if err != nil || r.Status != "verified" || r.BindingSequence != 3 || r.JournalSequence != 4 || loads != 2 {
		t.Fatal("first installed occurrence did not verify", r, err)
	}
	state := scheduledState(t, j)
	if len(state.History) != 1 || state.History[0].Occurrence.ID != r.VerifiedOccurrence {
		t.Fatal("verified receipt not reflected")
	}
	if _, err := VerifyEncrypted(ctx, state.History[0].Occurrence.ArchivePath, key); err != nil {
		t.Fatal("installed archive is not independently recoverable", err)
	}
	// Restart reopens only the pinned disk state, never a process-local cursor.
	r, err = InspectInstalledBackup(ctx, target)
	if err != nil || r.Status != "armed" || !r.NextDueUTC.Equal(c.NextDueUTC.Add(c.Interval)) {
		t.Fatal("restart lost cursor", r, err)
	}
	lost = true
	next := func() time.Time { return c.NextDueUTC.Add(c.Interval) }
	r, err = tickInstalledBackup(ctx, target, next, load)
	if !errors.Is(err, backupschedule.ErrInstalledReview) || !errors.Is(err, ErrScheduledKeyUnavailable) ||
		r.Status != "needs_review" || r.PendingOccurrence == "" || loads != 3 {
		t.Fatal("key loss not durably latched", r, err)
	}
	if s := scheduledState(t, j); s.Sequence != 4 || s.Current != nil {
		t.Fatal("key loss consumed a backup occurrence")
	}
	lost = false
	r, err = tickInstalledBackup(ctx, target, next, load)
	if !errors.Is(err, backupschedule.ErrInstalledReview) || r.Status != "needs_review" || loads != 3 {
		t.Fatal("restored key caused automatic replay", r, err)
	}
	r, err = InspectInstalledBackup(ctx, target)
	if err != nil || r.Status != "needs_review" || r.PendingOccurrence == "" {
		t.Fatal("restart did not show review", r, err)
	}
	entries, err := os.ReadDir(c.DestinationDir)
	if err != nil || len(entries) != 1 {
		t.Fatal("unexpected archive after key loss", err)
	}
}

func TestInstalledBackupInterruptedIntentAndChangedJournal(t *testing.T) {
	ctx := context.Background()
	_, j, c, target, journal, keyDir, key := installedBackupFixture(t)
	defer clear(key)
	loads := 0
	load := func(context.Context, backupkey.Binding) ([]byte, error) {
		loads++
		return append([]byte(nil), key...), nil
	}
	clock := func() time.Time { return c.NextDueUTC }
	if err := armInstalledBackup(ctx, target, journal, keyDir, installedAuthority(c), 1, clock, load); err != nil {
		t.Fatal(err)
	}
	// Simulate a crash just after the installed intent was durably committed.
	d, err := backupschedule.Plan(c, clock(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := backupschedule.WithInstalled(ctx, target, func(s *backupschedule.InstalledSession) error {
		return s.Intent(ctx, d.Occurrence, clock())
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tickInstalledBackup(ctx, target, clock, load); !errors.Is(err, backupschedule.ErrInstalledReview) || loads != 1 {
		t.Fatal("interrupted intent was replayed", err)
	}
	if s := scheduledState(t, j); s.Sequence != 1 || s.Current != nil {
		t.Fatal("restart unexpectedly modified original journal")
	}
	// Explicitly approved separate binding is allowed after review, but
	// changing its journal revision cannot be adopted silently.
	second := target
	second.Directory = filepath.Join(filepath.Dir(target.Directory), "second-installed")
	if err := armInstalledBackup(ctx, second, journal, keyDir, installedAuthority(c), 1, clock, load); err != nil {
		t.Fatal(err)
	}
	if _, err := ConfigureScheduled(ctx, j, 1, installedAuthority(c), false, c.Interval, c.NextDueUTC, c.MaxVerified, clock()); err != nil {
		t.Fatal(err)
	}
	r, err := tickInstalledBackup(ctx, second, clock, load)
	if err == nil || r.Status != "needs_review" || loads != 2 {
		t.Fatal("changed journal silently adopted", r, err)
	}
}
