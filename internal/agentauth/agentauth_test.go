package agentauth_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/agentauth"
	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/testkit"
)

// F-12: agent.auth.*, the member environment and the expiry check, through the real router,
// store and integration service, with a stub adapter and a fake terminal manager. The stub
// keeps a member's sign-in in the member's own configuration folder.

const (
	agentID  = "stub-agent"
	rowID    = "stubagent"
	homeVar  = "STUB_CONFIG_DIR"
	homeName = "stubhome"
	required = "2.0.0"
)

const manifest = `{"schema":1,"id":"stubagent","name":"Stub Agent","category":"agent","adapter":"stub-agent",
 "auth":{"scope":["member"],"methods":[{"id":"interactive","type":"pty","command":["stubagent","login"]}],
  "status":{"command":["stubagent","status"],"ok_exit":0},"logout":{"command":["stubagent","logout"]}}}`

var start = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

// stubAdapter implements the parts of agent.AgentAdapter the service uses; the embedded nil
// interface panics for any other. The account is the file "account" of the configuration
// folder, or of ownerDir when the environment names none.
type stubAdapter struct {
	agent.AgentAdapter
	ownerDir string

	mu        sync.Mutex
	detectErr error
	version   string
	expires   time.Time
	token     string // written into the configuration folder on every status check
	statusN   int
}

func (a *stubAdapter) with(fn func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	fn()
}

func (a *stubAdapter) checks() (n int) {
	a.with(func() { n = a.statusN })
	return n
}

func (a *stubAdapter) ID() string { return agentID }

func (a *stubAdapter) Detect(context.Context) (inst agent.Installation, err error) {
	a.with(func() {
		if errors.Is(a.detectErr, agent.ErrMissing) {
			err = a.detectErr
			return
		}
		inst, err = agent.Installation{Path: "/stub/stubagent", Version: a.version}, a.detectErr
	})
	return inst, err
}

func (a *stubAdapter) dir(env agent.Env) string {
	for _, kv := range env {
		if dir, ok := strings.CutPrefix(kv, homeVar+"="); ok {
			return dir
		}
	}
	return a.ownerDir
}

func (a *stubAdapter) AuthStatus(_ context.Context, env agent.Env) (st agent.AuthState, err error) {
	dir := a.dir(env)
	a.with(func() {
		a.statusN++
		if a.token != "" {
			if err = os.WriteFile(filepath.Join(dir, "credentials"), []byte(a.token), 0o600); err != nil {
				return
			}
		}
		account, readErr := os.ReadFile(filepath.Join(dir, "account"))
		if readErr != nil {
			return
		}
		st = agent.AuthState{SignedIn: true, Method: "stub", Identity: string(account), ExpiresAt: a.expires}
	})
	return st, err
}

func (a *stubAdapter) LoginCommand(env agent.Env) agent.Command {
	return agent.Command{Argv: []string{"/stub/stubagent", "login"}, Env: env}
}

type terms struct {
	mu    sync.Mutex
	gen   *id.Generator
	opens []terminal.OpenRequest
	infos []terminal.Info
	hooks []func(terminal.Info)
}

func (f *terms) Open(_ context.Context, c terminal.Caller, req terminal.OpenRequest) (terminal.Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	info := terminal.Info{ID: f.gen.ULID(), Kind: req.Kind, State: terminal.StateRunning, MemberID: c.MemberID}
	f.opens, f.infos = append(f.opens, req), append(f.infos, info)
	return info, nil
}

func (f *terms) OnExit(fn func(terminal.Info)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hooks = append(f.hooks, fn)
}

// exit ends the terminal id, as closing it or its program ending does.
func (f *terms) exit(t *testing.T, terminalID string) {
	t.Helper()
	f.mu.Lock()
	i := slices.IndexFunc(f.infos, func(x terminal.Info) bool { return x.ID == terminalID })
	hooks := slices.Clone(f.hooks)
	var info terminal.Info
	if i >= 0 {
		info = f.infos[i]
	}
	f.mu.Unlock()
	if i < 0 {
		t.Fatalf("no terminal %q was opened", terminalID)
	}
	info.State = terminal.StateExited
	for _, h := range hooks {
		h(info)
	}
}

func (f *terms) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.opens)
}

type notes struct {
	mu   sync.Mutex
	text []string
}

func (n *notes) Notify(_ context.Context, event string, params any, to rpc.Audience) {
	raw, _ := json.Marshal(params)
	n.mu.Lock()
	defer n.mu.Unlock()
	n.text = append(n.text, event+" "+to.MemberID+" "+string(raw))
}

func (n *notes) all() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.text)
}

type principal struct {
	member string
	role   rpc.Role
}

func (p principal) Pairing() bool                { return false }
func (p principal) Role() rpc.Role               { return p.role }
func (p principal) Revoked() bool                { return false }
func (p principal) MemberID() string             { return p.member }
func (p principal) DeviceID() string             { return "device-" + p.member }
func (p principal) HasProjectAccess(string) bool { return false }

type lockedLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLog) bytes() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	return bytes.Clone(l.b.Bytes())
}

type notice struct {
	member  string
	expires time.Time
}

type rig struct {
	t       *testing.T
	clk     *clock.Fake
	gen     *id.Generator
	db      *sql.DB
	data    string
	adapter *stubAdapter
	terms   *terms
	notes   *notes
	logs    *lockedLog
	auth    *agentauth.Service
	integ   *integration.Service
	env     *integration.EnvProvider
	router  *rpc.Router
	answers [][]byte
	audit   *auditLog

	mu     sync.Mutex
	pushes []notice
}

func newRig(t *testing.T, switches ...string) *rig {
	t.Helper()
	clk := clock.NewFake(start)
	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	gen := id.NewGenerator(clk.Now)
	r := &rig{
		t: t, clk: clk, gen: gen, db: db, data: t.TempDir(),
		adapter: &stubAdapter{ownerDir: t.TempDir(), version: "2.5.0"},
		terms:   &terms{gen: gen}, notes: &notes{}, logs: &lockedLog{}, router: rpc.NewRouter(nil),
		audit: &auditLog{},
	}
	log := slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	embedded := fstest.MapFS{rowID + "/integration.json": &fstest.MapFile{Data: []byte(manifest)}}
	manifests := integration.Load(embedded, r.data, log)
	if len(manifests) != 1 {
		t.Fatalf("%d manifests loaded, want the stub's", len(manifests))
	}
	st := integration.NewStore(db, clk)
	r.integ = integration.NewService(integration.ServiceConfig{
		Store: st, Manifests: func() []integration.Manifest { return manifests }, DataDir: r.data,
		Notifier: r.notes, Clock: clk, Logger: log, Terminals: r.terms,
		Agent: func(ctx context.Context, adapterID, member string) (integration.AgentMember, bool, error) {
			return r.auth.Lookup(ctx, adapterID, member)
		},
	})
	r.env = integration.NewEnvProvider(integration.EnvConfig{
		DataDir: r.data, Manifests: r.integ.Manifests, State: st,
		Member: func(ctx context.Context, member string) ([]string, error) { return r.auth.ConfigEnv(ctx, member) },
	})
	r.auth = agentauth.New(agentauth.Config{
		Adapter: r.adapter, Features: feature.New(switches, log), Logger: log, Clock: clk, DB: db, DataDir: r.data,
		Required: required, ConfigVar: homeVar, ConfigFolder: homeName, Terminals: r.terms, Integrations: r.integ,
		Audit: r.audit,
		Env: func(ctx context.Context, member string) ([]string, error) {
			return r.env.Env(ctx, member, terminal.KindAgent)
		},
		Notify: func(_ context.Context, member string, expires time.Time) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.pushes = append(r.pushes, notice{member, expires})
			return nil
		},
	})
	r.auth.Register(r.router)
	r.integ.Register(r.router)
	t.Cleanup(func() { _ = r.auth.Close(); _ = r.integ.Close() })
	return r
}

func on(t *testing.T) *rig { t.Helper(); return newRig(t, string(feature.Agent)) }

func (r *rig) member(role rpc.Role) principal {
	r.t.Helper()
	p := principal{member: r.gen.ULID(), role: role}
	if _, err := r.db.Exec(`INSERT INTO members(id, display_name, role, created_at) VALUES (?, ?, ?, 1)`,
		p.member, "Member", role.String()); err != nil {
		r.t.Fatalf("seed member: %v", err)
	}
	return p
}

// call returns the result, or the data code of the error.
func (r *rig) call(p principal, method, params string) (json.RawMessage, string) {
	r.t.Helper()
	msg := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params)
	raw := r.router.Serve(context.Background(), p, []byte(msg))
	r.answers = append(r.answers, raw)
	var env struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Data struct {
				Code string `json:"code"`
			} `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		r.t.Fatalf("%s: the answer is not JSON: %v", method, err)
	}
	if env.Error != nil {
		return nil, env.Error.Data.Code
	}
	return env.Result, ""
}

type status struct {
	Installed *string `json:"installed"`
	Required  string  `json:"required"`
	SignedIn  bool    `json:"signed_in"`
	Method    *string `json:"method"`
	Identity  *string `json:"identity"`
	Expires   *string `json:"expires"`
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func (r *rig) status(p principal) status {
	r.t.Helper()
	raw, code := r.call(p, "agent.auth.status", `{"agent":"stub-agent"}`)
	var s status
	if code != "" || json.Unmarshal(raw, &s) != nil {
		r.t.Fatalf("agent.auth.status: code %q", code)
	}
	return s
}

func (r *rig) login(p principal) string {
	r.t.Helper()
	raw, code := r.call(p, "agent.auth.login.start", `{"agent":"stub-agent"}`)
	var res struct {
		TerminalID string `json:"terminal_id"`
	}
	if code != "" || json.Unmarshal(raw, &res) != nil || res.TerminalID == "" {
		r.t.Fatalf("agent.auth.login.start: code %q", code)
	}
	return res.TerminalID
}

// dirOf is the folder the member's sign-in is kept in.
func (r *rig) dirOf(p principal) string {
	r.t.Helper()
	env, err := r.auth.MemberEnv(context.Background(), p.member)
	if err != nil {
		r.t.Fatalf("MemberEnv: %v", err)
	}
	return r.adapter.dir(env)
}

// signIn is what the stub's login flow does in the member's folder.
func (r *rig) signIn(p principal, account string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.dirOf(p), "account"), []byte(account), 0o600); err != nil {
		r.t.Fatalf("sign in: %v", err)
	}
}

func (r *rig) row(p principal) (statusText, identity, installed string) {
	r.t.Helper()
	raw, code := r.call(p, "integration.list", `{}`)
	var res struct {
		Integrations []struct {
			ID        string  `json:"id"`
			Status    string  `json:"status"`
			Identity  *string `json:"identity"`
			Installed *string `json:"installed"`
		} `json:"integrations"`
	}
	if code != "" || json.Unmarshal(raw, &res) != nil || len(res.Integrations) != 1 {
		r.t.Fatalf("integration.list: code %q, %d rows", code, len(res.Integrations))
	}
	x := res.Integrations[0]
	return x.Status, str(x.Identity), str(x.Installed)
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestF12_1_afterTheLoginEndsStatusSaysSignedInAndOneEventIsSent(t *testing.T) {
	r := on(t)
	p := r.member(rpc.RoleMember)
	if s := r.status(p); s.SignedIn || s.Identity != nil || str(s.Installed) != "2.5.0" || s.Required != required {
		t.Fatalf("status before sign-in = %+v", s)
	}
	if st, _, _ := r.row(p); st != "installed" {
		t.Fatalf("row before sign-in = %q", st)
	}
	before := len(r.notes.all())

	tid := r.login(p)
	if again := r.login(p); again != tid || r.terms.count() != 1 {
		t.Fatalf("a second login opened another terminal (%d opened)", r.terms.count())
	}
	if req := r.terms.opens[0]; req.Kind != terminal.KindLogin || !slices.Equal(req.Argv, []string{"/stub/stubagent", "login"}) {
		t.Fatalf("terminal request = kind %q argv %q", req.Kind, req.Argv)
	}
	r.signIn(p, "member@example.com")
	r.terms.exit(t, tid)

	// The fake clock does not move, so the event is within 5 seconds on it.
	eventually(t, "integration.updated", func() bool { return len(r.notes.all()) > before })
	if s := r.status(p); !s.SignedIn || str(s.Identity) != "member@example.com" {
		t.Fatalf("status after sign-in = %+v", s)
	}
	if err := r.auth.Close(); err != nil {
		t.Fatal(err)
	}
	sent := r.notes.all()[before:]
	if len(sent) != 1 || !strings.HasPrefix(sent[0], "integration.updated "+p.member) ||
		!strings.Contains(sent[0], "member@example.com") || !strings.Contains(sent[0], "connected") {
		t.Fatalf("events = %q, want one connected update to the member", sent)
	}
}

func TestF12_2_twoMembersGetDifferentFoldersAndIdentities(t *testing.T) {
	r := on(t)
	owner, a, b := r.member(rpc.RoleOwner), r.member(rpc.RoleMember), r.member(rpc.RoleAdmin)

	if env, err := r.auth.ConfigEnv(context.Background(), owner.member); err != nil || len(env) != 0 {
		t.Fatalf("owner addition = %q, %v; want nothing", env, err)
	}
	da, db := r.dirOf(a), r.dirOf(b)
	for _, tc := range []struct {
		p   principal
		dir string
	}{{a, da}, {b, db}} {
		if want := filepath.Join(r.data, "members", tc.p.member, homeName); tc.dir != want {
			t.Errorf("folder = %q, want %q", tc.dir, want)
		}
		info, err := os.Stat(tc.dir)
		if err != nil || !info.IsDir() {
			t.Fatalf("folder was not created: %v", err)
		}
		if perm := info.Mode().Perm(); os.PathSeparator == '/' && perm != 0o700 {
			t.Errorf("folder mode = %o, want 700", perm)
		}
		env, err := r.auth.MemberEnv(context.Background(), tc.p.member)
		n := 0
		for _, kv := range env {
			if strings.HasPrefix(kv, homeVar+"=") {
				n++
			}
		}
		if err != nil || n != 1 {
			t.Errorf("MemberEnv has the folder %d times (%v), want once", n, err)
		}
	}
	r.signIn(a, "a@example.com")
	r.signIn(b, "b@example.com")
	if ia, ib := str(r.status(a).Identity), str(r.status(b).Identity); ia != "a@example.com" || ib != "b@example.com" {
		t.Fatalf("identities = %q and %q", ia, ib)
	}
	if s := r.status(owner); s.SignedIn {
		t.Errorf("the owner shows a member's sign-in: %+v", s)
	}
}

func TestF12_2_aRoleThatCannotBeReadIsAnErrorNotTheOwnersFolder(t *testing.T) {
	r := on(t)
	unknown := r.gen.ULID()
	if env, err := r.auth.ConfigEnv(context.Background(), unknown); err == nil || env != nil {
		t.Errorf("ConfigEnv = %q, %v; want an error", env, err)
	}
	if env, err := r.auth.MemberEnv(context.Background(), unknown); err == nil || env != nil {
		t.Errorf("MemberEnv = %d entries, %v; want an error", len(env), err)
	}
}

func TestF12_3_noTokenReachesATableLogOrFile(t *testing.T) {
	r := on(t)
	secrets := testkit.NewSecrets()
	token := secrets.New(t, "stub token")
	r.adapter.with(func() { r.adapter.token = token })
	p := r.member(rpc.RoleMember)
	r.status(p)
	tid := r.login(p)
	r.signIn(p, "member@example.com")
	r.terms.exit(t, tid)
	eventually(t, "the check after the login", func() bool { return len(r.notes.all()) > 0 })
	r.row(p)
	if err := r.auth.Ready(context.Background(), p.member); err != nil {
		t.Fatalf("Ready: %v", err)
	}
	if err := r.auth.Close(); err != nil {
		t.Fatal(err)
	}

	own := r.dirOf2(p)
	if _, err := os.Stat(filepath.Join(own, "credentials")); err != nil {
		t.Fatalf("the stub wrote no token, so nothing is checked: %v", err)
	}
	err := filepath.WalkDir(r.data, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && path == own:
			return filepath.SkipDir // the stub's own folder
		case d.IsDir():
			return nil
		}
		b, err := os.ReadFile(path)
		secrets.AssertAbsent(t, "a file of the data directory", b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	tables, err := r.db.Query(`SELECT name FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for tables.Next() {
		var name string
		if err := tables.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	tables.Close()
	for _, name := range names {
		rows, err := r.db.Query(`SELECT * FROM "` + name + `"`)
		if err != nil {
			t.Fatal(err)
		}
		cols, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			values, into := make([]sql.RawBytes, len(cols)), make([]any, len(cols))
			for i := range values {
				into[i] = &values[i]
			}
			if err := rows.Scan(into...); err != nil {
				t.Fatal(err)
			}
			for _, v := range values {
				secrets.AssertAbsent(t, "table "+name, v)
			}
		}
		rows.Close()
	}
	secrets.AssertAbsent(t, "log", r.logs.bytes())
	secrets.AssertAbsent(t, "events", []byte(strings.Join(r.notes.all(), "\n")))
	secrets.AssertAbsent(t, "answers", bytes.Join(r.answers, []byte("\n")))
}

// dirOf2 is the member's folder without a call into the service, for after Close.
func (r *rig) dirOf2(p principal) string {
	return filepath.Join(r.data, "members", p.member, homeName)
}

func TestF12_4_missingAndTooOldAreShownAndNotReady(t *testing.T) {
	for name, tc := range map[string]struct {
		err       error
		installed string
	}{
		"missing": {agent.ErrMissing, ""},
		"too old": {agent.ErrTooOld, "1.0.0"},
	} {
		t.Run(name, func(t *testing.T) {
			r := on(t)
			p := r.member(rpc.RoleMember)
			r.adapter.with(func() { r.adapter.detectErr, r.adapter.version = tc.err, "1.0.0" })

			s := r.status(p) // not an RPC error
			if str(s.Installed) != tc.installed || (tc.installed == "") != (s.Installed == nil) || s.SignedIn || s.Required != required {
				t.Errorf("status = %+v", s)
			}
			var rpcErr *rpc.Error
			if err := r.auth.Ready(context.Background(), p.member); !errors.As(err, &rpcErr) || rpcErr.DataCode != "agent_missing" {
				t.Errorf("Ready = %v, want agent_missing", err)
			}
			if _, code := r.call(p, "agent.auth.login.start", `{"agent":"stub-agent"}`); code != "agent_missing" || r.terms.count() != 0 {
				t.Errorf("login.start: code %q, %d terminals", code, r.terms.count())
			}
			if st, _, installed := r.row(p); st != "missing" || installed != tc.installed {
				t.Errorf("row = %q %q, want missing %q", st, installed, tc.installed)
			}
		})
	}
}

func TestF12_4_readyWhenSignedInAndNotBefore(t *testing.T) {
	r := on(t)
	p := r.member(rpc.RoleMember)
	var rpcErr *rpc.Error
	if err := r.auth.Ready(context.Background(), p.member); !errors.As(err, &rpcErr) || rpcErr.DataCode != "agent_not_signed_in" {
		t.Errorf("Ready = %v, want agent_not_signed_in", err)
	}
	r.signIn(p, "member@example.com")
	if err := r.auth.Ready(context.Background(), p.member); err != nil {
		t.Errorf("Ready = %v, want nil", err)
	}
	if _, code := r.call(p, "agent.auth.status", `{"agent":"other"}`); code != "agent_missing" {
		t.Errorf("an unknown agent: code %q, want agent_missing", code)
	}
}

func TestF12_5_closingTheLoginTerminalLeavesNotSignedIn(t *testing.T) {
	r := on(t)
	p := r.member(rpc.RoleMember)
	r.row(p)
	tid := r.login(p)
	before := r.adapter.checks()
	r.terms.exit(t, tid) // abandoned: nothing was written
	eventually(t, "the check after the close", func() bool { return r.adapter.checks() > before })
	if s := r.status(p); s.SignedIn || s.Identity != nil {
		t.Errorf("status = %+v, want not signed in", s)
	}
	if st, identity, _ := r.row(p); st != "installed" || identity != "" {
		t.Errorf("row = %q %q, want installed", st, identity)
	}
	if next := r.login(p); next == tid || r.terms.count() != 2 {
		t.Error("a login after the close did not open a new terminal")
	}
}

func (r *rig) sent() []notice {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.pushes)
}

func TestF12_expiryNoticeIsSentOncePerDate(t *testing.T) {
	r := on(t)
	p := r.member(rpc.RoleMember)
	r.signIn(p, "member@example.com")
	soon := start.Add(72 * time.Hour)
	r.adapter.with(func() { r.adapter.expires = soon })
	r.auth.StartExpiry() // at start
	eventually(t, "the first notice", func() bool { return len(r.sent()) == 1 })

	nextDay := func() {
		t.Helper()
		before := r.adapter.checks()
		r.clk.Advance(24 * time.Hour)
		eventually(t, "the daily check", func() bool { return r.adapter.checks() > before })
	}
	nextDay() // the same date
	later := start.Add(96 * time.Hour)
	r.adapter.with(func() { r.adapter.expires = later })
	nextDay() // a new date
	eventually(t, "the second notice", func() bool { return len(r.sent()) == 2 })
	if err := r.auth.Close(); err != nil {
		t.Fatal(err)
	}
	want := []notice{{p.member, soon}, {p.member, later}}
	if got := r.sent(); !slices.Equal(got, want) {
		t.Errorf("notices = %v, want %v", got, want)
	}
}

func TestF12_noExpiryNoticeEarlyWithoutADateOrSignedOut(t *testing.T) {
	for name, tc := range map[string]struct {
		signedIn bool
		expires  time.Time
	}{
		"five days away": {true, start.Add(120 * time.Hour)},
		"no date":        {true, time.Time{}},
		"signed out":     {false, start.Add(time.Hour)},
	} {
		t.Run(name, func(t *testing.T) {
			r := on(t)
			p := r.member(rpc.RoleMember)
			if tc.signedIn {
				r.signIn(p, "member@example.com")
			}
			r.adapter.with(func() { r.adapter.expires = tc.expires })
			r.auth.StartExpiry()
			eventually(t, "the check at start", func() bool { return r.adapter.checks() > 0 })
			// A second check shows that the first one ran to its end.
			before := r.adapter.checks()
			r.clk.Advance(24 * time.Hour)
			eventually(t, "the daily check", func() bool { return r.adapter.checks() > before })
			if err := r.auth.Close(); err != nil {
				t.Fatal(err)
			}
			if got := r.sent(); len(got) != 0 {
				t.Errorf("notices = %v, want none", got)
			}
		})
	}
}

// auditLog is a fake recorder.
type auditLog struct {
	mu      sync.Mutex
	entries []audit.Entry
}

func (a *auditLog) Record(_ context.Context, e audit.Entry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, e)
	return nil
}

func (a *auditLog) all() []audit.Entry {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.entries)
}

// secondDevice is another device of the same member.
type secondDevice struct{ principal }

func (d secondDevice) DeviceID() string { return "second-" + d.member }

// endLogin ends the login terminal and waits for checks status checks after it, then closes
// the service, which waits for what is left.
func (r *rig) endLogin(terminalID string, checks int) {
	r.t.Helper()
	before := r.adapter.checks()
	r.terms.exit(r.t, terminalID)
	eventually(r.t, "the checks after the login", func() bool { return r.adapter.checks() >= before+checks })
	// Close cancels a check in flight, so a check or an entry too many gets a moment first.
	time.Sleep(200 * time.Millisecond)
	if err := r.auth.Close(); err != nil {
		r.t.Fatal(err)
	}
	if got := r.adapter.checks() - before; got != checks {
		r.t.Errorf("%d status checks after the login, want %d", got, checks)
	}
}

func TestF28_1_aLoginThatEndsSignedOutGivesNoEntry(t *testing.T) {
	r := newRig(t, string(feature.Agent), string(feature.Audit))
	p := r.member(rpc.RoleMember)
	r.endLogin(r.login(p), 2) // the row's check and the one for the entry
	if got := r.audit.all(); len(got) != 0 {
		t.Errorf("entries = %+v, want none", got)
	}
}

func TestF28_1_withTheAuditSwitchOffALoginGivesNoEntry(t *testing.T) {
	r := on(t)
	p := r.member(rpc.RoleMember)
	tid := r.login(p)
	r.signIn(p, "member@example.com")
	r.endLogin(tid, 1) // the row's check only
	if got := r.audit.all(); len(got) != 0 {
		t.Errorf("entries = %+v, want none", got)
	}
}

func TestF28_1_twoStartsOfOneLoginGiveOneEntryWithTheOpeningDevice(t *testing.T) {
	r := newRig(t, string(feature.Agent), string(feature.Audit))
	p := r.member(rpc.RoleMember)
	tid := r.login(p)
	raw := r.router.Serve(context.Background(), secondDevice{p}, []byte(
		`{"jsonrpc":"2.0","id":1,"method":"agent.auth.login.start","params":{"agent":"stub-agent"}}`))
	if !bytes.Contains(raw, []byte(tid)) || r.terms.count() != 1 {
		t.Fatalf("the second device did not get the running terminal (%d opened)", r.terms.count())
	}
	if got := r.audit.all(); len(got) != 0 {
		t.Errorf("entries before anyone signed in = %+v", got)
	}
	r.signIn(p, "member@example.com")
	r.endLogin(tid, 2)
	want := []audit.Entry{{
		MemberID: p.member, DeviceID: p.DeviceID(), Action: "integration.connect", Target: rowID,
		Detail: map[string]string{"scope": "member"},
	}}
	if got := r.audit.all(); !reflect.DeepEqual(got, want) {
		t.Errorf("entries = %+v, want %+v", got, want)
	}
}

func TestF12_switchOffChangesNothing(t *testing.T) {
	r := newRig(t)
	p := r.member(rpc.RoleMember)
	for _, method := range []string{"agent.auth.status", "agent.auth.login.start"} {
		if _, code := r.call(p, method, `{"agent":"stub-agent"}`); code != "unavailable" {
			t.Errorf("%s: code %q, want unavailable", method, code)
		}
	}
	if env, err := r.auth.ConfigEnv(context.Background(), p.member); err != nil || env != nil {
		t.Errorf("ConfigEnv = %q, %v", env, err)
	}
	if _, applies, err := r.auth.Lookup(context.Background(), agentID, p.member); applies || err != nil {
		t.Errorf("Lookup applies = %t, %v", applies, err)
	}
	r.auth.StartExpiry()
	if r.clk.Pending() != 0 || len(r.terms.hooks) != 1 { // the one hook is the integration service's
		t.Errorf("%d timers and %d exit hooks with the switch off", r.clk.Pending(), len(r.terms.hooks))
	}
}
