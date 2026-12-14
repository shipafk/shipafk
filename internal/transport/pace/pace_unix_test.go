//go:build darwin || linux

package pace_test

import (
	"crypto/tls"
	"net"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/shipafk/shipafk/internal/transport/pace"
)

// lowat reads TCP_NOTSENT_LOWAT back from the socket under c.
func lowat(t *testing.T, c syscall.Conn) int {
	t.Helper()
	rc, err := c.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var v int
	var gerr error
	if err := rc.Control(func(fd uintptr) {
		v, gerr = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT)
	}); err != nil {
		t.Fatal(err)
	}
	if gerr != nil {
		t.Fatalf("getsockopt TCP_NOTSENT_LOWAT: %v", gerr)
	}
	return v
}

// tcpPair is a connected loopback pair: the dialed and the accepted end.
func tcpPair(t *testing.T) (*net.TCPConn, *net.TCPConn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	d, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	a, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close(); _ = a.Close() })
	return d.(*net.TCPConn), a.(*net.TCPConn)
}

type wrapped struct{ net.Conn }

func (w wrapped) NetConn() net.Conn { return w.Conn }

func TestD62_connSetsNotSentLowatOnTheRealSocket(t *testing.T) {
	d, a := tcpPair(t)
	if v := lowat(t, a); v == pace.NotSentLowat {
		t.Fatalf("an unpaced socket already has TCP_NOTSENT_LOWAT %d: the test proves nothing", v)
	}
	cases := []struct {
		name string
		conn net.Conn
		sock *net.TCPConn
	}{
		{"accepted TCP", a, a},
		{"TLS over a listener wrapper", tls.Server(wrapped{d}, &tls.Config{}), d},
	}
	for _, tc := range cases {
		if err := pace.Conn(tc.conn); err != nil {
			t.Fatalf("%s: Conn: %v", tc.name, err)
		}
		if v := lowat(t, tc.sock); v != pace.NotSentLowat {
			t.Errorf("%s: TCP_NOTSENT_LOWAT %d, want %d", tc.name, v, pace.NotSentLowat)
		}
	}
}
