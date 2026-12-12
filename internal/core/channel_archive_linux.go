//go:build linux

package core

import (
	"os"

	"golang.org/x/sys/unix"
)

func channelArchiveSafeHandle(f *os.File, directory bool) bool {
	var info unix.Stat_t
	return unix.Fstat(int(f.Fd()), &info) == nil && (directory || info.Nlink == 1)
}

// Rename relative to the held directory descriptor. RENAME_NOREPLACE is
// essential: an unsupported filesystem fails closed, never uses os.Rename.
func publishChannelArchive(root *os.Root, from, to string) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	if err = unix.Renameat2(int(dir.Fd()), from, int(dir.Fd()), to, unix.RENAME_NOREPLACE); err != nil {
		return err
	}
	return dir.Sync()
}
