package jobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Core holds its instance lock when upgrading. VACUUM INTO takes a consistent
// SQLite snapshot including committed WAL records without loading the DB into Go.
func (s *Store) backupBeforeMigration(ctx context.Context, path string, version int) error {
	dir, err := os.MkdirTemp(filepath.Dir(path), fmt.Sprintf("before-schema-%d-", version))
	if err != nil {
		return err
	}
	name := filepath.Join(dir, filepath.Base(path))
	verified := false
	defer func() {
		if !verified {
			os.Remove(name)
			os.Remove(dir)
		}
	}()
	file, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	if _, err = s.db.ExecContext(ctx, "VACUUM main INTO ?", filepath.ToSlash(name)); err != nil {
		return err
	}
	snapshot, err := sql.Open("sqlite", filepath.ToSlash(name))
	if err != nil {
		return err
	}
	defer snapshot.Close()
	var integrity string
	var savedVersion int
	if err := snapshot.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&integrity); err != nil {
		return err
	}
	if err := snapshot.QueryRowContext(ctx, "PRAGMA user_version").Scan(&savedVersion); err != nil {
		return err
	}
	if integrity != "ok" || savedVersion != version {
		return errors.New("snapshot failed verification")
	}
	// Persist the verified bytes before permitting schema changes in the source.
	f, err := os.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	err = f.Sync()
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return errors.Join(err, closeErr)
	}
	verified = true
	return nil
}
