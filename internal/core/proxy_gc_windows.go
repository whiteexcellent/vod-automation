//go:build windows

package core

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"golang.org/x/sys/windows"
)

func gcLocalVolume(p string) bool {
	v := filepath.VolumeName(p)
	if len(v) != 2 || v[1] != ':' || !(v[0] >= 'a' && v[0] <= 'z' || v[0] >= 'A' && v[0] <= 'Z') {
		return false
	}
	name, err := windows.UTF16PtrFromString(v + "\\")
	if err != nil {
		return false
	}
	kind := windows.GetDriveType(name)
	return kind == 2 || kind == 3 || kind == 6
}

func gcCheckHandle(f *os.File, path string, directory bool) error {
	h := windows.Handle(f.Fd())
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || (!directory && info.NumberOfLinks != 1) {
		return jobs.ErrConflict
	}
	buf := make([]uint16, 32768)
	n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 2)
	if err != nil || n == 0 || n >= uint32(len(buf)) {
		return jobs.ErrConflict
	}
	for _, part := range strings.Split(windows.UTF16ToString(buf[:n]), "\\") {
		if strings.EqualFold(strings.TrimRight(part, " ."), ".legacy-local") {
			return jobs.ErrConflict
		}
	}
	n, err = windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
	if err != nil || n == 0 || n >= uint32(len(buf)) {
		return jobs.ErrConflict
	}
	p := windows.UTF16ToString(buf[:n])
	prefix := string([]byte{92, 92, 63, 92})
	if !strings.HasPrefix(p, prefix) {
		return jobs.ErrConflict
	}
	p = strings.TrimPrefix(p, prefix)
	if !gcPathPartsOK(p) || !strings.EqualFold(filepath.Clean(p), filepath.Clean(path)) {
		return jobs.ErrConflict
	}
	return nil
}

// Request deletion on the exact opened Windows file handle (not a second
// pathname lookup). No write/delete sharing while checking identity.
func gcUnlink(root *os.Root, dir, name string, expected os.FileInfo) error {
	entry, err := root.Lstat(name)
	if err != nil || !entry.Mode().IsRegular() || !os.SameFile(entry, expected) {
		return jobs.ErrConflict
	}
	p := filepath.Join(dir, name)
	path, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(path, windows.DELETE|windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(h), p)
	if f == nil {
		windows.CloseHandle(h)
		return jobs.ErrConflict
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || !os.SameFile(st, expected) || st.Size() != expected.Size() || !st.ModTime().Equal(expected.ModTime()) {
		return jobs.ErrConflict
	}
	if err = gcCheckHandle(f, p, false); err != nil {
		return err
	}
	// FILE_DISPOSITION_INFO is a one-byte BOOLEAN.
	flag := byte(1)
	if err = windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, &flag, 1); err != nil {
		return err
	}
	return f.Close()
}
