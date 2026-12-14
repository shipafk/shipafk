//go:build darwin || linux

package direct_test

import (
	"net"
	"runtime"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/shipafk/shipafk/internal/transport/direct"
	"github.com/shipafk/shipafk/internal/transport/pace"
)

// captureLn hands each socket it accepts to the test before the direct listener sees it.
type captureLn struct {
	net.Listener
	got chan net.Conn
}

func (l captureLn) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.got <- c
	}
	return c, err
}

// lowat reads TCP_NOTSENT_LOWAT back from the socket under c.
func lowat(c net.Conn) (int, error) {
	rc, err := c.(syscall.Conn).SyscallConn()
	if err != nil {
		return 0, err
	}
	var v int
	var gerr error
	if err := rc.Control(func(fd uintptr) {
		v, gerr = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT)
	}); err != nil {
		return 0, err
	}
	return v, gerr
}

// D-62: the direct listener paces every socket it accepts and keeps, before TLS or HTTP.
func TestD62_directListenerPacesAcceptedSockets(t *testing.T) {
	got := make(chan net.Conn, 1)
	listen := func(network, address string) (net.Listener, error) {
		ln, err := net.Listen(network, address)
		return captureLn{ln, got}, err
	}
	s := mustNew(t, direct.Config{BehindProxy: true, ProxyPort: freePort(t), Listen: listen, Serve: holdServe(nil)})
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c, err := net.Dial("tcp", s.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	sock := <-got
	var v int
	if !eventually(func() bool { v, err = lowat(sock); return err == nil && v == pace.NotSentLowat }) {
		t.Fatalf("accepted socket TCP_NOTSENT_LOWAT %d (error %v), want %d", v, err, pace.NotSentLowat)
	}
}

// D-62: on darwin the connection the direct listener hands on carries the write gate
// between its own wrapper and the socket (one more NetConn layer); elsewhere it does not.
func TestD62_directListenerGatesWritesOnDarwin(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	d, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	c, err := direct.AcceptPaced(ln)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	layers := 0
	for {
		u, ok := c.(interface{ NetConn() net.Conn })
		if !ok {
			break
		}
		c, layers = u.NetConn(), layers+1
	}
	want := 1 // pendingConn
	if runtime.GOOS == "darwin" {
		want++ // the write gate
	}
	if _, ok := c.(*net.TCPConn); !ok || layers != want {
		t.Fatalf("accepted connection unwraps through %d layers to %T, want %d to *net.TCPConn", layers, c, want)
	}
	if v, err := lowat(c); err != nil || v != pace.NotSentLowat {
		t.Errorf("TCP_NOTSENT_LOWAT %d (error %v), want %d", v, err, pace.NotSentLowat)
	}
}
