package service

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var getExtendedTCPTable = windows.NewLazySystemDLL("iphlpapi.dll").NewProc("GetExtendedTcpTable")

// tcpTableOwnerPIDListener is TCP_TABLE_OWNER_PID_LISTENER.
const tcpTableOwnerPIDListener = 3

// The layout of MIB_TCPROW_OWNER_PID and MIB_TCP6ROW_OWNER_PID: the size of a row and where
// its local port and owning process are. The port is in network byte order.
var tcpRows = []struct {
	family          uintptr
	size, port, pid int
}{
	{family: windows.AF_INET, size: 24, port: 8, pid: 20},
	{family: windows.AF_INET6, size: 56, port: 20, pid: 52},
}

// listening reads the listening sockets of the process tree from GetExtendedTcpTable.
func listening(ctx context.Context, pid int) ([]int, error) {
	if pid <= 0 {
		return nil, nil
	}
	tree, err := processTree(uint32(pid))
	if err != nil {
		return nil, err
	}
	var out []int
	for _, row := range tcpRows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		table, err := tcpTable(row.family)
		if err != nil {
			return nil, err
		}
		if len(table) < 4 {
			continue
		}
		n := int(binary.LittleEndian.Uint32(table))
		for i := range n {
			at := 4 + i*row.size
			if at+row.size > len(table) {
				break
			}
			if tree[binary.LittleEndian.Uint32(table[at+row.pid:])] {
				out = append(out, int(binary.BigEndian.Uint16(table[at+row.port:])))
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// tcpTable returns the listener table of one address family.
func tcpTable(family uintptr) ([]byte, error) {
	size := uint32(16 << 10)
	// The table can grow between two calls.
	for range 5 {
		buf := make([]byte, size)
		r, _, _ := getExtendedTCPTable.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)),
			0, family, tcpTableOwnerPIDListener, 0)
		if r == 0 {
			return buf, nil
		}
		if !errors.Is(syscall.Errno(r), windows.ERROR_INSUFFICIENT_BUFFER) {
			return nil, fmt.Errorf("service: GetExtendedTcpTable: %w", syscall.Errno(r))
		}
	}
	return nil, errors.New("service: GetExtendedTcpTable: the table keeps growing")
}

// processTree returns pid and its descendants.
// ponytail: a child whose parent in between has ended is not found; the job object of the
// terminal would find it, but the terminal manager does not hand it out.
func processTree(pid uint32) (map[uint32]bool, error) {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, fmt.Errorf("service: process list: %w", err)
	}
	defer func() { _ = windows.CloseHandle(snapshot) }()
	children := map[uint32][]uint32{}
	entry := windows.ProcessEntry32{}
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		children[entry.ParentProcessID] = append(children[entry.ParentProcessID], entry.ProcessID)
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return nil, fmt.Errorf("service: process list: %w", err)
	}
	out := map[uint32]bool{}
	for queue := []uint32{pid}; len(queue) > 0; queue = queue[1:] {
		if p := queue[0]; !out[p] {
			out[p] = true
			queue = append(queue, children[p]...)
		}
	}
	return out, nil
}
