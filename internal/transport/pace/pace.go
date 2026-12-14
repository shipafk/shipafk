// Package pace keeps the kernel send queue of the daemon's served TCP sockets short
// (D-62, F-02 AC2). The mux writer counts a frame as sent once the socket write returns
// (Mux.Sent), so a socket with an OS-default send buffer swallows a whole credit window
// (262,144 bytes, about 210 ms at 10 Mbit/s) of bulk DATA ahead of a terminal echo.
// Pacing limits only the UNSENT bytes in the kernel; data in flight is not limited.
package pace

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
)

// NotSentLowat is TCP_NOTSENT_LOWAT on a paced socket: the kernel holds at most this much
// UNSENT data, about one bulk mux frame (mux.InFlightCap), so the mux writer keeps the
// ability to put an echo frame ahead of bulk DATA at the last moment. In-flight data is not
// counted, so the congestion window still fills the pipe and throughput on fast and
// high-BDP links is not capped. On darwin the write gate (gate_darwin.go) starts a write
// only below this mark, so the unsent queue holds at most this plus one write (one 16 KiB
// mux frame and its framing): about 32 KiB, 26 ms at 10 Mbit/s.
const NotSentLowat = 16 << 10

// ErrUnsupported is returned by Conn on an OS without TCP_NOTSENT_LOWAT pacing here.
var ErrUnsupported = errors.New("pace: socket pacing is not supported on this OS")

var errNotTCP = errors.New("pace: not a TCP connection")

var (
	off    atomic.Bool // test seam (export_test.go); production never sets it
	logged sync.Once
)

// Conn sets TCP_NOTSENT_LOWAT to NotSentLowat on the TCP socket under c, unwrapping
// tls.Conn and the daemon's listener wrappers through their NetConn method.
func Conn(c net.Conn) error {
	if off.Load() {
		return nil
	}
	tc, err := tcpOf(c)
	if err != nil {
		return err
	}
	return set(tc)
}

func tcpOf(c net.Conn) (*net.TCPConn, error) {
	for {
		switch v := c.(type) {
		case *net.TCPConn:
			return v, nil
		case interface{ NetConn() net.Conn }:
			c = v.NetConn()
		default:
			return nil, errNotTCP
		}
	}
}

// Wrap paces the raw (pre-TLS) connection c and returns the connection to use in its place:
// on darwin a write-gated wrapper whose NetConn method returns c, elsewhere c itself. It
// never fails: the first failure in the process is logged (Debug when the OS is unsupported,
// Warn otherwise, error type only), later ones are silent, and c is returned unpaced.
func Wrap(c net.Conn, log *slog.Logger) net.Conn {
	if off.Load() {
		return c
	}
	tc, err := tcpOf(c)
	if err == nil {
		err = set(tc)
	}
	if err == nil {
		return gate(c, tc)
	}
	logged.Do(func() {
		if errors.Is(err, ErrUnsupported) {
			log.Debug("transport: socket pacing unsupported on this OS")
			return
		}
		log.Warn("transport: socket pacing not applied", "error_type", fmt.Sprintf("%T", err))
	})
	return c
}

// Listener returns l with every accepted connection passed through Wrap.
func Listener(l net.Listener, log *slog.Logger) net.Listener { return listener{l, log} }

type listener struct {
	net.Listener
	log *slog.Logger
}

func (l listener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return c, err
	}
	return Wrap(c, l.log), nil
}
