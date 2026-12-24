package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/terminal"
)

// F-24 (slice S57): integration.install, integration.connect.start, the login-terminal exit
// hook and Service.Reload, through the real router and store with a fake terminal manager
// (the real manager and real PTYs are exercised by test/integration). Manifests are written
// at run time; tools are stubs on PATH (internal/testkit). Neutral names only.

// s57Doc is a manifest with a pty sign-in, a status command and a per-member env. extra is
// raw JSON members (with a trailing comma) put before "auth".
func s57Doc(id, name, extra string) string {
	return fmt.Sprintf(`{"schema":1,"id":%q,"name":%q,"category":"cloud",%s
 "auth":{"scope":["member"],
  "methods":[{"id":"interactive","type":"pty","command":["stubconnect","--flag"]}],
  "status":{"command":["stubstatus"],"ok_exit":0,"identity_regex":"account (\\S+)"},
  "logout":{"command":["stublogout"]}},
 "env":{"STUB_CONFIG_DIR":"${member_dir}/stub"}}`, id, name, extra)
}

// s57Install is the "install" member of a manifest with one entry, for goos.
func s57Install(goos string, argv ...string) string {
	b, err := json.Marshal(map[string]any{goos: map[string]any{"command": argv}})
	if err != nil {
		panic(err)
	}
	return `"install":` + string(b) + `,`
}

// s57OtherOS is an OS name that is not runtime.GOOS.
func s57OtherOS() string {
	for _, name := range []string{"linux", "darwin", "windows"} {
		if name != runtime.GOOS {
			return name
		}
	}
	return ""
}

type s57Open struct {
	Caller terminal.Caller
	Req    terminal.OpenRequest
	Info   terminal.Info
}

// s57Terms is the fake terminal manager: it records every Open and lets a test end a
// terminal, which runs the exit hooks the service registered.
type s57Terms struct {
	mu    sync.Mutex
	gen   *id.Generator
	opens []s57Open
	hooks []func(terminal.Info)
}

func (f *s57Terms) Open(_ context.Context, c terminal.Caller, req terminal.OpenRequest) (terminal.Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	info := terminal.Info{
		ID: f.gen.ULID(), Kind: req.Kind, Title: req.Title, State: terminal.StateRunning,
		MemberID: c.MemberID, ProjectID: req.ProjectID, Cwd: req.Cwd, Cols: req.Cols, Rows: req.Rows,
	}
	f.opens = append(f.opens, s57Open{Caller: c, Req: req, Info: info})
	return info, nil
}

func (f *s57Terms) OnExit(fn func(terminal.Info)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hooks = append(f.hooks, fn)
}

func (f *s57Terms) opened() []s57Open {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.opens)
}

// exit ends the terminal info as the manager does: every registered hook runs once.
func (f *s57Terms) exit(info terminal.Info) {
	f.mu.Lock()
	hooks := slices.Clone(f.hooks)
	f.mu.Unlock()
	info.State = terminal.StateExited
	for _, h := range hooks {
		h(info)
	}
}

type s57Log struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *s57Log) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *s57Log) lines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Split(strings.TrimSpace(l.b.String()), "\n")
}

func (l *s57Log) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.b.Reset()
}

func (l *s57Log) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type s57 struct {
	*s56
	emb   fstest.MapFS
	terms *s57Terms
	logs  *s57Log
	log   *slog.Logger
	ids   atomic.Int64
}

// newS57 builds the S56 rig (store, stubs on PATH, fake clock) and replaces its service by
// one with the S57 config: the embedded tree emb, the manifests already in
// <data>/integrations (local, id to document) and the fake terminal manager. opts change the
// config before the service is built.
func newS57(t *testing.T, local map[string]string, opts ...func(*integration.ServiceConfig)) *s57 {
	t.Helper()
	f := newS56(t)
	emb := fstest.MapFS{"embtool/integration.json": &fstest.MapFile{Data: []byte(s57Doc("embtool", "Embedded Tool", ""))}}
	s := &s57{s56: f, emb: emb, logs: &s57Log{}, terms: &s57Terms{gen: f.gen}}
	s.log = slog.New(slog.NewTextHandler(s.logs, nil))
	for id, doc := range local {
		s.writeLocal(id, doc)
	}
	initial := integration.Load(emb, f.data, s.log)
	f.router = rpc.NewRouter(nil)
	cfg := integration.ServiceConfig{
		Store: f.store, Manifests: func() []integration.Manifest { return initial }, Embedded: emb,
		DataDir: f.data, Notifier: f.notes, Clock: f.clk, Logger: s.log, Terminals: s.terms,
	}
	for _, o := range opts {
		o(&cfg)
	}
	f.svc = integration.NewService(cfg)
	f.svc.Register(f.router)
	return s
}

func (s *s57) localDir() string { return filepath.Join(s.data, "integrations") }

// writeLocal writes <data>/integrations/<id>/integration.json with owner-only modes.
func (s *s57) writeLocal(id, doc string) {
	s.t.Helper()
	dir := filepath.Join(s.localDir(), id)
	for _, d := range []string{s.localDir(), dir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			s.t.Fatalf("mkdir %s: %v", id, err)
		}
		if err := os.Chmod(d, 0o700); err != nil {
			s.t.Fatalf("chmod %s: %v", id, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, integration.FileName), []byte(doc), 0o600); err != nil {
		s.t.Fatalf("write manifest %s: %v", id, err)
	}
}

func (s *s57) removeLocal(id string) {
	s.t.Helper()
	if err := os.RemoveAll(filepath.Join(s.localDir(), id)); err != nil {
		s.t.Fatalf("remove manifest %s: %v", id, err)
	}
}

func (s *s57) reload() {
	s.t.Helper()
	if err := s.svc.Reload(context.Background()); err != nil {
		s.t.Fatalf("Reload: %v", err)
	}
}

// answer is a router call that is safe from several goroutines.
func (s *s57) answer(p *s56Principal, method, params string) s56Answer {
	msg := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`, s.ids.Add(1), method, params)
	raw := s.router.Serve(context.Background(), p, []byte(msg))
	var env struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
			Data    struct {
				Code string `json:"code"`
			} `json:"data"`
		} `json:"error"`
	}
	a := s56Answer{Raw: raw}
	if json.Unmarshal(raw, &env) == nil {
		a.Result = env.Result
		if env.Error != nil {
			a.Code = env.Error.Data.Code
			if a.Code == "" {
				a.Code = "error"
			}
		}
	}
	return a
}

// errMessage is the human message of an error answer.
func errMessage(raw []byte) string {
	var env struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &env)
	return env.Error.Message
}

// terminalID decodes an install or connect.start answer; fields is whether the answer has
// a "fields" member.
func s57Terminal(t *testing.T, a s56Answer) (tid string, fields bool) {
	t.Helper()
	if a.Code != "" {
		t.Fatalf("the call failed with %q: %s", a.Code, errMessage(a.Raw))
	}
	var res map[string]json.RawMessage
	if err := json.Unmarshal(a.Result, &res); err != nil {
		t.Fatalf("result is not an object: %v", err)
	}
	_, fields = res["fields"]
	if err := json.Unmarshal(res["terminal_id"], &tid); err != nil || tid == "" {
		t.Fatalf("result has no terminal_id: %s", a.Result)
	}
	return tid, fields
}

func (s *s57) rowsOf(p *s56Principal, id string) []s56Row {
	var out []s56Row
	for _, r := range s.list(p) {
		if r.ID == id {
			out = append(out, r)
		}
	}
	return out
}

func (s *s57) get(id string, scope integration.Scope, scopeID string) (integration.State, bool) {
	st, ok, err := s.store.Get(context.Background(), id, scope, scopeID)
	if err != nil {
		s.t.Errorf("store.Get: %v", err)
	}
	return st, ok
}

func (s *s57) seedRow(id string, scope integration.Scope, scopeID string, status integration.ConnStatus) {
	s.t.Helper()
	if err := s.store.Set(context.Background(), integration.State{
		IntegrationID: id, Scope: scope, ScopeID: scopeID, Status: status, Identity: "octocat",
	}); err != nil {
		s.t.Fatalf("seed %s: %v", id, err)
	}
}

// eventually polls cond for at most 10 s of real time; it never replaces an assertion.
func s57Eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// hostile is an install command whose arguments are full of shell metacharacters.
var s57Hostile = []string{"stubinstall", "--note", "$(touch /tmp/s57-pwned); echo hi | cat > /tmp/s57-x", "a'b\"c`d`", "--", "&& rm -rf ~ ;"}

// F-24 AC1: install opens a login terminal that runs the manifest's install command for
// this OS exactly as the argv of the manifest: no shell, nothing interpreted.
func TestF24_A1_installOpensLoginTerminalRunningInstallArgvNeverAShell(t *testing.T) {
	f := newS57(t, map[string]string{"hostile": s57Doc("hostile", "Hostile", s57Install(runtime.GOOS, s57Hostile...))})
	p := f.principal(rpc.RoleMember)

	a := f.call(p, "integration.install", `{"id":"hostile"}`)
	tid, fields := s57Terminal(t, a)
	if fields {
		t.Fatalf("install answered with fields: %s", a.Result)
	}
	opens := f.terms.opened()
	if len(opens) != 1 {
		t.Fatalf("%d terminals opened, want 1", len(opens))
	}
	o := opens[0]
	if o.Info.ID != tid {
		t.Fatalf("answer terminal_id %q is not the opened terminal %q", tid, o.Info.ID)
	}
	if o.Req.Kind != terminal.KindLogin {
		t.Fatalf("install terminal kind %q, want login", o.Req.Kind)
	}
	if !slices.Equal(o.Req.Argv, s57Hostile) {
		t.Fatalf("install argv = %q, want the manifest argv verbatim %q (never through a shell)", o.Req.Argv, s57Hostile)
	}
	if o.Req.Shell != "" || o.Req.ProjectID != "" {
		t.Fatalf("a login terminal takes no shell id and no project: %+v", o.Req)
	}
	if o.Req.Cols < 1 || o.Req.Rows < 1 {
		t.Fatalf("size %dx%d: the terminal manager refuses a request without a size", o.Req.Cols, o.Req.Rows)
	}
	if o.Caller.MemberID != p.member || o.Caller.Role != rpc.RoleMember {
		t.Fatalf("terminal opened for %+v, want the calling member %s with role member", o.Caller, p.member)
	}
	want := filepath.Join(f.data, "members", p.member)
	if o.Req.Cwd != want {
		t.Fatalf("install cwd = %q, want the member home %q", o.Req.Cwd, want)
	}
	if st, err := os.Stat(want); err != nil || !st.IsDir() {
		t.Fatalf("the member home was not created: %v", err)
	}
}

// F-24 AC1: an OS with no install entry, and a manifest with no install at all, answer
// failed_precondition with a message, and open nothing.
func TestF24_A1_installWithNoEntryForThisOSIsFailedPrecondition(t *testing.T) {
	f := newS57(t, map[string]string{
		"otheros":   s57Doc("otheros", "Other OS", s57Install(s57OtherOS(), "stubinstall")),
		"noinstall": s57Doc("noinstall", "No Install", ""),
	})
	p := f.principal(rpc.RoleMember)
	for _, id := range []string{"otheros", "noinstall"} {
		a := f.call(p, "integration.install", fmt.Sprintf(`{"id":%q}`, id))
		if a.Code != "failed_precondition" {
			t.Fatalf("install of %s: code %q, want failed_precondition", id, a.Code)
		}
		if strings.TrimSpace(errMessage(a.Raw)) == "" {
			t.Fatalf("install of %s: the error has no message", id)
		}
	}
	if n := len(f.terms.opened()); n != 0 {
		t.Fatalf("%d terminals opened for an install that cannot run", n)
	}
}

func TestF24_A1_installAndConnectUnknownIntegrationOrMethodOpenNothing(t *testing.T) {
	f := newS57(t, map[string]string{"tool": s57Doc("tool", "Tool", s57Install(runtime.GOOS, "stubinstall"))})
	p := f.principal(rpc.RoleMember)
	if a := f.call(p, "integration.install", `{"id":"nosuch"}`); a.Code != "not_found" {
		t.Fatalf("install of an unknown id: code %q, want not_found", a.Code)
	}
	if a := f.call(p, "integration.connect.start", `{"id":"nosuch","method":"interactive"}`); a.Code == "" {
		t.Fatalf("connect.start of an unknown id succeeded: %s", a.Result)
	}
	if a := f.call(p, "integration.connect.start", `{"id":"tool","method":"nosuch"}`); a.Code == "" {
		t.Fatalf("connect.start of an unknown method succeeded: %s", a.Result)
	}
	if n := len(f.terms.opened()); n != 0 {
		t.Fatalf("%d terminals opened by failing calls", n)
	}
	// The same calls work for the right ids, so the errors above are not a missing method.
	s57Terminal(t, f.call(p, "integration.install", `{"id":"tool"}`))
	s57Terminal(t, f.call(p, "integration.connect.start", `{"id":"tool","method":"interactive"}`))
}

// F-24 AC1 and AC3, role table: a member may install and connect, a viewer may not.
func TestF24_A3_viewerCannotInstallOrConnect(t *testing.T) {
	f := newS57(t, map[string]string{"tool": s57Doc("tool", "Tool", s57Install(runtime.GOOS, "stubinstall"))})
	member, viewer := f.principal(rpc.RoleMember), f.principal(rpc.RoleViewer)
	s57Terminal(t, f.call(member, "integration.install", `{"id":"tool"}`))
	s57Terminal(t, f.call(member, "integration.connect.start", `{"id":"tool","method":"interactive"}`))
	before := len(f.terms.opened())
	for _, c := range [][2]string{
		{"integration.install", `{"id":"tool"}`},
		{"integration.connect.start", `{"id":"tool","method":"interactive"}`},
	} {
		if a := f.call(viewer, c[0], c[1]); a.Code != "permission_denied" {
			t.Fatalf("viewer %s: code %q, want permission_denied", c[0], a.Code)
		}
	}
	if n := len(f.terms.opened()); n != before {
		t.Fatalf("a viewer opened %d terminals", n-before)
	}
}

// F-24 AC3: a pty method opens a login terminal that runs the method's command as argv,
// in the calling member's own home; the answer holds terminal_id and no fields.
func TestF24_A3_connectStartPtyOpensLoginTerminalInCallersMemberHome(t *testing.T) {
	f := newS57(t, map[string]string{"tool": s57Doc("tool", "Tool", "")})
	a, b := f.principal(rpc.RoleMember), f.principal(rpc.RoleMember)
	var dirs []string
	for _, p := range []*s56Principal{a, b} {
		ans := f.call(p, "integration.connect.start", `{"id":"tool","method":"interactive"}`)
		tid, fields := s57Terminal(t, ans)
		if fields {
			t.Fatalf("a pty method answered with fields: %s", ans.Result)
		}
		opens := f.terms.opened()
		o := opens[len(opens)-1]
		if o.Info.ID != tid || o.Req.Kind != terminal.KindLogin {
			t.Fatalf("connect.start opened %q kind %q, want terminal %q of kind login", o.Info.ID, o.Req.Kind, tid)
		}
		if !slices.Equal(o.Req.Argv, []string{"stubconnect", "--flag"}) {
			t.Fatalf("login argv = %q, want the method command as argv", o.Req.Argv)
		}
		if o.Caller.MemberID != p.member {
			t.Fatalf("terminal opened for member %q, want %q", o.Caller.MemberID, p.member)
		}
		want := filepath.Join(f.data, "members", p.member)
		if o.Req.Cwd != want {
			t.Fatalf("login cwd = %q, want %q", o.Req.Cwd, want)
		}
		if st, err := os.Stat(want); err != nil || !st.IsDir() {
			t.Fatalf("member home %q not created: %v", want, err)
		}
		dirs = append(dirs, o.Req.Cwd)
	}
	if dirs[0] == dirs[1] {
		t.Fatalf("two members share the login directory %q", dirs[0])
	}
}

// F-24 AC3: a secret method answers failed_precondition until M5; nothing is opened and no
// field list is returned.
func TestF24_A3_connectStartSecretMethodIsFailedPreconditionUntilM5(t *testing.T) {
	doc := `{"schema":1,"id":"secrettool","name":"Secret Tool","category":"cloud",
 "auth":{"scope":["member"],"methods":[
  {"id":"token","type":"secret","fields":[{"key":"STUB_TOKEN","label":"API token","secret":true}]}],
  "status":{"command":["stubstatus"],"ok_exit":0}}}`
	f := newS57(t, map[string]string{"secrettool": doc})
	p := f.principal(rpc.RoleMember)
	a := f.call(p, "integration.connect.start", `{"id":"secrettool","method":"token"}`)
	if a.Code != "failed_precondition" {
		t.Fatalf("connect.start of a secret method: code %q (%s), want failed_precondition", a.Code, a.Result)
	}
	if n := len(f.terms.opened()); n != 0 {
		t.Fatalf("%d terminals opened for a secret method", n)
	}
}

// F-24 AC5 (connect.start half): a row in the error state may start a new sign-in.
func TestF24_A5_connectStartAllowedFromErrorRow(t *testing.T) {
	f := newS57(t, map[string]string{"tool": s57Doc("tool", "Tool", "")})
	p := f.principal(rpc.RoleMember)
	f.seedRow("tool", integration.ScopeMember, p.member, integration.StatusError)
	s57Terminal(t, f.call(p, "integration.connect.start", `{"id":"tool","method":"interactive"}`))
	if n := len(f.terms.opened()); n != 1 {
		t.Fatalf("%d terminals opened from the error state, want 1", n)
	}
}

// F-24 AC3: when the login terminal exits the row is checked again and turns connected,
// and integration.updated goes to that member. A terminal the service did not open changes
// nothing.
func TestF24_A3_loginTerminalExitRefreshesRowToConnected(t *testing.T) {
	f := newS57(t, map[string]string{"tool": s57Doc("tool", "Tool", "")})
	p := f.principal(rpc.RoleMember)
	f.statusFail() // not signed in yet
	if rows := f.rowsOf(p, "tool"); len(rows) != 1 || rows[0].Status != "installed" {
		t.Fatalf("rows before sign-in = %+v, want one installed row", rows)
	}
	tid, _ := s57Terminal(t, f.call(p, "integration.connect.start", `{"id":"tool","method":"interactive"}`))
	var login terminal.Info
	for _, o := range f.terms.opened() {
		if o.Info.ID == tid {
			login = o.Info
		}
	}
	f.statusOK() // the tool signed in while the terminal ran
	callsBefore := f.calls("stubstatus")

	f.terms.exit(terminal.Info{ID: f.gen.ULID(), Kind: terminal.KindLogin, MemberID: p.member}) // not ours
	f.terms.exit(login)

	s57Eventually(t, "the row to turn connected after the login terminal exited", func() bool {
		st, ok := f.get("tool", integration.ScopeMember, p.member)
		return ok && st.Status == integration.StatusConnected && st.Identity == "octocat"
	})
	if got := f.calls("stubstatus") - callsBefore; got != 1 {
		t.Fatalf("the status command ran %d times for one login exit, want 1 (an unrelated terminal must change nothing)", got)
	}
	var seen bool
	for _, n := range f.notes.updated() {
		if n.Params["id"] == "tool" && n.Params["status"] == "connected" &&
			n.To.Kind == rpc.AudienceMember && n.To.MemberID == p.member {
			seen = true
		}
	}
	if !seen {
		t.Fatal("no integration.updated (connected) was sent to the member after the login exit")
	}
}

// F-24 AC3: when the tool is still not signed in at exit the row stays as it was.
func TestF24_A3_loginTerminalExitWithoutSignInKeepsRow(t *testing.T) {
	f := newS57(t, map[string]string{"tool": s57Doc("tool", "Tool", "")})
	p := f.principal(rpc.RoleMember)
	f.statusFail()
	f.rowsOf(p, "tool")
	tid, _ := s57Terminal(t, f.call(p, "integration.connect.start", `{"id":"tool","method":"interactive"}`))
	login := f.terms.opened()[0].Info
	if login.ID != tid {
		t.Fatalf("opened %q, answered %q", login.ID, tid)
	}
	before := f.calls("stubstatus")
	f.terms.exit(login)
	s57Eventually(t, "the status check after the login exit", func() bool { return f.calls("stubstatus") > before })
	if st, ok := f.get("tool", integration.ScopeMember, p.member); !ok || st.Status != integration.StatusInstalled {
		t.Fatalf("row after an unsuccessful login = %+v (found %v), want it to stay installed", st, ok)
	}
	for _, n := range f.notes.updated() {
		if n.Params["status"] == "connected" {
			t.Fatal("integration.updated said connected although the tool is not signed in")
		}
	}
}

// s57Audit is a fake recorder; fail is what Record returns.
type s57Audit struct {
	mu      sync.Mutex
	entries []audit.Entry
	fail    error
}

func (a *s57Audit) Record(_ context.Context, e audit.Entry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, e)
	return a.fail
}

func (a *s57Audit) all() []audit.Entry {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.entries)
}

// s57Ended runs method on the integration "tool" as a new member, ends the terminal it
// opened, and returns once everything that follows the end is done.
func s57Ended(t *testing.T, rec *s57Audit, switches []string, method, params string, signedIn bool) (*s57, *s56Principal) {
	t.Helper()
	f := newS57(t, map[string]string{"tool": s57Doc("tool", "Tool", s57Install(runtime.GOOS, "stubinstall"))},
		func(c *integration.ServiceConfig) { c.Features, c.Audit = feature.New(switches, nil), rec })
	p := f.principal(rpc.RoleMember)
	if !signedIn {
		f.statusFail()
	}
	s57Terminal(t, f.call(p, method, params))
	if got := rec.all(); len(got) != 0 {
		t.Fatalf("entries before the terminal ended: %+v", got)
	}
	f.clk.Advance(time.Second)
	checked := f.clk.Now().UnixMilli()
	f.terms.exit(f.terms.opened()[0].Info)
	s57Eventually(t, "the status check after the terminal ended", func() bool {
		st, ok := f.get("tool", integration.ScopeMember, p.member)
		return ok && st.CheckedAt.UnixMilli() == checked
	})
	// The row is stored, and Close waits for what comes after it. It also cancels, so the
	// call that stored the row gets a moment to return.
	time.Sleep(200 * time.Millisecond)
	if err := f.svc.Close(); err != nil {
		t.Fatal(err)
	}
	return f, p
}

const (
	s57Connect       = "integration.connect.start"
	s57ConnectParams = `{"id":"tool","method":"interactive"}`
)

// F-28: a sign-in terminal that ends signed in is one entry, with the device that opened it.
func TestF28_1_aSignInTerminalThatEndsSignedInGivesOneEntry(t *testing.T) {
	rec := &s57Audit{}
	_, p := s57Ended(t, rec, []string{string(feature.Audit)}, s57Connect, s57ConnectParams, true)
	want := []audit.Entry{{
		MemberID: p.member, DeviceID: p.device, Action: "integration.connect", Target: "tool",
		Detail: map[string]string{"scope": "member"},
	}}
	if got := rec.all(); !reflect.DeepEqual(got, want) {
		t.Errorf("entries = %+v, want %+v", got, want)
	}
}

func TestF28_1_noSignInOrNoAuditSwitchGivesNoEntry(t *testing.T) {
	on := []string{string(feature.Audit)}
	for _, c := range []struct {
		name, method, params string
		switches             []string
		signedIn             bool
	}{
		{"ends signed out", s57Connect, s57ConnectParams, on, false},
		{"install terminal", "integration.install", `{"id":"tool"}`, on, true},
		{"switch off", s57Connect, s57ConnectParams, nil, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := &s57Audit{}
			s57Ended(t, rec, c.switches, c.method, c.params, c.signedIn)
			if got := rec.all(); len(got) != 0 {
				t.Errorf("entries = %+v, want none", got)
			}
		})
	}
}

// The sign-in has happened: a recorder that fails is only logged.
func TestF28_1_aSignInThatCannotBeRecordedIsLogged(t *testing.T) {
	rec := &s57Audit{fail: errors.New("disk full")}
	f, p := s57Ended(t, rec, []string{string(feature.Audit)}, s57Connect, s57ConnectParams, true)
	if st, ok := f.get("tool", integration.ScopeMember, p.member); !ok || st.Status != integration.StatusConnected {
		t.Errorf("row = %+v (found %v), want connected", st, ok)
	}
	if got := f.logs.String(); !strings.Contains(got, "not written to the audit log") || !strings.Contains(got, "disk full") {
		t.Errorf("the failure was not logged:\n%s", got)
	}
}

func rowIDs(rows []s56Row) []string {
	var ids []string
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	return ids
}

// F-24 AC1: a manifest folder added after start appears in integration.list after Reload
// with its name, and the embedded one is still there.
func TestF24_A1_reloadAddsNewFolderManifestToList(t *testing.T) {
	f := newS57(t, nil)
	p := f.principal(rpc.RoleMember)
	if ids := rowIDs(f.list(p)); !slices.Equal(ids, []string{"embtool"}) {
		t.Fatalf("rows before reload = %v, want [embtool]", ids)
	}
	f.writeLocal("newtool", s57Doc("newtool", "New Tool", s57Install(runtime.GOOS, "stubinstall")))
	f.reload()
	rows := f.list(p)
	if ids := rowIDs(rows); !slices.Equal(ids, []string{"embtool", "newtool"}) {
		t.Fatalf("rows after reload = %v, want [embtool newtool]", ids)
	}
	for _, r := range rows {
		if r.ID == "newtool" && (r.Name != "New Tool" || r.Scope != "member") {
			t.Fatalf("new row = %+v", r)
		}
	}
	// The new manifest is usable at once: install and connect need no restart.
	s57Terminal(t, f.call(p, "integration.install", `{"id":"newtool"}`))
	s57Terminal(t, f.call(p, "integration.connect.start", `{"id":"newtool","method":"interactive"}`))
}

// F-24 edge: a manifest that disappeared loses its state rows (member and server scope);
// rows of the manifests that stay are untouched; terminals already open are not touched.
func TestF24_A1_reloadDropsStateRowsOfRemovedManifests(t *testing.T) {
	f := newS57(t, map[string]string{"gone": s57Doc("gone", "Gone", "")})
	p := f.principal(rpc.RoleMember)
	f.seedRow("gone", integration.ScopeMember, p.member, integration.StatusConnected)
	f.seedRow("gone", integration.ScopeServer, f.serverID, integration.StatusConnected)
	f.seedRow("embtool", integration.ScopeMember, p.member, integration.StatusConnected)
	f.call(p, "integration.connect.start", `{"id":"gone","method":"interactive"}`)
	open := f.terms.opened()

	f.removeLocal("gone")
	f.reload()

	if _, ok := f.get("gone", integration.ScopeMember, p.member); ok {
		t.Fatal("the member row of a removed manifest survived the reload")
	}
	if _, ok := f.get("gone", integration.ScopeServer, f.serverID); ok {
		t.Fatal("the server row of a removed manifest survived the reload")
	}
	if _, ok := f.get("embtool", integration.ScopeMember, p.member); !ok {
		t.Fatal("the reload dropped the row of a manifest that is still loaded")
	}
	if ids := rowIDs(f.list(p)); slices.Contains(ids, "gone") {
		t.Fatalf("list still shows the removed manifest: %v", ids)
	}
	if a := f.call(p, "integration.connect.start", `{"id":"gone","method":"interactive"}`); a.Code == "" {
		t.Fatal("connect.start of a removed manifest succeeded")
	}
	if got := f.terms.opened(); len(got) != len(open) {
		t.Fatalf("terminals opened: %d before, %d after the reload", len(open), len(got))
	}
}

// F-24 AC1: the rows of a changed manifest are re-checked by the reload, without a list call.
func TestF24_A1_reloadRefreshesRowsOfChangedManifest(t *testing.T) {
	f := newS57(t, map[string]string{"chg": s57Doc("chg", "Changed v1", "")})
	p := f.principal(rpc.RoleMember)
	if rows := f.rowsOf(p, "chg"); len(rows) != 1 || rows[0].Status != "connected" {
		t.Fatalf("rows before the change = %+v, want one connected row", rows)
	}
	f.statusFail() // the tool breaks; the cached row (60 s, fake clock) still says connected
	f.writeLocal("chg", s57Doc("chg", "Changed v2", ""))
	f.reload()
	s57Eventually(t, "the changed manifest's row to be re-checked", func() bool {
		st, ok := f.get("chg", integration.ScopeMember, p.member)
		return ok && st.Status == integration.StatusError
	})
}

// F-24 AC4 and the reload path: one log line per skipped invalid manifest, naming the file,
// never a field value; valid siblings load.
func TestF24_A1_reloadLogsOneLinePerSkippedInvalidManifest(t *testing.T) {
	bad := `{"schema":1,"id":"badtool","name":"Bad","category":"cloud","bogus":"value-must-not-be-logged"}`
	bad2 := `{"schema":1,"name":"No Id","category":"cloud"}`
	f := newS57(t, map[string]string{"badtool": bad, "noid": bad2, "goodtool": s57Doc("goodtool", "Good", "")})
	p := f.principal(rpc.RoleMember)
	f.logs.reset()
	f.reload()
	var bads, noids int
	for _, l := range f.logs.lines() {
		if strings.Contains(l, "badtool") {
			bads++
		}
		if strings.Contains(l, "noid") {
			noids++
		}
	}
	if bads != 1 || noids != 1 {
		t.Fatalf("log lines for the invalid manifests: badtool %d, noid %d, want one each:\n%s", bads, noids, f.logs.String())
	}
	if strings.Contains(f.logs.String(), "value-must-not-be-logged") {
		t.Fatal("the log holds a manifest field value")
	}
	if ids := rowIDs(f.list(p)); !slices.Equal(ids, []string{"embtool", "goodtool"}) {
		t.Fatalf("rows = %v, want the valid manifests only", ids)
	}
}

// F-24 AC1 under -race: integration.list answers while the manifest list is swapped; every
// answer is a whole list (sorted, no duplicates, the embedded manifest always present).
func TestF24_A1_reloadIsAtomicWhileListRuns(t *testing.T) {
	f := newS57(t, map[string]string{"steady": s57Doc("steady", "Steady", "")})
	p := f.principal(rpc.RoleMember)
	f.list(p) // warm the cached rows (fake clock: they stay fresh)

	var wg sync.WaitGroup
	done := make(chan struct{})
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				a := f.answer(p, "integration.list", `{}`)
				var res struct {
					Integrations []s56Row `json:"integrations"`
				}
				if a.Code != "" || json.Unmarshal(a.Result, &res) != nil {
					t.Errorf("integration.list failed during a reload: %q", a.Code)
					return
				}
				ids := rowIDs(res.Integrations)
				if !slices.IsSorted(ids) || len(slices.Compact(slices.Clone(ids))) != len(ids) ||
					!slices.Contains(ids, "embtool") || !slices.Contains(ids, "steady") {
					t.Errorf("torn list during a reload: %v", ids)
					return
				}
			}
		})
	}
	var rw sync.WaitGroup
	for range 2 {
		rw.Go(func() {
			for range 30 {
				if err := f.svc.Reload(context.Background()); err != nil {
					t.Errorf("Reload: %v", err)
					return
				}
			}
		})
	}
	for i := range 30 { // the manifest list really changes between swaps
		if i%2 == 0 {
			f.writeLocal("flip", s57Doc("flip", "Flip", ""))
		} else {
			f.removeLocal("flip")
		}
	}
	rw.Wait()
	close(done)
	wg.Wait()
}
