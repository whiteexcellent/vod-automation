//go:build windows

package backup

import (
	"errors"
	"golang.org/x/sys/windows"
)

func publishScheduledNoReplace(src, dst string) error {
	a, err := windows.UTF16PtrFromString(src)
	if err != nil {
		return ErrPath
	}
	b, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		return ErrPath
	}
	// No COPY_ALLOWED or REPLACE_EXISTING. Request write-through for the
	// same-volume final rename before the completion journal record.
	err = windows.MoveFileEx(a, b, windows.MOVEFILE_WRITE_THROUGH)
	if errors.Is(err, windows.ERROR_FILE_EXISTS) || errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return ErrExists
	}
	return err
}
