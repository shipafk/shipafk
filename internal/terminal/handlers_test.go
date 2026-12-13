package terminal_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/terminal/conpty"
	"github.com/shipafk/shipafk/internal/terminal/ptyunix"
)

// helperEnv selects the helper-process mode of this test binary. It is not brand-prefixed,
// so the spawner passes it on from the EnvProvider.
const helperEnv = "TERMTEST_HELPER"

// TestMain turns the test binary into a portable child process (instead of top or a shell)
// when the EnvProvider of a test set helperEnv.
func TestMain(m *testing.M) {
	switch os.Getenv(helperEnv) {
	case "":
		os.Exit(m.Run())
	case "ticker": // the current screen keeps changing, like top
		for i := 0; ; i++ {
			fmt.Printf("tick-%06d\n", i)
			time.Sleep(10 * time.Millisecond)
		}
	case "env":
		for _, kv := range os.Environ() {
			fmt.Println("env:" + kv)
		}
		fmt.Println("env-done")
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	case "exit":
		fmt.Println("ready")
		_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		os.Exit(7)
	}
	os.Exit(2)
}

// realSpawner is the OS spawner: a PTY on unix, a ConPTY on Windows.
func realSpawner() terminal.Spawner {
	if runtime.GOOS == "windows" {
		return conpty.New()
	}
	return ptyunix.New()
}

type envFunc func(ctx context.Context, member string, kind terminal.Kind) ([]string, error)

func (f envFunc) Env(ctx context.Context, member string, kind terminal.Kind) ([]string, error) {
	return f(ctx, member, kind)
}

// realChild makes the manager start real children that run the helper mode.
func realChild(mode string, extra ...string) func(*terminal.Config) {
	return func(c *terminal.Config) {
		c.Spawner = realSpawner()
		c.Env = envFunc(func(context.Context, string, terminal.Kind) ([]string, error) {
			return append([]string{helperEnv + "=" + mode}, extra...), nil
		})
	}
}

// principal is a paired device of a seeded member, as the router sees it.
type principal struct {
	member, device string
	role           rpc.Role
	access         func(string) bool
}

func (p *principal) Pairing() bool                   { return false }
func (p *principal) Role() rpc.Role                  { return p.role }
func (p *principal) Revoked() bool                   { return false }
func (p *principal) MemberID() string                { return p.member }
func (p *principal) DeviceID() string                { return p.device }
func (p *principal) HasProjectAccess(id string) bool { return p.access(id) }

type connKey struct{}

// tconn is one app connection: its handler and channel context and the grants recorded on it.
type tconn struct {
	p   *principal
	ctx context.Context

	mu     sync.Mutex
	grants []string
}

func (c *tconn) granted() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.grants...)
}

type harness struct {
	*env
	router *rpc.Router
	svc    *terminal.Service
	nextID atomic.Int64
}

func newHarness(t *testing.T, mods ...func(*terminal.Config)) *harness {
	t.Helper()
	e := newEnv(t, mods...)
	r := rpc.NewRouter(e.logs.Logger())
	r.SetResolver("project_id", func(ctx context.Context, id string) (rpc.Target, error) {
		var one int
		err := e.db.QueryRowContext(ctx, `SELECT 1 FROM projects WHERE id = ?`, id).Scan(&one)
		return rpc.Target{ProjectID: id}, err
	})
	r.SetResolver("session_id", func(ctx context.Context, id string) (rpc.Target, error) {
		var p string
		err := e.db.QueryRowContext(ctx, `SELECT project_id FROM sessions WHERE id = ?`, id).Scan(&p)
		return rpc.Target{ProjectID: p, SessionID: id}, err
	})
	svc := terminal.NewService(terminal.ServiceConfig{
		Manager: e.m, DB: e.db,
		Conn: func(ctx context.Context) any {
			if c, ok := ctx.Value(connKey{}).(*tconn); ok && c != nil {
				return c
			}
			return nil
		},
		Grant: func(ctx context.Context, kind, ref string) error {
			c, ok := ctx.Value(connKey{}).(*tconn)
			if !ok || c == nil {
				return errors.New("not a connection context")
			}
			c.mu.Lock()
			c.grants = append(c.grants, kind+"/"+ref)
			c.mu.Unlock()
			return nil
		},
	})
	svc.Register(r)
	return &harness{env: e, router: r, svc: svc}
}

// conn is a new connection (a new device) of a seeded member.
func (h *harness) conn(who string) *tconn {
	h.t.Helper()
	m, ok := h.who[who]
	if !ok {
		h.t.Fatalf("unknown member %q", who)
	}
	c := &tconn{p: &principal{
		member: m.id, device: h.ids.ULID(), role: m.role,
		access: func(p string) bool { return m.hasAcces && p == h.project },
	}}
	c.ctx = context.WithValue(context.Background(), connKey{}, c)
	return c
}

type rpcErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    struct {
		Code         string `json:"code"`
		RequiredRole string `json:"required_role"`
	} `json:"data"`
}

func (h *harness) call(c *tconn, method string, params map[string]any) (json.RawMessage, *rpcErr) {
	h.t.Helper()
	p, err := json.Marshal(params)
	if err != nil {
		h.t.Fatalf("marshal params: %v", err)
	}
	msg, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": h.nextID.Add(1), "method": method, "params": json.RawMessage(p)})
	out := h.router.Serve(c.ctx, c.p, msg)
	var resp struct {
		Result json.RawMessage `json:"result"`
		Error  *rpcErr         `json:"error"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		h.t.Fatalf("%s: the answer is not JSON-RPC (%d bytes)", method, len(out))
	}
	return resp.Result, resp.Error
}

func (h *harness) ok(c *tconn, method string, params map[string]any) json.RawMessage {
	h.t.Helper()
	res, e := h.call(c, method, params)
	if e != nil {
		h.t.Fatalf("%s: error %d %s (%s)", method, e.Code, e.Data.Code, e.Message)
	}
	return res
}

func (h *harness) fails(c *tconn, method string, params map[string]any, want string) *rpcErr {
	h.t.Helper()
	_, e := h.call(c, method, params)
	if e == nil {
		h.t.Fatalf("%s: succeeded, want %s", method, want)
	}
	if e.Data.Code != want {
		h.t.Fatalf("%s: data.code %q (%s), want %q", method, e.Data.Code, e.Message, want)
	}
	return e
}

func openParams(project, root string, shell any) map[string]any {
	return map[string]any{"project_id": project, "root": root, "shell": shell, "cols": 80, "rows": 24}
}

func (h *harness) openRPC(c *tconn, root string, shell any) string {
	h.t.Helper()
	var r struct {
		TerminalID string `json:"terminal_id"`
	}
	if err := json.Unmarshal(h.ok(c, "terminal.open", openParams(h.project, root, shell)), &r); err != nil || r.TerminalID == "" {
		h.t.Fatalf("terminal.open: no terminal_id in the result")
	}
	return r.TerminalID
}

func attachParams(tid string, cols, rows int, replay bool) map[string]any {
	return map[string]any{"terminal_id": tid, "cols": cols, "rows": rows, "replay": replay}
}

func (h *harness) attachRPC(c *tconn, tid string, cols, rows int, replay bool) int {
	h.t.Helper()
	var r struct {
		ReplayBytes *int `json:"replay_bytes"`
	}
	if err := json.Unmarshal(h.ok(c, "terminal.attach", attachParams(tid, cols, rows, replay)), &r); err != nil || r.ReplayBytes == nil {
		h.t.Fatalf("terminal.attach: no replay_bytes in the result")
	}
	return *r.ReplayBytes
}

type wireTerm struct {
	ID        string  `json:"id"`
	Kind      string  `json:"kind"`
	State     string  `json:"state"`
	MemberID  string  `json:"member_id"`
	ProjectID *string `json:"project_id"`
	ExitCode  *int    `json:"exit_code"`
	ExitedAt  *int64  `json:"exited_at"`
}

func (h *harness) listRPC(c *tconn, project any) map[string]wireTerm {
	h.t.Helper()
	var r struct {
		Terminals []json.RawMessage `json:"terminals"`
	}
	if err := json.Unmarshal(h.ok(c, "terminal.list", map[string]any{"project_id": project}), &r); err != nil {
		h.t.Fatalf("terminal.list: bad result")
	}
	out := map[string]wireTerm{}
	for _, raw := range r.Terminals {
		var keys map[string]json.RawMessage
		var w wireTerm
		if json.Unmarshal(raw, &keys) != nil || json.Unmarshal(raw, &w) != nil {
			h.t.Fatalf("terminal.list: bad terminal object")
		}
		for _, k := range []string{"id", "kind", "title", "state", "member_id", "project_id", "shell", "cols", "rows", "exit_code", "created_at", "exited_at"} {
			if _, ok := keys[k]; !ok {
				h.t.Fatalf("terminal.list: terminal object without %q", k)
			}
		}
		out[w.ID] = w
	}
	return out
}

// openKind opens a terminal of another kind through the manager (agents, logins and
// actions are opened by other features).
func (h *harness) openKind(who string, kind terminal.Kind) (string, *terminal.FakeProcess) {
	h.t.Helper()
	info, fp := h.open(who, asKind(kind))
	return info.ID, fp
}

// openChild starts the helper-process child as an action terminal of alice.
func (h *harness) openChild() terminal.Info {
	h.t.Helper()
	exe, err := os.Executable()
	if err != nil {
		h.t.Fatalf("os.Executable: %v", err)
	}
	info, err := h.m.Open(context.Background(), h.caller("alice"), terminal.OpenRequest{
		Kind: terminal.KindAction, ProjectID: h.project, Title: "helper", Argv: []string{exe},
		Cwd: h.t.TempDir(), Cols: 80, Rows: 24,
	})
	if err != nil {
		h.t.Fatalf("open the helper child: %v", err)
	}
	return info
}

// fakeChan is the app end of a terminal channel.
type fakeChan struct {
	in      chan []byte
	appDone chan struct{}
	appOnce sync.Once
	pending []byte // only the server's reader touches it

	mu     sync.Mutex
	out    []byte
	closed bool
}

func newChan() *fakeChan {
	return &fakeChan{in: make(chan []byte, 64), appDone: make(chan struct{})}
}

func (c *fakeChan) Read(p []byte) (int, error) {
	if len(c.pending) == 0 {
		select {
		case b := <-c.in:
			c.pending = b
		case <-c.appDone:
			return 0, io.EOF
		}
	}
	n := copy(p, c.pending)
	c.pending = c.pending[n:]
	return n, nil
}

func (c *fakeChan) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, io.ErrClosedPipe
	}
	c.out = append(c.out, p...)
	return len(p), nil
}

func (c *fakeChan) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return nil
}

func (c *fakeChan) typeIn(s string) { c.in <- []byte(s) }
func (c *fakeChan) appClose()       { c.appOnce.Do(func() { close(c.appDone) }) }

func (c *fakeChan) output() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return bytes.Clone(c.out)
}

func (c *fakeChan) serverClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// bind opens the terminal channel for tid on c, as the app does after terminal.attach.
func (h *harness) bind(c *tconn, tid string) (*fakeChan, <-chan error) {
	ch, done := newChan(), make(chan error, 1)
	go func() { done <- h.svc.ServeChannel(c.ctx, tid, ch) }()
	h.t.Cleanup(ch.appClose)
	return ch, done
}

func waitDone(t *testing.T, what string, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		return nil
	}
}

// refused asserts that a channel OPEN of tid on ctx is refused without a byte written.
func (h *harness) refused(ctx context.Context, tid, why string) {
	h.t.Helper()
	ch, done := newChan(), make(chan error, 1)
	go func() { done <- h.svc.ServeChannel(ctx, tid, ch) }()
	defer ch.appClose()
	if err := waitDone(h.t, "a refused channel ("+why+")", done); !errors.Is(err, terminal.ErrNotGranted) {
		h.t.Fatalf("channel OPEN (%s): err %v, want ErrNotGranted", why, err)
	}
	if n := len(ch.output()); n != 0 {
		h.t.Fatalf("channel OPEN (%s): %d bytes written to a refused channel", why, n)
	}
}

var tickRE = regexp.MustCompile(`tick-(\d{6})`)

func ticks(b []byte) []int {
	var out []int
	for _, m := range tickRE.FindAllSubmatch(b, -1) {
		n, _ := strconv.Atoi(string(m[1]))
		out = append(out, n)
	}
	return out
}

func lastTick(b []byte) int {
	t := ticks(b)
	if len(t) == 0 {
		return -1
	}
	return t[len(t)-1]
}

// F-09 AC1: a scaled interval stands for the 10 minutes; the helper child changes its
// screen every 10 ms like top.
func TestF09_A1_processSurvivesDetachReplayHoldsLatestOutput(t *testing.T) {
	h := newHarness(t, realChild("ticker"))
	alice := h.conn("alice")
	info := h.openChild()
	r0, _ := h.row(info.ID)

	h.attachRPC(alice, info.ID, 80, 24, true)
	ch1, done1 := h.bind(alice, info.ID)
	eventually(t, "live ticks on the first channel", func() bool { return lastTick(ch1.output()) >= 3 })
	ch1.appClose() // the app is closed
	if err := waitDone(t, "the detach", done1); err != nil {
		t.Fatalf("ServeChannel after the app closed the channel: %v", err)
	}
	seen := lastTick(ch1.output())

	time.Sleep(300 * time.Millisecond) // the scaled "10 minutes" without any attachment

	r1, ok := h.row(info.ID)
	if !ok || r1.State != "running" || !r1.Pid.Valid || r1.Pid != r0.Pid {
		t.Fatalf("after the detach: row found %v state %q pid %v, want running with pid %v", ok, r1.State, r1.Pid, r0.Pid)
	}
	n := h.attachRPC(alice, info.ID, 80, 24, true)
	if n <= 0 {
		t.Fatalf("replay_bytes %d after the reopen, want the scrollback", n)
	}
	ch2, _ := h.bind(alice, info.ID)
	eventually(t, "replay then live ticks", func() bool {
		out := ch2.output()
		return len(out) > n && lastTick(out) > lastTick(out[:n])
	})
	out := ch2.output()
	replay := out[:n]
	if lastTick(replay) <= seen+5 {
		t.Fatalf("the replay ends at tick %d, the app last saw %d: the latest output is missing or the process stopped", lastTick(replay), seen)
	}
	all := ticks(out)
	if len(all) == 0 || all[0] != 0 {
		t.Fatalf("the channel does not start with the scrollback from tick 0")
	}
	for i := 1; i < len(all); i++ {
		if all[i] != all[i-1]+1 {
			t.Fatalf("tick %d follows %d on the channel: replay and live bytes overlap, leave a gap or are out of order", all[i], all[i-1])
		}
	}
	if r2, _ := h.row(info.ID); r2.Pid != r0.Pid || r2.State != "running" {
		t.Fatalf("the process changed or stopped")
	}
}

// F-09 AC4 with a real child: exit code N in terminal.list, the channel ends.
func TestF09_A4_exitedStateExitCodeNInputIgnoredChannelEnds(t *testing.T) {
	h := newHarness(t, realChild("exit"))
	alice := h.conn("alice")
	info := h.openChild()
	h.attachRPC(alice, info.ID, 80, 24, true)
	ch, done := h.bind(alice, info.ID)
	eventually(t, "the child is ready", func() bool { return bytes.Contains(ch.output(), []byte("ready")) })
	ch.typeIn("go\n")
	if err := waitDone(t, "the channel to end after the exit", done); err != nil {
		t.Fatalf("ServeChannel after the child exited: %v", err)
	}
	if !ch.serverClosed() {
		t.Fatalf("the server did not close the channel when the child exited")
	}
	var got wireTerm
	eventually(t, "state exited in terminal.list", func() bool {
		got = h.listRPC(alice, h.project)[info.ID]
		return got.State == "exited"
	})
	if got.ExitCode == nil || *got.ExitCode != 7 || got.ExitedAt == nil {
		t.Fatalf("exited terminal: exit_code %v exited_at %v, want 7 and a time", got.ExitCode, got.ExitedAt)
	}
	ch.typeIn("late input\n") // nobody reads it any more; nothing breaks
	h.ok(alice, "terminal.list", map[string]any{"project_id": nil})
}

func TestF09_A4_inputIgnoredAfterExitThroughChannel(t *testing.T) {
	h := newHarness(t)
	alice := h.conn("alice")
	tid := h.openRPC(alice, "main", nil)
	fp := h.sp.Proc(0)
	h.attachRPC(alice, tid, 80, 24, false)
	ch, done := h.bind(alice, tid)
	ch.typeIn("before\n")
	eventually(t, "input reaches the PTY", func() bool { return bytes.Contains(fp.Input(), []byte("before\n")) })
	fp.Exit(7)
	if err := waitDone(t, "the channel to end after the exit", done); err != nil {
		t.Fatalf("ServeChannel after the exit: %v", err)
	}
	h.attachRPC(alice, tid, 80, 24, true)
	ch2, _ := h.bind(alice, tid)
	ch2.typeIn("after-exit\n")
	ch.typeIn("after-exit\n")
	time.Sleep(100 * time.Millisecond)
	if bytes.Contains(fp.Input(), []byte("after-exit")) {
		t.Fatalf("input after the exit reached the process")
	}
}

func TestF09_A4_scrollbackStillAttachableAfterExit(t *testing.T) {
	h := newHarness(t)
	alice := h.conn("alice")
	tid := h.openRPC(alice, "main", nil)
	fp := h.sp.Proc(0)
	line := []byte("output " + h.secrets.New(t, "terminal output") + "\n") // terminal bytes never reach a log
	if err := fp.Output(line); err != nil {
		t.Fatalf("child output: %v", err)
	}
	h.waitReplay("alice", tid, "the output in the scrollback", func(b []byte) bool { return bytes.Equal(b, line) })
	fp.Exit(7)
	h.waitExited("alice", tid)

	n := h.attachRPC(alice, tid, 80, 24, true)
	if n != len(line) {
		t.Fatalf("replay_bytes %d after the exit, want %d", n, len(line))
	}
	ch, done := h.bind(alice, tid)
	if err := waitDone(t, "the channel of an exited terminal to end", done); err != nil {
		t.Fatalf("ServeChannel on an exited terminal: %v", err)
	}
	if !bytes.Equal(ch.output(), line) || !ch.serverClosed() {
		t.Fatalf("exited terminal channel: %d bytes, closed %v; want the %d scrollback bytes then a close", len(ch.output()), ch.serverClosed(), len(line))
	}
}

func TestF09_A4_closeOnExitedTerminalIdempotent(t *testing.T) {
	h := newHarness(t)
	alice := h.conn("alice")
	tid := h.openRPC(alice, "main", nil)
	h.sp.Proc(0).Exit(3)
	h.waitExited("alice", tid)
	h.ok(alice, "terminal.close", map[string]any{"terminal_id": tid})
	h.ok(alice, "terminal.close", map[string]any{"terminal_id": tid})
	if got := h.listRPC(alice, nil)[tid]; got.ExitCode == nil || *got.ExitCode != 3 {
		t.Fatalf("closing an exited terminal changed its exit code: %v", got.ExitCode)
	}
}

func TestF09_A5_viewerTerminalOpenPermissionDeniedRequiredRoleMember(t *testing.T) {
	h := newHarness(t)
	e := h.fails(h.conn("vera"), "terminal.open", openParams(h.project, "main", nil), "permission_denied")
	if e.Code != -32000 || e.Data.RequiredRole != "member" {
		t.Fatalf("viewer terminal.open: code %d required_role %q, want -32000 and member", e.Code, e.Data.RequiredRole)
	}
	if n := h.sp.Count(); n != 0 {
		t.Fatalf("a viewer's terminal.open started %d processes", n)
	}
	h.openRPC(h.conn("alice"), "main", nil) // the method is served for a member
	if n := h.sp.Count(); n != 1 {
		t.Fatalf("member terminal.open started %d processes, want 1", n)
	}
}

func TestF09_B_openCwdMainOrSessionRootAndValidatedShell(t *testing.T) {
	h := newHarness(t)
	alice := h.conn("alice")
	sessionID := "0b6f3c2a-6d1e-4c3b-9a5f-2e7d8c9b1a04"
	h.exec(`INSERT INTO sessions(id, project_id, member_id, agent, name, state, workdir, isolated, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?)`, sessionID, h.project, h.who["alice"].id, "agent", "s1", "working", "/work/proj-wt/s1", 1, t0.UnixMilli(), t0.UnixMilli())

	h.openRPC(alice, "main", nil)
	if s := h.sp.Spec(0); s.Cwd != "/work/proj" || s.Kind != terminal.KindShell || s.Shell.ID != "bash" {
		t.Fatalf("root main: cwd %q kind %q shell %q, want the project path, shell, the default bash", s.Cwd, s.Kind, s.Shell.ID)
	}
	h.openRPC(alice, sessionID, "zsh")
	if s := h.sp.Spec(1); s.Cwd != "/work/proj-wt/s1" || s.Shell.ID != "zsh" {
		t.Fatalf("session root: cwd %q shell %q, want the session workdir and zsh", s.Cwd, s.Shell.ID)
	}
	h.fails(alice, "terminal.open", openParams(h.project, "main", "fish"), "invalid_argument")
	h.fails(alice, "terminal.open", openParams(h.project, "main", "../bin/sh"), "invalid_argument")
	if n := h.sp.Count(); n != 2 {
		t.Fatalf("%d processes after two valid and two invalid opens", n)
	}
	h.fails(h.conn("carol"), "terminal.open", openParams(h.project, "main", nil), "permission_denied")
}

func TestF09_B_limit50ResourceExhaustedThroughRPC(t *testing.T) {
	h := newHarness(t)
	alice := h.conn("alice")
	for range 50 {
		h.openRPC(alice, "main", nil)
	}
	h.fails(alice, "terminal.open", openParams(h.project, "main", nil), "resource_exhausted")
	h.fails(h.conn("bob"), "terminal.open", openParams(h.project, "main", nil), "resource_exhausted")
	if n := h.sp.Count(); n != 50 {
		t.Fatalf("%d processes started, want 50", n)
	}
}

func TestF09_B_listNullProjectFiltersByCallerAndAccess(t *testing.T) {
	h := newHarness(t)
	alice, carol := h.conn("alice"), h.conn("carol")
	shell := h.openRPC(alice, "main", nil)
	aliceLogin, _ := h.openKind("alice", terminal.KindLogin)
	bobLogin, _ := h.openKind("bob", terminal.KindLogin)
	carolLogin, _ := h.openKind("carol", terminal.KindLogin)

	all := h.listRPC(alice, nil)
	if _, ok := all[shell]; !ok {
		t.Fatalf("list null: alice's shell missing")
	}
	if l, ok := all[aliceLogin]; !ok || l.ProjectID != nil || l.ExitCode != nil {
		t.Fatalf("list null: alice's login terminal missing or with a project or exit code")
	}
	if _, ok := all[bobLogin]; ok {
		t.Fatalf("list null: alice sees bob's login terminal")
	}
	if _, ok := all[carolLogin]; ok {
		t.Fatalf("list null: alice sees carol's login terminal")
	}
	proj := h.listRPC(alice, h.project)
	if _, ok := proj[shell]; !ok || len(proj) != 1 {
		t.Fatalf("list of the project: %d terminals, want only alice's shell", len(proj))
	}
	h.fails(carol, "terminal.list", map[string]any{"project_id": h.project}, "permission_denied")
	if got := h.listRPC(carol, nil); len(got) != 1 {
		t.Fatalf("list null as a member without project access: %d terminals, want only her login terminal", len(got))
	} else if _, ok := got[carolLogin]; !ok {
		t.Fatalf("list null as carol: her login terminal is missing")
	}
	e := h.fails(h.conn("vera"), "terminal.list", map[string]any{"project_id": nil}, "permission_denied")
	if e.Data.RequiredRole != "member" {
		t.Fatalf("viewer terminal.list: required_role %q, want member", e.Data.RequiredRole)
	}
}

func TestF09_B_attachRulesPerTerminalAccess(t *testing.T) {
	h := newHarness(t)
	alice := h.conn("alice")
	shell := h.openRPC(alice, "main", nil)
	agent, _ := h.openKind("alice", terminal.KindAgent)
	login, _ := h.openKind("alice", terminal.KindLogin)

	vera, bob, carol := h.conn("vera"), h.conn("bob"), h.conn("carol")
	for _, tc := range []struct {
		c    *tconn
		who  string
		tid  string
		want string // "" = attached
	}{
		{vera, "viewer on a shell", shell, "permission_denied"},
		{vera, "viewer on a login", login, "permission_denied"},
		{vera, "viewer on an agent", agent, ""},
		{bob, "other member on a shell", shell, "permission_denied"},
		{bob, "other member on a login", login, "permission_denied"},
		{bob, "other member on an agent", agent, ""},
		{carol, "member without project access on an agent", agent, "permission_denied"},
		{alice, "own login", login, ""},
		{alice, "own shell", shell, ""},
	} {
		if tc.want == "" {
			if _, e := h.call(tc.c, "terminal.attach", attachParams(tc.tid, 80, 24, true)); e != nil {
				t.Errorf("%s: %s, want attached", tc.who, e.Data.Code)
			}
			continue
		}
		if _, e := h.call(tc.c, "terminal.attach", attachParams(tc.tid, 80, 24, true)); e == nil || e.Data.Code != tc.want {
			t.Errorf("%s: %v, want %s", tc.who, e, tc.want)
		}
	}
	if g := vera.granted(); len(g) != 1 || g[0] != "terminal/"+agent {
		t.Fatalf("viewer grants %v, want one terminal grant for the agent terminal only", g)
	}
	if g := carol.granted(); len(g) != 0 {
		t.Fatalf("a refused attach recorded grants %v", g)
	}
}

func TestF09_B_viewerAndOthersCannotWriteToPTY(t *testing.T) {
	h := newHarness(t)
	agent, fp := h.openKind("alice", terminal.KindAgent)
	vera, bob, alice := h.conn("vera"), h.conn("bob"), h.conn("alice")
	for _, c := range []*tconn{vera, bob, alice} {
		h.attachRPC(c, agent, 80, 24, false)
	}
	vch, _ := h.bind(vera, agent)
	bch, _ := h.bind(bob, agent)
	ach, _ := h.bind(alice, agent)
	vch.typeIn("VIEWER-KEYS\n")
	bch.typeIn("OTHER-KEYS\n")
	time.Sleep(50 * time.Millisecond)
	ach.typeIn("OWNER-KEYS\n")
	eventually(t, "the owner's input reaches the PTY", func() bool { return bytes.Contains(fp.Input(), []byte("OWNER-KEYS")) })
	time.Sleep(100 * time.Millisecond)
	if in := fp.Input(); bytes.Contains(in, []byte("VIEWER-KEYS")) || bytes.Contains(in, []byte("OTHER-KEYS")) {
		t.Fatalf("a read-only attachment wrote to the PTY")
	}
	// read-only attachments still get the output
	if err := fp.Output([]byte("shared\n")); err != nil {
		t.Fatalf("child output: %v", err)
	}
	eventually(t, "output on the viewer's channel", func() bool { return bytes.Contains(vch.output(), []byte("shared\n")) })
}

func TestF09_B_channelGrantSingleUsePerConnection(t *testing.T) {
	h := newHarness(t)
	connA, connB := h.conn("alice"), h.conn("alice") // two devices of one member
	tid := h.openRPC(connA, "main", nil)
	fp := h.sp.Proc(0)

	h.refused(connA.ctx, tid, "no attach yet")
	h.refused(context.Background(), tid, "no connection")
	h.attachRPC(connA, tid, 80, 24, true)
	if g := connA.granted(); len(g) != 1 || g[0] != "terminal/"+tid {
		t.Fatalf("grants after terminal.attach: %v, want exactly one terminal grant for %s", g, tid)
	}
	if g := connB.granted(); len(g) != 0 {
		t.Fatalf("another connection got grants %v", g)
	}
	h.refused(connB.ctx, tid, "grant of another connection")
	ch, _ := h.bind(connA, tid)
	if err := fp.Output([]byte("hello\n")); err != nil {
		t.Fatalf("child output: %v", err)
	}
	eventually(t, "output on the granted channel", func() bool { return bytes.Contains(ch.output(), []byte("hello\n")) })
	h.refused(connA.ctx, tid, "second OPEN on a used grant")
}

func TestF09_B_resizeLastTyperWinsThroughRPC(t *testing.T) {
	h := newHarness(t)
	a, b := h.conn("alice"), h.conn("alice")
	tid := h.openRPC(a, "main", nil)
	fp := h.sp.Proc(0)
	h.attachRPC(a, tid, 80, 24, false)
	h.attachRPC(b, tid, 100, 30, false)
	ach, _ := h.bind(a, tid)
	bch, _ := h.bind(b, tid)
	size := func(cols, rows int, when string) {
		t.Helper()
		if c, r := fp.Size(); c != cols || r != rows {
			t.Fatalf("%s: PTY %dx%d, want %dx%d", when, c, r, cols, rows)
		}
	}

	ach.typeIn("a")
	eventually(t, "a's input", func() bool { return bytes.Contains(fp.Input(), []byte("a")) })
	size(80, 24, "a typed")
	h.ok(b, "terminal.resize", map[string]any{"terminal_id": tid, "cols": 120, "rows": 40})
	size(80, 24, "b resized without typing")
	h.ok(a, "terminal.resize", map[string]any{"terminal_id": tid, "cols": 90, "rows": 25})
	size(90, 25, "the last typer resized")
	bch.typeIn("b")
	eventually(t, "b's input", func() bool { return bytes.Contains(fp.Input(), []byte("b")) })
	size(120, 40, "b typed")
	for _, bad := range [][2]int{{0, 24}, {80, 0}, {65536, 24}, {80, 65536}} {
		h.fails(a, "terminal.resize", map[string]any{"terminal_id": tid, "cols": bad[0], "rows": bad[1]}, "invalid_argument")
	}
	h.fails(h.conn("vera"), "terminal.resize", map[string]any{"terminal_id": tid, "cols": 10, "rows": 10}, "permission_denied")
}

func TestF09_B_closeOwnerAdminAnyOthersDenied(t *testing.T) {
	h := newHarness(t)
	alice := h.conn("alice")
	t1 := h.openRPC(alice, "main", nil)
	t2 := h.openRPC(alice, "main", nil)
	t3 := h.openRPC(alice, "main", nil)

	h.fails(h.conn("bob"), "terminal.close", map[string]any{"terminal_id": t1}, "permission_denied")
	h.fails(h.conn("vera"), "terminal.close", map[string]any{"terminal_id": t1}, "permission_denied")
	if h.sp.Proc(0).Exited() {
		t.Fatalf("a refused close ended the process")
	}
	h.ok(h.conn("owner"), "terminal.close", map[string]any{"terminal_id": t1})
	h.ok(h.conn("admin"), "terminal.close", map[string]any{"terminal_id": t2})
	h.ok(alice, "terminal.close", map[string]any{"terminal_id": t3})
	for i := range 3 {
		if !h.sp.Proc(i).Exited() {
			t.Fatalf("terminal %d still running after terminal.close", i)
		}
	}
	h.fails(alice, "terminal.close", map[string]any{"terminal_id": h.ids.ULID()}, "not_found")
}

func TestF09_B_daemonSecretsNotInPTYEnv(t *testing.T) {
	secretKey := brand.EnvPrefix + "S49_TEST_TOKEN"
	h := newHarness(t, realChild("env", "MEMBER_TOOL_DIR=/opt/tools"))
	secret := h.secrets.New(t, "daemon environment secret")
	t.Setenv(secretKey, secret)
	alice := h.conn("alice")
	info := h.openChild()
	h.attachRPC(alice, info.ID, 80, 24, true)
	ch, _ := h.bind(alice, info.ID)
	eventually(t, "the child's environment", func() bool { return bytes.Contains(ch.output(), []byte("env-done")) })
	out := ch.output()
	h.secrets.AssertAbsent(t, "PTY environment", out)
	if bytes.Contains(out, []byte("env:"+brand.EnvPrefix)) {
		t.Fatalf("a brand-prefixed daemon variable reached the PTY")
	}
	for _, want := range []string{"env:TERM=xterm-256color", "env:COLORTERM=truecolor", "env:MEMBER_TOOL_DIR=/opt/tools", "env:" + helperEnv + "=env"} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("the PTY environment lacks %q", strings.TrimPrefix(want, "env:"))
		}
	}
}
