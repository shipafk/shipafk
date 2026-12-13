//go:build soak && unix

package main

import (
	"os/exec"
	"runtime"
	"syscall"
)

// raiseNoFile sets the soft RLIMIT_NOFILE to the hard limit and returns the soft limit in
// force. Setting it explicitly also makes the relay child inherit it: os/exec otherwise
// restores the original soft limit (often 256 on macOS) in child processes.
func raiseNoFile() (uint64, error) {
	var l syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &l); err != nil {
		return 0, err
	}
	want := l
	want.Cur = l.Max
	if syscall.Setrlimit(syscall.RLIMIT_NOFILE, &want) != nil {
		// macOS refuses an unlimited soft limit; the Go runtime already raised it to
		// kern.maxfilesperproc at start, so keep that value, set explicitly.
		want.Cur = l.Cur
		if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &want); err != nil {
			return uint64(l.Cur), err
		}
	}
	return uint64(want.Cur), nil
}

// stopAndMeasure kills and reaps the relay and returns its peak resident set size in bytes,
// as the kernel recorded it for that child process (wait4 rusage: bytes on macOS, KiB on
// Linux and the BSDs).
func stopAndMeasure(cmd *exec.Cmd) uint64 {
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	ru, ok := cmd.ProcessState.SysUsage().(*syscall.Rusage)
	if !ok {
		return 0
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "ios" {
		return uint64(ru.Maxrss)
	}
	return uint64(ru.Maxrss) * 1024
}
