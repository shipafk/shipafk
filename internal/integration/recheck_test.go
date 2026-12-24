package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/secret"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/vault"
)

// F-24: integration.check, the background checks and shared connections. These tests are in
// the package itself because they use markShared and sharedBy. The tools are stubs on PATH.

const (
	rcTool    = "stubint"
	rcAgent   = "agenttool"
	rcExpired = "token expired: please sign in again"
	rcOffline = "dial tcp: lookup api.example.com: no such host"
)

var rcStart = time.UnixMilli(1765000000000).UTC()

type rcNotes struct {
	mu       sync.Mutex
	statuses []string
	to       []rpc.Audience
}

func (n *rcNotes) Notify(_ context.Context, event string, params any, to rpc.Audience) {
	p, ok := params.(updated)
	if event != "integration.updated" || !ok {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.statuses = append(n.statuses, p.Status)
	n.to = append(n.to, to)
}

func (n *rcNotes) seen() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.statuses)
}

type rcTerms struct {
	mu    sync.Mutex
	hooks []func(terminal.Info)
}

func (*rcTerms) Open(context.Context, terminal.Caller, terminal.OpenRequest) (terminal.Info, error) {
	return terminal.Info{}, terminal.ErrPermissionDenied
}

func (t *rcTerms) OnExit(fn func(terminal.Info)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.hooks = append(t.hooks, fn)
}

func (t *rcTerms) exit(member string, kind terminal.Kind, code *int) {
	t.mu.Lock()
	hooks := slices.Clone(t.hooks)
	t.mu.Unlock()
	for _, h := range hooks {
		h(terminal.Info{Kind: kind, MemberID: member, State: terminal.StateExited, ExitCode: code})
	}
}

// rcAgents answers for the rows of the adapter manifest, so that a check runs no process.
// With gate set, every answer waits until the gate is closed.
type rcAgents struct {
	mu            sync.Mutex
	calls         map[string]int
	running, most int
	gate          chan struct{}
}

func (a *rcAgents) lookup(ctx context.Context, _, member string) (AgentMember, bool, error) {
	a.mu.Lock()
	a.calls[member]++
	a.running++
	a.most = max(a.most, a.running)
	gate := a.gate
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.running--
		a.mu.Unlock()
	}()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return AgentMember{}, false, ctx.Err()
		}
	}
	return AgentMember{SignedIn: true}, true, nil
}

func (a *rcAgents) counts() map[string]int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return maps.Clone(a.calls)
}

type rcProofs struct{}

func (rcProofs) CheckProof(context.Context, *rpc.Request) error { return nil }

type rcCaller struct {
	member string
	role   rpc.Role
}

func (rcCaller) Pairing() bool                { return false }
func (c rcCaller) Role() rpc.Role             { return c.role }
func (rcCaller) Revoked() bool                { return false }
func (c rcCaller) MemberID() string           { return c.member }
func (c rcCaller) DeviceID() string           { return c.member }
func (rcCaller) HasProjectAccess(string) bool { return false }

type rcRig struct {
	t             *testing.T
	clk           *clock.Fake
	gen           *id.Generator
	svc           *Service
	router        *rpc.Router
	notes         *rcNotes
	terms         *rcTerms
	agents        *rcAgents
	dir           string
	serverID      string
	admin, member rcCaller
}

// rcNew builds a service with the connect switch on unless off is set.
func rcNew(t *testing.T, off ...bool) *rcRig {
	t.Helper()
	clk := clock.NewFake(rcStart)
	data := t.TempDir()
	db, err := store.Open(filepath.Join(data, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	f := &rcRig{
		t: t, clk: clk, gen: id.NewGenerator(clk.Now), router: rpc.NewRouter(nil), notes: &rcNotes{},
		terms: &rcTerms{}, agents: &rcAgents{calls: map[string]int{}}, dir: t.TempDir(),
	}
	f.serverID = f.gen.ULID()
	if _, err := db.Exec(`INSERT OR REPLACE INTO meta(key, value) VALUES ('server_id', ?)`, f.serverID); err != nil {
		t.Fatalf("seed server id: %v", err)
	}
	f.admin = rcCaller{member: f.gen.ULID(), role: rpc.RoleAdmin}
	f.member = rcCaller{member: f.gen.ULID(), role: rpc.RoleMember}
	for _, m := range [][3]string{{f.admin.member, "Asha", "admin"}, {f.member.member, "Ravi", "member"}} {
		if _, err := db.Exec(`INSERT INTO members(id, display_name, role, created_at) VALUES (?, ?, ?, ?)`,
			m[0], m[1], m[2], rcStart.UnixMilli()); err != nil {
			t.Fatalf("seed member: %v", err)
		}
	}

	f.status(testkit.StubSpec{Stdout: "Logged in to example account octocat\n"})
	testkit.StubTool(t, f.dir, "stublogout", testkit.StubSpec{})
	testkit.UsePath(t, f.dir)

	secrets, err := secret.New(secret.NewFileProvider(filepath.Join(data, "master.key")))
	if err != nil {
		t.Fatalf("secret.New: %v", err)
	}
	keys, err := vault.New(db, secrets, clk, f.gen)
	if err != nil {
		t.Fatalf("vault.New: %v", err)
	}
	parse := func(doc string) Manifest {
		m, err := Parse([]byte(doc))
		if err != nil {
			t.Fatalf("fixture manifest: %v", err)
		}
		return *m
	}
	manifests := []Manifest{
		parse(`{"schema":1,"id":"stubint","name":"Stub Integration","category":"cloud",
 "auth":{"scope":["member","server"],
  "methods":[{"id":"token","type":"secret","fields":[{"key":"STUB_TOKEN","label":"API token","secret":true}]}],
  "status":{"command":["stubstatus"],"ok_exit":0,"identity_regex":"account (\\S+)"},
  "logout":{"command":["stublogout"]}}}`),
		parse(`{"schema":1,"id":"sharedonly","name":"Shared Only","category":"cloud",
 "auth":{"scope":["server"],"status":{"command":["stubstatus"],"ok_exit":0}}}`),
		{ID: rcAgent, Name: "Agent Tool", Category: "agent", Adapter: "stubadapter", Auth: Auth{Scope: []string{"member"}}},
	}
	features := feature.New([]string{string(feature.Connect)}, nil)
	if len(off) > 0 && off[0] {
		features = feature.New(nil, nil)
	}
	f.svc = NewService(ServiceConfig{
		Store: NewStore(db, clk), Manifests: func() []Manifest { return manifests }, DataDir: data,
		Notifier: f.notes, Clock: clk, Terminals: f.terms, Agent: f.agents.lookup,
		Vault: keys, Features: features, Audit: audit.New(db, clk),
	})
	t.Cleanup(func() { f.svc.Close() })
	f.router.SetProofChecker(rcProofs{})
	f.svc.Register(f.router)
	return f
}

func (f *rcRig) status(spec testkit.StubSpec) { testkit.StubTool(f.t, f.dir, "stubstatus", spec) }

func (f *rcRig) fail(message string) { f.status(testkit.StubSpec{Stderr: message + "\n", Exit: 1}) }

// call returns the result, the error code and the whole answer.
func (f *rcRig) call(c rcCaller, method, params string) (result, code, raw string) {
	f.t.Helper()
	proof := `{"nonce":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=","sig":"MEQCIBERERERERERERERERERERERERERERERERERERERERERAiAiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIg=="}`
	msg := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params)
	if method == "integration.connect.submit" {
		msg = strings.TrimSuffix(msg, "}") + `,"proof":` + proof + `}`
	}
	out := f.router.Serve(context.Background(), c, []byte(msg))
	var env struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Data struct {
				Code string `json:"code"`
			} `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal(out, &env); err != nil {
		f.t.Fatalf("%s: the answer is not JSON: %v", method, err)
	}
	if env.Error != nil {
		code = env.Error.Data.Code
	}
	return string(env.Result), code, string(out)
}

func (f *rcRig) checkStatus(c rcCaller, scope Scope) string {
	f.t.Helper()
	res, code, _ := f.call(c, "integration.check", fmt.Sprintf(`{"id":%q,"scope":%q}`, rcTool, scope))
	if code != "" {
		f.t.Fatalf("integration.check failed with %q", code)
	}
	var out struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(res), &out); err != nil {
		f.t.Fatalf("integration.check result: %v", err)
	}
	return out.Status
}

func (f *rcRig) seed(integrationID string, scope Scope, scopeID string, status ConnStatus) {
	f.t.Helper()
	if err := f.svc.cfg.Store.Set(context.Background(), State{
		IntegrationID: integrationID, Scope: scope, ScopeID: scopeID, Status: status,
	}); err != nil {
		f.t.Fatalf("seed: %v", err)
	}
}

func (f *rcRig) row(scope Scope, scopeID string) (State, bool) {
	f.t.Helper()
	st, ok, err := f.svc.cfg.Store.Get(context.Background(), rcTool, scope, scopeID)
	if err != nil {
		f.t.Fatalf("store.Get: %v", err)
	}
	return st, ok
}

func (f *rcRig) message(scope Scope, scopeID string) string {
	f.t.Helper()
	st, _ := f.row(scope, scopeID)
	_, message := splitNotice(st.Detail)
	return message
}

func (f *rcRig) mark(member string) {
	f.t.Helper()
	unlock := f.svc.lock(rcTool, ScopeServer, f.serverID)
	defer unlock()
	if err := f.svc.markShared(context.Background(), rcTool, member); err != nil {
		f.t.Fatalf("markShared: %v", err)
	}
}

// sharer is sharedBy of the stored row, "" for nil.
func (f *rcRig) sharer(scope Scope, scopeID string) string {
	f.t.Helper()
	st, ok := f.row(scope, scopeID)
	if !ok {
		f.t.Fatal("there is no row")
	}
	name, err := f.svc.sharedBy(context.Background(), st)
	if err != nil {
		f.t.Fatalf("sharedBy: %v", err)
	}
	if name == nil {
		return ""
	}
	return *name
}

// listedSharer returns shared_by of the shared row in the caller's list, "" when absent.
func (f *rcRig) listedSharer(c rcCaller) string {
	f.t.Helper()
	res, code, _ := f.call(c, "integration.list", `{}`)
	if code != "" {
		f.t.Fatalf("integration.list failed with %q", code)
	}
	var out struct {
		Integrations []struct {
			ID       string `json:"id"`
			Scope    Scope  `json:"scope"`
			SharedBy string `json:"shared_by"`
		} `json:"integrations"`
	}
	if err := json.Unmarshal([]byte(res), &out); err != nil {
		f.t.Fatalf("integration.list result: %v", err)
	}
	for _, r := range out.Integrations {
		if r.ID == rcTool && r.Scope == ScopeServer {
			return r.SharedBy
		}
	}
	return ""
}

func rcEventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func rcCode(n int) *int { return &n }

func TestF24_A5_checkAfterStatusStartsToFailGivesErrorAndOneEvent(t *testing.T) {
	f := rcNew(t)
	if got := f.checkStatus(f.member, ScopeMember); got != "connected" {
		t.Fatalf("first check = %q, want connected (and the missing row created)", got)
	}
	f.fail(rcExpired)
	for range 2 {
		if got := f.checkStatus(f.member, ScopeMember); got != "error" {
			t.Fatalf("check = %q, want error", got)
		}
	}
	if got := f.message(ScopeMember, f.member.member); got != rcExpired {
		t.Errorf("detail = %q, want the tool's message", got)
	}
	if got := f.notes.seen(); !slices.Equal(got, []string{"connected", "error"}) {
		t.Errorf("events = %v, want connected and then one error", got)
	}
}

func TestF24_A5_backgroundCheckFindsTheFailureOnce(t *testing.T) {
	f := rcNew(t)
	f.seed(rcTool, ScopeMember, f.member.member, StatusConnected)
	f.fail(rcExpired)
	if err := f.svc.StartRechecks(context.Background()); err != nil {
		t.Fatalf("StartRechecks: %v", err)
	}
	f.terms.exit(f.member.member, terminal.KindShell, rcCode(1))
	rcEventually(t, "the error event", func() bool { return len(f.notes.seen()) > 0 })
	f.svc.Close()
	if got := f.notes.seen(); !slices.Equal(got, []string{"error"}) {
		t.Errorf("events = %v, want one error", got)
	}
	if got := f.message(ScopeMember, f.member.member); got != rcExpired {
		t.Errorf("detail = %q, want the tool's message", got)
	}
}

func TestF24_A5_serverWithoutNetworkDoesNotTurnToError(t *testing.T) {
	f := rcNew(t)
	f.seed(rcTool, ScopeMember, f.member.member, StatusConnected)
	f.seed(rcTool, ScopeServer, f.serverID, StatusConnected)
	// The daemon starts the checks whenever the switch is on.
	if err := f.svc.StartRechecks(context.Background()); err != nil {
		t.Fatalf("StartRechecks: %v", err)
	}
	f.fail(rcOffline)
	for range 4 {
		if got := f.checkStatus(f.member, ScopeMember); got != "connected" {
			t.Fatalf("member check without a network = %q, want connected", got)
		}
		if got := f.checkStatus(f.admin, ScopeServer); got != "connected" {
			t.Fatalf("server check without a network = %q, want connected", got)
		}
	}
	if got := f.notes.seen(); len(got) != 0 {
		t.Errorf("events = %v, want none", got)
	}
	// A sign-in problem counts, and so does a failure that cannot be told apart.
	f.fail(rcExpired)
	if got := f.checkStatus(f.member, ScopeMember); got != "error" {
		t.Errorf("check with a sign-in problem = %q, want error", got)
	}
	f.fail("something went wrong")
	if got := f.checkStatus(f.admin, ScopeServer); got != "error" {
		t.Errorf("check with an unclear failure = %q, want error", got)
	}
}

func TestF24_A5_offlineFailure(t *testing.T) {
	failed := func(message string) StatusResult { return StatusResult{Detail: message} }
	for _, c := range []struct {
		name string
		res  StatusResult
		want bool
	}{
		{"success", StatusResult{OK: true, Detail: rcOffline}, false},
		{"timed out", StatusResult{TimedOut: true}, true},
		{"dns", failed(rcOffline), true},
		{"resolver", failed("curl: (6) Could not resolve host: api.example.com"), true},
		{"node", failed("request failed: getaddrinfo ENOTFOUND api.example.com"), true},
		{"unreachable", failed("connect: network is unreachable"), true},
		{"refused", failed("dial tcp 192.0.2.1:443: connect: connection refused"), true},
		{"handshake", failed("net/http: TLS handshake timeout"), true},
		{"login in a URL", failed(`Get "https://login.example.com/auth/token": i/o timeout`), true},
		{"expired", failed(rcExpired), false},
		{"unauthorized", failed("HTTP 401: Unauthorized"), false},
		{"not logged in", failed("You are not logged in."), false},
		{"sign-in and network", failed("authentication failed: connection reset by peer"), false},
		{"docker socket", failed("dial unix /var/run/docker.sock: connect: connection refused"), false},
		{"docker host", failed("Cannot connect to the daemon at unix:///var/run/docker.sock: connection refused"), false},
		{"windows pipe", failed("open npipe:////./pipe/docker_engine: connection refused"), false},
		{"unclear", failed("something went wrong"), false},
		{"session timeout", failed("your session timed out"), false},
		{"empty", failed(""), false},
	} {
		if got := offlineFailure(c.res); got != c.want {
			t.Errorf("%s: offlineFailure = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestF24_A5_offlineCheckKeepsTheRowAsItWas(t *testing.T) {
	f := rcNew(t)
	if err := f.svc.StartRechecks(context.Background()); err != nil {
		t.Fatalf("StartRechecks: %v", err)
	}
	if err := f.svc.cfg.Store.Set(context.Background(), State{
		IntegrationID: rcTool, Scope: ScopeServer, ScopeID: f.serverID, Status: StatusConnected, Identity: "octocat",
	}); err != nil {
		t.Fatal(err)
	}
	f.mark(f.admin.member)

	f.fail(rcOffline)
	if got := f.checkStatus(f.admin, ScopeServer); got != "connected" {
		t.Fatalf("check = %q, want connected", got)
	}
	if st, _ := f.row(ScopeServer, f.serverID); st.Identity != "octocat" {
		t.Errorf("identity = %q, want it kept", st.Identity)
	}
	if got := f.sharer(ScopeServer, f.serverID); got != "Asha" {
		t.Errorf("sharer = %q, want Asha", got)
	}

	f.fail(rcExpired)
	f.checkStatus(f.admin, ScopeServer)
	f.fail(rcOffline)
	if got := f.checkStatus(f.admin, ScopeServer); got != "error" {
		t.Fatalf("offline check of an error row = %q, want error", got)
	}
	if got := f.message(ScopeServer, f.serverID); got != rcExpired {
		t.Errorf("detail = %q, want the old message", got)
	}
	if got := f.sharer(ScopeServer, f.serverID); got != "Asha" {
		t.Errorf("sharer = %q, want Asha", got)
	}
	if got := f.notes.seen(); !slices.Equal(got, []string{"error"}) {
		t.Errorf("events = %v, want only the one of the sign-in failure", got)
	}
}

func TestF24_edge_disconnectWithoutANetworkEndsInstalled(t *testing.T) {
	f := rcNew(t)
	if err := f.svc.StartRechecks(context.Background()); err != nil {
		t.Fatalf("StartRechecks: %v", err)
	}
	f.seed(rcTool, ScopeMember, f.member.member, StatusConnected)
	f.fail(rcOffline)
	if _, code, _ := f.call(f.member, "integration.disconnect", `{"id":"stubint","scope":"member"}`); code != "" {
		t.Fatalf("disconnect failed with %q", code)
	}
	if st, _ := f.row(ScopeMember, f.member.member); st.Status != StatusInstalled {
		t.Errorf("row = %q, want installed", st.Status)
	}
}

func TestF24_A5_withoutRechecksANetworkFailureIsAnError(t *testing.T) {
	f := rcNew(t)
	f.seed(rcTool, ScopeMember, f.member.member, StatusConnected)
	f.fail(rcOffline)
	if got := f.checkStatus(f.member, ScopeMember); got != "error" {
		t.Errorf("check = %q, want error", got)
	}
}

func TestF24_edge_listNamesTheSharer(t *testing.T) {
	f := rcNew(t)
	f.seed(rcTool, ScopeServer, f.serverID, StatusConnected)
	if got := f.listedSharer(f.member); got != "" {
		t.Errorf("shared_by of an unmarked row = %q, want none", got)
	}
	if _, _, raw := f.call(f.member, "integration.list", `{}`); strings.Contains(raw, `"shared_by"`) {
		t.Error("a row without a sharer has a shared_by key, want it absent")
	}
	f.mark(f.admin.member)
	if got := f.listedSharer(f.member); got != "Asha" {
		t.Errorf("shared_by = %q, want Asha", got)
	}
}

// The parts that submit a secret, and the name that submit records, need the
// integration.connect.submit of submit.go to call markShared.
func TestF24_edge_sharedConnectionIsForAdminsAndLabelled(t *testing.T) {
	f := rcNew(t)
	submit := `{"id":"stubint","method":"token","values":{"STUB_TOKEN":"stub-value-1234"},"scope":"server"}`
	disconnect := `{"id":"stubint","scope":"server"}`

	if _, code, _ := f.call(f.member, "integration.connect.submit", submit); code != "permission_denied" {
		t.Errorf("member submit: code %q, want permission_denied", code)
	}
	if _, ok := f.row(ScopeServer, f.serverID); ok {
		t.Error("a member created a shared connection")
	}
	if _, code, _ := f.call(f.admin, "integration.connect.submit", submit); code != "" {
		t.Fatalf("admin submit failed with %q", code)
	}
	if got := f.listedSharer(f.member); got != "Asha" {
		t.Errorf("shared_by = %q, want Asha", got)
	}
	if _, code, _ := f.call(f.member, "integration.disconnect", disconnect); code != "permission_denied" {
		t.Errorf("member disconnect: code %q, want permission_denied", code)
	}
	if st, _ := f.row(ScopeServer, f.serverID); st.Status != StatusConnected {
		t.Errorf("row = %q after a member's disconnect, want connected", st.Status)
	}
	f.fail(rcExpired)
	if _, code, _ := f.call(f.admin, "integration.disconnect", disconnect); code != "" {
		t.Fatalf("admin disconnect failed with %q", code)
	}
	if got := f.listedSharer(f.member); got != "" {
		t.Errorf("shared_by = %q after the disconnect, want none", got)
	}
}

func TestF24_edge_checkRefusals(t *testing.T) {
	f := rcNew(t)
	for _, c := range []struct {
		who    rcCaller
		params string
		want   string
	}{
		{f.member, `{"id":"stubint","scope":"server"}`, "permission_denied"},
		{f.member, `{"id":"nosuch","scope":"server"}`, "permission_denied"},
		{f.admin, `{"id":"nosuch","scope":"server"}`, "not_found"},
		{f.admin, `{"id":"stubint","scope":"server"}`, "not_found"},
		{f.member, `{"id":"nosuch","scope":"member"}`, "not_found"},
		{f.member, `{"id":"sharedonly","scope":"member"}`, "failed_precondition"},
	} {
		if _, code, _ := f.call(c.who, "integration.check", c.params); code != c.want {
			t.Errorf("check %s as %v: code %q, want %q", c.params, c.who.role, code, c.want)
		}
	}
	if n := len(testkit.Calls(t, f.dir, "stubstatus")); n != 0 {
		t.Errorf("status ran %d times for refused calls", n)
	}
	if _, ok := f.row(ScopeServer, f.serverID); ok {
		t.Error("a refused check created a row")
	}
}

func TestF24_edge_checkIsUnavailableWithTheSwitchOff(t *testing.T) {
	f := rcNew(t, true)
	if _, code, _ := f.call(f.admin, "integration.check", `{"id":"stubint","scope":"member"}`); code != "unavailable" {
		t.Errorf("code = %q, want unavailable", code)
	}
}

func TestF24_edge_serverCheckAsksForNoMembersEnvironment(t *testing.T) {
	f := rcNew(t)
	f.seed(rcAgent, ScopeServer, f.serverID, StatusConnected)
	if _, code, _ := f.call(f.admin, "integration.check", `{"id":"agenttool","scope":"server"}`); code != "" {
		t.Fatalf("check failed with %q", code)
	}
	if got := f.agents.counts(); len(got) != 0 {
		t.Errorf("a member's environment was asked for: %v", got)
	}
}

func TestF24_edge_sharerSurvivesChecks(t *testing.T) {
	f := rcNew(t)
	f.seed(rcTool, ScopeServer, f.serverID, StatusConnected)
	f.mark(f.admin.member)
	for _, step := range []struct {
		spec testkit.StubSpec
		want string
	}{
		{testkit.StubSpec{Stdout: "Logged in to example account octocat\n"}, "connected"},
		{testkit.StubSpec{Stderr: rcExpired + "\n", Exit: 1}, "error"},
		{testkit.StubSpec{Stdout: "Logged in to example account octocat\n"}, "connected"},
	} {
		f.status(step.spec)
		if got := f.checkStatus(f.admin, ScopeServer); got != step.want {
			t.Fatalf("check = %q, want %q", got, step.want)
		}
		if got := f.sharer(ScopeServer, f.serverID); got != "Asha" {
			t.Errorf("sharer of a %s row = %q, want Asha", step.want, got)
		}
	}
}

func TestF24_edge_sharedByNamesOnlyALiveSharedRow(t *testing.T) {
	f := rcNew(t)
	if err := f.svc.markShared(context.Background(), rcTool, f.admin.member); err == nil {
		t.Error("markShared of a missing row succeeded")
	}
	f.seed(rcTool, ScopeServer, f.serverID, StatusConnected)
	if got := f.sharer(ScopeServer, f.serverID); got != "" {
		t.Errorf("sharer of an unmarked row = %q, want none", got)
	}
	f.mark(f.gen.ULID())
	if got := f.sharer(ScopeServer, f.serverID); got != "" {
		t.Errorf("sharer who is not a member = %q, want none", got)
	}
	f.mark(f.admin.member)
	if got := f.sharer(ScopeServer, f.serverID); got != "Asha" {
		t.Errorf("sharer of a connected row = %q, want Asha", got)
	}
	f.fail(rcExpired)
	f.checkStatus(f.admin, ScopeServer)
	if got := f.sharer(ScopeServer, f.serverID); got != "Asha" {
		t.Errorf("sharer of an error row = %q, want Asha", got)
	}
	if _, code, _ := f.call(f.admin, "integration.disconnect", `{"id":"stubint","scope":"server"}`); code != "" {
		t.Fatalf("disconnect failed with %q", code)
	}
	if got := f.sharer(ScopeServer, f.serverID); got != "" {
		t.Errorf("sharer after a disconnect = %q, want none", got)
	}

	if err := f.svc.cfg.Store.Set(context.Background(), State{
		IntegrationID: rcTool, Scope: ScopeMember, ScopeID: f.member.member, Status: StatusConnected,
		Detail: joinNotice(sharedPrefix+f.admin.member, ""),
	}); err != nil {
		t.Fatal(err)
	}
	if got := f.sharer(ScopeMember, f.member.member); got != "" {
		t.Errorf("sharer of a member row = %q, want none", got)
	}
}

func TestF24_edge_listNeverSendsTheMarkedLine(t *testing.T) {
	f := rcNew(t)
	f.seed(rcTool, ScopeServer, f.serverID, StatusConnected)
	f.mark(f.admin.member)
	f.fail(rcExpired)
	f.checkStatus(f.admin, ScopeServer)
	_, code, raw := f.call(f.member, "integration.list", `{}`)
	if code != "" {
		t.Fatalf("integration.list failed with %q", code)
	}
	if strings.Contains(raw, "shared-by:") || strings.Contains(raw, f.admin.member) {
		t.Error("the list carries the marked line or the member id")
	}
}

func TestF24_edge_everyRowHasItsOwnMomentInSixHours(t *testing.T) {
	early := 0
	for i := range 100 {
		k := rowKey{fmt.Sprintf("tool%03d", i), ScopeMember, "m"}
		if turn(k, rcStart.Add(recheckEvery)) != turn(k, rcStart)+1 {
			t.Fatalf("row %d: not exactly one turn in %s", i, recheckEvery)
		}
		if turn(k, rcStart.Add(time.Hour)) != turn(k, rcStart) {
			early++
		}
	}
	if early == 0 || early > 50 {
		t.Errorf("%d of 100 rows have their turn in the first hour, want them spread", early)
	}
}

func TestF24_edge_backgroundChecksConnectedRowsTwoAtATime(t *testing.T) {
	f := rcNew(t)
	var connected []string
	for range 5 {
		m := f.gen.ULID()
		connected = append(connected, m)
		f.seed(rcAgent, ScopeMember, m, StatusConnected)
	}
	installed, failing := f.gen.ULID(), f.gen.ULID()
	f.seed(rcAgent, ScopeMember, installed, StatusInstalled)
	f.seed(rcAgent, ScopeMember, failing, StatusError)
	gate := make(chan struct{})
	f.agents.gate = gate
	if err := f.svc.StartRechecks(context.Background()); err != nil {
		t.Fatalf("StartRechecks: %v", err)
	}
	f.clk.Advance(recheckEvery + recheckTick)
	rcEventually(t, "a first check", func() bool { return len(f.agents.counts()) > 0 })
	// A failed terminal shares the same two slots.
	f.terms.exit(connected[4], terminal.KindAgent, rcCode(1))
	time.Sleep(100 * time.Millisecond)
	close(gate)
	f.clk.Advance(recheckTick)
	rcEventually(t, "every connected row", func() bool { return len(f.agents.counts()) == len(connected) })
	f.svc.Close()
	got := f.agents.counts()
	if got[installed] != 0 || got[failing] != 0 {
		t.Errorf("rows that are not connected were checked: %v", got)
	}
	if f.agents.most > maxRechecks {
		t.Errorf("%d checks ran at once, want at most %d", f.agents.most, maxRechecks)
	}
}

func TestF24_edge_failedTerminalChecksOwnAndSharedRowsOnceInTenMinutes(t *testing.T) {
	f := rcNew(t)
	other := f.gen.ULID()
	f.seed(rcAgent, ScopeMember, f.member.member, StatusConnected)
	f.seed(rcAgent, ScopeMember, other, StatusConnected)
	f.seed(rcTool, ScopeMember, f.member.member, StatusError)
	f.seed(rcTool, ScopeServer, f.serverID, StatusConnected)
	r := &rechecker{s: f.svc, ctx: context.Background(), asked: map[rowKey]time.Time{}}
	asked := func() []rowKey {
		var out []rowKey
		for _, st := range r.askedBy(f.member.member) {
			out = append(out, keyOf(st))
		}
		return out
	}
	want := []rowKey{{rcAgent, ScopeMember, f.member.member}, {rcTool, ScopeServer, f.serverID}}
	if got := asked(); !slices.Equal(got, want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}
	f.clk.Advance(recheckAfterError - time.Second)
	if got := asked(); len(got) != 0 {
		t.Errorf("rows within 10 minutes = %v, want none", got)
	}
	f.clk.Advance(time.Second)
	if got := asked(); !slices.Equal(got, want) {
		t.Errorf("rows after 10 minutes = %v, want %v", got, want)
	}
}

func TestF24_edge_otherTerminalExitsCheckNothing(t *testing.T) {
	f := rcNew(t)
	f.seed(rcAgent, ScopeMember, f.member.member, StatusConnected)
	if err := f.svc.StartRechecks(context.Background()); err != nil {
		t.Fatalf("StartRechecks: %v", err)
	}
	f.terms.exit(f.member.member, terminal.KindShell, rcCode(0))
	f.terms.exit(f.member.member, terminal.KindShell, nil)
	f.terms.exit(f.member.member, terminal.KindLogin, rcCode(1))
	f.svc.Close()
	f.terms.exit(f.member.member, terminal.KindShell, rcCode(1))
	if got := f.agents.counts(); len(got) != 0 {
		t.Errorf("checks = %v, want none", got)
	}
}
