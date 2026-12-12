// Package instance enforces one active core per data directory. The OS releases
// the lock on exit or crash; the empty lock file may remain.
package instance

import (
	"errors"
	"os"
	"path/filepath"
)

var ErrLocked = errors.New("data directory is already in use by another VOD Core")

type Lock struct{ file *os.File }

func Acquire(dir string) (*Lock, error) {
	p := filepath.Join(dir, "core.lock")
	if s, err := os.Lstat(dir); err != nil || !s.IsDir() || s.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("invalid core lock directory")
	}
	if s, err := os.Lstat(p); err == nil {
		if !s.Mode().IsRegular() {
			return nil, errors.New("invalid core lock file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	f, err := openLockFile(p)
	if err != nil {
		return nil, err
	}
	if err = lockFile(f); err != nil {
		f.Close()
		return nil, err
	}
	// Confirm the path still identifies the locked file. Never delete or
	// truncate an existing lock: other processes may still own it.
	opened, openErr := f.Stat()
	current, pathErr := os.Lstat(p)
	if openErr != nil || pathErr != nil || !current.Mode().IsRegular() || !os.SameFile(opened, current) {
		f.Close()
		return nil, errors.New("core lock path changed during acquisition")
	}
	return &Lock{file: f}, nil
}
func (l *Lock) Close() error { return l.file.Close() }
