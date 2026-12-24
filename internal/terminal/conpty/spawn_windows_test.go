//go:build windows

package conpty_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/terminal/conpty"
)

// These tests need Windows 11 (amd64 and arm64) with ConPTY, pwsh and Git for Windows.
// They are the manual leg of F-09 AC3 until a Windows runner exists (CI-RUNNERS).

func start(t *testing.T, spec terminal.SpawnSpec) (terminal.Process, *capture) {
	t.Helper()
	if spec.Cwd == "" {
		spec.Cwd = t.TempDir()
	}
	p, err := conpty.New().Start(context.Background(), spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if p.Pid() <= 0 {
		t.Fatalf("Pid = %d", p.Pid())
	}
	o := &onceClose{Process: p}
	c := newCapture(t, o)
	t.Cleanup(func() {
		o.mu.Lock()
		closed := o.closed
		o.mu.Unlock()
		if !closed {
			_ = o.Signal(os.Kill)
			_ = o.Close()
		}
	})
	return o, c
}

// onceClose calls Close on the process once: the cleanup only ends a process that the
// test left running.
type onceClose struct {
	terminal.Process
	mu     sync.Mutex
	closed bool
	err    error
}

func (o *onceClose) Close() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.closed {
		o.closed = true
		o.err = o.Process.Close()
	}
	return o.err
}

func resolve(t *testing.T, id string) terminal.Resolved {
	t.Helper()
	r, err := terminal.ResolveShell("windows", id, terminal.Lookups{})
	if err != nil {
		t.Fatalf("ResolveShell(%q): %v (the Windows runner needs pwsh and Git for Windows)", id, err)
	}
	if r.ID != id {
		t.Fatalf("ResolveShell(%q).ID = %q", id, r.ID)
	}
	return r
}

func TestF09_A3_openPwshAndGitBashEchoResizeClose(t *testing.T) {
	tok := token()
	shells := []struct {
		id                string
		echo, size, sized string
		wantSize, wantNew string
	}{
		{
			id:       "pwsh",
			echo:     `Write-Output ("mk" + "` + tok + `")`,
			size:     `Write-Output ("S" + "=" + [Console]::WindowWidth + "x" + [Console]::WindowHeight)`,
			sized:    `Write-Output ("R" + "=" + [Console]::WindowWidth + "x" + [Console]::WindowHeight)`,
			wantSize: "S=100x30", wantNew: "R=120x40",
		},
		{
			id:       "git-bash",
			echo:     `echo "mk""` + tok + `"`,
			size:     `echo "S""=$(stty size | tr ' ' x)"`,
			sized:    `echo "R""=$(stty size | tr ' ' x)"`,
			wantSize: "S=30x100", wantNew: "R=40x120",
		},
	}
	for _, sh := range shells {
		t.Run(sh.id, func(t *testing.T) {
			r := resolve(t, sh.id)
			p, c := start(t, terminal.SpawnSpec{Kind: terminal.KindShell, Shell: r, Cols: 100, Rows: 30})

			typeLine(t, p, sh.echo)
			c.waitFor(t, "mk"+tok)

			typeLine(t, p, sh.size)
			c.waitFor(t, sh.wantSize)

			if err := p.Resize(120, 40); err != nil {
				t.Fatalf("Resize: %v", err)
			}
			typeLine(t, p, sh.sized)
			c.waitFor(t, sh.wantNew)

			typeLine(t, p, "exit 7")
			if st := waitExit(t, p); st != (terminal.ExitStatus{Code: 7}) {
				t.Fatalf("exit status = %+v, want code 7", st)
			}
			if err := p.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			c.waitDone(t)
		})
	}
}

func TestF09_A3_closeKillsProcessTreeViaJobObject(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	tree := func(t *testing.T) (terminal.Process, *capture, int) {
		p, c := start(t, terminal.SpawnSpec{
			Kind: terminal.KindAction, Argv: []string{exe}, Env: []string{helperEnv + "=tree"}, Cols: 200, Rows: 25,
		})
		m := c.waitRe(regexp.MustCompile(`CHILD=(\d+)`), bound)
		if m == nil {
			t.Fatal("the tree helper never printed its child pid")
		}
		return p, c, atoi(t, m[1])
	}

	t.Run("kill", func(t *testing.T) {
		p, c, child := tree(t)
		hChild := openPid(t, child)
		hTop := openPid(t, p.Pid())
		if err := p.Signal(os.Kill); err != nil {
			t.Fatalf("Signal(os.Kill): %v", err)
		}
		waitExit(t, p)
		assertGone(t, hTop, "the terminal process")
		assertGone(t, hChild, "the grandchild")
		if err := p.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		c.waitDone(t)
	})

	t.Run("close", func(t *testing.T) {
		p, c, child := tree(t)
		hChild := openPid(t, child)
		hTop := openPid(t, p.Pid())
		if err := p.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		assertGone(t, hTop, "the terminal process")
		assertGone(t, hChild, "the grandchild")
		c.waitDone(t)
	})

	// The daemon dying closes its job handle: kill-on-close ends the tree without any
	// cleanup code running in the daemon.
	t.Run("daemonDies", func(t *testing.T) {
		d := exec.Command(exe)
		d.Env = append(os.Environ(), helperEnv+"=daemon")
		out, err := d.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.Process.Kill(); _ = d.Wait() })
		m := readLine(t, bufio.NewReader(out), regexp.MustCompile(`TREE=(\d+),(\d+)`))
		hTop := openPid(t, atoi(t, m[1]))
		hChild := openPid(t, atoi(t, m[2]))
		if err := d.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		assertGone(t, hTop, "the terminal process of the dead daemon")
		assertGone(t, hChild, "the grandchild of the dead daemon")
	})
}

// init adds two helper modes to those of TestMain, and runs before it: "orphan" runs
// "middle" and stays, and "middle" starts a "sleep" child, prints its pid and ends, so that
// the child is left behind.
func init() {
	mode := os.Getenv(helperEnv)
	if mode != "orphan" && mode != "middle" {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		os.Exit(3)
	}
	next := map[string]string{"orphan": "middle", "middle": "sleep"}[mode]
	c := exec.Command(exe)
	c.Env = append(os.Environ(), helperEnv+"="+next)
	if mode == "middle" {
		if err := c.Start(); err != nil {
			os.Exit(3)
		}
		fmt.Print(c.Process.Pid)
		os.Exit(0)
	}
	pid, err := c.Output() // returns once "middle" has ended
	if err != nil {
		os.Exit(3)
	}
	fmt.Printf("LEFT=%s END\r\n", pid)
	time.Sleep(10 * time.Minute)
	os.Exit(0)
}

// TestF25_pidsOfTheJob: a child whose parent has ended is still in the list, and a closed
// terminal has none.
func TestF25_pidsOfTheJob(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	p, c := start(t, terminal.SpawnSpec{
		Kind: terminal.KindAction, Argv: []string{exe}, Env: []string{helperEnv + "=orphan"}, Cols: 200, Rows: 25,
	})
	m := c.waitRe(regexp.MustCompile(`LEFT=(\d+) END`), bound)
	if m == nil {
		t.Fatal("the helper never printed the pid of the process left behind")
	}
	left := atoi(t, m[1])
	lister, ok := p.(*onceClose).Process.(interface{ Pids() ([]int, error) })
	if !ok {
		t.Fatal("the process cannot list its job")
	}
	got, err := lister.Pids()
	if err != nil {
		t.Fatalf("Pids: %v", err)
	}
	if !slices.Contains(got, p.Pid()) || !slices.Contains(got, left) {
		t.Fatalf("Pids = %v, want the child %d and the process left behind %d", got, p.Pid(), left)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got, err := lister.Pids(); !errors.Is(err, os.ErrClosed) || got != nil {
		t.Fatalf("Pids after Close = %v, %v; want os.ErrClosed", got, err)
	}
}

func TestF09_A3_wslDistroLauncherArgv(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// The resolved WSL launcher reaches the program as exactly -d <distro>; the test
	// binary stands in for wsl.exe so no distro has to be installed.
	t.Run("wsl", func(t *testing.T) {
		r, err := terminal.ResolveShell("windows", "wsl:Ubuntu-22.04", terminal.Lookups{
			LookPath: func(string) (string, error) { return exe, nil },
		})
		if err != nil {
			t.Fatalf("ResolveShell: %v", err)
		}
		_, c := start(t, terminal.SpawnSpec{
			Kind: terminal.KindShell, Shell: r, Env: []string{helperEnv + "=argv"}, Cols: 4000, Rows: 25,
		})
		m := c.waitRe(regexp.MustCompile(`ARGS:([0-9a-f]+):END`), bound)
		if m == nil {
			t.Fatal("the launcher never printed its argv")
		}
		if got, want := decodeArgs(t, m[1]), []string{"-d", "Ubuntu-22.04"}; !slices.Equal(got, want) {
			t.Fatalf("argv = %q, want %q", got, want)
		}
	})

	// Arguments that look like quoting or options stay single arguments end to end.
	t.Run("hostileArgv", func(t *testing.T) {
		hostile := []string{"", "a b", `a"b`, `a\"b`, `\`, `a b\`, `" -c "evil`, `x" --exec "calc`, `&|<>^%!`, "ünï 😀", "%PATH%"}
		_, c := start(t, terminal.SpawnSpec{
			Kind: terminal.KindAction, Argv: append([]string{exe}, hostile...),
			Env: []string{helperEnv + "=argv"}, Cols: 4000, Rows: 25,
		})
		m := c.waitRe(regexp.MustCompile(`ARGS:([0-9a-f]+):END`), bound)
		if m == nil {
			t.Fatal("the helper never printed its argv")
		}
		if got := decodeArgs(t, m[1]); !slices.Equal(got, hostile) {
			t.Fatalf("argv = %q, want %q", got, hostile)
		}
	})
}

func TestF09_A3_ctrlCAsByte03InterruptsCmd(t *testing.T) {
	tok := token()
	p, c := start(t, terminal.SpawnSpec{Kind: terminal.KindShell, Shell: resolve(t, "cmd"), Cols: 120, Rows: 30})
	typeLine(t, p, "ping -t 127.0.0.1")
	c.waitFor(t, "TTL=")
	if err := p.Signal(syscall.SIGINT); err != nil {
		t.Fatalf("Signal(SIGINT): %v", err)
	}
	typeLine(t, p, "echo mk^"+tok)
	c.waitFor(t, "mk"+tok)
	typeLine(t, p, "exit 0")
	waitExit(t, p)
}

func TestF09_A3_cmdEnvExitCodeAndNoLeaks(t *testing.T) {
	tok := token()
	secretVar := brand.EnvPrefix + "CONPTY_SECRET"
	t.Setenv(secretVar, "hidden"+tok)
	before := runtime.NumGoroutine()

	p, c := start(t, terminal.SpawnSpec{
		Kind: terminal.KindShell, Shell: resolve(t, "cmd"), Env: []string{"CONPTY_EXTRA=extra" + tok}, Cols: 200, Rows: 30,
	})
	typeLine(t, p, "echo [%TERM%][%COLORTERM%][%CONPTY_EXTRA%][%"+secretVar+"%]")
	c.waitFor(t, "[xterm-256color][truecolor][extra"+tok+"][%"+secretVar+"%]")
	if regexp.MustCompile("hidden" + tok).MatchString(c.text()) {
		t.Fatal("a brand-prefixed daemon variable reached the shell")
	}

	typeLine(t, p, "exit 3")
	if st := waitExit(t, p); st != (terminal.ExitStatus{Code: 3}) {
		t.Fatalf("exit status = %+v, want code 3", st)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	c.waitDone(t)

	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before {
		t.Fatalf("%d goroutines after Close, %d before Start", n, before)
	}
}
