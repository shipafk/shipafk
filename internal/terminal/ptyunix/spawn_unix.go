//go:build !windows

package ptyunix

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/terminal"
)

const (
	// defaultGrace is how long Close leaves a process group between SIGHUP and SIGKILL when
	// Spawner.Grace is zero.
	defaultGrace = 3 * time.Second
	maxSize      = 65535
	killWait     = 5 * time.Second // how long Close waits for a SIGKILLed leader to be reaped
	pollStep     = 10 * time.Millisecond
)

// Start runs the spec on a new PTY with setsid, so the child leads a session and a process
// group of its own and has the PTY as controlling terminal. The context only bounds the
// start: the child never depends on it. The environment is the daemon's without the
// brand-prefixed variables, then spec.Env, then TERM and COLORTERM.
func (s *Spawner) Start(ctx context.Context, spec terminal.SpawnSpec) (terminal.Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	argv := spec.Argv
	if spec.Kind == terminal.KindShell {
		argv = append([]string{spec.Shell.Path}, spec.Shell.Args...)
	}
	if len(argv) == 0 || argv[0] == "" {
		return nil, errors.New("ptyunix: nothing to run")
	}
	if spec.Cols < 1 || spec.Cols > maxSize || spec.Rows < 1 || spec.Rows > maxSize {
		return nil, fmt.Errorf("ptyunix: size must be 1..%d columns and rows", maxSize)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = spec.Cwd
	cmd.Env = childEnv(os.Environ(), spec.Env)
	master, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: uint16(spec.Rows), Cols: uint16(spec.Cols)})
	if err != nil {
		return nil, fmt.Errorf("ptyunix: start: %w", err)
	}
	f, err := pollable(master)
	if err != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
		return nil, fmt.Errorf("ptyunix: start: %w", err)
	}
	grace := s.Grace
	if grace <= 0 {
		grace = defaultGrace
	}
	p := &proc{pid: cmd.Process.Pid, pty: f, grace: grace, done: make(chan struct{})}
	go p.reap(cmd)
	return p, nil
}

// childEnv is the daemon environment without brand-prefixed variables, then extra, then
// the terminal type. A later entry for the same key wins (os/exec drops the earlier ones).
func childEnv(daemon, extra []string) []string {
	env := make([]string, 0, len(daemon)+len(extra)+2)
	for _, kv := range daemon {
		if !strings.HasPrefix(kv, brand.EnvPrefix) {
			env = append(env, kv)
		}
	}
	env = append(env, extra...)
	return append(env, "TERM=xterm-256color", "COLORTERM=truecolor")
}

// pollable replaces the PTY master with a non-blocking duplicate that the runtime poller
// owns, so that closing it makes a blocked Read return. creack/pty hands out a blocking
// file whose Close would wait for the Read.
func pollable(master *os.File) (*os.File, error) {
	var nfd int
	var ferr error
	raw, err := master.SyscallConn()
	if err == nil {
		err = raw.Control(func(fd uintptr) { nfd, ferr = unix.FcntlInt(fd, unix.F_DUPFD_CLOEXEC, 0) })
	}
	_ = master.Close()
	if err == nil {
		err = ferr
	}
	if err != nil {
		return nil, err
	}
	if err := unix.SetNonblock(nfd, true); err != nil {
		_ = unix.Close(nfd)
		return nil, err
	}
	return os.NewFile(uintptr(nfd), "pty"), nil
}

// proc is one child on a PTY. Pid, the group and the descriptor never change; status and
// err are written once, before done is closed.
type proc struct {
	pid   int
	pty   *os.File
	grace time.Duration

	done   chan struct{} // the leader has been reaped
	status terminal.ExitStatus
	err    error

	closeOnce sync.Once
	closeErr  error
}

// reap waits for the leader as soon as it ends, so there is never a zombie, whether or
// not anyone calls Wait.
func (p *proc) reap(cmd *exec.Cmd) {
	defer close(p.done)
	err := cmd.Wait()
	ps := cmd.ProcessState
	if ps == nil {
		p.err = err
		return
	}
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		p.status = terminal.ExitStatus{Signal: int(ws.Signal())}
		return
	}
	p.status = terminal.ExitStatus{Code: ps.ExitCode()}
}

func (p *proc) Pid() int { return p.pid }

// Read returns io.EOF once every holder of the terminal has gone.
func (p *proc) Read(b []byte) (int, error) {
	n, err := p.pty.Read(b)
	if errors.Is(err, syscall.EIO) { // Linux: the slave side is closed
		err = io.EOF
	}
	return n, err
}

func (p *proc) Write(b []byte) (int, error) { return p.pty.Write(b) }

// Resize sets the window size the child sees (TIOCSWINSZ); the kernel sends it SIGWINCH.
func (p *proc) Resize(cols, rows int) error {
	if cols < 1 || cols > maxSize || rows < 1 || rows > maxSize {
		return fmt.Errorf("ptyunix: size must be 1..%d columns and rows", maxSize)
	}
	raw, err := p.pty.SyscallConn()
	if err != nil {
		return err
	}
	var ierr error
	if err := raw.Control(func(fd uintptr) {
		ierr = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{Row: uint16(rows), Col: uint16(cols)})
	}); err != nil {
		return err
	}
	return ierr
}

// Signal sends sig to the whole process group of the child. os.ErrProcessDone means the
// leader has ended: the group id may be free again, so nothing is sent.
func (p *proc) Signal(sig os.Signal) error {
	s, ok := sig.(syscall.Signal)
	if !ok {
		return fmt.Errorf("ptyunix: unsupported signal %v", sig)
	}
	select {
	case <-p.done:
		return os.ErrProcessDone
	default:
	}
	return syscall.Kill(-p.pid, s)
}

// Wait returns when the leader has ended, as often as it is called.
func (p *proc) Wait() (terminal.ExitStatus, error) {
	<-p.done
	return p.status, p.err
}

// Close ends whatever is left of the process group (SIGHUP, then SIGKILL after the grace),
// waits for the leader to be reaped and releases the PTY; a Read in progress returns. It is
// idempotent and a concurrent second call waits for the first.
func (p *proc) Close() error {
	p.closeOnce.Do(func() {
		killErr := p.endGroup()
		p.closeErr = errors.Join(killErr, p.pty.Close())
	})
	return p.closeErr
}

// endGroup returns at once when no process of the group is left. The leader may have been
// reaped long ago, but a process group id stays taken while a member exists.
func (p *proc) endGroup() error {
	if syscall.Kill(-p.pid, syscall.SIGHUP) == nil {
		grace := time.NewTimer(p.grace)
		defer grace.Stop()
		tick := time.NewTicker(pollStep)
		defer tick.Stop()
	wait:
		for {
			select {
			case <-grace.C:
				_ = syscall.Kill(-p.pid, syscall.SIGKILL)
				break wait
			case <-tick.C:
				if errors.Is(syscall.Kill(-p.pid, 0), syscall.ESRCH) {
					break wait
				}
			}
		}
	}
	t := time.NewTimer(killWait)
	defer t.Stop()
	select {
	case <-p.done:
		return nil
	case <-t.C:
		return errors.New("ptyunix: the process did not end after SIGKILL")
	}
}
