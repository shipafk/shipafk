package preview

import (
	"context"
	"encoding/binary"
	"errors"
	"io/fs"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
)

// listenState is TCP_LISTEN in /proc/net/tcp.
const listenState = "0A"

// listSockets matches the listening sockets of /proc/net/tcp and tcp6 with the socket
// inodes of every process whose descriptors can be read.
func listSockets(ctx context.Context) ([]socket, error) {
	listening := map[string]socket{} // by inode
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
			if len(f) < 10 || f[3] != listenState {
				continue
			}
			hexAddr, hexPort, ok := strings.Cut(f[1], ":")
			port, err := strconv.ParseUint(hexPort, 16, 16)
			addr, good := procAddr(hexAddr)
			if !ok || err != nil || !good {
				return nil, errors.New("an address in /proc/net/tcp cannot be read")
			}
			listening[f[9]] = socket{addr: addr, port: int(port)}
		}
	}

	pids, err := processIDs()
	if err != nil {
		return nil, err
	}
	var out []socket
	owned := map[string]bool{}
	for _, pid := range pids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dir := "/proc/" + strconv.Itoa(pid) + "/fd"
		fds, err := os.ReadDir(dir)
		if err != nil {
			continue // ended, or not ours to read
		}
		for _, fd := range fds {
			link, err := os.Readlink(dir + "/" + fd.Name())
			inode, ok := strings.CutPrefix(link, "socket:[")
			if err != nil || !ok {
				continue
			}
			inode = strings.TrimSuffix(inode, "]")
			if k, ok := listening[inode]; ok {
				k.pid, owned[inode] = pid, true
				out = append(out, k)
			}
		}
	}
	// A socket without a known owner stays in the list, with no process.
	for inode, k := range listening {
		if !owned[inode] {
			out = append(out, k)
		}
	}
	return out, nil
}

// procAddr reads an address of /proc/net/tcp: groups of four bytes, each written as a
// number in the byte order of the host.
func procAddr(text string) (netip.Addr, bool) {
	if len(text) != 8 && len(text) != 32 {
		return netip.Addr{}, false
	}
	var raw []byte
	for group := range slices.Chunk([]byte(text), 8) {
		v, err := strconv.ParseUint(string(group), 16, 32)
		if err != nil {
			return netip.Addr{}, false
		}
		raw = binary.NativeEndian.AppendUint32(raw, uint32(v))
	}
	return netip.AddrFromSlice(raw)
}

// processIDs returns the processes of /proc.
func processIDs() ([]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var out []int
	for _, e := range entries {
		if pid, err := strconv.Atoi(e.Name()); err == nil {
			out = append(out, pid)
		}
	}
	return out, nil
}

// linkedProcesses returns the roots, their descendants and the processes of the sessions
// the roots lead, which keeps those whose parent has ended, with their descendants.
func linkedProcesses(ctx context.Context, roots []int) (map[int]bool, error) {
	pids, err := processIDs()
	if err != nil {
		return nil, err
	}
	leads := map[int]bool{}
	for _, root := range roots {
		leads[root] = true
	}
	children := map[int][]int{}
	seeds := slices.Clone(roots)
	for _, pid := range pids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if err != nil {
			continue // ended
		}
		// pid (name) state ppid pgrp session: the name may hold spaces and brackets.
		f := strings.Fields(string(data[strings.LastIndexByte(string(data), ')')+1:]))
		if len(f) < 4 {
			continue
		}
		parent, _ := strconv.Atoi(f[1])
		children[parent] = append(children[parent], pid)
		if session, _ := strconv.Atoi(f[3]); leads[session] {
			seeds = append(seeds, pid)
		}
	}
	return walk(seeds, children), nil
}
