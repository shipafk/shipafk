//go:build darwin || linux

package pace

import (
	"net"

	"golang.org/x/sys/unix"
)

// set applies the option through the socket's own descriptor. x/sys/unix defines
// TCP_NOTSENT_LOWAT for both: 25 on Linux, 0x201 on darwin (netinet/tcp.h).
func set(tc *net.TCPConn) error {
	rc, err := tc.SyscallConn()
	if err != nil {
		return err
	}
	var serr error
	if err := rc.Control(func(fd uintptr) {
		serr = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT, NotSentLowat)
	}); err != nil {
		return err
	}
	return serr
}
