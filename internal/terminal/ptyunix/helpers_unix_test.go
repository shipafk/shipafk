//go:build !windows

package ptyunix_test

import (
	"context"
	"errors"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/terminal/ptyunix"
)

var _ terminal.Spawner = (*ptyunix.Spawner)(nil)

const bound = 10 * time.Second

// capture drains a process in its own goroutine, like the manager's read loop. detach
// makes it stop calling Read (nobody attached) until reattach.
type capture struct {
	mu     sync.Mutex
	cond   *sync.Cond // on mu
	buf    []byte
	paused bool
	done   chan struct{}
}

func newCapture(p terminal.Process) *capture {
	c := &capture{done: make(chan struct{})}
	c.cond = sync.NewCond(&c.mu)
	go func() {
		defer close(c.done)
		b := make([]byte, 4096)
		for {
			c.mu.Lock()
			for c.paused {
				c.cond.Wait()
			}
			c.mu.Unlock()
			n, err := p.Read(b)
			c.mu.Lock()
			c.buf = append(c.buf, b[:n]...)
			c.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	return c
}

func (c *capture) setPaused(v bool) {
	c.mu.Lock()
	c.paused = v
	c.mu.Unlock()
	c.cond.Broadcast()
}

func (c *capture) detach()   { c.setPaused(true) }
func (c *capture) reattach() { c.setPaused(false) }

func (c *capture) text() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return string(c.buf)
}

// waitFor fails the test when sub does not show up. The failure never prints the output.
func (c *capture) waitFor(t *testing.T, sub string) {
	t.Helper()
	if !poll(bound, func() bool { return strings.Contains(c.text(), sub) }) {
		t.Fatalf("output never contained %q (%d bytes seen)", sub, len(c.text()))
	}
}

func (c *capture) match(t *testing.T, re *regexp.Regexp) []string {
	t.Helper()
	var m []string
	if !poll(bound, func() bool { m = re.FindStringSubmatch(c.text()); return m != nil }) {
		t.Fatalf("output never matched %v (%d bytes seen)", re, len(c.text()))
	}
	return m
}

// end waits until Read has returned an error, that is until the output is over.
func (c *capture) end(t *testing.T) {
	t.Helper()
	select {
	case <-c.done:
	case <-time.After(bound):
		t.Fatal("Read never returned an error: the output did not end")
	}
}

func poll(d time.Duration, f func() bool) bool {
	deadline := time.Now().Add(d)
	for {
		if f() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
}

var gcRe = regexp.MustCompile(`gc:(\d+)\r?\n`)

// grandchild reads the pid a test script printed as "gc:<pid>" and makes sure it dies with
// the test even when the code under test failed to kill it.
func (c *capture) grandchild(t *testing.T) int {
	t.Helper()
	n, err := strconv.Atoi(c.match(t, gcRe)[1])
	if err != nil {
		t.Fatalf("grandchild pid: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Kill(n, syscall.SIGKILL) })
	return n
}

// gone waits until the process does not exist any more (a zombie still answers signal 0).
func gone(pid int) bool {
	return poll(5*time.Second, func() bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) })
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

// shell is a spec that runs script with /bin/sh in a fresh directory.
func shell(t *testing.T, script string) terminal.SpawnSpec {
	t.Helper()
	return terminal.SpawnSpec{
		Kind:  terminal.KindShell,
		Shell: terminal.Resolved{ID: "sh", Path: "/bin/sh", Args: []string{"-c", script}},
		Cwd:   t.TempDir(), Cols: 100, Rows: 30,
	}
}

func newSpawner() *ptyunix.Spawner { return &ptyunix.Spawner{Grace: 300 * time.Millisecond} }

// startSpec starts the spec and kills and releases the process when the test ends.
func startSpec(t *testing.T, sp *ptyunix.Spawner, spec terminal.SpawnSpec) terminal.Process {
	t.Helper()
	p, err := sp.Start(context.Background(), spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = p.Signal(os.Kill); _ = p.Close() })
	return p
}

// run starts script and drains its output.
func run(t *testing.T, script string) (terminal.Process, *capture) {
	t.Helper()
	p := startSpec(t, newSpawner(), shell(t, script))
	return p, newCapture(p)
}

func waitStatus(t *testing.T, p terminal.Process) terminal.ExitStatus {
	t.Helper()
	type result struct {
		st  terminal.ExitStatus
		err error
	}
	ch := make(chan result, 1)
	go func() { st, err := p.Wait(); ch <- result{st, err} }()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("Wait: %v", r.err)
		}
		return r.st
	case <-time.After(bound):
		t.Fatal("Wait did not return")
		return terminal.ExitStatus{}
	}
}

func openFDs(t *testing.T) int {
	t.Helper()
	ents, err := os.ReadDir("/dev/fd")
	if err != nil {
		t.Fatalf("list open descriptors: %v", err)
	}
	return len(ents)
}

// settle waits until the process holds no more descriptors and goroutines than base.
func settle(t *testing.T, fds, goroutines int) {
	t.Helper()
	if !poll(5*time.Second, func() bool { return openFDs(t) <= fds && runtime.NumGoroutine() <= goroutines }) {
		t.Fatalf("leak: %d descriptors (was %d), %d goroutines (was %d)",
			openFDs(t), fds, runtime.NumGoroutine(), goroutines)
	}
}
