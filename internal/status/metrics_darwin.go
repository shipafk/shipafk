package status

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// readSystem asks top, vm_stat and sysctl, and measures the volume of dataDir. The counters
// behind top and vm_stat are reachable in this process only with cgo.
func readSystem(ctx context.Context, dataDir string, fail failFunc) Metrics {
	m := darwinMetrics(ctx, darwinSource{
		top: func(ctx context.Context) ([]byte, error) {
			return output(ctx, "/usr/bin/top", "-l", "2", "-n", "0", "-s", "1")
		},
		vmStat:  func(ctx context.Context) ([]byte, error) { return output(ctx, "/usr/bin/vm_stat") },
		memSize: func() (uint64, error) { return unix.SysctlUint64("hw.memsize") },
		bootTime: func() (time.Time, error) {
			tv, err := unix.SysctlTimeval("kern.boottime")
			if err != nil {
				return time.Time{}, err
			}
			return time.Unix(int64(tv.Sec), int64(tv.Usec)*1000), nil
		},
		now: time.Now,
	}, fail)
	setDisk(&m, dataDir, diskUsage, fail)
	return m
}

// output runs a system program in the C locale and returns what it prints. The program is
// killed when ctx ends.
func output(ctx context.Context, path string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("status: %s: %w", path, err)
	}
	return out, nil
}

func diskUsage(path string) (available, total uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	size := uint64(st.Bsize)
	return uint64(st.Bavail) * size, uint64(st.Blocks) * size, nil
}
