//go:build darwin || linux

package ctl

import (
	"net"
	"syscall"
)

func socketPID(c net.Conn, ask func(fd int) (int, error)) int {
	sc, ok := c.(syscall.Conn)
	if !ok {
		return 0
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return 0
	}
	pid := 0
	if raw.Control(func(fd uintptr) {
		if n, err := ask(int(fd)); err == nil {
			pid = n
		}
	}) != nil {
		return 0
	}
	return pid
}
