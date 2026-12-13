package conpty

import (
	"os"
	"syscall"
	"testing"
)

// S48 follow-up: the close path's SIGHUP (and SIGTERM) must end the tree at once instead
// of being unsupported, which made every Windows close wait the full grace period.
func TestF09_B_closeSignalsHupAndTermTerminate(t *testing.T) {
	for _, sig := range []os.Signal{syscall.SIGHUP, syscall.SIGTERM, syscall.SIGKILL, os.Kill} {
		if got := signalAction(sig); got != sigTerminate {
			t.Errorf("signalAction(%v) = %v, want the terminate action", sig, got)
		}
	}
	if got := signalAction(syscall.SIGINT); got != sigCtrlC {
		t.Errorf("signalAction(SIGINT) = %v, want Ctrl+C", got)
	}
}
