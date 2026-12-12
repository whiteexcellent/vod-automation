//go:build windows

package dbscaletest

import (
	"golang.org/x/sys/windows"
	"unsafe"
)

type processMemoryCounters struct {
	Cb, PageFaultCount uint32
	PeakWorkingSetSize, WorkingSetSize, QuotaPeakPagedPoolUsage, QuotaPagedPoolUsage,
	QuotaPeakNonPagedPoolUsage, QuotaNonPagedPoolUsage, PagefileUsage, PeakPagefileUsage uintptr
}

var memoryInfo = windows.NewLazySystemDLL("psapi.dll").NewProc("GetProcessMemoryInfo")

func memory() (current, peak uint64, ok bool) {
	var c processMemoryCounters
	c.Cb = uint32(unsafe.Sizeof(c))
	ret, _, _ := memoryInfo.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&c)), uintptr(c.Cb))
	if ret == 0 {
		return 0, 0, false
	}
	return uint64(c.WorkingSetSize), uint64(c.PeakWorkingSetSize), true
}
