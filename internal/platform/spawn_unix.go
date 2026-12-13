//go:build !windows

package platform

import (
	"os/exec"
	"syscall"
)

// SpawnSession starts program in a new session (setsid), so a signal to the caller's
// process group does not reach it; stdin, stdout and stderr are the null device. The child
// is reaped in the background.
func SpawnSession(program string, args []string) error {
	cmd := exec.Command(program, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}
