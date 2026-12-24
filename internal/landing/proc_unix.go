//go:build !windows

package landing

import (
	"os/exec"
	"syscall"

	"github.com/shipafk/shipafk/internal/terminal"
)

// procTree is a started command and everything it starts.
type procTree struct{ pgid int }

// setCommandLine does nothing here: the arguments reach the shell as they are.
func setCommandLine(*exec.Cmd, terminal.Resolved, string) {}

// startTree starts cmd as the leader of its own session, so it has no terminal and kill
// reaches every descendant that did not leave its process group.
func startTree(cmd *exec.Cmd) (*procTree, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &procTree{pgid: cmd.Process.Pid}, nil
}

// kill ends the whole process group with a signal that no process can ignore.
func (t *procTree) kill() { _ = syscall.Kill(-t.pgid, syscall.SIGKILL) }

// close releases the tree; on Unix there is nothing to release.
func (t *procTree) close() {}
