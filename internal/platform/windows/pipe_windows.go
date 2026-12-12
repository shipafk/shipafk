package windows

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"
	"unsafe"

	xwin "golang.org/x/sys/windows"
)

// pipeLocal is the Windows Local (CTLWIN): a per-user named pipe whose DACL lets only the
// current user in (PipeSDDL), closed to remote clients. Connections are overlapped handles
// wrapped in *os.File, so reads and writes use the runtime poller and honour deadlines.
type pipeLocal struct{}

const pipePrefix = `\\.\pipe\`

// dialWait bounds how long Dial waits while every instance of the pipe is busy.
const dialWait = 5 * time.Second

func checkPipeName(ep string) error {
	if len(ep) <= len(pipePrefix) || !strings.EqualFold(ep[:len(pipePrefix)], pipePrefix) ||
		strings.ContainsRune(ep[len(pipePrefix):], '\\') {
		return fmt.Errorf("windows platform: %q is not a local named pipe name", ep)
	}
	return nil
}

type pipeAddr string

func (pipeAddr) Network() string  { return "pipe" }
func (a pipeAddr) String() string { return string(a) }

type pipeConn struct {
	*os.File
	addr pipeAddr
}

func (c *pipeConn) LocalAddr() net.Addr  { return c.addr }
func (c *pipeConn) RemoteAddr() net.Addr { return c.addr }

func newPipeConn(h xwin.Handle, name string) net.Conn {
	return &pipeConn{File: os.NewFile(uintptr(h), name), addr: pipeAddr(name)}
}

// Listen creates the first instance of the pipe; FILE_FLAG_FIRST_PIPE_INSTANCE makes it fail
// when the name already exists, so a second listener or a squatter is refused.
func (pipeLocal) Listen(ep string) (net.Listener, error) {
	if err := checkPipeName(ep); err != nil {
		return nil, err
	}
	sid, err := currentSID()
	if err != nil {
		return nil, err
	}
	sddl, err := PipeSDDL(sid.String())
	if err != nil {
		return nil, err
	}
	sd, err := xwin.SecurityDescriptorFromString(sddl)
	if err != nil {
		return nil, fmt.Errorf("windows platform: pipe security descriptor: %w", err)
	}
	l := &pipeListener{name: ep, ops: map[*pending]struct{}{}, sa: &xwin.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(xwin.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}}
	if l.next, err = l.instance(true); err != nil {
		return nil, fmt.Errorf("windows platform: create pipe %s: %w", ep, err)
	}
	if l.closeEv, err = xwin.CreateEvent(nil, 1, 0, nil); err != nil {
		xwin.CloseHandle(l.next)
		return nil, fmt.Errorf("windows platform: create event: %w", err)
	}
	return l, nil
}

// Dial opens the pipe for read and write at identification level only (the server cannot
// impersonate the caller) and refuses a pipe not owned by the current user.
func (pipeLocal) Dial(ep string) (net.Conn, error) {
	if err := checkPipeName(ep); err != nil {
		return nil, err
	}
	name, err := xwin.UTF16PtrFromString(ep)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(dialWait)
	for {
		h, err := xwin.CreateFile(name, xwin.GENERIC_READ|xwin.GENERIC_WRITE, 0, nil, xwin.OPEN_EXISTING,
			xwin.FILE_FLAG_OVERLAPPED|xwin.SECURITY_SQOS_PRESENT|xwin.SECURITY_IDENTIFICATION, 0)
		if err == nil {
			if err := checkOwner(h); err != nil {
				xwin.CloseHandle(h)
				return nil, err
			}
			return newPipeConn(h, ep), nil
		}
		if !errors.Is(err, xwin.ERROR_PIPE_BUSY) || time.Now().After(deadline) {
			return nil, fmt.Errorf("windows platform: dial %s: %w", ep, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// checkOwner fails unless the pipe behind h is owned by the user of this process.
func checkOwner(h xwin.Handle) error {
	sd, err := xwin.GetSecurityInfo(h, xwin.SE_FILE_OBJECT, xwin.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("windows platform: read pipe owner: %w", err)
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return fmt.Errorf("windows platform: read pipe owner: %w", err)
	}
	me, err := currentSID()
	if err != nil {
		return err
	}
	if owner == nil || !owner.Equals(me) {
		return errors.New("windows platform: the pipe is not owned by the current user")
	}
	return nil
}

type pipeListener struct {
	name    string
	sa      *xwin.SecurityAttributes
	closeEv xwin.Handle // set by Close; wakes every Accept

	mu     sync.Mutex
	next   xwin.Handle // the listening instance no Accept has taken yet, or 0
	closed bool
	ops    map[*pending]struct{} // connects in flight; holding them keeps them on the heap
	wg     sync.WaitGroup        // running Accepts; closeEv is freed after them
}

func (l *pipeListener) instance(first bool) (xwin.Handle, error) {
	name, err := xwin.UTF16PtrFromString(l.name)
	if err != nil {
		return 0, err
	}
	flags := uint32(xwin.PIPE_ACCESS_DUPLEX | xwin.FILE_FLAG_OVERLAPPED)
	if first {
		flags |= xwin.FILE_FLAG_FIRST_PIPE_INSTANCE
	}
	return xwin.CreateNamedPipe(name, flags,
		xwin.PIPE_TYPE_BYTE|xwin.PIPE_READMODE_BYTE|xwin.PIPE_WAIT|xwin.PIPE_REJECT_REMOTE_CLIENTS,
		xwin.PIPE_UNLIMITED_INSTANCES, 64<<10, 64<<10, 0, l.sa)
}

// Accept waits for a client on a listening instance, then creates the next instance at once
// so the pipe name stays held by this listener.
func (l *pipeListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil, net.ErrClosed
	}
	h := l.next
	l.next = 0
	l.wg.Add(1)
	l.mu.Unlock()
	defer l.wg.Done()

	if h == 0 {
		var err error
		if h, err = l.instance(false); err != nil {
			return nil, fmt.Errorf("windows platform: create pipe instance: %w", err)
		}
	}
	if err := l.connect(h); err != nil {
		xwin.CloseHandle(h)
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		xwin.CloseHandle(h)
		return nil, net.ErrClosed
	}
	if l.next == 0 {
		if n, err := l.instance(false); err == nil {
			l.next = n
		}
	}
	return newPipeConn(h, l.name), nil
}

// pending is one overlapped ConnectNamedPipe. The kernel writes into it until the operation
// completes, so it must not live on a goroutine stack, which the runtime may move: l.ops
// holds it, which makes the compiler allocate it on the heap.
type pending struct {
	ov xwin.Overlapped
}

func (l *pipeListener) connect(h xwin.Handle) error {
	ev, err := xwin.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return fmt.Errorf("windows platform: create event: %w", err)
	}
	defer xwin.CloseHandle(ev)
	p := &pending{ov: xwin.Overlapped{HEvent: ev}}
	l.mu.Lock()
	l.ops[p] = struct{}{}
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.ops, p)
		l.mu.Unlock()
	}()
	err = xwin.ConnectNamedPipe(h, &p.ov)
	switch {
	case err == nil, errors.Is(err, xwin.ERROR_PIPE_CONNECTED):
		return nil
	case !errors.Is(err, xwin.ERROR_IO_PENDING):
		return fmt.Errorf("windows platform: connect pipe: %w", err)
	}
	// closeEv comes first, so a Close wins over a client arriving at the same moment.
	w, err := xwin.WaitForMultipleObjects([]xwin.Handle{l.closeEv, ev}, false, xwin.INFINITE)
	var n uint32
	if err == nil && w == xwin.WAIT_OBJECT_0+1 {
		if err := xwin.GetOverlappedResult(h, &p.ov, &n, false); err != nil {
			return fmt.Errorf("windows platform: connect pipe: %w", err)
		}
		return nil
	}
	_ = xwin.CancelIoEx(h, &p.ov)
	_ = xwin.GetOverlappedResult(h, &p.ov, &n, true) // the kernel is done with p after this
	if err != nil {
		return fmt.Errorf("windows platform: wait for pipe client: %w", err)
	}
	return net.ErrClosed
}

// Close stops listening: Accepts in progress return net.ErrClosed, connections already
// accepted stay open.
func (l *pipeListener) Close() error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return net.ErrClosed
	}
	l.closed = true
	if l.next != 0 {
		xwin.CloseHandle(l.next)
		l.next = 0
	}
	err := xwin.SetEvent(l.closeEv)
	l.mu.Unlock()
	l.wg.Wait()
	xwin.CloseHandle(l.closeEv)
	return err
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr(l.name) }
