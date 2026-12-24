//go:build windows

package conpty

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/shipafk/shipafk/internal/terminal"
)

const (
	maxSize  = 65535           // the terminal size range of F-09
	maxCoord = 32767           // a pseudo console size is a COORD of two SHORTs
	killCode = 1               // exit code given by TerminateJobObject, as os.Process.Kill does
	killWait = 5 * time.Second // how long Close waits for a terminated child to be reaped
)

// Start runs the spec on a new pseudo console of the requested size, inside a new job
// object with kill-on-close. The context only bounds the start: the child never depends
// on it. The environment is the daemon's without the brand-prefixed variables, then
// spec.Env, then TERM and COLORTERM.
func (s *Spawner) Start(ctx context.Context, spec terminal.SpawnSpec) (terminal.Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	argv := spec.Argv
	if spec.Kind == terminal.KindShell {
		argv = append([]string{spec.Shell.Path}, spec.Shell.Args...)
	}
	if len(argv) == 0 || argv[0] == "" {
		return nil, errors.New("conpty: nothing to run")
	}
	size, err := consoleSize(spec.Cols, spec.Rows)
	if err != nil {
		return nil, err
	}
	path, err := exec.LookPath(argv[0])
	if err != nil {
		return nil, fmt.Errorf("conpty: start: %w", err)
	}
	line, err := commandLine(path, argv[1:])
	if err != nil {
		return nil, err
	}
	env, err := envBlock(childEnv(os.Environ(), spec.Env))
	if err != nil {
		return nil, err
	}
	app, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, errors.New("conpty: the program path holds a NUL")
	}
	cmd, err := windows.UTF16PtrFromString(line)
	if err != nil {
		return nil, errors.New("conpty: the command line holds a NUL")
	}
	var dir *uint16
	if spec.Cwd != "" {
		if dir, err = windows.UTF16PtrFromString(spec.Cwd); err != nil {
			return nil, errors.New("conpty: the working directory holds a NUL")
		}
	}
	return start(app, cmd, env, dir, size)
}

// consoleSize checks a terminal size and fits it into a COORD: F-09 allows up to 65,535
// columns and rows, a pseudo console at most 32,767.
func consoleSize(cols, rows int) (windows.Coord, error) {
	if cols < 1 || cols > maxSize || rows < 1 || rows > maxSize {
		return windows.Coord{}, fmt.Errorf("conpty: size must be 1..%d columns and rows", maxSize)
	}
	return windows.Coord{X: int16(min(cols, maxCoord)), Y: int16(min(rows, maxCoord))}, nil
}

func start(app, cmd *uint16, env []uint16, dir *uint16, size windows.Coord) (_ *proc, err error) {
	p := &proc{done: make(chan struct{})}
	defer func() {
		if err != nil {
			_ = p.free()
		}
	}()
	if p.job, err = newJob(); err != nil {
		return nil, err
	}

	// Our ends (input write, output read) are synchronous pipes in os.File: Close cancels
	// a blocked Read or Write (CancelIoEx) and later calls get os.ErrClosed.
	var inR, inW, outR, outW windows.Handle
	if err = windows.CreatePipe(&inR, &inW, nil, 0); err != nil {
		return nil, fmt.Errorf("conpty: CreatePipe: %w", err)
	}
	p.in = os.NewFile(uintptr(inW), "conpty-in")
	if err = windows.CreatePipe(&outR, &outW, nil, 0); err != nil {
		_ = windows.CloseHandle(inR)
		return nil, fmt.Errorf("conpty: CreatePipe: %w", err)
	}
	p.out = os.NewFile(uintptr(outR), "conpty-out")

	// Flags 0: no PSEUDOCONSOLE_INHERIT_CURSOR, which would wait for a cursor-position
	// reply. The pipes carry UTF-8 and VT sequences either way.
	err = windows.CreatePseudoConsole(size, inR, outW, 0, &p.hpc)
	// The pseudo console holds duplicates of its ends: ours go now, or Read never ends.
	_ = windows.CloseHandle(inR)
	_ = windows.CloseHandle(outW)
	if err != nil {
		p.hpc = 0
		return nil, fmt.Errorf("conpty: CreatePseudoConsole: %w", err)
	}

	list := startAttrs((*uintptr)(&p.hpc), (*uintptr)(&p.job))
	attrs, err := windows.NewProcThreadAttributeList(uint32(len(list)))
	if err != nil {
		return nil, fmt.Errorf("conpty: NewProcThreadAttributeList: %w", err)
	}
	defer attrs.Delete() // after CreateProcess, which copies what it needs
	for _, a := range list {
		if err = attrs.Update(a.id, a.value, a.size); err != nil {
			return nil, fmt.Errorf("conpty: proc thread attribute %#x: %w", a.id, err)
		}
	}

	si := windows.StartupInfoEx{ProcThreadAttributeList: attrs.List()}
	si.Cb = uint32(unsafe.Sizeof(si))
	// Explicitly invalid standard handles: otherwise a daemon whose own stdio is
	// redirected passes it on and the child writes there instead of to the pseudo console.
	si.Flags = windows.STARTF_USESTDHANDLES
	si.StdInput, si.StdOutput, si.StdErr = windows.InvalidHandle, windows.InvalidHandle, windows.InvalidHandle
	var pi windows.ProcessInformation
	if err = windows.CreateProcess(app, cmd, nil, nil, false, creationFlags(), &env[0], dir, &si.StartupInfo, &pi); err != nil {
		return nil, fmt.Errorf("conpty: CreateProcess: %w", err)
	}
	_ = windows.CloseHandle(pi.Thread)
	p.pid = int(pi.ProcessId)
	go p.reap(pi.Process)
	return p, nil
}

// newJob creates an unnamed, non-inheritable job object that kills its processes when its
// last handle closes. Only this process holds that handle, so the daemon dying ends the tree.
func newJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("conpty: CreateJobObject: %w", err)
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = jobLimitFlags()
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		return 0, fmt.Errorf("conpty: SetInformationJobObject: %w", err)
	}
	return job, nil
}

// proc is one child on a pseudo console. pid, in and out never change; hpc and job are
// used under mu until closed; status and err are written once, before done is closed.
type proc struct {
	pid     int
	in, out *os.File

	mu     sync.Mutex
	closed bool
	hpc    windows.Handle
	job    windows.Handle

	done   chan struct{} // the child has ended and its handle is closed
	status terminal.ExitStatus
	err    error

	closeOnce sync.Once
	closeErr  error
}

// reap owns the process handle: it waits for the child, reads the exit code and closes
// the handle, whether or not anyone calls Wait.
func (p *proc) reap(h windows.Handle) {
	defer close(p.done)
	defer windows.CloseHandle(h)
	if _, err := windows.WaitForSingleObject(h, windows.INFINITE); err != nil {
		p.err = fmt.Errorf("conpty: wait: %w", err)
		return
	}
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		p.err = fmt.Errorf("conpty: exit code: %w", err)
		return
	}
	p.status = exitStatus(code)
}

func (p *proc) Pid() int { return p.pid }

// Read returns the pseudo console's output: VT sequences in UTF-8. It ends with an error
// once Close has run.
func (p *proc) Read(b []byte) (int, error) { return p.out.Read(b) }

// Write sends input (UTF-8 and VT sequences) to the pseudo console.
func (p *proc) Write(b []byte) (int, error) { return p.in.Write(b) }

// Resize sets the pseudo console size; the child gets a window-size event.
func (p *proc) Resize(cols, rows int) error {
	size, err := consoleSize(cols, rows)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return os.ErrClosed
	}
	return windows.ResizePseudoConsole(p.hpc, size)
}

// Pids returns the processes of the job: the child and everything started below it that is
// still running, also when the process in between has ended. It returns os.ErrClosed once
// Close has begun.
func (p *proc) Pids() ([]int, error) {
	const (
		basicProcessIDList = 3 // JobObjectBasicProcessIdList
		tries              = 5
		// JOBOBJECT_BASIC_PROCESS_ID_LIST is two DWORDs, then one ULONG_PTR per process:
		// the two counts take this many elements of a []uintptr.
		header = int(8 / unsafe.Sizeof(uintptr(0)))
	)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, os.ErrClosed
	}
	room := 64
	for range tries {
		buf := make([]uintptr, header+room)
		counts := (*struct{ assigned, listed uint32 })(unsafe.Pointer(&buf[0]))
		// Pinned, so that the address stays good while it travels as a uintptr.
		var pin runtime.Pinner
		pin.Pin(&buf[0])
		err := windows.QueryInformationJobObject(p.job, basicProcessIDList, uintptr(unsafe.Pointer(&buf[0])),
			uint32(uintptr(len(buf))*unsafe.Sizeof(buf[0])), nil)
		pin.Unpin()
		if errors.Is(err, windows.ERROR_MORE_DATA) {
			room = max(2*room, int(counts.assigned)+16)
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("conpty: QueryInformationJobObject: %w", err)
		}
		ids := buf[header:]
		out := make([]int, 0, counts.listed)
		for _, id := range ids[:min(int(counts.listed), len(ids))] {
			out = append(out, int(id))
		}
		return out, nil
	}
	return nil, errors.New("conpty: QueryInformationJobObject: the list keeps growing")
}

// Signal maps an interrupt to Ctrl-C (the byte 0x03 on the input, which the pseudo
// console turns into CTRL_C_EVENT) and a kill to TerminateJobObject, which ends the whole
// tree. os.ErrProcessDone means the child has ended; Close ends what is left.
func (p *proc) Signal(sig os.Signal) error {
	select {
	case <-p.done:
		return os.ErrProcessDone
	default:
	}
	switch signalAction(sig) {
	case sigCtrlC:
		_, err := p.in.Write([]byte{0x03})
		return err
	case sigTerminate:
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.closed {
			return os.ErrProcessDone
		}
		return windows.TerminateJobObject(p.job, killCode)
	}
	return errNotImplemented
}

// Wait returns when the child has ended, as often as it is called.
func (p *proc) Wait() (terminal.ExitStatus, error) {
	<-p.done
	return p.status, p.err
}

// Close ends whatever is left of the tree, waits for the child to be reaped and releases
// the pipes, the pseudo console and the job; a Read in progress returns. It is idempotent
// and a concurrent second call waits for the first.
func (p *proc) Close() error {
	p.closeOnce.Do(func() {
		p.mu.Lock()
		p.closed = true
		p.mu.Unlock()
		// An empty job makes this a no-op; if it fails, closing the job handle in free
		// still kills every process in it.
		_ = windows.TerminateJobObject(p.job, killCode)
		var errs []error
		t := time.NewTimer(killWait)
		select {
		case <-p.done:
		case <-t.C:
			errs = append(errs, errors.New("conpty: the process did not end after TerminateJobObject"))
		}
		t.Stop()
		p.closeErr = errors.Join(append(errs, p.free())...)
	})
	return p.closeErr
}

// free releases the handles in the one order that cannot deadlock: our pipe ends first,
// so a blocked Read returns and the pseudo console can no longer block on output nobody
// reads (ClosePseudoConsole waits for its host to exit before Windows 11 24H2); then the
// pseudo console; then the job, whose kill-on-close ends anything still in it.
func (p *proc) free() error {
	var errs []error
	if p.in != nil {
		errs = append(errs, p.in.Close())
	}
	if p.out != nil {
		errs = append(errs, p.out.Close())
	}
	if p.hpc != 0 {
		windows.ClosePseudoConsole(p.hpc)
	}
	if p.job != 0 {
		errs = append(errs, windows.CloseHandle(p.job))
	}
	return errors.Join(errs...)
}
