//go:build windows

package update

import (
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

func safeUpdateDirHandle(f *os.File, path string) bool {
	handle := windows.Handle(f.Fd())
	var info windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(handle, &info) != nil ||
		info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 ||
		info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false
	}
	buf := make([]uint16, 32768)
	n, err := windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), 2)
	if err != nil || n == 0 || n >= uint32(len(buf)) || protectedPath(windows.UTF16ToString(buf[:n])) {
		return false
	}
	n, err = windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), 0)
	if err != nil || n == 0 || n >= uint32(len(buf)) {
		return false
	}
	real := windows.UTF16ToString(buf[:n])
	const prefix = "\\\\?\\"
	if !strings.HasPrefix(real, prefix) {
		return false
	}
	real = strings.TrimPrefix(real, prefix)
	return !protectedPath(real) && localVolume(real) && strings.EqualFold(real, path)
}

func lockOffline(f *os.File) error {
	var ov windows.Overlapped
	return windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ov)
}
func unlockOffline(f *os.File) {
	var ov windows.Overlapped
	_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ov)
}

// File contents are synced; Windows directory metadata power-loss durability
// is not asserted. Every restart rechecks all signed bytes and exact records.
func syncOfflineDir(root *os.Root) error { return checkDir(root) }

func offlineFreeBytes(root *os.Root) (uint64, error) {
	p, err := windows.UTF16PtrFromString(root.Name())
	if err != nil {
		return 0, err
	}
	var available uint64
	err = windows.GetDiskFreeSpaceEx(p, &available, nil, nil)
	return available, err
}
