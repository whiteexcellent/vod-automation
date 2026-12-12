//go:build linux

package backupschedule

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

func nativeJournalMkdir(path string) error {
	if os.Mkdir(path, 0700) != nil {
		return ErrJournalIO
	}
	parent, err := os.Open(filepath.Dir(path))
	if err != nil {
		return ErrJournalIO
	}
	defer parent.Close()
	if parent.Sync() != nil {
		return ErrJournalIO
	}
	return nil
}

func nativeJournalCheck(f *os.File, path string, dir, private bool) bool {
	canonical, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
	if err != nil || canonical != path {
		return false
	}
	info, err := f.Stat()
	if err != nil || info.IsDir() != dir || !dir && !info.Mode().IsRegular() {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !dir && st.Nlink != 1 {
		return false
	}
	if private && (st.Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0077 != 0) {
		return false
	}
	// Only known local filesystems; do not claim network filesystem CAS.
	var fs unix.Statfs_t
	if unix.Fstatfs(int(f.Fd()), &fs) != nil {
		return false
	}
	switch uint32(fs.Type) {
	case 0xef53, 0x58465342, 0x9123683e, 0x01021994, 0x794c7630: // ext, XFS, Btrfs, tmpfs, overlay
		return true
	default:
		return false
	}
}

func nativeJournalPublish(src, dst string) error {
	if unix.Renameat2(unix.AT_FDCWD, src, unix.AT_FDCWD, dst, unix.RENAME_NOREPLACE) != nil {
		return ErrJournalIO
	}
	dir, err := os.Open(filepath.Dir(dst))
	if err != nil {
		return ErrJournalIO
	}
	defer dir.Close()
	if dir.Sync() != nil {
		return ErrJournalIO
	}
	return nil
}
