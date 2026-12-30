package ctl

import (
	"net"

	"golang.org/x/sys/unix"
)

// peerPID is the process at the other end of a local connection, or 0.
func peerPID(c net.Conn) int {
	return socketPID(c, func(fd int) (int, error) { return unix.GetsockoptInt(fd, unix.SOL_LOCAL, unix.LOCAL_PEERPID) })
}

// ParentPID is the parent of a process, or 0.
func ParentPID(pid int) int {
	p, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || p == nil {
		return 0
	}
	return int(p.Eproc.Ppid)
}
