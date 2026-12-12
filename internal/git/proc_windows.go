//go:build windows

package git

import (
	"os/exec"
	"strconv"
	"syscall"
)

// confineProcess gives git its own process group and makes the cancel of its context end
// the whole process tree with taskkill, so a child that holds the output pipes cannot
// outlive the command.
func confineProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP, HideWindow: true}
	cmd.Cancel = func() error {
		pid := strconv.Itoa(cmd.Process.Pid)
		_ = exec.Command("taskkill", "/T", "/F", "/PID", pid).Run()
		return cmd.Process.Kill()
	}
}
