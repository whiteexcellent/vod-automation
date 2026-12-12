package backup

import (
	"context"
	"errors"
	"time"

	"github.com/whiteexcellent/vod-automation/internal/backupschedule"
)

const (
	MaxScheduledWatchRuntime = time.Hour
	MaxScheduledWatchRuns    = 8
	scheduledWatchPoll       = 10 * time.Second
)

var ErrScheduledWatchLimits = errors.New("scheduled backup watch requires explicit bounded runtime and run count")

type ScheduledWatchOptions struct {
	MaxRuntime time.Duration
	MaxRuns    int
}

func (o ScheduledWatchOptions) Validate() error {
	if o.MaxRuntime <= 0 || o.MaxRuntime > MaxScheduledWatchRuntime || o.MaxRuns < 1 || o.MaxRuns > MaxScheduledWatchRuns {
		return ErrScheduledWatchLimits
	}
	return nil
}

// ScheduledWatchResult reports only completed, durably verified occurrences.
// A caller receiving an error must inspect the journal before any new
// invocation. A successful idle timeout does not consume an occurrence.
type ScheduledWatchResult struct {
	Sequence    uint64    `json:"sequence"`
	VerifiedIDs []string  `json:"verified_occurrence_ids"`
	StopReason  string    `json:"stop_reason"`
	NextDueUTC  time.Time `json:"next_due_utc"`
}

// WatchScheduled is an explicitly invoked foreground, bounded offline
// supervisor. It never installs a service, enables a disabled schedule,
// changes authorization, repairs an uncertain occurrence, retries a denied
// operation or deletes an archive. The caller must independently authorize
// the installation/data/revision/paths/key reference and provide a recoverable
// key capability for the whole invocation. This function never caches keys.
// A context deadline is cooperative; blocking filesystem operations may
// delay return. Journal/source locks are acquired only for individual checks
// and due operations, never held during idle waits.
func WatchScheduled(ctx context.Context, j *backupschedule.Journal, expected uint64, authority ScheduledAuthority, resolve ScheduledKeyResolver, clock func() time.Time, opts ScheduledWatchOptions) (ScheduledWatchResult, error) {
	return watchScheduled(ctx, j, expected, authority, resolve, clock, opts, waitScheduledWatch)
}

// WatchScheduledWithKeyRelease is for a protected resolver that loads a
// short-lived caller-owned key per occurrence. Release clears that memory
// immediately after RunScheduled returns, including failure, before any
// subsequent journal check or idle wait. The resolver must load afresh.
func WatchScheduledWithKeyRelease(ctx context.Context, j *backupschedule.Journal, expected uint64, authority ScheduledAuthority, resolve ScheduledKeyResolver, release func(), clock func() time.Time, opts ScheduledWatchOptions) (ScheduledWatchResult, error) {
	if release == nil {
		return ScheduledWatchResult{}, ErrPath
	}
	return watchScheduledWithKeyRelease(ctx, j, expected, authority, resolve, release, clock, opts, waitScheduledWatch)
}

func waitScheduledWatch(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// wait is a deterministic test seam; public callers always use a cancellable
// real timer. Every wake reopens the exact journal state and checks its CAS.
func watchScheduled(parent context.Context, j *backupschedule.Journal, expected uint64, authority ScheduledAuthority, resolve ScheduledKeyResolver, clock func() time.Time, opts ScheduledWatchOptions, wait func(context.Context, time.Duration) error) (ScheduledWatchResult, error) {
	return watchScheduledWithKeyRelease(parent, j, expected, authority, resolve, nil, clock, opts, wait)
}

func watchScheduledWithKeyRelease(parent context.Context, j *backupschedule.Journal, expected uint64, authority ScheduledAuthority, resolve ScheduledKeyResolver, release func(), clock func() time.Time, opts ScheduledWatchOptions, wait func(context.Context, time.Duration) error) (ScheduledWatchResult, error) {
	var result ScheduledWatchResult
	if parent == nil || j == nil || clock == nil || wait == nil {
		return result, ErrPath
	}
	if err := opts.Validate(); err != nil {
		return result, err
	}
	if resolve == nil {
		return result, ErrScheduledKeyUnavailable
	}
	ctx, cancel := context.WithTimeout(parent, opts.MaxRuntime)
	defer cancel()
	result.VerifiedIDs = make([]string, 0, opts.MaxRuns)
	var lastClock time.Time
	checkedClock := func() time.Time {
		now := clock()
		if now.IsZero() || now.UTC().Truncate(time.Second).Before(lastClock) {
			return time.Time{}
		}
		lastClock = now.UTC().Truncate(time.Second)
		return now
	}
	for {
		state, err := InspectScheduled(ctx, j, authority)
		if err != nil {
			return result, err
		}
		if state.Sequence != expected {
			return result, backupschedule.ErrJournalConflict
		}
		if state.Current != nil {
			return result, ErrScheduledReview
		}
		result.Sequence, result.NextDueUTC = state.Sequence, state.Config.NextDueUTC
		if !state.Config.Enabled {
			return result, backupschedule.ErrNotDue
		}
		if expected >= backupschedule.MaxJournalRecords-3 {
			return result, backupschedule.ErrJournalLimit
		}
		now := checkedClock()
		if now.IsZero() || now.UTC().Truncate(time.Second).Before(state.LastUTC) {
			return result, backupschedule.ErrJournalConflict
		}
		decision, err := backupschedule.Plan(state.Config, now.UTC().Truncate(time.Second), nil)
		if err != nil {
			return result, err
		}
		if decision.Kind == backupschedule.NotDue {
			delay := min(decision.FollowingDue.Sub(now), scheduledWatchPoll)
			if delay <= 0 {
				return result, backupschedule.ErrJournalConflict
			}
			if err := wait(ctx, delay); err != nil {
				// Only our own window expiry during an idle wait is a
				// clean stop. Parent cancellation or an in-flight failure
				// is always reported as an error.
				if parent.Err() == nil && errors.Is(ctx.Err(), context.DeadlineExceeded) && errors.Is(err, context.DeadlineExceeded) {
					result.StopReason = "runtime_elapsed"
					return result, nil
				}
				return result, err
			}
			continue
		}
		if decision.Kind != backupschedule.PlanRun {
			return result, backupschedule.ErrJournalConflict
		}
		// RunScheduled independently rechecks CAS, authority, due time,
		// source lock, paths and key while holding its journal session.
		// Record the actual admission clock to prove its resulting receipt;
		// the preliminary plan may be stale if a later slot became due.
		var admission time.Time
		runClock := func() time.Time {
			t := checkedClock()
			if admission.IsZero() {
				admission = t
			}
			return t
		}
		_, runErr := RunScheduled(ctx, j, expected, authority, resolve, runClock)
		if release != nil {
			release()
		}
		if runErr != nil {
			return result, runErr // no retry or reconciliation, even for busy Core
		}
		actual, err := backupschedule.Plan(state.Config, admission.UTC().Truncate(time.Second), nil)
		if err != nil || actual.Kind != backupschedule.PlanRun {
			return result, ErrScheduledReview
		}
		after, err := InspectScheduled(ctx, j, authority)
		if err != nil {
			return result, err
		}
		// Exactly begin, prepare, complete must have committed. Refuse to
		// follow a new sequence written by another process between runs.
		if after.Sequence != expected+3 || after.Current != nil ||
			len(after.History) != len(state.History)+1 || !after.Config.NextDueUTC.Equal(actual.FollowingDue) {
			return result, backupschedule.ErrJournalConflict
		}
		record := after.History[len(after.History)-1]
		if record.Status != backupschedule.Verified || record.Occurrence != actual.Occurrence ||
			record.Receipt == nil || !record.Receipt.ValidFor(record.Occurrence) {
			return result, ErrScheduledReview
		}
		expected = after.Sequence
		result.Sequence, result.NextDueUTC = expected, after.Config.NextDueUTC
		result.VerifiedIDs = append(result.VerifiedIDs, record.Occurrence.ID)
		if len(result.VerifiedIDs) == opts.MaxRuns {
			result.StopReason = "run_limit"
			return result, nil
		}
	}
}
