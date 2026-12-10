//go:build windows

package backup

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
	root, err := windows.UTF16PtrFromString(v + string(byte(92)))
	if err != nil {
		return false
	}
	kind := windows.GetDriveType(root)
	// DRIVE_REMOVABLE=2, DRIVE_FIXED=3, DRIVE_RAMDISK=6. Do not
	// follow UNC paths, mapped network drives or DOS device namespaces.
	return kind == 2 || kind == 3 || kind == 6
}

func canonicalHandle(f *os.File) (string, error) {
	buf := make([]uint16, 32768)
	// VOLUME_NAME_NT (2) checks the physical NT device path as well as
	// the DOS spelling. A substituted drive must not hide a legacy path.
	ntLen, ntErr := windows.GetFinalPathNameByHandle(windows.Handle(f.Fd()), &buf[0], uint32(len(buf)), 2)
	if ntErr != nil || ntLen == 0 || ntLen >= uint32(len(buf)) || protectedPath(windows.UTF16ToString(buf[:ntLen])) {
		return "", ErrPath
	}
	n, err := windows.GetFinalPathNameByHandle(windows.Handle(f.Fd()), &buf[0], uint32(len(buf)), 0)
	if err != nil || n == 0 || n >= uint32(len(buf)) {
		return "", ErrPath
	}
	p := windows.UTF16ToString(buf[:n])
	// Local disk only. Reject UNC/network shares and unusual namespace paths.
	prefix := string([]byte{92, 92, 63, 92})
	if !strings.HasPrefix(p, prefix) || strings.HasPrefix(strings.ToUpper(p), prefix+"UNC"+string(byte(92))) {
		return "", ErrPath
	}
	p = strings.TrimPrefix(p, prefix)
	if len(p) < 3 || p[1] != ':' || p[2] != '\\' {
		return "", ErrPath
	}
	return filepath.Clean(p), nil
}
func singleLink(f *os.File) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info); err != nil {
		return err
	}
	if info.NumberOfLinks != 1 || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return ErrPath
	}
	return nil
}
func samePath(a, b string) bool { return strings.EqualFold(filepath.Clean(a), filepath.Clean(b)) }
func publishNoReplace(src, dst string) error {
	a, err := windows.UTF16PtrFromString(src)
	if err != nil {
		return err
	}
	b, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		return err
	}
	return windows.MoveFile(a, b) // no REPLACE_EXISTING flag
}
