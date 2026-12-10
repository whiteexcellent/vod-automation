//go:build linux

package backup

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func canonicalHandle(f *os.File) (string, error) {
	p, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
	if err != nil || !filepath.IsAbs(p) || strings.HasSuffix(p, " (deleted)") {
		return "", ErrPath
	}
	return filepath.Clean(p), nil
}
func singleLink(f *os.File) error {
	st, err := f.Stat()
	if err != nil {
		return err
	}
	v, ok := st.Sys().(*syscall.Stat_t)
	if !ok || v.Nlink != 1 {
		return ErrPath
	}
	return nil
}
func samePath(a, b string) bool { return filepath.Clean(a) == filepath.Clean(b) }
func localVolume(p string) bool { return filepath.IsAbs(p) }
func publishNoReplace(src, dst string) error {
	return unix.Renameat2(unix.AT_FDCWD, src, unix.AT_FDCWD, dst, unix.RENAME_NOREPLACE)
}
