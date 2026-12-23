//go:build unix

package hook_test

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/shipafk/shipafk/internal/hook"
)

func TestSocketAndDirectoryAreOwnerOnly(t *testing.T) {
	l := layoutAt(t)
	if err := os.MkdirAll(l.Run, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(l.Run, 0o777); err != nil { // a run directory left wide open
		t.Fatal(err)
	}
	s := hook.New(hook.Config{Layout: l})
	old := syscall.Umask(0) // the server must not rely on the caller's umask
	err := s.Start()
	syscall.Umask(old)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer s.Close()

	if fi, err := os.Stat(l.Run); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("run directory: %v, %v; want mode 0700", fi, err)
	}
	fi, err := os.Lstat(l.Hook)
	if err != nil {
		t.Fatalf("socket: %v", err)
	}
	if fi.Mode().Type() != os.ModeSocket || fi.Mode().Perm() != 0o600 {
		t.Errorf("socket mode %v, want a socket with mode 0600", fi.Mode())
	}
}

func TestStaleSocketIsReplacedAndALiveOneKept(t *testing.T) {
	l := layoutAt(t)
	if err := os.MkdirAll(l.Run, 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", l.Hook)
	if err != nil {
		t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	ln.Close() // a daemon that died: the socket file stays, nothing answers

	first := hook.New(hook.Config{Layout: l})
	if err := first.Start(); err != nil {
		t.Fatalf("Start over a stale socket: %v", err)
	}
	defer first.Close()
	second := hook.New(hook.Config{Layout: l})
	if err := second.Start(); err == nil {
		second.Close()
		t.Fatal("a second server started on the socket of a running one")
	}
	if got := call(t, l, "nonsense\n"); got != "{}\n" {
		t.Errorf("first server after the second one failed: reply %q", got)
	}
}

func TestSocketOutsideRunDirectoryIsRefused(t *testing.T) {
	for _, rel := range []string{"elsewhere.sock", "run/../hook.sock"} {
		l := layoutAt(t)
		l.Hook = filepath.Dir(l.Run) + "/" + rel
		s := hook.New(hook.Config{Layout: l})
		if err := s.Start(); err == nil {
			s.Close()
			t.Errorf("%s: started outside the run directory", rel)
		}
		if _, err := os.Lstat(filepath.Clean(l.Hook)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: something was created there: %v", rel, err)
		}
	}
}
