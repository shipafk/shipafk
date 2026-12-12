//go:build !windows

package git

import (
	"errors"
	"os/exec"
	"syscall"
)

// confineProcess puts git in a process group of its own and makes the cancel of its
// context kill the whole group, so a hook, a credential helper or an ssh child that holds
// the output pipes cannot outlive the command.
func confineProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
}
