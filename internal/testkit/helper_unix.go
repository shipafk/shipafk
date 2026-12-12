//go:build !windows

package testkit

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// prepareHelper puts the helper in its own process group and makes cancellation kill the
// whole group, so children the helper started die with it.
func prepareHelper(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}
