//go:build windows

package core

import (
	"os"
	"path/filepath"

	"github.com/whiteexcellent/vod-automation/internal/jobs"
	"golang.org/x/sys/windows"
)

func channelArchiveSafeHandle(f *os.File, directory bool) bool {
	var info windows.ByHandleFileInformation
	return windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info) == nil &&
		info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0 &&
		(directory || info.NumberOfLinks == 1)
}

// MoveFileEx without REPLACE_EXISTING publishes the independent staged copy.
// The directory remains open through the move, and WRITE_THROUGH requests
// durable publication. Neither the source nor an existing final is removed.
func publishChannelArchive(root *os.Root, from, to string) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	opened, err := dir.Stat()
	if err != nil || !opened.IsDir() || !channelArchiveSafeHandle(dir, true) {
		return jobs.ErrConflict
	}
	path, err := os.Lstat(root.Name())
	if err != nil || !path.IsDir() || !os.SameFile(path, opened) {
		return jobs.ErrConflict
	}
	a, err := windows.UTF16PtrFromString(filepath.Join(root.Name(), from))
	if err != nil {
		return err
	}
	b, err := windows.UTF16PtrFromString(filepath.Join(root.Name(), to))
	if err != nil {
		return err
	}
	return windows.MoveFileEx(a, b, windows.MOVEFILE_WRITE_THROUGH)
}
