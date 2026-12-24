//go:build !windows

package github

import (
	"os/exec"
	"syscall"
)

// procTree is a started command and everything it starts.
type procTree struct{ pgid int }

// startTree starts cmd as the leader of its own process group, so kill reaches every
// descendant that did not leave the group.
func startTree(cmd *exec.Cmd) (*procTree, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &procTree{pgid: cmd.Process.Pid}, nil
}

// kill ends the whole process group.
func (t *procTree) kill() { _ = syscall.Kill(-t.pgid, syscall.SIGKILL) }

// close releases the tree; on Unix there is nothing to release.
func (t *procTree) close() {}
