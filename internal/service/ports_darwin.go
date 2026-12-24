package service

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// lsofPath is absolute: a LaunchAgent has a short PATH.
const lsofPath = "/usr/sbin/lsof"

// listening asks lsof for the listening TCP sockets of the process group of pid. A service
// leads its own group.
func listening(ctx context.Context, pid int) ([]int, error) {
	if pid <= 0 {
		return nil, nil
	}
	group, err := syscall.Getpgid(pid)
	if errors.Is(err, syscall.ESRCH) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("service: process group: %w", err)
	}
	cmd := exec.CommandContext(ctx, lsofPath, "-nP", "-w", "-a", "-g", strconv.Itoa(group), "-iTCP", "-sTCP:LISTEN", "-Fn")
	cmd.WaitDelay = time.Second
	data, err := cmd.Output()
	// lsof exits 1 when it finds nothing.
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 {
		err = nil
	}
	if err != nil {
		return nil, fmt.Errorf("service: lsof: %w", err)
	}
	var out []int
	for line := range strings.SplitSeq(string(data), "\n") {
		// A name line: n*:3000, n127.0.0.1:3000 or n[::1]:3000.
		if !strings.HasPrefix(line, "n") {
			continue
		}
		port, err := strconv.Atoi(line[strings.LastIndexByte(line, ':')+1:])
		if err == nil {
			out = append(out, port)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}
