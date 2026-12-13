//go:build !windows

package project

import (
	"os/exec"
	"syscall"
)

// killTree starts cmd as the leader of its own process group, so a cancel kills every
// descendant that did not leave the group.
func killTree(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
