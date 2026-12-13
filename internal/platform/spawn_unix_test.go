//go:build !windows

package platform_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/testkit"
)

func TestMain(m *testing.M) {
	testkit.HelperMain(m, map[string]testkit.HelperFunc{"session-ids": sessionIDs})
}

func isDevNull(f *os.File) bool {
	a, err1 := f.Stat()
	b, err2 := os.Stat(os.DevNull)
	return err1 == nil && err2 == nil && os.SameFile(a, b)
}

// sessionIDs writes "pid pgid sid ppid null" to args[0], then waits to be killed.
func sessionIDs(args []string) int {
	if len(args) != 1 {
		return 2
	}
	pgid, _ := unix.Getpgid(0)
	sid, _ := unix.Getsid(0)
	null := 0
	if isDevNull(os.Stdin) && isDevNull(os.Stdout) && isDevNull(os.Stderr) {
		null = 1
	}
	tmp := args[0] + ".tmp"
	os.WriteFile(tmp, fmt.Appendf(nil, "%d %d %d %d %d\n", os.Getpid(), pgid, sid, os.Getppid(), null), 0o600)
	os.Rename(tmp, args[0])
	time.Sleep(time.Minute)
	return 0
}

func TestF05_C_spawnSessionLeavesTheCallersSession(t *testing.T) {
	out := filepath.Join(t.TempDir(), "ids")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TESTKIT_HELPER", "session-ids")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	var pid int
	t.Cleanup(func() {
		if pid <= 1 {
			return
		}
		syscall.Kill(pid, syscall.SIGKILL)
		for deadline := time.Now().Add(5 * time.Second); !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Errorf("helper %d still exists (not reaped by the Wait goroutine)", pid)
				return
			}
		}
	})
	if err := platform.SpawnSession(exe, []string{out}); err != nil {
		t.Fatalf("SpawnSession: %v", err)
	}
	var pgid, sid, ppid, null int
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		b, err := os.ReadFile(out)
		if err == nil {
			if _, err := fmt.Sscan(string(b), &pid, &pgid, &sid, &ppid, &null); err == nil {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the spawned helper never reported its ids")
		}
	}
	myPgid, err := unix.Getpgid(0)
	if err != nil {
		t.Fatal(err)
	}
	if sid != pid {
		t.Errorf("sid = %d, want the child's own pid %d (a session leader)", sid, pid)
	}
	if pgid == myPgid {
		t.Errorf("child pgid = %d is the caller's process group", pgid)
	}
	if ppid != os.Getpid() {
		t.Errorf("ppid = %d, want the caller %d", ppid, os.Getpid())
	}
	if null != 1 {
		t.Error("the child's stdin, stdout and stderr are not the null device")
	}
}
