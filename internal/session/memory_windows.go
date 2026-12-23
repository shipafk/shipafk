package session

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var globalMemoryStatusEx = windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalMemoryStatusEx")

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

// systemMemory is the physical memory in bytes that is available.
func systemMemory() (uint64, error) {
	if err := globalMemoryStatusEx.Find(); err != nil {
		return 0, err
	}
	var st memoryStatusEx
	st.length = uint32(unsafe.Sizeof(st))
	if ok, _, err := globalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&st))); ok == 0 {
		return 0, err
	}
	return st.availPhys, nil
}
