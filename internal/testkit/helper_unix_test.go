//go:build !windows

package testkit

import (
	"errors"
	"fmt"
	"syscall"
	"testing"
	"time"
)

// A helper that started a child of its own must not leave it running: the group is killed.
func TestHelper_CleanupKillsHelpersChildren(t *testing.T) {
	var pid int
	t.Run("owner", func(t *testing.T) {
		cmd := HelperCommand(t, "spawn")
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if _, err := fmt.Fscan(out, &pid); err != nil || pid <= 0 {
			t.Fatalf("no child pid from the helper: %v", err)
		}
	})
	deadline := time.Now().Add(15 * time.Second)
	for {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the helper's child outlived the test")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
