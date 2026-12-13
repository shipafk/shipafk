//go:build !windows

package integration_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/rpc"
)

// s56LogoutManifest is the fixture manifest whose logout is the script at script with
// out as its argument.
func s56LogoutManifest(t *testing.T, script, out string) integration.Manifest {
	t.Helper()
	cmd, _ := json.Marshal([]string{script, out})
	doc := strings.Replace(s56Manifest, `["stublogout"]`, string(cmd), 1)
	return s56Parse(t, doc)
}

// F-24 edge: the logout runs with the member's env (${member_dir} expanded to that
// member's directory), so it signs out of that member's tool configuration.
func TestF24_edge_disconnectLogoutRunsWithMemberEnv(t *testing.T) {
	out := filepath.Join(t.TempDir(), "env.out")
	script := writeScript(t, "printf '%s' \"$STUB_CONFIG_DIR\" > \"$1\"\n")
	f := newS56(t, s56With(s56LogoutManifest(t, script, out)))
	a := f.principal(rpc.RoleMember)
	f.seed(integration.ScopeMember, a.member, integration.StatusConnected, "octocat", "")

	if r := f.call(a, "integration.disconnect", `{"id":"stubint","scope":"member"}`); r.Code != "" {
		t.Fatalf("disconnect failed with %q", r.Code)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("the logout did not run: %v", err)
	}
	if want := filepath.Join(f.data, "members", a.member, "stub"); filepath.Clean(string(got)) != want {
		t.Errorf("STUB_CONFIG_DIR in the logout = %q, want %q", got, want)
	}
}

// F-24 edge: the logout gets the same 10 s bound and process-tree kill as the status
// command: at 10 s on the injected clock the call returns and the grandchild is gone.
func TestF24_edge_disconnectLogoutTimeoutKillsTree(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	script := writeScript(t, "sleep 300 &\necho $! > \"$1\"\nwait\n")
	t.Cleanup(func() {
		if pid := readPid(pidFile); pid > 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	f := newS56(t, s56With(s56LogoutManifest(t, script, pidFile)))
	a := f.principal(rpc.RoleMember)
	f.seed(integration.ScopeMember, a.member, integration.StatusConnected, "octocat", "")

	done := make(chan s56Answer, 1)
	go func() { done <- f.call(a, "integration.disconnect", `{"id":"stubint","scope":"member"}`) }()
	deadline := time.Now().Add(10 * time.Second)
	for readPid(pidFile) <= 0 || f.clk.Pending() < 1 {
		if time.Now().After(deadline) {
			t.Fatalf("the logout did not start or its timer was not armed on the injected clock (pid %d, timers %d)", readPid(pidFile), f.clk.Pending())
		}
		time.Sleep(10 * time.Millisecond)
	}
	grandchild := readPid(pidFile)
	f.clk.Advance(integration.StatusTimeout)
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("integration.disconnect did not return after the logout timeout: the tree was not killed")
	}
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if err := syscall.Kill(grandchild, 0); errors.Is(err, syscall.ESRCH) {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("the logout's grandchild %d is still alive after the timeout", grandchild)
		}
	}
}
