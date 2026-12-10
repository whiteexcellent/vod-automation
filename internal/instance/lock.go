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
	if s, err := os.Lstat(p); err == nil && !s.Mode().IsRegular() {
		return nil, errors.New("invalid core lock file")
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = lockFile(f); err != nil {
		f.Close()
		return nil, err
	}
	return &Lock{file: f}, nil
}
func (l *Lock) Close() error { return l.file.Close() }
