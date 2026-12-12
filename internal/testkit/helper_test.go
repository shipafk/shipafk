package testkit

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestHelper_RunsNamedHelperWithArgs(t *testing.T) {
	cmd := HelperCommand(t, "echo", "a", "b")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if stdout.String() != "a b\n" && stdout.String() != "a b\r\n" {
		t.Fatalf("stdout = %q", stdout.String())
	}
	if stderr.Len() == 0 {
		t.Fatal("stderr is empty")
	}
}

func TestHelper_ExitCodeIsTheHelpersReturn(t *testing.T) {
	err := HelperCommand(t, "exit", "7").Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 7 {
		t.Fatalf("err = %v, want exit code 7", err)
	}
}

func TestHelper_UnknownNameExitsTwo(t *testing.T) {
	err := HelperCommand(t, "no-such-helper").Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 2 {
		t.Fatalf("err = %v, want exit code 2", err)
	}
}

func TestHelper_SelectorIsNotPassedOnToTheHelper(t *testing.T) {
	out, err := HelperCommand(t, "env").Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := string(bytes.TrimSpace(out)); got != `""` {
		t.Fatalf("helper saw selector %s", got)
	}
}

func TestHelper_UnstartedCommandCleansUpQuietly(t *testing.T) {
	HelperCommand(t, "hang") // never started: the cleanup must not fail the test
}

// waitGone fails the test if proc is still running after the limit. Process.Wait both
// detects the exit and reaps the child.
func waitGone(t *testing.T, proc *os.Process) {
	t.Helper()
	done := make(chan struct{})
	go func() { proc.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("helper outlived the test that started it")
	}
}

func TestHelper_CleanupKillsRunningHelper(t *testing.T) {
	var proc *os.Process
	t.Run("owner", func(t *testing.T) {
		cmd := HelperCommand(t, "hang")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		proc = cmd.Process
	})
	waitGone(t, proc)
}
