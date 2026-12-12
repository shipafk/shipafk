package terminal

import (
	"context"
	"io"
	"os"
	"sync"
	"syscall"
)

// FakeSpawner is a Spawner whose processes live in memory: no shell, no PTY. It is a test
// double (like clock.Fake); no production code imports it. Tests drive a child through
// the FakeProcess it returns.
type FakeSpawner struct {
	mu    sync.Mutex
	procs []*FakeProcess
	specs []SpawnSpec
	fail  error
}

// NewFakeSpawner returns a spawner with no processes yet.
func NewFakeSpawner() *FakeSpawner { return &FakeSpawner{} }

// FailWith makes every following Start return err; nil restores success.
func (s *FakeSpawner) FailWith(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail = err
}

// Start records the spec and returns a new FakeProcess.
func (s *FakeSpawner) Start(_ context.Context, spec SpawnSpec) (Process, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return nil, s.fail
	}
	pr, pw := io.Pipe()
	p := &FakeProcess{
		pid: 1000 + len(s.procs), pr: pr, pw: pw, done: make(chan struct{}),
		sizes: [][2]int{{spec.Cols, spec.Rows}}, ignored: map[os.Signal]bool{},
	}
	s.procs = append(s.procs, p)
	s.specs = append(s.specs, spec)
	return p, nil
}

// Count is the number of processes started.
func (s *FakeSpawner) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.procs)
}

// Proc is the i-th started process, in start order.
func (s *FakeSpawner) Proc(i int) *FakeProcess {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.procs[i]
}

// Spec is the spec of the i-th started process.
func (s *FakeSpawner) Spec(i int) SpawnSpec {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.specs[i]
}

// FakeProcess is an in-memory Process. The child's output travels through an io.Pipe, so
// Output blocks until the manager has read the bytes, as a child blocks on a full PTY.
type FakeProcess struct {
	pid int
	pr  *io.PipeReader
	pw  *io.PipeWriter

	mu      sync.Mutex
	input   []byte
	sizes   [][2]int
	signals []os.Signal
	ignored map[os.Signal]bool
	status  ExitStatus
	exited  bool
	closed  bool
	done    chan struct{}
}

func (p *FakeProcess) Pid() int { return p.pid }

func (p *FakeProcess) Read(b []byte) (int, error) { return p.pr.Read(b) }

// Write records the bytes (also after the exit, so a test can see input that should have
// been dropped) and fails once the child has exited.
func (p *FakeProcess) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.input = append(p.input, b...)
	if p.exited {
		return 0, io.ErrClosedPipe
	}
	return len(b), nil
}

func (p *FakeProcess) Resize(cols, rows int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sizes = append(p.sizes, [2]int{cols, rows})
	return nil
}

// Signal records sig and, unless the test asked to ignore it, ends the child by that signal.
func (p *FakeProcess) Signal(sig os.Signal) error {
	p.mu.Lock()
	p.signals = append(p.signals, sig)
	skip := p.ignored[sig]
	p.mu.Unlock()
	if skip {
		return nil
	}
	n := 0
	if s, ok := sig.(syscall.Signal); ok {
		n = int(s)
	}
	p.end(ExitStatus{Signal: n})
	return nil
}

func (p *FakeProcess) Wait() (ExitStatus, error) {
	<-p.done
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.status, nil
}

func (p *FakeProcess) Close() error {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	return p.pr.Close()
}

// Output is the child writing to its terminal; it returns when the manager has read the
// bytes, or with an error once the child ended or the manager closed the process.
func (p *FakeProcess) Output(b []byte) error {
	_, err := p.pw.Write(b)
	return err
}

// Exit ends the child with the exit code; only the first end counts.
func (p *FakeProcess) Exit(code int) { p.end(ExitStatus{Code: code}) }

// ExitSignal ends the child as if signal number sig killed it.
func (p *FakeProcess) ExitSignal(sig int) { p.end(ExitStatus{Signal: sig}) }

func (p *FakeProcess) end(st ExitStatus) {
	p.mu.Lock()
	if p.exited {
		p.mu.Unlock()
		return
	}
	p.exited, p.status = true, st
	p.mu.Unlock()
	p.pw.CloseWithError(io.EOF) // the reader sees every byte written so far, then EOF
	close(p.done)
}

// IgnoreAllButKill makes Signal a no-op for everything except os.Kill.
func (p *FakeProcess) IgnoreAllButKill() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range []os.Signal{syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT} {
		p.ignored[s] = true
	}
}

// Input is every byte written to the child so far.
func (p *FakeProcess) Input() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]byte(nil), p.input...)
}

// Size is the last size the child was given (the spec size until the first Resize).
func (p *FakeProcess) Size() (cols, rows int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	last := p.sizes[len(p.sizes)-1]
	return last[0], last[1]
}

// Sizes is every size the child was given, the spawn size first.
func (p *FakeProcess) Sizes() [][2]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([][2]int(nil), p.sizes...)
}

// Signals is every signal sent to the child.
func (p *FakeProcess) Signals() []os.Signal {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]os.Signal(nil), p.signals...)
}

// Exited reports whether the child has ended.
func (p *FakeProcess) Exited() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exited
}

// Closed reports whether the manager released the process.
func (p *FakeProcess) Closed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}
