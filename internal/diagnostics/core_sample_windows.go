//go:build windows

package diagnostics

import (
	"golang.org/x/sys/windows"
	"runtime"
	"sync"
	"time"
	"unsafe"
)

type memoryCounters struct {
	Size, Faults                                                                       uint32
	Peak, WorkingSet, PagedPeak, Paged, NonPagedPeak, NonPaged, Pagefile, PagefilePeak uintptr
}

var getMemory = windows.NewLazySystemDLL("psapi.dll").NewProc("GetProcessMemoryInfo")

// WindowsCoreSampler is called by a background producer. Snapshot never probes.
type WindowsCoreSampler struct {
	mu    sync.Mutex
	last  time.Time
	ticks uint64
}

func (s *WindowsCoreSampler) Sample(store *HealthStore) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	proc := windows.CurrentProcess()
	var mem memoryCounters
	mem.Size = uint32(unsafe.Sizeof(mem))
	ok, _, _ := getMemory.Call(uintptr(proc), uintptr(unsafe.Pointer(&mem)), uintptr(mem.Size))
	store.Observe(ResidentBytes, uint64(mem.WorkingSet), now, ok != 0)
	var create, exit, kernel, user windows.Filetime
	if windows.GetProcessTimes(proc, &create, &exit, &kernel, &user) != nil {
		s.last = time.Time{}
		store.Observe(CPUPercent, 0, now, false)
		return
	}
	ticks := (uint64(kernel.HighDateTime)<<32 | uint64(kernel.LowDateTime)) + (uint64(user.HighDateTime)<<32 | uint64(user.LowDateTime))
	if !s.last.IsZero() && ticks >= s.ticks && now.After(s.last) {
		percent := float64(ticks-s.ticks) * 1e-5 / (now.Sub(s.last).Seconds() * float64(runtime.NumCPU()))
		store.Observe(CPUPercent, uint64(min(100, percent)), now, true)
	}
	s.ticks = ticks
	s.last = now
}

// SampleWindowsDisk queries available bytes for one trusted local data directory.
func SampleWindowsDisk(store *HealthStore, path string, reserve uint64) error {
	if !validPath(path) || !localVolume(path) {
		return ErrInvalid
	}
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return ErrInvalid
	}
	now := time.Now()
	var available, total uint64
	err = windows.GetDiskFreeSpaceEx(ptr, &available, &total, nil)
	store.Observe(DiskTotalBytes, total, now, err == nil)
	store.Observe(DiskReserveBytes, reserve, now, true)
	store.Observe(DiskBytesFree, available, now, err == nil)
	if err != nil {
		return ErrUnavailable
	}
	return nil
}
