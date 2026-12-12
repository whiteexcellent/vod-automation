package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/backupkey"
	"github.com/whiteexcellent/vod-automation/internal/backupschedule"
	"github.com/whiteexcellent/vod-automation/internal/instance"
)

type InstalledBackupReport struct {
	Status             string    `json:"status"`
	BindingSequence    uint64    `json:"binding_sequence"`
	JournalSequence    uint64    `json:"journal_sequence"`
	NextDueUTC         time.Time `json:"next_due_utc,omitzero"`
	PendingOccurrence  string    `json:"pending_occurrence_id,omitempty"`
	VerifiedOccurrence string    `json:"verified_occurrence_id,omitempty"`
}

type installedKeyLoader func(context.Context, backupkey.Binding) ([]byte, error)

func installedAuthority(c backupschedule.Config) ScheduledAuthority {
	return ScheduledAuthority{InstallationID: c.InstallationID, DataID: c.DataID, Revision: c.Revision,
		SourceDir: c.SourceDir, DestinationDir: c.DestinationDir, KeyRef: c.KeyRef, Mode: c.Mode}
}

func installedKeyBinding(b backupschedule.InstalledBinding) backupkey.Binding {
	c := b.Config
	return backupkey.Binding{InstallationID: c.InstallationID, DataID: c.DataID, KeyRef: c.KeyRef,
		Directory: b.KeyDir, Journal: b.JournalDir, Source: c.SourceDir, Destination: c.DestinationDir, Mode: c.Mode}
}

// ArmInstalledBackup writes an immutable opt-in binding. It does not install
// or enable an OS task, start/stop Core, change schedule policy or create a
// key. The existing data identity is proved from a recovered private SQLite
// snapshot under the real source lock before the binding can be published.
func ArmInstalledBackup(ctx context.Context, target backupschedule.InstalledTarget, journalDir, keyDir string, a ScheduledAuthority, expected uint64, clock func() time.Time) error {
	return armInstalledBackup(ctx, target, journalDir, keyDir, a, expected, clock, backupkey.Load)
}

func armInstalledBackup(ctx context.Context, target backupschedule.InstalledTarget, journalDir, keyDir string, a ScheduledAuthority, expected uint64, clock func() time.Time, load installedKeyLoader) error {
	if ctx == nil || clock == nil || load == nil || target.Validate() != nil ||
		target.InstallationID != a.InstallationID || target.DataDir != a.SourceDir ||
		!backupkey.ValidCommittedReference(a.KeyRef) {
		return ErrScheduledAuthority
	}
	j, err := backupschedule.OpenJournal(ctx, journalDir, a.InstallationID)
	if err != nil {
		return err
	}
	return j.WithSession(ctx, func(s *backupschedule.Session) error {
		state, err := s.Snapshot(ctx)
		if err != nil {
			return err
		}
		if !a.matches(state.Config) || !state.Config.Enabled {
			return ErrScheduledAuthority
		}
		if state.Current != nil || state.Sequence != expected {
			return backupschedule.ErrJournalConflict
		}
		now := clock()
		if now.IsZero() || now.UTC().Truncate(time.Second).Before(state.LastUTC) {
			return backupschedule.ErrJournalConflict
		}
		b := backupschedule.InstalledBinding{Target: target, JournalDir: journalDir, KeyDir: keyDir,
			Config: state.Config, InitialSequence: state.Sequence, InitialJournalSHA256: backupschedule.JournalProof(state)}
		kb := installedKeyBinding(b)
		if b.Validate() != nil || kb.Validate() != nil {
			return ErrScheduledAuthority
		}
		if err = s.CheckPaths(ctx, expected, true); err != nil {
			return err
		}
		// Reject an existing binding before doing potentially large I/O.
		if _, err = os.Lstat(target.Directory); err == nil {
			return backupschedule.ErrJournalExists
		} else if !errors.Is(err, os.ErrNotExist) {
			return ErrPath
		}
		data, err := existingPath(a.SourceDir, true)
		if err != nil || !samePath(data, a.SourceDir) {
			return ErrPath
		}
		lock, err := acquireBackupLock(data)
		if err != nil {
			return err
		}
		defer lock.Close()
		key, err := load(ctx, kb)
		valid := err == nil && backupkey.MatchesReference(a.InstallationID, a.DataID, a.KeyRef, key)
		clear(key)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !valid {
			return ErrScheduledKeyUnavailable
		}
		scratch, err := privateTemp()
		if err != nil {
			return err
		}
		defer os.RemoveAll(scratch)
		if inside(data, scratch) {
			return ErrPath
		}
		id := &snapshotIdentity{expected: a.DataID}
		if _, _, err = snapshotDB(ctx, data, scratch, filepath.Join(scratch, "identity.sqlite"), "studio.sqlite", true, id); err != nil {
			return err
		}
		if id.observed != a.DataID {
			return ErrSourceIdentity
		}
		after := clock()
		if after.IsZero() || after.UTC().Truncate(time.Second).Before(now.UTC().Truncate(time.Second)) {
			return backupschedule.ErrJournalConflict
		}
		return backupschedule.CreateInstalled(ctx, b, after)
	})
}

func installedReport(s backupschedule.InstalledState) InstalledBackupReport {
	r := InstalledBackupReport{Status: "armed", BindingSequence: s.Sequence, JournalSequence: s.JournalSequence}
	if s.Pending != nil {
		r.Status, r.PendingOccurrence = "needs_review", s.Pending.ID
	}
	return r
}

func inspectInstalledJournal(ctx context.Context, s backupschedule.InstalledState) (*backupschedule.Journal, backupschedule.JournalState, error) {
	b := s.Binding
	j, err := backupschedule.OpenJournal(ctx, b.JournalDir, b.Target.InstallationID)
	if err != nil {
		return nil, backupschedule.JournalState{}, err
	}
	state, err := InspectScheduled(ctx, j, installedAuthority(b.Config))
	if err != nil {
		return nil, backupschedule.JournalState{}, err
	}
	if state.Sequence != s.JournalSequence || backupschedule.JournalProof(state) != s.JournalSHA256 ||
		state.Current != nil || !state.Config.Enabled {
		return nil, backupschedule.JournalState{}, backupschedule.ErrInstalledReview
	}
	return j, state, nil
}

// InspectInstalledBackup does not access the protected key, start any
// process or perform archive I/O. "armed" is not OS activation or proof of
// future key availability. Pending/changed journal state remains blocked.
func InspectInstalledBackup(ctx context.Context, target backupschedule.InstalledTarget) (InstalledBackupReport, error) {
	var report InstalledBackupReport
	err := backupschedule.WithInstalled(ctx, target, func(s *backupschedule.InstalledSession) error {
		state := s.State()
		report = installedReport(state)
		if state.Pending != nil {
			return nil
		}
		_, j, err := inspectInstalledJournal(ctx, state)
		if err != nil {
			report.Status = "needs_review"
			return err
		}
		report.NextDueUTC = j.Config.NextDueUTC
		return nil
	})
	if err != nil && report.Status == "" {
		report.Status = "unavailable"
	}
	return report, err
}

// TickInstalledBackup is one bounded OS launcher invocation. A durable
// intent precedes every due attempt. A verified result advances the pinned
// journal proof; key loss, cancellation, uncertain I/O and restart after an
// intent require explicit review. There is no automatic reconciliation.
func TickInstalledBackup(ctx context.Context, target backupschedule.InstalledTarget, clock func() time.Time) (InstalledBackupReport, error) {
	return tickInstalledBackup(ctx, target, clock, backupkey.Load)
}

func tickInstalledBackup(ctx context.Context, target backupschedule.InstalledTarget, clock func() time.Time, load installedKeyLoader) (InstalledBackupReport, error) {
	var report InstalledBackupReport
	if ctx == nil || clock == nil || load == nil {
		return report, ErrPath
	}
	err := backupschedule.WithInstalled(ctx, target, func(s *backupschedule.InstalledSession) error {
		state := s.State()
		report = installedReport(state)
		if state.Pending != nil {
			return backupschedule.ErrInstalledReview
		}
		j, before, err := inspectInstalledJournal(ctx, state)
		if err != nil {
			if errors.Is(err, instance.ErrLocked) {
				report.Status = "source_or_journal_busy"
				return nil
			}
			report.Status = "needs_review"
			return err
		}
		now := clock()
		if now.IsZero() || now.UTC().Truncate(time.Second).Before(before.LastUTC) ||
			now.UTC().Truncate(time.Second).Before(state.LastUTC) {
			report.Status = "needs_review"
			return backupschedule.ErrJournalConflict
		}
		report.NextDueUTC = before.Config.NextDueUTC
		d, err := backupschedule.Plan(before.Config, now.UTC().Truncate(time.Second), nil)
		if err != nil {
			return err
		}
		if d.Kind == backupschedule.NotDue {
			report.Status = "not_due"
			return nil
		}
		if d.Kind != backupschedule.PlanRun {
			report.Status = "needs_review"
			return backupschedule.ErrInstalledReview
		}
		a, kb := installedAuthority(state.Binding.Config), installedKeyBinding(state.Binding)
		var key []byte
		defer func() { clear(key) }()
		resolve := func(ctx context.Context, ref string) ([]byte, error) {
			if ref != a.KeyRef || key != nil {
				return nil, ErrScheduledKeyUnavailable
			}
			var err error
			key, err = load(ctx, kb)
			return key, err
		}
		first := true
		runClock := func() time.Time {
			if first {
				first = false
				return now // the exact occurrence whose intent was persisted
			}
			return clock()
		}
		intentAttempted := false
		_, runErr := runScheduled(ctx, j, state.JournalSequence, a, resolve, runClock, state.JournalSHA256, func(o backupschedule.Occurrence) error {
			if o != d.Occurrence {
				return backupschedule.ErrInstalledReview
			}
			intentAttempted = true
			if err := s.Intent(ctx, o, now); err != nil {
				return err
			}
			report = installedReport(s.State())
			return nil
		})
		clear(key)
		if runErr != nil {
			// A lock denial before intent and key resolution is a known
			// no-effect defer, so normal Core uptime does not fill the ledger.
			if !intentAttempted && errors.Is(runErr, instance.ErrLocked) {
				report.Status = "source_or_journal_busy"
				return nil
			}
			// Other pre-effect failures still stop the schedule for review.
			// If the intent publication itself was uncertain, a second
			// append is forbidden by the poisoned session.
			if !intentAttempted {
				runErr = errors.Join(runErr, s.Intent(ctx, d.Occurrence, now))
			}
			report = installedReport(s.State())
			report.Status = "needs_review"
			return errors.Join(backupschedule.ErrInstalledReview, runErr)
		}
		after, err := InspectScheduled(ctx, j, a)
		if err != nil {
			return errors.Join(backupschedule.ErrInstalledReview, err)
		}
		if after.Sequence != state.JournalSequence+3 || after.Current != nil ||
			len(after.History) != len(before.History)+1 || !after.Config.NextDueUTC.Equal(d.FollowingDue) {
			return backupschedule.ErrInstalledReview
		}
		r := after.History[len(after.History)-1]
		if r.Status != backupschedule.Verified || r.Occurrence != d.Occurrence ||
			r.Receipt == nil || !r.Receipt.ValidFor(r.Occurrence) {
			return backupschedule.ErrInstalledReview
		}
		if err = s.Finish(ctx, d.Occurrence, after, clock()); err != nil {
			return errors.Join(backupschedule.ErrInstalledReview, err)
		}
		report = installedReport(s.State())
		report.NextDueUTC = after.Config.NextDueUTC
		report.Status, report.VerifiedOccurrence = "verified", d.Occurrence.ID
		return nil
	})
	if err != nil && report.Status == "" {
		report.Status = "unavailable"
	}
	return report, err
}
