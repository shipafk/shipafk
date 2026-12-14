//go:build darwin || linux

package relayclient_test

import (
	"context"
	"net"
	"runtime"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/pace"
	"github.com/shipafk/shipafk/internal/transport/relayclient"
)

// D-62: every socket the daemon dials for its relay rounds (control and accept) is paced
// before the TLS handshake, because the daemon serves the client pipes accepted on it; on
// darwin the dialed connection also carries the write gate.
func TestD62_relayDialPacesTheDialedSocket(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c, err := relayclient.New(relayclient.Config{URL: "ws://" + ln.Addr().String(), Identity: newIdentity(t),
		Serve: func(context.Context, *conn.Socket) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	sock, err := relayclient.DialRound(context.Background(), c, ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	gated := false
	if u, ok := sock.(interface{ NetConn() net.Conn }); ok {
		sock, gated = u.NetConn(), true
	}
	if gated != (runtime.GOOS == "darwin") {
		t.Errorf("dialed relay socket write-gated %v, want %v on %s", gated, !gated, runtime.GOOS)
	}
	rc, err := sock.(syscall.Conn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var v int
	var gerr error
	if err := rc.Control(func(fd uintptr) {
		v, gerr = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT)
	}); err != nil || gerr != nil {
		t.Fatalf("getsockopt: %v %v", err, gerr)
	}
	if v != pace.NotSentLowat {
		t.Errorf("dialed relay socket TCP_NOTSENT_LOWAT %d, want %d", v, pace.NotSentLowat)
	}
}
