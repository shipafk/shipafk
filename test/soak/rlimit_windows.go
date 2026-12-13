//go:build soak && windows

package main

import (
	"os/exec"
	"unsafe"

	"golang.org/x/sys/windows"
)

// raiseNoFile: Windows has no RLIMIT_NOFILE (a process may hold about 16 million handles),
// so there is nothing to raise and 0 means no limit to check. The limit a Windows soak meets
// is the dynamic port range for outbound loopback connections: 16,384 ports by default
// (49152 to 65535), and every pipe costs two (client and accept socket), so about 8,000
// pipes at most; widen it with netsh int ipv4 set dynamicport tcp.
func raiseNoFile() (uint64, error) { return 0, nil }

var getProcessMemoryInfo = windows.NewLazySystemDLL("kernel32.dll").NewProc("K32GetProcessMemoryInfo")

// processMemoryCounters is PROCESS_MEMORY_COUNTERS.
type processMemoryCounters struct {
	cb                         uint32
	pageFaultCount             uint32
	peakWorkingSetSize         uintptr
	workingSetSize             uintptr
	quotaPeakPagedPoolUsage    uintptr
	quotaPagedPoolUsage        uintptr
	quotaPeakNonPagedPoolUsage uintptr
	quotaNonPagedPoolUsage     uintptr
	pagefileUsage              uintptr
	peakPagefileUsage          uintptr
}

// stopAndMeasure reads the relay's peak working set (the Windows resident set) while it
// still runs, then kills and reaps it.
func stopAndMeasure(cmd *exec.Cmd) uint64 {
	var peak uint64
	if h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(cmd.Process.Pid)); err == nil {
		var m processMemoryCounters
		m.cb = uint32(unsafe.Sizeof(m))
		if r, _, _ := getProcessMemoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&m)), uintptr(m.cb)); r != 0 {
			peak = uint64(m.peakWorkingSetSize)
		}
		_ = windows.CloseHandle(h)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	return peak
}
