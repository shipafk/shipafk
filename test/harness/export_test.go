package harness

import (
	"log/slog"
	"net"
	"testing"
)

// WatchPace calls f with each connection the rig listener hands to the HTTP server, after
// pacing, until the test ends. Call it before Start.
func WatchPace(t testing.TB, f func(net.Conn)) {
	prev := paceListener
	paceListener = func(l net.Listener, log *slog.Logger) net.Listener {
		return watchLn{prev(l, log), f}
	}
	t.Cleanup(func() { paceListener = prev })
}

type watchLn struct {
	net.Listener
	f func(net.Conn)
}

func (l watchLn) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.f(c)
	}
	return c, err
}
