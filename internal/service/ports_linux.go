package service

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
)

// listenState is TCP_LISTEN in /proc/net/tcp.
const listenState = "0A"

// listening matches the socket inodes of the process tree with the listening sockets of
// /proc/net/tcp and tcp6.
func listening(ctx context.Context, pid int) ([]int, error) {
	if pid <= 0 {
		return nil, nil
	}
	pids, err := processTree(pid)
	if err != nil {
		return nil, err
	}
	inodes := map[string]bool{}
	for _, p := range pids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dir := "/proc/" + strconv.Itoa(p) + "/fd"
		fds, err := os.ReadDir(dir)
		if err != nil {
			continue // ended, or not ours to read
		}
		for _, fd := range fds {
			link, err := os.Readlink(dir + "/" + fd.Name())
			if inode, ok := strings.CutPrefix(link, "socket:["); err == nil && ok {
				inodes[strings.TrimSuffix(inode, "]")] = true
			}
		}
	}
	var out []int
	for _, name := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		data, err := os.ReadFile(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue // no IPv6
		}
		if err != nil {
			return nil, err
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			// sl local_address rem_address st queues timer retransmits uid timeout inode
			f := strings.Fields(line)
			if len(f) < 10 || f[3] != listenState || !inodes[f[9]] {
				continue
			}
			_, hex, ok := strings.Cut(f[1], ":")
			port, err := strconv.ParseUint(hex, 16, 16)
			if ok && err == nil {
				out = append(out, int(port))
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// processTree returns pid, its descendants and the other processes of the session it leads,
// which keeps those whose parent has ended.
func processTree(pid int) ([]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	children := map[int][]int{}
	queue := []int{pid}
	for _, e := range entries {
		p, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		data, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		// pid (name) state ppid pgrp session: the name may hold spaces and brackets.
		f := strings.Fields(string(data[strings.LastIndexByte(string(data), ')')+1:]))
		if len(f) < 4 {
			continue
		}
		parent, _ := strconv.Atoi(f[1])
		children[parent] = append(children[parent], p)
		if session, _ := strconv.Atoi(f[3]); session == pid && p != pid {
			queue = append(queue, p)
		}
	}
	seen := map[int]bool{}
	var out []int
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		if seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
		queue = append(queue, children[p]...)
	}
	return out, nil
}
