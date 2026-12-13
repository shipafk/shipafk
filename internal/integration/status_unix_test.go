//go:build !windows

package integration_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/integration"
)

// writeScript writes an executable sh script into a fresh directory and returns its path.
func writeScript(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "tool.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// F-24 AC3 (precursor): the status command runs with the member env, so `gh auth status`
// sees that member's config directory; the identity comes from identity_regex.
func TestF24_A3_statusRunsWithMemberEnv(t *testing.T) {
	f := newS54(t)
	a, b := f.member("owner"), f.member("member")
	script := writeScript(t, "echo \"Logged in to host account $S54_CONFIG_DIR\"\n")
	spec := integration.Status{Command: []string{script}, IdentityRegex: `account (\S+)`}
	for _, m := range []string{a, b} {
		dir := filepath.Join(f.data, "members", m, "gh")
		res, err := integration.RunStatus(context.Background(), f.clk, spec, []string{"S54_CONFIG_DIR=" + dir})
		if err != nil || !res.OK || res.Identity != dir {
			t.Errorf("RunStatus for %s = %+v, %v; want ok with identity %q", m, res, err, dir)
		}
	}
}

// F-24 AC5 (precursor): a status command that runs longer than 10 s is killed together with
// every process it started. The timer is armed on the injected clock, so the test advances
// the fake clock: at 9 s the command still runs, at 10 s the tree is gone and the result
// says it timed out. The child is a real shell that starts a grandchild and waits.
func TestF24_A5_statusTimeout10sKillsTree(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "grandchild.pid")
	script := writeScript(t, "sleep 300 &\necho $! > \"$1\"\nwait\n")
	t.Cleanup(func() { // never outlive the test, whatever the implementation did
		if pid := readPid(pidFile); pid > 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})

	clk := clock.NewFake(time.UnixMilli(1765000000000).UTC())
	type outcome struct {
		res integration.StatusResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := integration.RunStatus(context.Background(), clk,
			integration.Status{Command: []string{script, pidFile}}, nil)
		done <- outcome{res, err}
	}()

	deadline := time.Now().Add(10 * time.Second)
	for readPid(pidFile) <= 0 || clk.Pending() < 1 {
		if time.Now().After(deadline) {
			t.Fatalf("the child did not start or the status timer was not armed on the injected clock (pid %d, timers %d)", readPid(pidFile), clk.Pending())
		}
		time.Sleep(10 * time.Millisecond)
	}
	grandchild := readPid(pidFile)
	if err := syscall.Kill(grandchild, 0); err != nil {
		t.Fatalf("the grandchild %d is not running before the timeout: %v", grandchild, err)
	}

	clk.Advance(integration.StatusTimeout - time.Second)
	select {
	case o := <-done:
		t.Fatalf("RunStatus returned at 9 s: %+v, %v", o.res, o.err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := syscall.Kill(grandchild, 0); err != nil {
		t.Fatalf("the tree was killed before the 10 s timeout: %v", err)
	}

	clk.Advance(time.Second)
	select {
	case o := <-done:
		if o.err != nil {
			t.Errorf("a timeout is a result, not an error: %v", o.err)
		}
		if o.res.OK || !o.res.TimedOut {
			t.Errorf("result = %+v, want not ok and TimedOut", o.res)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("RunStatus did not return after the timeout: the process tree was not killed")
	}

	for end := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		err := syscall.Kill(grandchild, 0)
		if errors.Is(err, syscall.ESRCH) {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("the grandchild %d is still alive after the timeout: only the direct child was killed", grandchild)
		}
	}
}

func readPid(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return 0
	}
	return n
}
