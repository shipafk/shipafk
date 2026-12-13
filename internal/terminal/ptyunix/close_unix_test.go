//go:build !windows

package ptyunix_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/terminal"
)

func TestF09_A1_signalsGoToTheWholeProcessGroup(t *testing.T) {
	// The grandchild of the TERM and KILL cases ignores SIGHUP, so only a signal sent to
	// the whole group can end it (the kernel's hangup at the leader's death cannot).
	const ignoresHup = `(trap '' HUP; exec sleep 60) & echo gc:$!; wait`
	for _, tc := range []struct {
		name, script string
		sig          os.Signal
		want         int
	}{
		{"SIGHUP", `sleep 60 & echo gc:$!; wait`, syscall.SIGHUP, int(syscall.SIGHUP)},
		{"SIGTERM", ignoresHup, syscall.SIGTERM, int(syscall.SIGTERM)},
		{"SIGKILL", ignoresHup, os.Kill, int(syscall.SIGKILL)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, c := run(t, tc.script)
			gc := c.grandchild(t)
			if err := p.Signal(tc.sig); err != nil {
				t.Fatalf("Signal: %v", err)
			}
			if st := waitStatus(t, p); st.Signal != tc.want {
				t.Fatalf("status = %+v, want signal %d", st, tc.want)
			}
			if !gone(gc) {
				t.Fatal("a child of the shell survived the signal: it was not sent to the process group")
			}
		})
	}
}

func TestF09_A1_closeKillsProcessGroupHupThenKill(t *testing.T) {
	t.Run("hup first", func(t *testing.T) {
		sp := newSpawner()
		sp.Grace = 10 * time.Second // a child that dies of SIGHUP must not wait for the grace
		p := startSpec(t, sp, shell(t, `sleep 60 & echo gc:$!; wait`))
		c := newCapture(p)
		gc := c.grandchild(t)
		done := make(chan terminal.ExitStatus, 1)
		go func() { st, _ := p.Wait(); done <- st }()
		start := time.Now()
		if err := p.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("Close took %v: it waited for the grace although SIGHUP was enough", d)
		}
		select {
		case st := <-done:
			if st.Signal != int(syscall.SIGHUP) {
				t.Fatalf("status = %+v, want the child ended by SIGHUP", st)
			}
		case <-time.After(bound):
			t.Fatal("a Wait in progress did not return after Close")
		}
		if !gone(gc) || !gone(p.Pid()) {
			t.Fatal("a process of the group is still there after Close")
		}
	})
	t.Run("kill after the grace", func(t *testing.T) {
		sp := newSpawner()
		sp.Grace = 400 * time.Millisecond
		// The shell and its child ignore SIGHUP: only the SIGKILL after the grace ends them.
		p := startSpec(t, sp, shell(t, `trap '' HUP; sleep 60 & echo gc:$!; wait`))
		c := newCapture(p)
		gc := c.grandchild(t)
		done := make(chan terminal.ExitStatus, 1)
		go func() { st, _ := p.Wait(); done <- st }()
		start := time.Now()
		if err := p.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if d := time.Since(start); d < 300*time.Millisecond || d > 8*time.Second {
			t.Fatalf("Close took %v, want about the 400ms grace", d)
		}
		select {
		case st := <-done:
			if st.Signal != int(syscall.SIGKILL) {
				t.Fatalf("status = %+v, want the child ended by SIGKILL", st)
			}
		case <-time.After(bound):
			t.Fatal("a Wait in progress did not return after Close")
		}
		if !gone(gc) || !gone(p.Pid()) {
			t.Fatal("a process of the group is still there after Close")
		}
	})
}

func TestF09_A1_closeKillsStragglersAfterTheLeaderExited(t *testing.T) {
	// The shell ends at once and leaves a background child that ignores SIGHUP and still
	// holds the PTY: Close must end it and must make the blocked Read return.
	p, c := run(t, `(trap '' HUP; exec sleep 60) & echo gc:$!; exit 0`)
	gc := c.grandchild(t)
	if st := waitStatus(t, p); st.Code != 0 || st.Signal != 0 {
		t.Fatalf("status = %+v", st)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	c.end(t)
	if !gone(gc) {
		t.Fatal("a child of the shell survived Close")
	}
}

func TestF09_A1_closeOfAnEndedChildIsPromptAndIdempotent(t *testing.T) {
	sp := newSpawner()
	sp.Grace = 10 * time.Second
	p := startSpec(t, sp, shell(t, `exit 3`))
	c := newCapture(p)
	if st := waitStatus(t, p); st.Code != 3 {
		t.Fatalf("status = %+v", st)
	}
	start := time.Now()
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("Close of a child that ended took %v: it waited for the grace with nothing to kill", d)
	}
	_ = p.Close() // a second Close must not panic or hang
	c.end(t)
	if _, err := p.Write([]byte("x")); err == nil {
		t.Error("Write after Close succeeded")
	}
	if err := p.Resize(90, 20); err == nil {
		t.Error("Resize after Close succeeded")
	}
	if _, err := p.Read(make([]byte, 8)); err == nil {
		t.Error("Read after Close returned no error")
	}
}

func TestF09_A1_closeMakesABlockedReadReturnAndReapsTheChild(t *testing.T) {
	p, c := run(t, `cat`)
	time.Sleep(100 * time.Millisecond) // the reader is blocked in Read: cat prints nothing
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	c.end(t)
	waitStatus(t, p) // Wait after Close still returns
	if !gone(p.Pid()) {
		t.Fatal("the child is still in the process table after Close (zombie)")
	}
}

func TestF09_A1_noZombieNoFdLeakOnClose(t *testing.T) {
	cycle := map[string]func(t *testing.T){
		"closed after the child exited": func(t *testing.T) {
			p, c := run(t, `echo hi`)
			c.end(t)
			waitStatus(t, p)
			_ = p.Close()
			if !gone(p.Pid()) {
				t.Fatal("zombie after Wait and Close")
			}
		},
		"closed while the child runs": func(t *testing.T) {
			p, c := run(t, `cat`) // nobody calls Wait: Close must reap the child itself
			_ = p.Close()
			c.end(t)
			if !gone(p.Pid()) {
				t.Fatal("zombie after Close")
			}
		},
		"start fails": func(t *testing.T) {
			ok, c := run(t, `:`) // control: a valid spec starts and is released
			c.end(t)
			waitStatus(t, ok)
			_ = ok.Close()
			spec := shell(t, `:`)
			spec.Shell.Path = filepath.Join(spec.Cwd, "missing")
			if p, err := newSpawner().Start(context.Background(), spec); err == nil {
				_ = p.Close()
				t.Fatal("Start of a missing program succeeded")
			}
		},
	}
	for name, one := range cycle {
		t.Run(name, func(t *testing.T) {
			one(t) // warm-up: the runtime opens its poller descriptors on first use
			fds, goroutines := openFDs(t), runtime.NumGoroutine()
			for i := 0; i < 15; i++ {
				one(t)
			}
			settle(t, fds, goroutines)
		})
	}
}

func TestF09_A1_concurrentUseIsRaceFree(t *testing.T) {
	p, c := run(t, `cat`)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				_ = p.Resize(80+j, 24+i)
				_, _ = p.Write([]byte("x"))
				_ = p.Pid()
			}
		}()
	}
	wg.Wait()
	go func() { _ = p.Close() }()
	_ = p.Close()
	c.end(t)
	waitStatus(t, p)
}
