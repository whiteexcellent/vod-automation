//go:build windows

package media

import "syscall"

// MoveFile never replaces an existing destination and works across Windows
// filesystems that do not support hard links. The temporary file is a sibling
// of the final file, so this move does not need a cross-volume copy.
func publishFile(temp, target string) error {
	from, err := syscall.UTF16PtrFromString(temp)
	if err != nil {
		return err
	}
	to, err := syscall.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	return syscall.MoveFile(from, to)
}
