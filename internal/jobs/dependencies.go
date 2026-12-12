package jobs

import (
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
)

// DependencyStatus reports only the prerequisites, separately from scheduling,
// global pause and the job's own lifecycle.
type DependencyStatus string

const (
	DependenciesReady   DependencyStatus = "ready"
	DependenciesWaiting DependencyStatus = "waiting"
	DependenciesBlocked DependencyStatus = "blocked"
)

const MaxJobDependencies = 64

func normalizeDependencies(ids []string) ([]string, error) {
	if len(ids) > MaxJobDependencies {
		return nil, fmt.Errorf("%w: too many prerequisites", ErrInvalid)
	}
	normalized := append([]string(nil), ids...)
	for _, id := range normalized {
		if len(id) != 32 || strings.ToLower(id) != id {
			return nil, fmt.Errorf("%w: invalid prerequisite ID", ErrInvalid)
		}
		if _, err := hex.DecodeString(id); err != nil {
			return nil, fmt.Errorf("%w: invalid prerequisite ID", ErrInvalid)
		}
	}
	slices.Sort(normalized)
	return slices.Compact(normalized), nil
}

func sameDependencies(a, b []string) bool             { return slices.Equal(a, b) }
func containsDependency(ids []string, id string) bool { return slices.Contains(ids, id) }

// The left join deliberately fails closed even if a database was corrupted or
// an unsupported writer disabled foreign keys. A successful but canceled job
// must not authorize downstream effects (e.g. a late download completion).
const dependencyUnreadySQL = `EXISTS(
 SELECT 1 FROM job_dependencies d LEFT JOIN jobs p ON p.id=d.prerequisite_id
 WHERE d.job_id=jobs.id AND (p.id IS NULL OR p.state<>'succeeded' OR p.cancel_requested<>0))`

const dependencyBlockedSQL = `EXISTS(
 SELECT 1 FROM job_dependencies d LEFT JOIN jobs p ON p.id=d.prerequisite_id
 WHERE d.job_id=jobs.id AND (p.id IS NULL OR p.state IN ('failed','canceled') OR (p.state='succeeded' AND p.cancel_requested<>0)))`

const dependencyColumns = `(SELECT json_group_array(d.prerequisite_id ORDER BY d.prerequisite_id) FROM job_dependencies d WHERE d.job_id=jobs.id),
 CASE WHEN ` + dependencyBlockedSQL + ` THEN 'blocked' WHEN ` + dependencyUnreadySQL + ` THEN 'waiting' ELSE 'ready' END`

// addDependencies is called only inside the same write transaction that has
// inserted a new job. The prerequisite must already exist. Existing jobs can
// never have their edges changed; consequently valid API calls cannot form
// a cycle, including concurrent creates and idempotency-key replays.
func addDependencies(ctx context.Context, tx *sql.Tx, id string, prerequisites []string) error {
	for _, prerequisite := range prerequisites {
		if prerequisite == id {
			return fmt.Errorf("%w: self dependency", ErrInvalid)
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO job_dependencies(job_id,prerequisite_id)
 SELECT ?,id FROM jobs WHERE id=?`, id, prerequisite)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("%w: prerequisite does not exist", ErrNotFound)
		}
	}
	return nil
}

const failedDependencyMessage = "A prerequisite failed or was canceled; this job was not started."

// Newly created jobs with irreversibly failed prerequisites are retained under
// their original ID, but will never start. Reviewable or space-limited
// prerequisites remain waiting until they are reconciled successfully.
func failNewBlockedJob(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `UPDATE jobs SET state='failed',error=? WHERE id=? AND state='queued'
 AND attempts=0 AND `+dependencyBlockedSQL, failedDependencyMessage, id)
	return err
}

// Propagate a terminal failure in the parent transaction. Only never-started
// descendants may be failed automatically; previous/ambiguous effects retain
// their original state and evidence. UNION deduplicates converging paths and
// terminates even if the graph is corrupted by a writer outside this API.
func failDependentJobs(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `WITH RECURSIVE blocked(id) AS (
 SELECT d.job_id FROM job_dependencies d JOIN jobs p ON p.id=d.prerequisite_id
 JOIN jobs j ON j.id=d.job_id
 WHERE d.prerequisite_id=? AND (p.state IN ('failed','canceled') OR (p.state='succeeded' AND p.cancel_requested<>0))
 AND j.state='queued' AND j.attempts=0
 UNION
 SELECT d.job_id FROM blocked b JOIN job_dependencies d ON d.prerequisite_id=b.id
 JOIN jobs j ON j.id=d.job_id WHERE j.state='queued' AND j.attempts=0
 )
 UPDATE jobs SET state='failed',error=?,updated_ms=MAX(updated_ms,CAST(unixepoch('subsec')*1000 AS INTEGER))
 WHERE id IN (SELECT id FROM blocked) AND state='queued' AND attempts=0`, id, failedDependencyMessage)
	return err
}
