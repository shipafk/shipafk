package direct_test

import (
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/transport/direct"
)

// DIRECT-MODE: unprivileged Linux cannot bind 443; Start says so and names the setcap and
// sysctl fixes. The bind failure is injected, so the test runs with any privileges.
func TestF04_A1_linuxBind443DeniedNamesSetcapAndSysctl(t *testing.T) {
	cert, key := newPair(t, 1).files(t, t.TempDir(), time.Now())
	denied := func(network, address string) (net.Listener, error) {
		return nil, &net.OpError{Op: "listen", Net: network, Err: os.NewSyscallError("bind", syscall.EACCES)}
	}
	s := mustNew(t, direct.Config{CertFile: cert, KeyFile: key, Addr: ":443", Listen: denied, Serve: holdServe(nil)})
	err := s.Start()
	if err == nil {
		_ = s.Close()
		t.Fatal("Start succeeded with the bind denied")
	}
	for _, want := range []string{"443", "setcap", "sysctl"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
}
