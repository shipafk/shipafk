package pace

import (
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

// gated starts each Write only once the socket's unsent queue is below NotSentLowat. darwin
// write() ignores TCP_NOTSENT_LOWAT; only poll and kqueue writability honour it, and Go
// waits on kqueue only after EAGAIN. The wait runs in the runtime poller through RawConn,
// so the write deadline and Close end it. A Write is never split: the unsent queue exceeds
// the mark by at most one Write (one mux frame).
type gated struct {
	net.Conn
	rc syscall.RawConn
}

func gate(c net.Conn, tc *net.TCPConn) net.Conn {
	rc, err := tc.SyscallConn()
	if err != nil {
		return c
	}
	return &gated{Conn: c, rc: rc}
}

// NetConn is the paced connection, as tls.Conn has it.
func (g *gated) NetConn() net.Conn { return g.Conn }

func (g *gated) Write(p []byte) (int, error) {
	if err := g.rc.Write(belowMark); err != nil {
		return 0, err
	}
	return g.Conn.Write(p)
}

// belowMark reports POLLOUT, which darwin raises only below TCP_NOTSENT_LOWAT. An error,
// POLLERR or POLLHUP also ends the wait, so the Write that follows reports the real error;
// false hands the wait to the runtime poller (kqueue), which calls it again when writable.
func belowMark(fd uintptr) bool {
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
	_, err := unix.Poll(fds, 0)
	return err != nil || fds[0].Revents != 0
}
