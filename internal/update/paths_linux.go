//go:build linux

package update

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func localVolume(p string) bool {
	return filepath.IsAbs(p) && !strings.HasPrefix(p, "//")
}

func checkLocalHandle(f *os.File, path string) error {
	st, err := f.Stat()
	if err != nil {
		return ErrInvalid
	}
	info, ok := st.Sys().(*syscall.Stat_t)
	if !ok || info.Nlink != 1 || !linuxLocalFilesystem(f) {
		return ErrInvalid
	}
	real, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
	if err != nil || protectedPath(real) || real != path {
		return ErrInvalid
	}
	return nil
}

// Fail closed for network, FUSE and unrecognized filesystems. The caller
// still owns the choice of a genuinely local, private volume: a filesystem
// magic value cannot establish the physical backing of a bind/overlay mount.
func linuxLocalFilesystem(f *os.File) bool {
	var st unix.Statfs_t
	if unix.Fstatfs(int(f.Fd()), &st) != nil {
		return false
	}
	switch uint32(st.Type) {
	case 0xef53, // ext2/3/4
		0x58465342, // XFS
		0x9123683e, // Btrfs
		0x01021994, // tmpfs
		0x858458f6, // ramfs
		0x794c7630, // overlayfs
		0xf2f52010, // F2FS
		0x4d44,     // FAT
		0x2011bab0, // exFAT
		0x5346544e, // native NTFS
		0x2fc12fc1: // ZFS
		return true
	default:
		return false
	}
}
