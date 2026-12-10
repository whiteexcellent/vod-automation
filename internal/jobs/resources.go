package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/whiteexcellent/vod-automation/internal/resource"
)

const resourceKey = "resource_profile_v1"

func (s *Store) Resources(ctx context.Context) (resource.Settings, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key=?", resourceKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return resource.Default(), nil
	}
	if err != nil {
		return resource.Settings{}, err
	}
	var v resource.Settings
	if err = json.Unmarshal([]byte(raw), &v); err != nil || v.Validate() != nil {
		return resource.Settings{}, errors.New("invalid persisted resource settings")
	}
	return v, nil
}
func (s *Store) SetResources(ctx context.Context, v resource.Settings) error {
	if v.Validate() != nil {
		return ErrInvalid
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", resourceKey, string(raw))
	return err
}

// Change the profile without overwriting the configured transfer limits.
func (s *Store) SetResourceProfile(ctx context.Context, profile string) (resource.Settings, error) {
	if (resource.Settings{Profile: profile}).Validate() != nil {
		return resource.Settings{}, ErrInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return resource.Settings{}, err
	}
	defer tx.Rollback()
	var raw string
	v := resource.Default()
	err = tx.QueryRowContext(ctx, "SELECT value FROM settings WHERE key=?", resourceKey).Scan(&raw)
	if err == nil {
		if err = json.Unmarshal([]byte(raw), &v); err != nil || v.Validate() != nil {
			return resource.Settings{}, errors.New("invalid persisted resource settings")
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return resource.Settings{}, err
	}
	v.Profile = profile
	b, err := json.Marshal(v)
	if err != nil {
		return resource.Settings{}, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", resourceKey, string(b)); err != nil {
		return resource.Settings{}, err
	}
	if err = tx.Commit(); err != nil {
		return resource.Settings{}, err
	}
	return v, nil
}
