//go:build unix

package ctl_test

import (
	"bytes"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/shipafk/shipafk/internal/ctl"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/platform"
)

func TestF05_A1_socketAndDirectoryOwnerOnly(t *testing.T) {
	l := layoutAt(tempBase(t))
	if err := os.MkdirAll(l.Run, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(l.Run, 0o777); err != nil { // a run directory left wide open
		t.Fatal(err)
	}
	old := syscall.Umask(0) // the daemon must not rely on the caller's umask
	_, err := start(t, l)
	syscall.Umask(old)
	if err != nil {
		t.Fatalf("daemon.Run: %v", err)
	}

	if fi, err := os.Stat(l.Run); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("run directory: %v, %v; want mode 0700", fi, err)
	}
	fi, err := os.Lstat(l.Ctl)
	if err != nil {
		t.Fatalf("socket: %v", err)
	}
	if fi.Mode().Type() != os.ModeSocket || fi.Mode().Perm() != 0o600 {
		t.Errorf("socket mode %v, want a socket with mode 0600", fi.Mode())
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
		t.Errorf("socket owner: %v, want uid %d", fi.Sys(), os.Getuid())
	}
}

func TestF05_A1_staleSocketCleanup(t *testing.T) {
	t.Run("stale socket replaced", func(t *testing.T) {
		l := layoutAt(tempBase(t))
		if err := os.MkdirAll(l.Run, 0o700); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("unix", l.Ctl)
		if err != nil {
			t.Fatal(err)
		}
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		ln.Close() // a daemon that died: the socket file stays, nothing answers
		mustStart(t, l, handlers("test-status", daemon.OrderStatus, map[string]ctl.Handler{"status": value("ok")}))
		var s string
		if err := call(l.Ctl, "status", nil, &s); err != nil || s != "ok" {
			t.Errorf("status over the replaced socket = %q, %v; want ok", s, err)
		}
	})

	t.Run("live daemon kept", func(t *testing.T) {
		l := layoutAt(tempBase(t))
		mustStart(t, l, handlers("test-status", daemon.OrderStatus, map[string]ctl.Handler{"status": value("ok")}))
		if _, err := start(t, l); err == nil {
			t.Fatal("a second daemon started on the socket of a running one")
		}
		var s string
		if err := call(l.Ctl, "status", nil, &s); err != nil || s != "ok" {
			t.Errorf("first daemon after the second one failed = %q, %v; want ok", s, err)
		}
	})

	t.Run("non-socket kept", func(t *testing.T) {
		for _, kind := range []string{"regular file", "symlink"} {
			l := layoutAt(tempBase(t))
			if err := os.MkdirAll(l.Run, 0o700); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(filepath.Dir(l.Data), "precious")
			content := []byte("not a socket")
			if err := os.WriteFile(target, content, 0o600); err != nil {
				t.Fatal(err)
			}
			if kind == "regular file" {
				target = l.Ctl
				if err := os.WriteFile(target, content, 0o600); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Symlink(target, l.Ctl); err != nil {
				t.Fatal(err)
			}
			if _, err := start(t, l); err == nil {
				t.Errorf("%s at the socket path: daemon started", kind)
			}
			if fi, err := os.Lstat(l.Ctl); err != nil || fi.Mode().Type() == os.ModeSocket {
				t.Errorf("%s at the socket path was replaced or removed: %v, %v", kind, fi, err)
			}
			if got, err := os.ReadFile(target); err != nil || !bytes.Equal(got, content) {
				t.Errorf("%s: the file behind the socket path changed: %v", kind, err)
			}
		}
	})
}

func TestF05_A1_tooLongSocketPathRefused(t *testing.T) {
	home := filepath.Join(tempBase(t), strings.Repeat("h", 110))
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	l := layoutAt(home)
	_, err := start(t, l)
	if !errors.Is(err, platform.ErrSocketPathTooLong) {
		t.Errorf("daemon.Run with a %d-byte socket path = %v, want platform.ErrSocketPathTooLong", len(l.Ctl), err)
	}
	if _, err := os.Lstat(l.Ctl); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("socket path exists after the refusal: %v", err)
	}
}

func TestF05_A1_socketOutsideRunDirRefused(t *testing.T) {
	for _, rel := range []string{"elsewhere.sock", "run/../ctl.sock"} {
		base := tempBase(t)
		l := layoutAt(base)
		l.Ctl = filepath.Dir(l.Run) + "/" + rel
		if _, err := start(t, l); err == nil {
			t.Errorf("ctl endpoint %s outside the run directory %s: daemon started", l.Ctl, l.Run)
		}
		if _, err := os.Lstat(filepath.Clean(l.Ctl)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("ctl endpoint %s: something was created there: %v", l.Ctl, err)
		}
	}
}
