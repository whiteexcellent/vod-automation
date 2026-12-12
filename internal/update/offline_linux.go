//go:build linux

package update

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func safeUpdateDirHandle(f *os.File, path string) bool {
	info, err := f.Stat()
	if err != nil || !info.IsDir() || !linuxLocalFilesystem(f) {
		return false
	}
	real, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
	return err == nil && real == path && !protectedPath(real)
}

func lockOffline(f *os.File) error {
	return unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
}
func unlockOffline(f *os.File) {
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
}

func syncOfflineDir(root *os.Root) error {
	f, err := root.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func offlineFreeBytes(root *os.Root) (uint64, error) {
	f, err := root.Open(".")
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var st unix.Statfs_t
	if err = unix.Fstatfs(int(f.Fd()), &st); err != nil {
		return 0, err
	}
	if st.Bsize <= 0 {
		return 0, ErrInvalid
	}
	b := uint64(st.Bsize)
	if st.Bavail > ^uint64(0)/b {
		return ^uint64(0), nil
	}
	return st.Bavail * b, nil
}
