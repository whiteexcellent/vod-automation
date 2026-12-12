//go:build linux

package diagnostics

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

func samePath(a, b string) bool          { return filepath.Clean(a) == filepath.Clean(b) }
func localVolume(p string) bool          { return filepath.IsAbs(p) }
func plainDirectory(st os.FileInfo) bool { return st.IsDir() && st.Mode()&os.ModeSymlink == 0 }

func checkDirectory(f *os.File, expected string) bool {
	actual, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
	if err != nil || !validPath(actual) || !samePath(actual, expected) {
		return false
	}
	st, err := f.Stat()
	if err != nil || !st.IsDir() || st.Mode().Perm()&0077 != 0 {
		return false
	}
	info, ok := st.Sys().(*syscall.Stat_t)
	if !ok || info.Uid != uint32(os.Geteuid()) {
		return false
	}
	// Conservative local filesystem allowlist. Unsupported filesystems fail
	// closed rather than writing to an unverified network or FUSE mount.
	var fs unix.Statfs_t
	if unix.Fstatfs(int(f.Fd()), &fs) != nil {
		return false
	}
	switch fs.Type {
	case unix.EXT4_SUPER_MAGIC, unix.XFS_SUPER_MAGIC, unix.BTRFS_SUPER_MAGIC, unix.TMPFS_MAGIC, unix.OVERLAYFS_SUPER_MAGIC:
		return true
	default:
		return false
	}
}

func singleLink(f *os.File) bool {
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return false
	}
	info, ok := st.Sys().(*syscall.Stat_t)
	return ok && info.Nlink == 1
}

func syncDirectory(root *os.Root) bool {
	f, err := root.Open(".")
	if err != nil {
		return false
	}
	syncErr := f.Sync()
	closeErr := f.Close()
	return syncErr == nil && closeErr == nil
}
