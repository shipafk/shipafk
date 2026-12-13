package terminal

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sync"
	"time"
)

const (
	readChunk = 32 << 10
	// drainGrace is how long the output may keep coming after the child ended (a
	// background process can hold the PTY open) before the manager closes it.
	drainGrace = 500 * time.Millisecond
	// maxPending bounds what one attachment may have queued and not yet taken.
	maxPending = ringMaxBytes
)

// term is one running (or ended, until closed) terminal of this daemon run.
type term struct {
	m       *Manager
	id      string
	owner   string
	kind    Kind
	project string
	proc    Process

	mu         sync.Mutex // guards the fields below; never held across a call into proc
	ring       *ring
	subs       map[*sub]struct{}
	last       *sub // the attachment that typed last
	cols, rows int  // the size the PTY should have
	ended      bool

	wmu sync.Mutex // serialises writes to the process
	rmu sync.Mutex // serialises resizes of the process

	readDone chan struct{} // the output reader returned
	done     chan struct{} // the terminal has ended: state recorded, attachments finished
}

// readLoop drains the process whether or not anyone is attached: the scrollback gets the
// bytes and every attachment's queue gets a copy, and neither ever waits for a device.
func (t *term) readLoop() {
	defer t.m.wg.Done()
	defer close(t.readDone)
	buf := make([]byte, readChunk)
	for {
		n, err := t.proc.Read(buf)
		if n > 0 {
			t.publish(bytes.Clone(buf[:n]))
		}
		if err != nil {
			return
		}
	}
}

func (t *term) publish(chunk []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ring.write(chunk)
	for s := range t.subs {
		if !s.push(chunk) {
			delete(t.subs, s) // too far behind: it re-attaches with replay
			if t.last == s {
				t.last = nil
			}
		}
	}
}

// waitLoop waits for the child, lets the reader take the last bytes, releases the PTY
// and records the end.
func (t *term) waitLoop() {
	defer t.m.wg.Done()
	st, werr := t.proc.Wait()
	tm := t.m.clk.NewTimer(drainGrace)
	select {
	case <-t.readDone:
	case <-tm.C():
	}
	tm.Stop()
	if err := t.proc.Close(); err != nil {
		t.m.log.Debug("terminal process release failed", "terminal", t.id, "error", err)
	}
	<-t.readDone
	t.finish(st, werr)
}

// finish marks the terminal ended. The order matters to observers: memory first (input is
// ignored from here), then the slot, then the row (what List shows), then done.
func (t *term) finish(st ExitStatus, werr error) {
	m := t.m
	t.mu.Lock()
	t.ended = true
	for s := range t.subs {
		s.finish()
	}
	t.mu.Unlock()
	m.release(t.owner)
	var code any
	var exitCode *int
	if werr == nil {
		c := st.Code
		if st.Signal > 0 {
			c = 128 + st.Signal
		}
		code, exitCode = c, &c
	}
	exitedAt := m.clk.Now()
	_, err := m.db.ExecContext(context.Background(),
		`UPDATE terminals SET state = 'exited', exit_code = ?, exited_at = ?, pid = NULL WHERE id = ?`,
		code, exitedAt.UnixMilli(), t.id)
	if err != nil {
		m.log.Warn("terminal exit not recorded", "terminal", t.id, "error", err)
	}
	m.log.Info("terminal ended", "terminal", t.id, "exit_code", code, "signal", st.Signal)
	close(t.done)
	m.mu.Lock()
	hooks := slices.Clone(m.onExit)
	m.mu.Unlock()
	info := Info{ID: t.id, Kind: t.kind, State: StateExited, MemberID: t.owner, ProjectID: t.project,
		ExitCode: exitCode, ExitedAt: time.UnixMilli(exitedAt.UnixMilli()).UTC()}
	for _, fn := range hooks {
		fn(info)
	}
}

// applySize gives the process the size the terminal should have now.
func (t *term) applySize() {
	t.rmu.Lock()
	defer t.rmu.Unlock()
	t.mu.Lock()
	cols, rows, ended := t.cols, t.rows, t.ended
	t.mu.Unlock()
	if ended {
		return
	}
	if err := t.proc.Resize(cols, rows); err != nil {
		t.m.log.Warn("terminal resize failed", "terminal", t.id, "error", err)
		return
	}
	if _, err := t.m.db.ExecContext(context.Background(), `UPDATE terminals SET cols = ?, rows = ? WHERE id = ?`,
		cols, rows, t.id); err != nil {
		t.m.log.Warn("terminal size not recorded", "terminal", t.id, "error", err)
	}
}

// sub is one attached device: a bounded queue of output chunks that a pump goroutine
// hands to the device, so a slow device never holds up the reader or other devices.
type sub struct {
	m    *Manager
	t    *term // nil on an attachment to an ended terminal
	out  chan []byte
	wake chan struct{}
	stop chan struct{}
	once sync.Once

	cols, rows int // this device's size; guarded by t.mu

	mu      sync.Mutex
	q       [][]byte
	pending int
	fin     bool // nothing more will be queued; the pump ends when the queue is empty
}

func newSub(m *Manager, cols, rows int) *sub {
	return &sub{
		m: m, cols: cols, rows: rows,
		out: make(chan []byte), wake: make(chan struct{}, 1), stop: make(chan struct{}),
	}
}

// push queues a chunk; false means the device is too far behind and has been finished.
func (s *sub) push(b []byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fin {
		return true
	}
	if s.pending+len(b) > maxPending {
		s.fin = true
		s.wakeUp()
		return false
	}
	s.q = append(s.q, b)
	s.pending += len(b)
	s.wakeUp()
	return true
}

// finish ends the stream after what is queued.
func (s *sub) finish() {
	s.mu.Lock()
	s.fin = true
	s.mu.Unlock()
	s.wakeUp()
}

func (s *sub) wakeUp() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *sub) pop() (b []byte, last bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.q) == 0 {
		return nil, s.fin
	}
	b = s.q[0]
	s.q[0] = nil
	s.q = s.q[1:]
	s.pending -= len(b)
	return b, false
}

func (s *sub) pump() {
	defer s.m.wg.Done()
	defer close(s.out)
	for {
		b, last := s.pop()
		if b != nil {
			select {
			case s.out <- b:
			case <-s.stop:
				return
			case <-s.m.quit:
				return
			}
			continue
		}
		if last {
			return
		}
		select {
		case <-s.wake:
		case <-s.stop:
			return
		case <-s.m.quit:
			return
		}
	}
}

// Write sends input and makes this attachment the last typer. Input to an exited
// terminal is ignored and returns nil.
func (a *Attachment) Write(p []byte) error {
	if a.ReadOnly {
		return denied("this attachment is read-only")
	}
	t := a.s.t
	if t == nil {
		return nil
	}
	t.mu.Lock()
	if t.ended {
		t.mu.Unlock()
		return nil
	}
	resize := false
	if t.last != a.s {
		t.last = a.s
		if t.cols != a.s.cols || t.rows != a.s.rows {
			t.cols, t.rows = a.s.cols, a.s.rows
			resize = true
		}
	}
	t.mu.Unlock()
	if resize {
		t.applySize()
	}
	t.wmu.Lock()
	_, err := t.proc.Write(p)
	t.wmu.Unlock()
	if err != nil {
		t.mu.Lock()
		ended := t.ended
		t.mu.Unlock()
		if !ended {
			return fmt.Errorf("terminal: write to the process: %w", err)
		}
	}
	return nil
}

// Resize records this device's size (cols and rows 1..65535, else ErrInvalidArgument); the
// PTY takes it only while this attachment is the last typer.
func (a *Attachment) Resize(cols, rows int) error {
	if !validSize(cols, rows) {
		return invalid("size must be %d..%d columns and rows", minSize, maxSize)
	}
	t := a.s.t
	if t == nil {
		return nil
	}
	t.mu.Lock()
	a.s.cols, a.s.rows = cols, rows
	apply := !t.ended && t.last == a.s && (t.cols != cols || t.rows != rows)
	if apply {
		t.cols, t.rows = cols, rows
	}
	t.mu.Unlock()
	if apply {
		t.applySize()
	}
	return nil
}

// Close detaches. It is idempotent and never blocks the child.
func (a *Attachment) Close() {
	s := a.s
	s.once.Do(func() {
		if t := s.t; t != nil {
			t.mu.Lock()
			delete(t.subs, s)
			if t.last == s {
				t.last = nil
			}
			t.mu.Unlock()
		}
		close(s.stop)
	})
}
