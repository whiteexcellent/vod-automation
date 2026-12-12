package backup

import (
	"context"

	"github.com/whiteexcellent/vod-automation/internal/backupschedule"
)

// WithScheduledKeyAuthority holds the native journal lock while an explicit
// local key status/provisioning action executes. The callback receives no
// mutable journal session, cannot change schedule policy, and must use only
// independently approved paths and identity. Pending occurrences remain
// fenced; reprovisioning the same committed recovery key is not reconciliation.
func WithScheduledKeyAuthority(ctx context.Context, j *backupschedule.Journal, expected uint64, authority ScheduledAuthority, action func(context.Context) error) error {
	if ctx == nil || j == nil || action == nil {
		return ErrPath
	}
	return j.WithSession(ctx, func(s *backupschedule.Session) error {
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
		if err := ctx.Err(); err != nil {
			return err
		}
		return action(ctx)
	})
}
