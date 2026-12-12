package terminal_test

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/testkit"
)

var t0 = time.UnixMilli(1765000000000).UTC()

// who names the seeded members: owner, admin, alice and bob (members with access to the
// project), carol (a member without access) and vera (a viewer with access).
type member struct {
	id       string
	role     rpc.Role
	dbRole   string
	hasAcces bool
}

type env struct {
	t       *testing.T
	db      *sql.DB
	clk     *clock.Fake
	ids     *id.Generator
	sp      *terminal.FakeSpawner
	m       *terminal.Manager
	secrets *testkit.Secrets
	logs    *testkit.Capture
	cfg     terminal.Config
	who     map[string]member
	project string
}

func newEnv(t *testing.T, mods ...func(*terminal.Config)) *env {
	t.Helper()
	clk := clock.NewFake(t0)
	e := &env{
		t: t, clk: clk, ids: id.NewGenerator(clk.Now), sp: terminal.NewFakeSpawner(),
		secrets: testkit.NewSecrets(), who: map[string]member{},
	}
	e.logs = e.secrets.NewCapture()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	e.db = db
	t.Cleanup(func() { db.Close() })
	e.seed()
	e.cfg = terminal.Config{
		DB: db, Clock: clk, Logger: e.logs.Logger(), IDs: e.ids, Spawner: e.sp,
		GOOS: "linux", Lookups: unixLookups("/bin/bash"),
	}
	for _, f := range mods {
		f(&e.cfg)
	}
	e.start()
	t.Cleanup(func() { e.logs.AssertNoSecrets(t) })
	return e
}

func (e *env) seed() {
	e.t.Helper()
	e.project = e.ids.ULID()
	for _, m := range []struct {
		name   string
		role   rpc.Role
		dbRole string
		access bool
	}{
		{"owner", rpc.RoleOwner, "owner", true}, {"admin", rpc.RoleAdmin, "admin", true},
		{"alice", rpc.RoleMember, "member", true}, {"bob", rpc.RoleMember, "member", true},
		{"carol", rpc.RoleMember, "member", false}, {"vera", rpc.RoleViewer, "viewer", true},
	} {
		mid := e.ids.ULID()
		e.who[m.name] = member{id: mid, role: m.role, dbRole: m.dbRole, hasAcces: m.access}
		e.exec(`INSERT INTO members(id, display_name, role, created_at) VALUES (?,?,?,?)`, mid, m.name, m.dbRole, t0.UnixMilli())
	}
	e.exec(`INSERT INTO projects(id, slug, name, path, default_branch, created_at) VALUES (?,?,?,?,?,?)`,
		e.project, "proj", "proj", "/work/proj", "main", t0.UnixMilli())
	for name, m := range e.who {
		if m.hasAcces && m.role < rpc.RoleAdmin {
			e.exec(`INSERT INTO project_access(project_id, member_id) VALUES (?,?)`, e.project, e.who[name].id)
		}
	}
}

func (e *env) exec(q string, args ...any) {
	e.t.Helper()
	if _, err := e.db.Exec(q, args...); err != nil {
		e.t.Fatalf("exec %q: %v", q, err)
	}
}

func (e *env) start() {
	e.t.Helper()
	m, err := terminal.New(e.cfg)
	if err != nil {
		e.t.Fatalf("terminal.New: %v", err)
	}
	e.m = m
	e.t.Cleanup(func() { m.Shutdown(context.Background()) })
}

// restart ends the manager and starts a new one on the same database, as a daemon restart.
func (e *env) restart() {
	e.t.Helper()
	if e.m != nil {
		e.m.Shutdown(context.Background())
	}
	e.start()
}

func (e *env) caller(who string) terminal.Caller {
	e.t.Helper()
	m, ok := e.who[who]
	if !ok {
		e.t.Fatalf("unknown member %q", who)
	}
	return terminal.Caller{
		MemberID: m.id, Role: m.role,
		HasProjectAccess: func(p string) bool { return m.hasAcces && p == e.project },
	}
}

func (e *env) req(mod ...func(*terminal.OpenRequest)) terminal.OpenRequest {
	r := terminal.OpenRequest{Kind: terminal.KindShell, ProjectID: e.project, Title: "term", Cwd: "/work/proj", Cols: 80, Rows: 24}
	for _, f := range mod {
		f(&r)
	}
	return r
}

func (e *env) tryOpen(who string, mod ...func(*terminal.OpenRequest)) (terminal.Info, error) {
	return e.m.Open(context.Background(), e.caller(who), e.req(mod...))
}

// open opens a terminal and returns it with its fake process.
func (e *env) open(who string, mod ...func(*terminal.OpenRequest)) (terminal.Info, *terminal.FakeProcess) {
	e.t.Helper()
	info, err := e.tryOpen(who, mod...)
	if err != nil {
		e.t.Fatalf("Open as %s: %v", who, err)
	}
	return info, e.sp.Proc(e.sp.Count() - 1)
}

func asKind(k terminal.Kind) func(*terminal.OpenRequest) {
	return func(r *terminal.OpenRequest) {
		r.Kind = k
		if k != terminal.KindShell {
			r.Argv = []string{"run-" + string(k)}
		}
		if k == terminal.KindLogin {
			r.ProjectID = ""
		}
	}
}

func (e *env) tryAttach(who, tid string, cols, rows int, replay bool) (*terminal.Attachment, error) {
	a, err := e.m.Attach(context.Background(), e.caller(who), tid, terminal.AttachRequest{Cols: cols, Rows: rows, Replay: replay})
	if err == nil {
		e.t.Cleanup(a.Close)
	}
	return a, err
}

func (e *env) attach(who, tid string, cols, rows int, replay bool) *terminal.Attachment {
	e.t.Helper()
	a, err := e.tryAttach(who, tid, cols, rows, replay)
	if err != nil {
		e.t.Fatalf("Attach as %s: %v", who, err)
	}
	return a
}

func (e *env) list(who, project string) []terminal.Info {
	e.t.Helper()
	l, err := e.m.List(context.Background(), e.caller(who), project)
	if err != nil {
		e.t.Fatalf("List as %s: %v", who, err)
	}
	return l
}

func (e *env) info(who, tid string) (terminal.Info, bool) {
	e.t.Helper()
	for _, i := range e.list(who, "") {
		if i.ID == tid {
			return i, true
		}
	}
	return terminal.Info{}, false
}

func (e *env) waitExited(who, tid string) terminal.Info {
	e.t.Helper()
	var got terminal.Info
	eventually(e.t, "state exited", func() bool {
		i, ok := e.info(who, tid)
		got = i
		return ok && i.State == terminal.StateExited
	})
	return got
}

// replay attaches with replay, returns the scrollback and detaches.
func (e *env) replay(who, tid string) []byte {
	e.t.Helper()
	a := e.attach(who, tid, 80, 24, true)
	defer a.Close()
	return append([]byte(nil), a.Replay...)
}

// waitReplay polls the scrollback until ok accepts it (output reaches the ring after
// FakeProcess.Output returned).
func (e *env) waitReplay(who, tid string, what string, ok func([]byte) bool) []byte {
	e.t.Helper()
	var got []byte
	eventually(e.t, what, func() bool {
		got = e.replay(who, tid)
		return ok(got)
	})
	return got
}

type row struct {
	State    string
	ExitCode sql.NullInt64
	ExitedAt sql.NullInt64
	Pid      sql.NullInt64
	Cols     int
	Rows     int
	Shell    sql.NullString
}

func (e *env) row(tid string) (row, bool) {
	e.t.Helper()
	var r row
	err := e.db.QueryRow(`SELECT state, exit_code, exited_at, pid, cols, rows, shell FROM terminals WHERE id = ?`, tid).
		Scan(&r.State, &r.ExitCode, &r.ExitedAt, &r.Pid, &r.Cols, &r.Rows, &r.Shell)
	if err == sql.ErrNoRows {
		return row{}, false
	}
	if err != nil {
		e.t.Fatalf("select terminal row: %v", err)
	}
	return r, true
}

func (e *env) insertRow(tid, who, kind, state string, exitCode, exitedAt any) {
	e.t.Helper()
	var pid any
	if state == "running" {
		pid = 4242
	}
	e.exec(`INSERT INTO terminals(id, member_id, project_id, kind, title, shell, cwd, cols, rows, pid, state, exit_code, created_at, exited_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		tid, e.who[who].id, e.project, kind, "old", "bash", "/work/proj", 80, 24, pid, state, exitCode, t0.UnixMilli(), exitedAt)
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// drain reads an attachment's Output until it is closed.
func drain(t *testing.T, a *terminal.Attachment) []byte {
	t.Helper()
	var out []byte
	timeout := time.After(30 * time.Second)
	for {
		select {
		case b, ok := <-a.Output:
			if !ok {
				return out
			}
			out = append(out, b...)
		case <-timeout:
			t.Fatalf("timed out draining an attachment after %d bytes", len(out))
		}
	}
}

// produce has the child write every chunk from its own goroutine and fails the test if
// that takes longer than within: a child blocked on a full terminal never finishes.
func produce(t *testing.T, fp *terminal.FakeProcess, chunks [][]byte, within time.Duration) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, c := range chunks {
			if err := fp.Output(c); err != nil {
				t.Errorf("child write failed: %v", err)
				return
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(within):
		t.Fatalf("the child was blocked writing output for %v", within)
	}
}

func lines(from, to int) []byte {
	var b bytes.Buffer
	for i := from; i < to; i++ {
		fmt.Fprintf(&b, "line-%06d\n", i)
	}
	return b.Bytes()
}

// unixLookups reports shellPath as $SHELL (none when empty) and finds every program in /usr/bin.
func unixLookups(shellPath string) terminal.Lookups {
	return terminal.Lookups{
		Getenv: func(k string) string {
			if k == "SHELL" {
				return shellPath
			}
			return ""
		},
		LookPath:   func(f string) (string, error) { return "/usr/bin/" + f, nil },
		FileExists: func(string) bool { return false },
	}
}

// winLookups finds the programs named in found (key: lower-case name without .exe).
func winLookups(found map[string]string, gitBash bool) terminal.Lookups {
	return terminal.Lookups{
		Getenv: func(k string) string {
			switch k {
			case "ProgramFiles", "ProgramW6432":
				return `C:\Program Files`
			case "ProgramFiles(x86)":
				return `C:\Program Files (x86)`
			case "SystemRoot", "windir":
				return `C:\Windows`
			}
			return ""
		},
		LookPath: func(f string) (string, error) {
			if p, ok := found[strings.TrimSuffix(strings.ToLower(f), ".exe")]; ok {
				return p, nil
			}
			return "", fmt.Errorf("%s: not found", f)
		},
		FileExists: func(p string) bool {
			n := strings.ToLower(strings.ReplaceAll(p, `\`, "/"))
			return gitBash && (strings.HasSuffix(n, "/git/bin/bash.exe") || strings.HasSuffix(n, "/git/usr/bin/bash.exe"))
		},
	}
}

func baseName(p string) string {
	p = strings.ToLower(p)
	if i := strings.LastIndexAny(p, `/\`); i >= 0 {
		p = p[i+1:]
	}
	return p
}
