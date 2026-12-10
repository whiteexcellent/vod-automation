//go:build windows

package update

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func localVolume(p string) bool {
	v := filepath.VolumeName(p)
	if len(v) != 2 || v[1] != ':' || !(v[0] >= 'a' && v[0] <= 'z' || v[0] >= 'A' && v[0] <= 'Z') {
		return false
	}
	root, err := windows.UTF16PtrFromString(v + "\\")
	if err != nil {
		return false
	}
	kind := windows.GetDriveType(root)
	return kind == 2 || kind == 3 || kind == 6 // removable, fixed, RAM disk
}

func checkLocalHandle(f *os.File, path string) error {
	handle := windows.Handle(f.Fd())
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil ||
		info.NumberOfLinks != 1 || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return ErrInvalid
	}
	buf := make([]uint16, 32768)
	// Inspect the physical NT spelling too: a substituted drive can hide an
	// excluded directory in the normal DOS spelling.
	n, err := windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), 2)
	if err != nil || n == 0 || n >= uint32(len(buf)) || protectedPath(windows.UTF16ToString(buf[:n])) {
		return ErrInvalid
	}
	n, err = windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), 0)
	if err != nil || n == 0 || n >= uint32(len(buf)) {
		return ErrInvalid
	}
	real := windows.UTF16ToString(buf[:n])
	const prefix = "\\\\?\\"
	if !strings.HasPrefix(real, prefix) {
		return ErrInvalid
	}
	real = strings.TrimPrefix(real, prefix)
	if protectedPath(real) || !localVolume(real) || !strings.EqualFold(real, path) {
		return ErrInvalid
	}
	return nil
}
