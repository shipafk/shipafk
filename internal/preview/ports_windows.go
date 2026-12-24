package preview

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var getExtendedTCPTable = windows.NewLazySystemDLL("iphlpapi.dll").NewProc("GetExtendedTcpTable")

// tcpTableOwnerPIDListener is TCP_TABLE_OWNER_PID_LISTENER.
const tcpTableOwnerPIDListener = 3

// The layout of MIB_TCPROW_OWNER_PID and MIB_TCP6ROW_OWNER_PID: the size of a row and where
// its local address, its local port and its owning process are. Address and port are in
// network byte order.
var tcpRows = []struct {
	family                             uintptr
	size, addr, addrLen, port, process int
}{
	{family: windows.AF_INET, size: 24, addr: 4, addrLen: 4, port: 8, process: 20},
	{family: windows.AF_INET6, size: 56, addr: 0, addrLen: 16, port: 20, process: 52},
}

// listSockets reads the listening sockets of both families from GetExtendedTcpTable.
func listSockets(ctx context.Context) ([]socket, error) {
	var out []socket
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
			entry := table[at : at+row.size]
			addr, ok := netip.AddrFromSlice(entry[row.addr : row.addr+row.addrLen])
			if !ok {
				return nil, errors.New("GetExtendedTcpTable: an address cannot be read")
			}
			out = append(out, socket{
				addr: addr,
				port: int(binary.BigEndian.Uint16(entry[row.port:])),
				pid:  int(binary.LittleEndian.Uint32(entry[row.process:])),
			})
		}
	}
	return out, nil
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
			return nil, fmt.Errorf("GetExtendedTcpTable: %w", syscall.Errno(r))
		}
	}
	return nil, errors.New("GetExtendedTcpTable: the table keeps growing")
}

// linkedProcesses returns the roots. They already are every process of the project's
// terminals: terminal.Manager.Processes reads them from the job object of each, which also
// keeps those whose parent has ended. Parent ids are not followed, because Windows gives the
// id of an ended process to a new one.
func linkedProcesses(_ context.Context, roots []int) (map[int]bool, error) {
	return walk(roots, nil), nil
}
