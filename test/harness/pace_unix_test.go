//go:build darwin || linux

package harness_test

import (
	"net"
	"runtime"
	"sync"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/shipafk/shipafk/internal/transport/pace"
	"github.com/shipafk/shipafk/test/harness"
)

// D-62: the harness keeps its own listener, so it must apply the production pacing to each
// accepted socket as the direct listener does (setsockopt, and the write gate on darwin);
// this fails if it stops wrapping its listener. A wrong gate shows as value -1.
func TestD62_harnessListenerPacesAcceptedSockets(t *testing.T) {
	var (
		mu   sync.Mutex
		got  []int
		errs []error
	)
	harness.WatchPace(t, func(c net.Conn) {
		gated := false
		if u, ok := c.(interface{ NetConn() net.Conn }); ok {
			c, gated = u.NetConn(), true
		}
		var v int
		if gated != (runtime.GOOS == "darwin") {
			v = -1 // the write gate must wrap the socket on darwin, and only there
		}
		rc, err := c.(syscall.Conn).SyscallConn()
		if err == nil {
			if cerr := rc.Control(func(fd uintptr) {
				if v == 0 {
					v, err = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT)
				}
			}); cerr != nil {
				err = cerr
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			errs = append(errs, err)
			return
		}
		got = append(got, v)
	})
	rig := harness.Start(t, harness.Options{})
	rig.PairOwner(t)
	mu.Lock()
	defer mu.Unlock()
	if len(got) == 0 || len(errs) != 0 {
		t.Fatalf("the rig listener paced %d sockets (read-back errors %v), want at least 1", len(got), errs)
	}
	for _, v := range got {
		if v != pace.NotSentLowat {
			t.Errorf("accepted socket TCP_NOTSENT_LOWAT %d, want %d", v, pace.NotSentLowat)
		}
	}
}
