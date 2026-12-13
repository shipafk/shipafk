//go:build windows

package conpty_test

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/terminal/conpty"
)

var _ terminal.Spawner = (*conpty.Spawner)(nil)

const bound = 30 * time.Second

// helperEnv selects a helper mode of the test binary. It is not brand-prefixed, because
// the spawner removes brand-prefixed variables; tests pass it through SpawnSpec.Env.
const helperEnv = "CONPTY_TEST_HELPER"

// TestMain turns the test binary into a helper child when helperEnv is set:
//
//	sleep   sleeps (a grandchild that only the job object can end)
//	tree    starts a "sleep" child, prints CHILD=<pid>, sleeps
//	argv    prints ARGS:<hex of the JSON of os.Args[1:]>:END, sleeps
//	daemon  starts a "tree" helper through conpty, prints TREE=<pid>,<childpid> on its
//	        stdout pipe, sleeps (the test then kills it like a crashed daemon)
func TestMain(m *testing.M) {
	switch os.Getenv(helperEnv) {
	case "":
		os.Exit(m.Run())
	case "sleep":
		time.Sleep(10 * time.Minute)
	case "tree":
		exe, _ := os.Executable()
		c := exec.Command(exe)
		c.Env = append(os.Environ(), helperEnv+"=sleep")
		if err := c.Start(); err != nil {
			os.Exit(3)
		}
		fmt.Printf("CHILD=%d\r\n", c.Process.Pid)
		time.Sleep(10 * time.Minute)
	case "argv":
		b, _ := json.Marshal(os.Args[1:])
		fmt.Printf("ARGS:%s:END\r\n", hex.EncodeToString(b))
		time.Sleep(10 * time.Minute)
	case "daemon":
		exe, _ := os.Executable()
		p, err := conpty.New().Start(context.Background(), terminal.SpawnSpec{
			Kind: terminal.KindAction, Argv: []string{exe}, Cwd: os.TempDir(),
			Env: []string{helperEnv + "=tree"}, Cols: 200, Rows: 25,
		})
		if err != nil {
			os.Exit(4)
		}
		c := newCaptureNoT(p)
		m := c.waitRe(regexp.MustCompile(`CHILD=(\d+)`), bound)
		if m == nil {
			os.Exit(5)
		}
		fmt.Printf("TREE=%d,%s\n", p.Pid(), m[1])
		time.Sleep(10 * time.Minute)
	}
	os.Exit(0)
}

// vt matches CSI, OSC and two-byte escape sequences that ConPTY adds to the output.
var vt = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[@-Z\\-_]`)

// capture drains a process in its own goroutine, like the manager's read loop.
type capture struct {
	mu   sync.Mutex
	buf  []byte
	err  error
	done chan struct{}
}

func newCaptureNoT(p terminal.Process) *capture {
	c := &capture{done: make(chan struct{})}
	go func() {
		defer close(c.done)
		b := make([]byte, 4096)
		for {
			n, err := p.Read(b)
			c.mu.Lock()
			c.buf = append(c.buf, b[:n]...)
			c.err = err
			c.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	return c
}

func newCapture(t *testing.T, p terminal.Process) *capture {
	t.Helper()
	return newCaptureNoT(p)
}

// text is the output without escape sequences and line breaks (ConPTY wraps at cols).
func (c *capture) text() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := vt.ReplaceAllString(string(c.buf), "")
	return strings.NewReplacer("\r", "", "\n", "").Replace(s)
}

func (c *capture) waitRe(re *regexp.Regexp, d time.Duration) []string {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if m := re.FindStringSubmatch(c.text()); m != nil {
			return m
		}
		time.Sleep(20 * time.Millisecond)
	}
	return nil
}

// waitFor fails the test when sub never shows up. The failure never prints the output.
func (c *capture) waitFor(t *testing.T, sub string) {
	t.Helper()
	if c.waitRe(regexp.MustCompile(regexp.QuoteMeta(sub)), bound) == nil {
		t.Fatalf("output never contained the expected text (%d bytes seen)", len(c.text()))
	}
}

func (c *capture) waitDone(t *testing.T) {
	t.Helper()
	select {
	case <-c.done:
	case <-time.After(bound):
		t.Fatal("Read did not return after the process ended and Close")
	}
}

func typeLine(t *testing.T, p terminal.Process, line string) {
	t.Helper()
	if _, err := p.Write([]byte(line + "\r")); err != nil {
		t.Fatalf("Write: %v", err)
	}
}

func waitExit(t *testing.T, p terminal.Process) terminal.ExitStatus {
	t.Helper()
	type res struct {
		st  terminal.ExitStatus
		err error
	}
	ch := make(chan res, 1)
	go func() { st, err := p.Wait(); ch <- res{st, err} }()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("Wait: %v", r.err)
		}
		return r.st
	case <-time.After(bound):
		t.Fatal("Wait did not return")
	}
	return terminal.ExitStatus{}
}

// openPid opens a process for SYNCHRONIZE right away, so a recycled pid cannot fool the
// later check; the handle is closed and the process killed in t.Cleanup.
func openPid(t *testing.T, pid int) windows.Handle {
	t.Helper()
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		t.Fatalf("OpenProcess(%d): %v", pid, err)
	}
	t.Cleanup(func() {
		_ = windows.TerminateProcess(h, 1)
		_ = windows.CloseHandle(h)
	})
	return h
}

func assertGone(t *testing.T, h windows.Handle, what string) {
	t.Helper()
	ev, err := windows.WaitForSingleObject(h, uint32(bound/time.Millisecond))
	if err != nil || ev != windows.WAIT_OBJECT_0 {
		t.Fatalf("%s still running after the terminal ended (event %d, err %v)", what, ev, err)
	}
}

func atoi(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatalf("not a pid: %q", s)
	}
	return n
}

func decodeArgs(t *testing.T, hexed string) []string {
	t.Helper()
	b, err := hex.DecodeString(hexed)
	if err != nil {
		t.Fatalf("argv line is not hex")
	}
	var args []string
	if err := json.Unmarshal(b, &args); err != nil {
		t.Fatalf("argv line is not JSON")
	}
	return args
}

func readLine(t *testing.T, r *bufio.Reader, re *regexp.Regexp) []string {
	t.Helper()
	ch := make(chan []string, 1)
	go func() {
		for {
			line, err := r.ReadString('\n')
			if m := re.FindStringSubmatch(line); m != nil {
				ch <- m
				return
			}
			if err != nil {
				ch <- nil
				return
			}
		}
	}()
	select {
	case m := <-ch:
		if m == nil {
			t.Fatal("helper ended without the expected line")
		}
		return m
	case <-time.After(bound):
		t.Fatal("helper never printed the expected line")
	}
	return nil
}

func token() string { return strconv.FormatInt(time.Now().UnixNano()%1_000_000_000, 10) }
