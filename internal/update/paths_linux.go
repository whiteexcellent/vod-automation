//go:build linux

package update

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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
	if !ok || info.Nlink != 1 {
		return ErrInvalid
	}
	real, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
	if err != nil || protectedPath(real) || real != path {
		return ErrInvalid
	}
	return nil
}
