//go:build windows

package composition

import "syscall"

// MoveFile refuses an existing destination. The staging directory is a
// sibling, so the move is within the same volume.
func publish(temp, target string) error {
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
