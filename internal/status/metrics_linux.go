package status

import (
	"context"
	"os"
	"syscall"
	"time"
)

// readSystem reads /proc, the control group files of a container, and the volume of dataDir.
func readSystem(ctx context.Context, dataDir string, fail failFunc) Metrics {
	m := linuxMetrics(ctx, linuxSource{readFile: os.ReadFile, wait: pause, now: time.Now}, fail)
	setDisk(&m, dataDir, diskUsage, fail)
	return m
}

func diskUsage(path string) (available, total uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	size := uint64(st.Bsize)
	return uint64(st.Bavail) * size, uint64(st.Blocks) * size, nil
}
