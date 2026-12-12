//go:build windows

package diagnostics

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

func samePath(a, b string) bool { return strings.EqualFold(filepath.Clean(a), filepath.Clean(b)) }

func plainDirectory(st os.FileInfo) bool {
	info, ok := st.Sys().(*syscall.Win32FileAttributeData)
	return ok && st.IsDir() && info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0
}

func localVolume(p string) bool {
	v := filepath.VolumeName(p)
	if len(v) != 2 || v[1] != ':' || !(v[0] >= 'A' && v[0] <= 'Z' || v[0] >= 'a' && v[0] <= 'z') {
		return false
	}
	root, err := windows.UTF16PtrFromString(v + "\\")
	if err != nil {
		return false
	}
	// Only local fixed, removable or RAM disks; not mapped network shares.
	kind := windows.GetDriveType(root)
	return kind == 2 || kind == 3 || kind == 6
}

func checkDirectory(f *os.File, expected string) bool {
	h := windows.Handle(f.Fd())
	var info windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &info) != nil || info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false
	}
	buf := make([]uint16, 32768)
	n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 2)
	if err != nil || n == 0 || n >= uint32(len(buf)) {
		return false
	}
	for _, part := range strings.Split(windows.UTF16ToString(buf[:n]), "\\") {
		if strings.EqualFold(strings.TrimRight(part, " ."), ".legacy-local") {
			return false
		}
	}
	n, err = windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
	if err != nil || n == 0 || n >= uint32(len(buf)) {
		return false
	}
	p := windows.UTF16ToString(buf[:n])
	const prefix = "\\\\?\\"
	if !strings.HasPrefix(p, prefix) {
		return false
	}
	p = strings.TrimPrefix(p, prefix)
	return validPath(p) && localVolume(p) && samePath(p, expected)
}

func singleLink(f *os.File) bool {
	var info windows.ByHandleFileInformation
	return windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info) == nil && info.NumberOfLinks == 1 && info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) == 0
}

// Windows does not expose portable directory fsync through os.File.Sync.
// The stage is synced before the atomic name addition; no power-loss guarantee
// for the directory entry is made on Windows.
func syncDirectory(*os.Root) bool { return true }
