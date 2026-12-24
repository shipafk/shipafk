package status

import (
	"context"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel32             = windows.NewLazySystemDLL("kernel32.dll")
	getSystemTimes       = kernel32.NewProc("GetSystemTimes")
	globalMemoryStatusEx = kernel32.NewProc("GlobalMemoryStatusEx")
	getTickCount64       = kernel32.NewProc("GetTickCount64")
)

// memoryStatusEx is MEMORYSTATUSEX.
type memoryStatusEx struct {
	length               uint32
	memoryLoad           uint32
	totalPhys            uint64
	availPhys            uint64
	totalPageFile        uint64
	availPageFile        uint64
	totalVirtual         uint64
	availVirtual         uint64
	availExtendedVirtual uint64
}

// readSystem asks kernel32 and measures the volume of dataDir.
func readSystem(ctx context.Context, dataDir string, fail failFunc) Metrics {
	m := windowsMetrics(ctx, windowsSource{
		systemTimes: systemTimes,
		memory:      memoryStatus,
		uptime:      sinceBoot,
		wait:        pause,
	}, fail)
	setDisk(&m, dataDir, diskUsage, fail)
	return m
}

func systemTimes() (idle, kernel, user uint64, err error) {
	if err := getSystemTimes.Find(); err != nil {
		return 0, 0, 0, err
	}
	var i, k, u windows.Filetime
	ok, _, err := getSystemTimes.Call(uintptr(unsafe.Pointer(&i)), uintptr(unsafe.Pointer(&k)), uintptr(unsafe.Pointer(&u)))
	if ok == 0 {
		return 0, 0, 0, err
	}
	ticks := func(f windows.Filetime) uint64 { return uint64(f.HighDateTime)<<32 | uint64(f.LowDateTime) }
	return ticks(i), ticks(k), ticks(u), nil
}

func memoryStatus() (total, available uint64, err error) {
	if err := globalMemoryStatusEx.Find(); err != nil {
		return 0, 0, err
	}
	var st memoryStatusEx
	st.length = uint32(unsafe.Sizeof(st))
	if ok, _, err := globalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&st))); ok == 0 {
		return 0, 0, err
	}
	return st.totalPhys, st.availPhys, nil
}

// sinceBoot is GetTickCount64, which fits one register on the 64-bit systems built for.
func sinceBoot() (time.Duration, error) {
	if err := getTickCount64.Find(); err != nil {
		return 0, err
	}
	ms, _, _ := getTickCount64.Call()
	return time.Duration(ms) * time.Millisecond, nil
}

func diskUsage(path string) (available, total uint64, err error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, err
	}
	var free uint64
	if err := windows.GetDiskFreeSpaceEx(p, &available, &total, &free); err != nil {
		return 0, 0, err
	}
	return available, total, nil
}
