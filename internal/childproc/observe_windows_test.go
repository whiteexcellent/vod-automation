//go:build windows

package childproc

import (
	"fmt"
	"golang.org/x/sys/windows"
)

func observeChildExit(pid int) (func() error, error) {
	h, e := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(pid))
	if e != nil {
		return nil, e
	}
	return func() error {
		defer windows.CloseHandle(h)
		result, e := windows.WaitForSingleObject(h, 5000)
		if e != nil {
			return e
		}
		if result != windows.WAIT_OBJECT_0 {
			_ = windows.TerminateProcess(h, 1)
			return fmt.Errorf("wait result %d", result)
		}
		return nil
	}, nil
}
