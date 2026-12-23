package worktree

import (
	"fmt"
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/shipafk/shipafk/internal/terminal"
)

// procTree is a started command and everything it starts: a job object that ends its
// processes when terminated or when its handle closes.
type procTree struct{ job windows.Handle }

// setCommandLine writes the command line of cmd.exe, which does not read quotes the way
// other programs do: /s takes away the outer pair and leaves script as it is.
func setCommandLine(cmd *exec.Cmd, r terminal.Resolved, script string) {
	if r.ID == "cmd" {
		cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `"` + r.Path + `" /d /s /c "` + script + `"`}
	}
}

// startTree starts cmd without a console window and puts it in a new job object with
// kill-on-close.
// ponytail: the job is assigned right after the start, so a grandchild started in that
// window is outside it; a suspended start would close the window but os/exec cannot resume.
func startTree(cmd *exec.Cmd) (*procTree, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("worktree: CreateJobObject: %w", err)
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("worktree: SetInformationJobObject: %w", err)
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW
	if err := cmd.Start(); err != nil {
		_ = windows.CloseHandle(job)
		return nil, err
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err == nil {
		err = windows.AssignProcessToJobObject(job, h)
		_ = windows.CloseHandle(h)
	}
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("worktree: putting the command in a job object: %w", err)
	}
	return &procTree{job: job}, nil
}

// kill ends every process of the job.
func (t *procTree) kill() { _ = windows.TerminateJobObject(t.job, 1) }

// close closes the job handle, which ends anything still in the job.
func (t *procTree) close() { _ = windows.CloseHandle(t.job) }
