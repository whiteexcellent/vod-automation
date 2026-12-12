//go:build windows

// Package childproc contains local media tools so killing Core cannot leave
// an attached encoder writing its private staging directory indefinitely.
package childproc

import (
	"errors"
	"fmt"
	"os/exec"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Run starts a media tool and immediately attaches it to a private,
// non-inheritable kill-on-close Job Object. Failure to attach is fatal; do
// not continue running an uncontained encoder. There is a small OS launch
// window before assignment (no claim of atomic spawn+attach).
func Run(cmd *exec.Cmd) error {
	job, e := windows.CreateJobObject(nil, nil)
	if e != nil {
		return fmt.Errorf("media process containment unavailable: %w", e)
	}
	defer windows.CloseHandle(job)
	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, e = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); e != nil {
		return fmt.Errorf("media process containment configuration: %w", e)
	}
	if e = cmd.Start(); e != nil {
		return e
	}
	p, e := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(cmd.Process.Pid))
	if e == nil {
		e = windows.AssignProcessToJobObject(job, p)
		_ = windows.CloseHandle(p)
	}
	if e != nil {
		// A very short process may already have exited, but its containment
		// cannot be proven. Reap it and fail closed.
		killErr := cmd.Process.Kill()
		waitErr := cmd.Wait()
		return errors.Join(fmt.Errorf("media process could not be contained: %w", e), killErr, waitErr)
	}
	return cmd.Wait()
}
