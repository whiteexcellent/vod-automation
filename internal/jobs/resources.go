package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/whiteexcellent/vod-automation/internal/resource"
)

const (
	resourceKey         = "resource_profile_v1"
	resourceRevisionKey = "resource_revision_v1"
)

type resourceQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readResourceSettings(ctx context.Context, q resourceQueryer) (resource.Settings, bool, error) {
	var raw string
	err := q.QueryRowContext(ctx, "SELECT value FROM settings WHERE key=?", resourceKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return resource.Default(), false, nil
	}
	if err != nil {
		return resource.Settings{}, false, err
	}
	v, err := resource.DecodeSettings([]byte(raw))
	if err != nil {
		return resource.Settings{}, false, errors.New("invalid persisted resource settings")
	}
	return v, true, nil
}

func (s *Store) Resources(ctx context.Context) (resource.Settings, error) {
	v, _, err := readResourceSettings(ctx, s.db)
	return v, err
}

func readResourceSnapshot(ctx context.Context, q resourceQueryer) (resource.Snapshot, error) {
	v, exists, err := readResourceSettings(ctx, q)
	if err != nil {
		return resource.Snapshot{}, err
	}
	snapshot := resource.Snapshot{Settings: v}
	if err = q.QueryRowContext(ctx, "SELECT value FROM settings WHERE key='data_id_v1'").Scan(&snapshot.DataID); err != nil {
		return resource.Snapshot{}, err
	}
	if !validChannelID(snapshot.DataID) {
		return resource.Snapshot{}, errors.New("invalid persisted resource database identity")
	}
	var raw string
	err = q.QueryRowContext(ctx, "SELECT value FROM settings WHERE key=?", resourceRevisionKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return snapshot, nil
	}
	if err != nil {
		return resource.Snapshot{}, err
	}
	rev, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || rev < 1 || rev > resource.MaxRevision || strconv.FormatInt(rev, 10) != raw || !exists {
		return resource.Snapshot{}, errors.New("invalid persisted resource revision")
	}
	snapshot.Revision = rev
	return snapshot, nil
}

// ResourceSnapshot reads settings, revision and database identity from one
// SQLite snapshot, with no initialization or migration side effect.
func (s *Store) ResourceSnapshot(ctx context.Context) (resource.Snapshot, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return resource.Snapshot{}, err
	}
	defer tx.Rollback()
	v, err := readResourceSnapshot(ctx, tx)
	if err != nil {
		return resource.Snapshot{}, err
	}
	if err = tx.Commit(); err != nil {
		return resource.Snapshot{}, err
	}
	return v, nil
}

// PatchResources merges only explicit settings under the shared SQLite write
// fence. A modern patch must match both data identity and revision, even if
// its requested changes would be a no-op. Legacy edits may omit the identity.
func (s *Store) PatchResources(ctx context.Context, expectedDataID string, patch resource.Patch) (resource.Snapshot, error) {
	return s.patchResources(ctx, expectedDataID, patch, false)
}

// PatchResourcesWithUnaccountedRemote prevents enabling advanced transfer
// policy while a separately leased remote role can transfer without the local
// ledger. The merge, revision CAS and refusal share one write transaction.
func (s *Store) PatchResourcesWithUnaccountedRemote(ctx context.Context, expectedDataID string, patch resource.Patch) (resource.Snapshot, error) {
	return s.patchResources(ctx, expectedDataID, patch, true)
}

func (s *Store) patchResources(ctx context.Context, expectedDataID string, patch resource.Patch, unaccountedRemote bool) (resource.Snapshot, error) {
	expectedRevision, modern := patch.ExpectedRevision()
	if (modern || expectedDataID != "") && !validChannelID(expectedDataID) {
		return resource.Snapshot{}, ErrInvalid
	}
	return s.editResources(ctx, func(current resource.Snapshot) (resource.Settings, error) {
		if (expectedDataID != "" && current.DataID != expectedDataID) || (modern && current.Revision != expectedRevision) {
			return resource.Settings{}, ErrConflict
		}
		next, err := patch.Apply(current.Settings)
		if err != nil {
			return resource.Settings{}, ErrInvalid
		}
		if unaccountedRemote && resourceBudgetPolicyConfigured(next) {
			return resource.Settings{}, ErrConflict
		}
		return next, nil
	})
}

// SetResources is a trusted full replacement for internal callers, not an
// HTTP or legacy-client API. It participates in the same revision fence.
func (s *Store) SetResources(ctx context.Context, v resource.Settings) error {
	_, err := s.editResources(ctx, func(current resource.Snapshot) (resource.Settings, error) {
		return v, nil
	})
	return err
}

// SetResourceProfile changes only the profile (e.g. trusted tray action).
func (s *Store) SetResourceProfile(ctx context.Context, profile string) (resource.Settings, error) {
	v, err := s.SetResourceProfileSnapshot(ctx, "", profile)
	return v.Settings, err
}

// SetResourceProfileSnapshot gives the tray/profile route an atomic response.
// A supplied data identity is checked in the transaction.
func (s *Store) SetResourceProfileSnapshot(ctx context.Context, expectedDataID, profile string) (resource.Snapshot, error) {
	if (resource.Settings{Profile: profile}).Validate() != nil ||
		(expectedDataID != "" && !validChannelID(expectedDataID)) {
		return resource.Snapshot{}, ErrInvalid
	}
	return s.editResources(ctx, func(current resource.Snapshot) (resource.Settings, error) {
		if expectedDataID != "" && current.DataID != expectedDataID {
			return resource.Settings{}, ErrConflict
		}
		v := current.Settings
		v.Profile = profile
		return v, nil
	})
}

func (s *Store) editResources(ctx context.Context, edit func(resource.Snapshot) (resource.Settings, error)) (resource.Snapshot, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return resource.Snapshot{}, err
	}
	defer tx.Rollback()
	if err = fenceStoreWrite(ctx, tx); err != nil {
		return resource.Snapshot{}, err
	}
	current, err := readResourceSnapshot(ctx, tx)
	if err != nil {
		return resource.Snapshot{}, err
	}
	next, err := edit(current)
	if err != nil {
		return resource.Snapshot{}, err
	}
	if next.Validate() != nil {
		return resource.Snapshot{}, ErrInvalid
	}
	if next != current.Settings {
		if current.Revision == resource.MaxRevision {
			return resource.Snapshot{}, ErrConflict
		}
		b, err := json.Marshal(next)
		if err != nil {
			return resource.Snapshot{}, err
		}
		current.Revision++
		const upsert = "INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value"
		if _, err = tx.ExecContext(ctx, upsert, resourceKey, string(b)); err != nil {
			return resource.Snapshot{}, err
		}
		if _, err = tx.ExecContext(ctx, upsert, resourceRevisionKey, strconv.FormatInt(current.Revision, 10)); err != nil {
			return resource.Snapshot{}, err
		}
		current.Settings = next
	}
	if err = tx.Commit(); err != nil {
		return resource.Snapshot{}, err
	}
	return current, nil
}
