//go:build windows

package adminauth

import (
	"errors"
	"math"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// Hold both directory chains and the existing SQLite and Core lock files.
// The Core lock needs write sharing for instance.Acquire. Reject DB writers
// for the entire immutable read, including the interval before acquisition.
type windowsOfflinePaths struct {
	dirs         windowsVerifier
	db, lock     *os.File
	dbID, lockID string
}

func openOfflinePaths(c StoreConfig) (OfflinePathGuard, error) {
	if err := ValidateStoreConfig(c); err != nil {
		return nil, err
	}
	p := &windowsOfflinePaths{}
	fail := func(err error) (OfflinePathGuard, error) { _ = p.Close(); return nil, err }
	var err error
	b := &p.dirs
	if b.sid, err = currentSID(); err != nil {
		return fail(err)
	}
	if b.root, err = openWindowsDirs(c.Root, b.sid, true); err != nil {
		return fail(err)
	}
	if b.data, err = openWindowsDirs(c.DataDir, b.sid, false); err != nil {
		return fail(err)
	}
	if err = b.checkDirs(); err != nil {
		return fail(err)
	}
	pin := func(name string, share uint32, limit int64) (*os.File, string, error) {
		path := filepath.Join(c.DataDir, name)
		f, err := winOpen(path, windows.GENERIC_READ|windows.READ_CONTROL, share, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, nil)
		if err != nil {
			return nil, "", windowsStoreOpenError(err, ErrStoreUnsafe)
		}
		id, err := windowsFileIdentity(f, path, false, b.sid, false, true, limit)
		if err != nil {
			_ = f.Close()
			return nil, "", err
		}
		return f, id, nil
	}
	if p.db, p.dbID, err = pin("studio.sqlite", windows.FILE_SHARE_READ, math.MaxInt64); err != nil {
		return fail(err)
	}
	if p.lock, p.lockID, err = pin("core.lock", windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, 0); err != nil {
		return fail(err)
	}
	if err = p.Check(); err != nil {
		return fail(err)
	}
	return p, nil
}

func (p *windowsOfflinePaths) Check() error {
	if p == nil || p.db == nil || p.lock == nil || p.dirs.checkDirs() != nil {
		return ErrStoreUnsafe
	}
	dir := p.dirs.dataDir().path
	for _, v := range []struct {
		name, id string
		f        *os.File
		limit    int64
	}{
		{"studio.sqlite", p.dbID, p.db, math.MaxInt64},
		{"core.lock", p.lockID, p.lock, 0},
	} {
		path := filepath.Join(dir, v.name)
		id, err := windowsFileIdentity(v.f, path, false, p.dirs.sid, false, true, v.limit)
		if err != nil || id != v.id {
			return ErrStoreUnsafe
		}
		named, err := windowsNamedIdentity(path, false, p.dirs.sid, false, true, v.limit)
		if err != nil || named != id {
			return ErrStoreUnsafe
		}
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(filepath.Join(dir, "studio.sqlite"+suffix)); !errors.Is(err, os.ErrNotExist) {
			return ErrStoreReview
		}
	}
	return nil
}

func (p *windowsOfflinePaths) Close() error {
	var err error
	for _, f := range []*os.File{p.lock, p.db} {
		if f != nil {
			err = errors.Join(err, f.Close())
		}
	}
	p.db, p.lock = nil, nil
	if errors.Join(err, p.dirs.close()) != nil {
		return ErrStoreIO
	}
	return nil
}
