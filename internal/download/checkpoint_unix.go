//go:build linux || darwin || freebsd

package download

import (
	"errors"
	"golang.org/x/sys/unix"
	"os"
)

func lockCheckpoint(f *os.File) error { return unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) }
func singleLink(f *os.File) bool {
	var info unix.Stat_t
	return unix.Fstat(int(f.Fd()), &info) == nil && info.Nlink == 1
}
func replaceCheckpoint(from, to string) error { return os.Rename(from, to) }
func syncCheckpointDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
func isDiskFull(err error) bool { return errors.Is(err, unix.ENOSPC) || errors.Is(err, unix.EDQUOT) }
