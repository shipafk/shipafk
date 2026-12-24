package preview

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// lsofPath is absolute: a LaunchAgent has a short PATH.
const lsofPath = "/usr/sbin/lsof"

// listSockets asks lsof for the listening TCP sockets and their processes.
func listSockets(ctx context.Context) ([]socket, error) {
	cmd := exec.CommandContext(ctx, lsofPath, "-nP", "-w", "-iTCP", "-sTCP:LISTEN", "-Fpn")
	cmd.WaitDelay = time.Second
	data, err := cmd.Output()
	// lsof exits 1 when it finds nothing.
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 && len(data) == 0 {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lsof: %w", err)
	}
	var out []socket
	pid := 0
	for line := range strings.SplitSeq(string(data), "\n") {
		if line == "" {
			continue
		}
		switch line[0] {
		case 'p':
			if pid, err = strconv.Atoi(line[1:]); err != nil {
				return nil, errors.New("lsof: a process id cannot be read")
			}
		case 'n':
			k, ok := lsofSocket(line[1:])
			if !ok {
				return nil, errors.New("lsof: an address cannot be read")
			}
			k.pid = pid
			out = append(out, k)
		}
	}
	return out, nil
}

// lsofSocket reads a name of lsof: *:3000, 127.0.0.1:3000 or [::1]:3000.
func lsofSocket(name string) (socket, bool) {
	at := strings.LastIndexByte(name, ':')
	if at < 0 {
		return socket{}, false
	}
	port, err := strconv.Atoi(name[at+1:])
	if err != nil {
		return socket{}, false
	}
	// All addresses, of either family.
	if name[:at] == "*" {
		return socket{addr: netip.IPv4Unspecified(), port: port}, true
	}
	addr, err := netip.ParseAddr(strings.Trim(name[:at], "[]"))
	return socket{addr: addr, port: port}, err == nil
}

// linkedProcesses returns the roots, their descendants and the processes of the sessions
// the roots lead, which keeps those whose parent has ended, with their descendants.
func linkedProcesses(ctx context.Context, roots []int) (map[int]bool, error) {
	all, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, fmt.Errorf("process list: %w", err)
	}
	leads := map[int]bool{}
	for _, root := range roots {
		leads[root] = true
	}
	children := map[int][]int{}
	seeds := slices.Clone(roots)
	for _, p := range all {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pid := int(p.Proc.P_pid)
		if pid <= 0 {
			continue // Getsid(0) would answer for the daemon itself
		}
		parent := int(p.Eproc.Ppid)
		children[parent] = append(children[parent], pid)
		if session, err := unix.Getsid(pid); err == nil && leads[session] {
			seeds = append(seeds, pid)
		}
	}
	return walk(seeds, children), nil
}
