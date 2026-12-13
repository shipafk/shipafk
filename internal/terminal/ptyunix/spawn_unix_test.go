//go:build !windows

package ptyunix_test

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/testkit"
)

// F-09 has no numbered criterion for the PTY itself: these tests are the precursor of
// AC1 (a terminal process keeps running while nobody is attached, and its output and
// size are right when a device comes back).

func TestF09_A1_unixSpawnerPidStableAcrossDetachAndReattach(t *testing.T) {
	p, c := run(t, `echo pid:$$; sleep 0.3; echo late; read x; echo got:$x`)
	m := c.match(t, regexp.MustCompile(`pid:(\d+)\r?\n`))
	child, _ := strconv.Atoi(m[1])
	if p.Pid() != child {
		t.Fatalf("Pid() = %d, the shell reports itself as %d", p.Pid(), child)
	}
	c.detach() // the app is closed: nobody reads
	time.Sleep(600 * time.Millisecond)
	if !alive(p.Pid()) {
		t.Fatal("the process stopped while nobody was attached")
	}
	if _, err := p.Write([]byte("hello\n")); err != nil {
		t.Fatalf("Write while detached: %v", err)
	}
	c.reattach()
	c.waitFor(t, "late") // produced while detached
	c.waitFor(t, "got:hello")
	if p.Pid() != child {
		t.Fatalf("Pid() changed from %d to %d", child, p.Pid())
	}
	if st := waitStatus(t, p); st.Code != 0 || st.Signal != 0 {
		t.Fatalf("status = %+v, want a clean exit", st)
	}
}

func TestF09_A1_outputArrivesAndInputReachesTheProcess(t *testing.T) {
	p, c := run(t, `printf 'hello\n'; read x; echo got:$x`)
	c.waitFor(t, "hello\r\n") // a terminal turns \n into \r\n
	if n, err := p.Write([]byte("ping\n")); err != nil || n != 5 {
		t.Fatalf("Write = %d, %v", n, err)
	}
	c.waitFor(t, "got:ping") // the typed text alone would only be the tty echo
	c.end(t)
	waitStatus(t, p)
}

func TestF09_A1_outputBeforeTheExitIsNotLost(t *testing.T) {
	p, c := run(t, `i=0; while [ $i -lt 2000 ]; do
printf 'line %04d aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n' $i; i=$((i+1)); done; echo END`)
	c.end(t) // after the last byte Read returns an error
	lines := regexp.MustCompile(`(?m)^line (\d{4}) `).FindAllStringSubmatch(c.text(), -1)
	if len(lines) != 2000 {
		t.Fatalf("%d of 2000 lines arrived", len(lines))
	}
	for i, l := range lines {
		if n, _ := strconv.Atoi(l[1]); n != i {
			t.Fatalf("line %d arrived as number %d: bytes lost or reordered", i, n)
		}
	}
	if !strings.Contains(c.text(), "END\r\n") {
		t.Fatal("the last line is missing")
	}
	waitStatus(t, p)
}

func TestF09_A1_sizeAtStartAndResizeAreVisibleToTheChild(t *testing.T) {
	spec := shell(t, `stty size; read x; stty size`)
	spec.Cols, spec.Rows = 100, 30
	p := startSpec(t, newSpawner(), spec)
	c := newCapture(p)
	c.waitFor(t, "30 100\r\n") // stty prints "rows cols"
	if err := p.Resize(132, 43); err != nil {
		t.Fatalf("Resize: %v", err)
	}
	if _, err := p.Write([]byte("\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	c.waitFor(t, "43 132\r\n")
	c.end(t)
	waitStatus(t, p)
}

func TestF09_A1_exitCodesAndSignalExits(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		code, signal int
	}{
		{"zero", `exit 0`, 0, 0},
		{"seven", `exit 7`, 7, 0},
		{"255", `exit 255`, 255, 0},
		{"sigterm", `kill -TERM $$`, 0, int(syscall.SIGTERM)},
		{"sigkill", `kill -KILL $$`, 0, int(syscall.SIGKILL)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, c := run(t, tc.script)
			st := waitStatus(t, p)
			if st.Signal != tc.signal || (tc.signal == 0 && st.Code != tc.code) {
				t.Fatalf("status = %+v, want code %d signal %d", st, tc.code, tc.signal)
			}
			if again := waitStatus(t, p); again != st { // Wait can be called again
				t.Fatalf("second Wait = %+v, first %+v", again, st)
			}
			c.end(t)
			if err := p.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if !gone(p.Pid()) {
				t.Fatal("the child is still in the process table after Wait and Close (zombie)")
			}
		})
	}
}

func TestF09_A1_newSessionControllingTerminalAndOwnProcessGroup(t *testing.T) {
	p, c := run(t, `[ -t 0 ] && [ -t 1 ] && echo ISATTY; if echo x >/dev/tty; then echo CTTY-OK; else echo CTTY-NO; fi`)
	c.end(t)
	for _, want := range []string{"ISATTY", "CTTY-OK"} {
		if !strings.Contains(c.text(), want) {
			t.Errorf("output lacks %s: the child has no controlling terminal on a PTY", want)
		}
	}
	waitStatus(t, p)
	// The child is its own process group leader (setsid), so a group signal reaches it
	// and its children and never the daemon.
	p2, _ := run(t, `sleep 60`)
	pg, err := syscall.Getpgid(p2.Pid())
	if err != nil || pg != p2.Pid() {
		t.Fatalf("process group of the child = %d, %v; want its own pid %d", pg, err, p2.Pid())
	}
	if pg == syscall.Getpgrp() {
		t.Fatal("the child shares the daemon's process group")
	}
}

func TestF09_A1_workingDirectoryIsRespected(t *testing.T) {
	spec := shell(t, `pwd -P`)
	want, err := filepath.EvalSymlinks(spec.Cwd)
	if err != nil {
		t.Fatal(err)
	}
	p := startSpec(t, newSpawner(), spec)
	c := newCapture(p)
	c.waitFor(t, want+"\r\n")
	waitStatus(t, p)
}

func TestF09_A1_argvKindsRunTheCommand(t *testing.T) {
	spec := terminal.SpawnSpec{
		Kind: terminal.KindLogin, Argv: []string{"/bin/sh", "-c", "echo argv-$1", "sh", "ok"},
		Cwd: t.TempDir(), Cols: 80, Rows: 24,
	}
	p := startSpec(t, newSpawner(), spec)
	c := newCapture(p)
	c.waitFor(t, "argv-ok\r\n")
	if st := waitStatus(t, p); st.Code != 0 || st.Signal != 0 {
		t.Fatalf("status = %+v", st)
	}
}

func TestF09_A1_envHasTermAndColorTermAndNoBrandPrefixedVars(t *testing.T) {
	secrets := testkit.NewSecrets()
	token := secrets.New(t, "brand-prefixed daemon variable")
	t.Setenv(brand.EnvPrefix+"TEST_TOKEN", token)
	t.Setenv("PTYUNIX_DAEMON_VAR", "from-daemon")
	t.Setenv("TERM", "dumb") // the daemon's own terminal type must not reach the child
	t.Setenv("COLORTERM", "other")
	spec := shell(t, `env`)
	spec.Env = []string{"PTYUNIX_MEMBER_VAR=from-member", "LANG=en_US.UTF-8"}
	p := startSpec(t, newSpawner(), spec)
	c := newCapture(p)
	c.end(t)
	waitStatus(t, p)

	got := map[string]string{}
	for _, line := range strings.Split(c.text(), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSuffix(line, "\r"), "="); ok {
			got[k] = v
		}
	}
	for k, want := range map[string]string{
		"TERM": "xterm-256color", "COLORTERM": "truecolor",
		"PTYUNIX_DAEMON_VAR": "from-daemon", // the daemon environment is passed on
		"PTYUNIX_MEMBER_VAR": "from-member", // what the EnvProvider gave
		"LANG":               "en_US.UTF-8", // what the caller gave
	} {
		if got[k] != want {
			t.Errorf("%s in the child is not the expected value (set: %v)", k, got[k] != "")
		}
	}
	for k := range got {
		if strings.HasPrefix(k, brand.EnvPrefix) {
			t.Errorf("brand-prefixed variable %s reached the child", k)
		}
	}
	secrets.AssertAbsent(t, "child environment", []byte(c.text()))
}

func TestF09_A1_cancelingTheStartContextDoesNotKillTheChild(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	p, err := newSpawner().Start(ctx, shell(t, `read x; echo got:$x`))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = p.Signal(os.Kill); _ = p.Close() })
	c := newCapture(p)
	cancel()
	time.Sleep(300 * time.Millisecond)
	if !alive(p.Pid()) {
		t.Fatal("the child died with the start context")
	}
	if _, err := p.Write([]byte("late\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	c.waitFor(t, "got:late")
	waitStatus(t, p)
}

func TestF09_A1_aCanceledStartContextStartsNothing(t *testing.T) {
	// Control: with a live context the same command runs and leaves its marker.
	live := shell(t, `: > ran`)
	startSpec(t, newSpawner(), live)
	if !poll(bound, func() bool { _, err := os.Stat(filepath.Join(live.Cwd, "ran")); return err == nil }) {
		t.Fatal("the control command did not run")
	}
	spec := shell(t, `: > ran`)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p, err := newSpawner().Start(ctx, spec)
	if err == nil {
		_ = p.Signal(os.Kill)
		_ = p.Close()
		t.Fatal("Start with a canceled context succeeded")
	}
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(spec.Cwd, "ran")); err == nil {
		t.Fatal("the command ran although the start was canceled")
	}
}

func TestF09_A1_startFailuresReturnErrorsWithoutEnvValues(t *testing.T) {
	secrets := testkit.NewSecrets()
	value := secrets.New(t, "member environment value")
	env := []string{"MEMBER_SECRET=" + value}
	missing := filepath.Join(t.TempDir(), "missing")
	// Control: a valid spec with the same environment starts.
	ok := shell(t, `:`)
	ok.Env = env
	waitStatus(t, startSpec(t, newSpawner(), ok))
	for name, spec := range map[string]terminal.SpawnSpec{
		"missing program": {Kind: terminal.KindLogin, Argv: []string{missing}, Env: env, Cols: 80, Rows: 24},
		"missing cwd": {Kind: terminal.KindShell, Cwd: missing, Env: env, Cols: 80, Rows: 24,
			Shell: terminal.Resolved{ID: "sh", Path: "/bin/sh"}},
		"missing shell": {Kind: terminal.KindShell, Env: env, Cols: 80, Rows: 24,
			Shell: terminal.Resolved{ID: "sh", Path: missing}},
		"no argv": {Kind: terminal.KindAction, Env: env, Cols: 80, Rows: 24},
	} {
		p, err := newSpawner().Start(context.Background(), spec)
		if err == nil {
			_ = p.Signal(os.Kill)
			_ = p.Close()
			t.Errorf("%s: Start succeeded", name)
			continue
		}
		secrets.AssertAbsent(t, name+" error", []byte(err.Error()))
	}
}
