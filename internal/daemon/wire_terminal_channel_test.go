package daemon_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/invite"
	"github.com/shipafk/shipafk/internal/member"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/internal/transport/conn"
)

// S49b: the terminal channel end to end over real sockets. The terminal module runs on
// its default (real) spawner; the "shell" it resolves from $SHELL is this test binary,
// which TestMain turns into a line echo child when termHelperEnv is set. The spawner
// passes the daemon environment on, so the child sees it.

// The server end of a data channel is what the terminal service serves.
var _ terminal.Channel = (*conn.ServerChannel)(nil)

// termHelperEnv selects the PTY child mode of this test binary (not brand-prefixed, so the
// spawner's environment filter passes it on).
const termHelperEnv = "TERMTEST_HELPER"

func TestMain(m *testing.M) {
	switch os.Getenv(termHelperEnv) {
	case "":
		os.Exit(m.Run())
	case "echo": // prints ready, answers each line, exits 5 on "quit"
		fmt.Println("ready")
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "quit" {
				fmt.Println("bye")
				os.Exit(5)
			}
			fmt.Println("got:" + line)
		}
		os.Exit(0)
	}
	os.Exit(2)
}

func terminalModule(t *testing.T) daemon.Module {
	t.Helper()
	var found []daemon.Module
	for _, m := range daemon.Registered() {
		if m.Order == daemon.OrderTerminal {
			found = append(found, m)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d modules registered at OrderTerminal, want exactly 1 (wire_terminal.go)", len(found))
	}
	return found[0]
}

type termRig struct {
	*pairRig
	owner   paired
	project string
}

// startTerminals runs core, member, terminal and the probe listener, pairs the owner and
// adds one project whose main checkout is a temp directory.
func startTerminals(t *testing.T) *termRig {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	if exe, err = filepath.Abs(exe); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", exe)
	t.Setenv(termHelperEnv, "echo")
	push := &fakePush{}
	pm := daemon.Module{Name: "push-fake", Order: daemon.OrderPush, Init: func(d *daemon.Deps) error {
		return daemon.Provide[member.PushRegistrar](d, push)
	}}
	useMasterKey(t, newMasterKey(t))
	l := coreLayout(t.TempDir())
	r := &coreRun{t: t, l: l, served: make(chan error, 64)}
	stop := startDaemon(t, coreOpts(l), []daemon.Module{coreModule(t), auditModule(t), memberModule(t), terminalModule(t), pm, r.listener()})
	var once sync.Once
	var stopErr error
	r.stop = func() error {
		once.Do(func() { stopErr = stop() })
		return stopErr
	}
	t.Cleanup(func() { _ = r.stop() })
	rig := &pairRig{
		coreRun: r,
		invites: invite.New(invite.Config{DB: r.db, Clock: clock.Real{}}),
		ids:     id.NewGenerator(time.Now),
		secrets: testkit.NewSecrets(),
	}
	tr := &termRig{pairRig: rig, owner: rig.owner(t), project: rig.ids.ULID()}
	if _, err := r.db.Exec(`INSERT INTO projects(id, slug, name, path, default_branch, created_at) VALUES (?,?,?,?,?,?)`,
		tr.project, "proj", "proj", t.TempDir(), "main", time.Now().UnixMilli()); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	return tr
}

func (r *termRig) openParams() map[string]any {
	return map[string]any{"project_id": r.project, "root": "main", "shell": nil, "cols": 80, "rows": 24}
}

func (r *termRig) openTerminal(t *testing.T, c *client.Client) string {
	t.Helper()
	var res struct {
		TerminalID string `json:"terminal_id"`
	}
	if err := json.Unmarshal(mustCall(t, c, "terminal.open", r.openParams()), &res); err != nil || res.TerminalID == "" {
		t.Fatalf("terminal.open result: %v", err)
	}
	return res.TerminalID
}

func attachTerminal(t *testing.T, c *client.Client, tid string) int {
	t.Helper()
	var res struct {
		ReplayBytes int `json:"replay_bytes"`
	}
	raw := mustCall(t, c, "terminal.attach", map[string]any{"terminal_id": tid, "cols": 80, "rows": 24, "replay": true})
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("terminal.attach result: %v", err)
	}
	return res.ReplayBytes
}

func openTermChannel(t *testing.T, c *client.Client, tid string) *client.Channel {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	ch, err := c.OpenChannel(ctx, "terminal", tid)
	if err != nil {
		t.Fatalf("OpenChannel(terminal): %v", err)
	}
	return ch
}

// termReadUntil appends what ch delivers to buf until buf holds want. Failures name byte
// counts only: terminal bytes stay out of the test output.
func termReadUntil(t *testing.T, ch *client.Channel, buf *[]byte, want, what string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	for !bytes.Contains(*buf, []byte(want)) {
		p, err := ch.Read(ctx)
		if err != nil {
			t.Fatalf("%s: terminal channel ended (%v) after %d bytes without the expected output", what, err, len(*buf))
		}
		*buf = append(*buf, p...)
	}
}

func termWrite(t *testing.T, ch *client.Channel, s string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if err := ch.Write(ctx, []byte(s)); err != nil {
		t.Fatalf("terminal channel write: %v", err)
	}
}

// termEnd reads ch until it ends and returns why.
func termEnd(t *testing.T, ch *client.Channel, what string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	for {
		if _, err := ch.Read(ctx); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("%s: terminal channel did not end", what)
			}
			return err
		}
	}
}

// readyTerminal opens a terminal and waits on a first attachment until the child printed
// "ready", then ends that attachment, so the scrollback holds it.
func (r *termRig) readyTerminal(t *testing.T, c *client.Client) string {
	t.Helper()
	tid := r.openTerminal(t, c)
	attachTerminal(t, c, tid)
	ch := openTermChannel(t, c, tid)
	var buf []byte
	termReadUntil(t, ch, &buf, "ready", "first attachment")
	if err := ch.Close(); err != nil {
		t.Fatalf("close the first attachment: %v", err)
	}
	if err := termEnd(t, ch, "first attachment closed by the app"); !errors.Is(err, io.EOF) {
		t.Fatalf("first attachment ended with %v, want io.EOF", err)
	}
	return tid
}

func TestF09_A1_reattachReplaysThenLiveInputReachesPTY(t *testing.T) {
	r := startTerminals(t)
	c := r.owner.c()
	tid := r.readyTerminal(t, c)

	n := attachTerminal(t, c, tid)
	if n < len("ready") {
		t.Fatalf("replay_bytes %d on reattach, want the scrollback holding the child's first line", n)
	}
	ch := openTermChannel(t, c, tid)
	var buf []byte
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	for len(buf) < n {
		p, err := ch.Read(ctx)
		if err != nil {
			t.Fatalf("replay: channel ended after %d of %d bytes: %v", len(buf), n, err)
		}
		buf = append(buf, p...)
	}
	if !bytes.Contains(buf[:n], []byte("ready")) {
		t.Fatal("the first replay_bytes bytes of the channel do not hold the scrollback")
	}
	termWrite(t, ch, "hello\n")
	termReadUntil(t, ch, &buf, "got:hello", "live output after input")
	if i := bytes.Index(buf, []byte("got:hello")); i < n {
		t.Fatalf("live output at byte %d, inside the %d replay bytes: replay must come first", i, n)
	}
}

func TestF09_A4_childExitEndsChannelWithExitState(t *testing.T) {
	r := startTerminals(t)
	c := r.owner.c()
	tid := r.openTerminal(t, c)
	attachTerminal(t, c, tid)
	ch := openTermChannel(t, c, tid)
	var buf []byte
	termReadUntil(t, ch, &buf, "ready", "child start")
	termWrite(t, ch, "quit\n")
	termReadUntil(t, ch, &buf, "bye", "child exit")
	if err := termEnd(t, ch, "child exited"); !errors.Is(err, io.EOF) {
		t.Fatalf("terminal channel ended with %v after the child exited, want io.EOF (closed by the server)", err)
	}
	deadline := time.Now().Add(wait)
	for {
		var res struct {
			Terminals []struct {
				ID       string `json:"id"`
				State    string `json:"state"`
				ExitCode *int   `json:"exit_code"`
			} `json:"terminals"`
		}
		if err := json.Unmarshal(mustCall(t, c, "terminal.list", map[string]any{"project_id": r.project}), &res); err != nil {
			t.Fatal(err)
		}
		for _, x := range res.Terminals {
			if x.ID == tid && x.State == "exited" {
				if x.ExitCode == nil || *x.ExitCode != 5 {
					t.Fatalf("exited terminal exit_code %v, want 5", x.ExitCode)
				}
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("terminal.list never showed the terminal exited")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestF09_A1_secondOpenOfOneGrantRefused(t *testing.T) {
	r := startTerminals(t)
	c := r.owner.c()
	tid := r.openTerminal(t, c)
	attachTerminal(t, c, tid)
	first := openTermChannel(t, c, tid)
	var buf []byte
	termReadUntil(t, first, &buf, "ready", "first channel")
	again := openTermChannel(t, c, tid)
	if err := termEnd(t, again, "second OPEN of one grant"); !errors.Is(err, client.ErrChannelReset) {
		t.Fatalf("second OPEN of one terminal grant ended with %v, want a RESET", err)
	}
	termWrite(t, first, "one\n")
	termReadUntil(t, first, &buf, "got:one", "first channel after the refused OPEN")
}

func TestF09_A5_viewerCannotOpenAttachOrWrite(t *testing.T) {
	r := startTerminals(t)
	viewer := r.joinMember(t, "viewer", "Vera", []string{r.project}, r.owner.res.MemberID)
	wantCode(t, viewer.c(), "terminal.open", r.openParams(), "permission_denied", "viewer terminal.open")

	c := r.owner.c()
	tid := r.openTerminal(t, c)
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if _, err := viewer.c().Call(ctx, "terminal.attach", map[string]any{"terminal_id": tid, "cols": 80, "rows": 24, "replay": true}, nil); err == nil {
		t.Fatal("a viewer attached to a shell terminal, want it refused")
	}
	vch := openTermChannel(t, viewer.c(), tid)
	_ = vch.Write(ctx, []byte("viewer-input\n"))
	if err := termEnd(t, vch, "viewer OPEN"); !errors.Is(err, client.ErrChannelReset) {
		t.Fatalf("viewer terminal channel ended with %v, want a RESET (no grant)", err)
	}

	attachTerminal(t, c, tid)
	ch := openTermChannel(t, c, tid)
	var buf []byte
	termReadUntil(t, ch, &buf, "ready", "owner channel")
	termWrite(t, ch, "owner\n")
	termReadUntil(t, ch, &buf, "got:owner", "owner input")
	if bytes.Contains(buf, []byte("viewer-input")) {
		t.Fatal("the viewer's bytes reached the PTY")
	}
}

func TestF09_A1_noTerminalBytesInDaemonLog(t *testing.T) {
	r := startTerminals(t)
	c := r.owner.c()
	marker := r.secrets.Add(t, "terminal bytes", fmt.Sprintf("termmarker%d", time.Now().UnixNano()))
	tid := r.openTerminal(t, c)
	attachTerminal(t, c, tid)
	ch := openTermChannel(t, c, tid)
	var buf []byte
	termReadUntil(t, ch, &buf, "ready", "child start")
	termWrite(t, ch, marker+"\n")
	termReadUntil(t, ch, &buf, "got:"+marker, "marker echo")
	if err := r.stop(); err != nil {
		t.Fatalf("daemon stop: %v", err)
	}
	b, err := os.ReadFile(r.l.Log)
	if err != nil {
		t.Fatalf("daemon log: %v", err)
	}
	r.secrets.AssertAbsent(t, "daemon log", b)
	if bytes.Contains(b, []byte("got:")) {
		t.Fatal("the daemon log holds terminal output")
	}
}
