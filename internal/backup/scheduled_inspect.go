package backup

import (
	"context"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/backupschedule"
)

// InspectScheduled reads the exact independently authorized schedule. It is
// useful even if the source or destination is currently unavailable. It does
// not infer authorization from journal contents or authenticate archives.
func InspectScheduled(ctx context.Context, j *backupschedule.Journal, authority ScheduledAuthority) (backupschedule.JournalState, error) {
	if ctx == nil || j == nil {
		return backupschedule.JournalState{}, ErrPath
	}
	var result backupschedule.JournalState
	err := j.WithSession(ctx, func(s *backupschedule.Session) error {
		state, err := s.Snapshot(ctx)
		if err != nil {
			return err
		}
		if !authority.matches(state.Config) {
			return ErrScheduledAuthority
		}
		result = state
		return nil
	})
	if err != nil {
		return backupschedule.JournalState{}, err
	}
	return result, nil
}

// ConfigureScheduled only changes scheduling policy and increments its
// revision. Identity, paths, mode and key reference cannot be silently
// substituted. The native journal lock and sequence fence cover the entire
// transition; a pending occurrence must be resolved first.
func ConfigureScheduled(ctx context.Context, j *backupschedule.Journal, expected uint64, authority ScheduledAuthority, enabled bool, interval time.Duration, nextDue time.Time, maxVerified int, now time.Time) (backupschedule.JournalState, error) {
	if ctx == nil || j == nil {
		return backupschedule.JournalState{}, ErrPath
	}
	var result backupschedule.JournalState
	err := j.WithSession(ctx, func(s *backupschedule.Session) error {
		state, err := s.Snapshot(ctx)
		if err != nil {
			return err
		}
		if !authority.matches(state.Config) {
			return ErrScheduledAuthority
		}
		if state.Sequence != expected || state.Current != nil || state.Config.Revision == ^uint64(0) {
			return backupschedule.ErrJournalConflict
		}
		c := state.Config
		c.Revision++
		c.Enabled, c.Interval, c.NextDueUTC, c.MaxVerified = enabled, interval, nextDue, maxVerified
		result, err = s.Configure(ctx, expected, c, now)
		return err
	})
	if err != nil {
		return backupschedule.JournalState{}, err
	}
	return result, nil
}

// ScheduledRetentionAdvice never deletes, moves or verifies files. It derives
// only historical, verified receipts in the current revision and mode under
// an exact sequence and independently supplied authority. Older revisions,
// abandoned occurrences and unknown files are protected from this advice.
// Even an advised candidate must be independently authenticated before any
// future manual retention action; there is no deletion authority here.
func ScheduledRetentionAdvice(ctx context.Context, j *backupschedule.Journal, expected uint64, authority ScheduledAuthority) ([]backupschedule.VerifiedArchive, error) {
	if ctx == nil || j == nil {
		return nil, ErrPath
	}
	var result []backupschedule.VerifiedArchive
	err := j.WithSession(ctx, func(s *backupschedule.Session) error {
		state, err := s.Snapshot(ctx)
		if err != nil {
			return err
		}
		if !authority.matches(state.Config) {
			return ErrScheduledAuthority
		}
		if state.Sequence != expected {
			return backupschedule.ErrJournalConflict
		}
		if state.Current != nil {
			return ErrScheduledReview
		}
		if err := s.CheckPaths(ctx, expected, false); err != nil {
			return err
		}
		ledger := make([]backupschedule.VerifiedArchive, 0, len(state.History))
		for _, r := range state.History {
			if r.Status != backupschedule.Verified || r.Receipt == nil ||
				r.Occurrence.Revision != state.Config.Revision || r.Occurrence.Mode != state.Config.Mode {
				continue
			}
			if !r.Receipt.ValidFor(r.Occurrence) {
				return backupschedule.ErrJournalInvalid
			}
			ledger = append(ledger, backupschedule.VerifiedArchive{
				Occurrence: r.Occurrence, ArchiveSHA256: r.Receipt.CiphertextSHA256,
				CompletedUTC: r.UpdatedUTC,
			})
		}
		result, err = backupschedule.RetentionCandidates(state.Config, ledger)
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
