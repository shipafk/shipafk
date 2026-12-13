package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/testkit"
)

// F-24 (slice S56): integration.list, status re-check, integration.disconnect and the
// integration.updated event, through the real router, the real store and the injected
// clock. The tools are stubs on PATH (testkit.StubTool); never a real tool. Messages and
// fixtures use neutral names.

const (
	s56ID       = "stubint"
	s56Frame    = 65514 // the largest channel-0 message (PROTOCOL 5)
	s56Expired  = "token expired: please sign in again"
	s56Manifest = `{
  "schema": 1,
  "id": "stubint",
  "name": "Stub Integration",
  "category": "cloud",
  "auth": {
    "scope": ["member", "server"],
    "methods": [{"id": "interactive", "type": "pty", "command": ["stubconnect"]}],
    "status": {"command": ["stubstatus"], "ok_exit": 0, "identity_regex": "account (\\S+)"},
    "logout": {"command": ["stublogout"]}
  },
  "env": {"STUB_CONFIG_DIR": "${member_dir}/stub"}
}`
)

type s56Note struct {
	Event  string
	Params map[string]any
	To     rpc.Audience
}

type s56Notifier struct {
	mu    sync.Mutex
	notes []s56Note
}

func (n *s56Notifier) Notify(_ context.Context, event string, params any, to rpc.Audience) {
	raw, _ := json.Marshal(params)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	n.mu.Lock()
	defer n.mu.Unlock()
	n.notes = append(n.notes, s56Note{Event: event, Params: m, To: to})
}

func (n *s56Notifier) updated() []s56Note {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []s56Note
	for _, x := range n.notes {
		if x.Event == "integration.updated" {
			out = append(out, x)
		}
	}
	return out
}

type s56Principal struct {
	member, device string
	role           rpc.Role
}

func (p *s56Principal) Pairing() bool                { return false }
func (p *s56Principal) Role() rpc.Role               { return p.role }
func (p *s56Principal) Revoked() bool                { return false }
func (p *s56Principal) MemberID() string             { return p.member }
func (p *s56Principal) DeviceID() string             { return p.device }
func (p *s56Principal) HasProjectAccess(string) bool { return false }

type s56 struct {
	t        *testing.T
	clk      *clock.Fake
	gen      *id.Generator
	store    *integration.Store
	data     string
	dir      string // the stub tools, first on PATH
	notes    *s56Notifier
	router   *rpc.Router
	svc      *integration.Service
	secrets  *testkit.Secrets
	serverID string
	next     int64
}

type s56Opt func(*s56Cfg)

type s56Cfg struct{ manifests []integration.Manifest }

func s56With(ms ...integration.Manifest) s56Opt { return func(c *s56Cfg) { c.manifests = ms } }

func s56Parse(t *testing.T, doc string) integration.Manifest {
	t.Helper()
	m, err := integration.Parse([]byte(doc))
	if err != nil {
		t.Fatalf("the S56 fixture manifest does not parse: %v", err)
	}
	return *m
}

// newS56 builds the rig: stub status (connected as octocat) and stub logout (exit 0) on
// PATH, the one fixture manifest and the service registered on a real router.
func newS56(t *testing.T, opts ...s56Opt) *s56 {
	t.Helper()
	cfg := s56Cfg{manifests: []integration.Manifest{s56Parse(t, s56Manifest)}}
	for _, o := range opts {
		o(&cfg)
	}
	clk := clock.NewFake(s54T0)
	db, err := store.Open(t.TempDir() + "/state.db")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	f := &s56{
		t: t, clk: clk, gen: id.NewGenerator(clk.Now), store: integration.NewStore(db, clk),
		data: t.TempDir(), dir: t.TempDir(), notes: &s56Notifier{}, secrets: testkit.NewSecrets(),
		router: rpc.NewRouter(nil),
	}
	f.statusOK()
	testkit.StubTool(t, f.dir, "stublogout", testkit.StubSpec{})
	testkit.UsePath(t, f.dir)
	// The daemon's identity module writes meta.server_id (SPEC 5.1); the rig stands in for it.
	if _, err := db.Exec(`INSERT OR REPLACE INTO meta(key, value) VALUES ('server_id', ?)`, f.gen.ULID()); err != nil {
		t.Fatalf("seed meta.server_id: %v", err)
	}
	f.serverID, err = f.store.ServerScopeID(context.Background())
	if err != nil {
		t.Fatalf("server scope id: %v", err)
	}
	f.svc = integration.NewService(integration.ServiceConfig{
		Store: f.store, Manifests: func() []integration.Manifest { return cfg.manifests },
		DataDir: f.data, Notifier: f.notes, Clock: clk,
	})
	f.svc.Register(f.router)
	return f
}

func (f *s56) statusOK() {
	testkit.StubTool(f.t, f.dir, "stubstatus", testkit.StubSpec{Stdout: "Logged in to example account octocat\n"})
}
func (f *s56) statusFail() {
	testkit.StubTool(f.t, f.dir, "stubstatus", testkit.StubSpec{Stderr: s56Expired + "\n", Exit: 1})
}

func (f *s56) principal(role rpc.Role) *s56Principal {
	return &s56Principal{member: f.gen.ULID(), device: f.gen.ULID(), role: role}
}

type s56Answer struct {
	Raw    []byte
	Result json.RawMessage
	Code   string
}

func (f *s56) call(p *s56Principal, method, params string) s56Answer {
	f.t.Helper()
	f.next++
	msg := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`, f.next, method, params)
	raw := f.router.Serve(context.Background(), p, []byte(msg))
	var env struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Data struct {
				Code string `json:"code"`
			} `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		f.t.Fatalf("%s: the answer is not JSON: %v", method, err)
	}
	a := s56Answer{Raw: raw, Result: env.Result}
	if env.Error != nil {
		a.Code = env.Error.Data.Code
	}
	return a
}

type s56Row struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	Status    string  `json:"status"`
	Identity  *string `json:"identity"`
	Installed *string `json:"installed"`
	Scope     string  `json:"scope"`
	Detail    *string `json:"detail"`
	CheckedAt int64   `json:"checked_at"`
}

func (f *s56) list(p *s56Principal) []s56Row {
	f.t.Helper()
	a := f.call(p, "integration.list", `{}`)
	if a.Code != "" {
		f.t.Fatalf("integration.list failed with %q", a.Code)
	}
	var res struct {
		Integrations []s56Row `json:"integrations"`
	}
	if err := json.Unmarshal(a.Result, &res); err != nil {
		f.t.Fatalf("integration.list result: %v", err)
	}
	return res.Integrations
}

// rowOf returns the row of the fixture integration in scope, and whether there is one.
func s56RowOf(rows []s56Row, scope string) (s56Row, bool) {
	for _, r := range rows {
		if r.ID == s56ID && r.Scope == scope {
			return r, true
		}
	}
	return s56Row{}, false
}

func (f *s56) seed(scope integration.Scope, scopeID string, status integration.ConnStatus, identity, detail string) {
	f.t.Helper()
	if err := f.store.Set(context.Background(), integration.State{
		IntegrationID: s56ID, Scope: scope, ScopeID: scopeID, Status: status, Identity: identity, Detail: detail,
	}); err != nil {
		f.t.Fatalf("seed: %v", err)
	}
}

func (f *s56) stored(scope integration.Scope, scopeID string) integration.State {
	f.t.Helper()
	st, ok, err := f.store.Get(context.Background(), s56ID, scope, scopeID)
	if err != nil || !ok {
		f.t.Fatalf("stored row of %s/%s: found %v, %v", s56ID, scope, ok, err)
	}
	return st
}

func (f *s56) calls(tool string) int { return len(testkit.Calls(f.t, f.dir, tool)) }

func s56Str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// F-24 AC5: a status command that fails after the integration was connected makes the row
// error with the tool's message, and integration.list shows it.
func TestF24_A5_statusFailsAfterConnectedShowsErrorWithToolMessage(t *testing.T) {
	f := newS56(t)
	a := f.principal(rpc.RoleMember)

	row, ok := s56RowOf(f.list(a), "member")
	if !ok || row.Status != "connected" || s56Str(row.Identity) != "octocat" || row.Name != "Stub Integration" {
		t.Fatalf("first list = %+v (found %v), want connected as octocat", row, ok)
	}
	if row.CheckedAt != s54T0.UnixMilli() {
		t.Errorf("checked_at = %d, want the injected clock %d", row.CheckedAt, s54T0.UnixMilli())
	}

	f.statusFail()
	f.clk.Advance(61 * time.Second)
	row, ok = s56RowOf(f.list(a), "member")
	if !ok || row.Status != "error" {
		t.Fatalf("list after the status command failed = %+v (found %v), want status error", row, ok)
	}
	if s56Str(row.Detail) != s56Expired {
		t.Errorf("detail = %q, want the tool's message %q", s56Str(row.Detail), s56Expired)
	}
	if st := f.stored(integration.ScopeMember, a.member); st.Status != integration.StatusError || st.Detail != s56Expired {
		t.Errorf("stored row = %q / %q, want error with the message", st.Status, st.Detail)
	}
}

// F-24 AC5: the message is scrubbed and capped at 1 KiB before it reaches the list.
func TestF24_A5_errorDetailInListScrubbedAndCappedAt1KiB(t *testing.T) {
	f := newS56(t)
	a := f.principal(rpc.RoleMember)
	f.seed(integration.ScopeMember, a.member, integration.StatusConnected, "octocat", "")

	secret := f.secrets.Add(t, "stub token", "ghp_"+strings.Repeat("Ab3dE5gH7j", 4))
	testkit.StubTool(t, f.dir, "stubstatus", testkit.StubSpec{
		Stderr: "denied for " + secret + " " + strings.Repeat("filler words ", 200) + "\n", Exit: 1})
	f.clk.Advance(61 * time.Second)
	row, ok := s56RowOf(f.list(a), "member")
	if !ok || row.Status != "error" {
		t.Fatalf("row = %+v (found %v), want error", row, ok)
	}
	if len(s56Str(row.Detail)) > integration.DetailMax {
		t.Errorf("detail is %d bytes, want at most %d", len(s56Str(row.Detail)), integration.DetailMax)
	}
	if strings.Contains(s56Str(row.Detail), secret) {
		t.Error("the detail carries the token the tool printed")
	}
}

// F-24 AC5 (error only after connected): a status failure of a never-connected integration
// is installed, not error.
func TestF24_A5_statusFailureOfNeverConnectedIsNotError(t *testing.T) {
	f := newS56(t)
	f.statusFail()
	row, ok := s56RowOf(f.list(f.principal(rpc.RoleMember)), "member")
	if !ok || row.Status != "installed" {
		t.Fatalf("row = %+v (found %v), want installed for an integration that was never connected", row, ok)
	}
}

// F-24 AC5: integration.updated carries id, status and identity (6.4), goes to the owning
// member's devices for a member-scope row and is sent only when the status changed.
func TestF24_A5_integrationUpdatedEmitted(t *testing.T) {
	f := newS56(t)
	a := f.principal(rpc.RoleMember)
	f.seed(integration.ScopeMember, a.member, integration.StatusConnected, "octocat", "")
	f.statusFail()
	f.clk.Advance(61 * time.Second)
	f.list(a)

	got := f.notes.updated()
	if len(got) != 1 {
		t.Fatalf("%d integration.updated events after connected became error, want 1", len(got))
	}
	n := got[0]
	if n.Params["id"] != s56ID || n.Params["status"] != "error" {
		t.Errorf("event params = %v, want id %q and status error", n.Params, s56ID)
	}
	if _, has := n.Params["identity"]; !has || len(n.Params) != 3 {
		t.Errorf("event params = %v, want exactly id, status and identity (events.json)", n.Params)
	}
	if n.To.Kind != rpc.AudienceMember || n.To.MemberID != a.member {
		t.Errorf("audience = %+v, want the owning member's devices only", n.To)
	}

	// The same failure again changes nothing, so it sends nothing.
	f.clk.Advance(61 * time.Second)
	f.list(a)
	if n := len(f.notes.updated()); n != 1 {
		t.Errorf("%d events after an unchanged status check, want still 1", n)
	}

	// A server-scope change goes to admins and above.
	f.seed(integration.ScopeServer, f.serverID, integration.StatusConnected, "shared", "")
	if err := f.svc.Refresh(context.Background(), s56ID, integration.ScopeServer, f.serverID); err != nil {
		t.Fatalf("Refresh(server): %v", err)
	}
	got = f.notes.updated()
	last := got[len(got)-1]
	if len(got) != 2 || last.To.Kind != rpc.AudienceAdmins || last.Params["status"] != "error" {
		t.Errorf("server-scope event = %+v (of %d), want status error to the admins", last, len(got))
	}
}

// F-24 AC5: after the error, signing in again (the login terminal exits, S57 calls Refresh)
// takes the row from error back to connected, so connect.start from error stays possible.
func TestF24_A5_connectStartStillWorksFromError(t *testing.T) {
	f := newS56(t)
	a := f.principal(rpc.RoleMember)
	f.seed(integration.ScopeMember, a.member, integration.StatusError, "octocat", s56Expired)

	if err := f.svc.Refresh(context.Background(), s56ID, integration.ScopeMember, a.member); err != nil {
		t.Fatalf("Refresh from error: %v", err)
	}
	if st := f.stored(integration.ScopeMember, a.member); st.Status != integration.StatusConnected || st.Identity != "octocat" || st.Detail != "" {
		t.Errorf("row after sign-in = %+v, want connected as octocat with no detail", st)
	}
	got := f.notes.updated()
	if len(got) != 1 || got[0].Params["status"] != "connected" {
		t.Errorf("events = %+v, want one integration.updated with status connected", got)
	}
	if row, ok := s56RowOf(f.list(a), "member"); !ok || row.Status != "connected" {
		t.Errorf("list = %+v (found %v), want connected", row, ok)
	}
}

// F-24 edge: status is cached; a list re-checks only a row older than 60 s on the
// injected clock.
func TestF24_edge_listCachesStatus60sThenRefreshes(t *testing.T) {
	f := newS56(t)
	a := f.principal(rpc.RoleMember)
	f.list(a)
	if n := f.calls("stubstatus"); n != 1 {
		t.Fatalf("status ran %d times for the first list, want 1", n)
	}
	f.clk.Advance(59 * time.Second)
	f.list(a)
	if n := f.calls("stubstatus"); n != 1 {
		t.Errorf("status ran %d times by 59 s, want the cached row (1)", n)
	}
	f.clk.Advance(2 * time.Second)
	f.list(a)
	if n := f.calls("stubstatus"); n != 2 {
		t.Errorf("status ran %d times after 61 s, want a refresh (2)", n)
	}
}

// F-24 edge: server-scope connections are labelled shared (scope server) and visible to all
// roles; another member's member-scope row is never listed.
func TestF24_edge_listRowCarriesScopeServerLabelledShared(t *testing.T) {
	f := newS56(t)
	a, viewer, admin, other := f.principal(rpc.RoleMember), f.principal(rpc.RoleViewer), f.principal(rpc.RoleAdmin), f.principal(rpc.RoleMember)
	f.seed(integration.ScopeServer, f.serverID, integration.StatusConnected, "shared-identity", "")
	f.seed(integration.ScopeMember, other.member, integration.StatusConnected, "other-members-identity", "")

	want := []string{"checked_at", "detail", "id", "identity", "installed", "name", "scope", "status"}
	for who, p := range map[string]*s56Principal{"member": a, "viewer": viewer, "admin": admin} {
		a := f.call(p, "integration.list", `{}`)
		if a.Code != "" {
			t.Fatalf("%s: integration.list failed with %q", who, a.Code)
		}
		var res struct {
			Integrations []map[string]any `json:"integrations"`
		}
		if err := json.Unmarshal(a.Result, &res); err != nil {
			t.Fatal(err)
		}
		shared := 0
		for _, r := range res.Integrations {
			keys := make([]string, 0, len(r))
			for k := range r {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			if !slices.Equal(keys, want) {
				t.Errorf("%s: row keys = %v, want exactly the schema's %v", who, keys, want)
			}
			if r["identity"] == "other-members-identity" {
				t.Errorf("%s: the list shows another member's member-scope row", who)
			}
			if r["id"] == s56ID && r["scope"] == "server" {
				shared++
				if r["status"] != "connected" || r["identity"] != "shared-identity" {
					t.Errorf("%s: server-scope row = %v, want the shared connection", who, r)
				}
			}
		}
		if shared != 1 {
			t.Errorf("%s: %d server-scope rows for %s, want exactly 1 (labelled shared)", who, shared, s56ID)
		}
	}
}

// F-24 AC5 and the 6.2 result rule: the whole result fits one control frame. More rows
// than fit are cut deterministically (the same prefix, in id order, on every call).
func TestF24_edge_listResultFitsOneControlFrameAndTruncatesDeterministically(t *testing.T) {
	var ms []integration.Manifest
	for i := range 200 {
		ms = append(ms, s56Parse(t, fmt.Sprintf(`{"schema":1,"id":"bulk%03d","name":"Bulk %03d","category":"cloud"}`, i, i)))
	}
	f := newS56(t, s56With(ms...))
	a := f.principal(rpc.RoleMember)
	for _, m := range ms {
		if err := f.store.Set(context.Background(), integration.State{
			IntegrationID: m.ID, Scope: integration.ScopeMember, ScopeID: a.member, Status: integration.StatusError,
			Detail: strings.Repeat("the tool said this ", 60),
		}); err != nil {
			t.Fatal(err)
		}
	}
	first := f.call(a, "integration.list", `{}`)
	if first.Code != "" {
		t.Fatalf("integration.list with %d large rows failed with %q, want a truncated result", len(ms), first.Code)
	}
	if len(first.Raw) > s56Frame {
		t.Fatalf("the answer is %d bytes, over the %d byte control frame", len(first.Raw), s56Frame)
	}
	ids := func(raw []byte) []string {
		var res struct {
			Integrations []s56Row `json:"integrations"`
		}
		_ = json.Unmarshal(raw, &res)
		var out []string
		for _, r := range res.Integrations {
			out = append(out, r.ID)
		}
		return out
	}
	got := ids(first.Result)
	if len(got) == 0 || len(got) >= len(ms) || !slices.IsSorted(got) {
		t.Fatalf("%d rows of %d, sorted %v: want a non-empty sorted prefix that is shorter than the full list", len(got), len(ms), slices.IsSorted(got))
	}
	if !slices.Equal(got, ids(f.call(a, "integration.list", `{}`).Result)) {
		t.Error("two lists of unchanged data cut at different rows: the truncation is not deterministic")
	}
	for i, id := range got {
		if id != fmt.Sprintf("bulk%03d", i) {
			t.Fatalf("row %d is %q: the cut must keep the first rows in id order", i, id)
		}
	}
}

// F-24 edge: only Owner or Admin may disconnect a server-scope connection. The logout
// runs, the row goes back to installed (not error: the status command fails after logout)
// and the admins get integration.updated.
func TestF24_edge_serverScopeDisconnectOwnerAdminOnly(t *testing.T) {
	for _, role := range []rpc.Role{rpc.RoleOwner, rpc.RoleAdmin} {
		f := newS56(t)
		f.statusFail()
		f.seed(integration.ScopeServer, f.serverID, integration.StatusConnected, "shared", "")
		p := f.principal(role)
		if a := f.call(p, "integration.disconnect", `{"id":"stubint","scope":"server"}`); a.Code != "" {
			t.Fatalf("role %v: disconnect of the server scope failed with %q", role, a.Code)
		}
		if n := f.calls("stublogout"); n != 1 {
			t.Errorf("role %v: logout ran %d times, want 1", role, n)
		}
		if st := f.stored(integration.ScopeServer, f.serverID); st.Status != integration.StatusInstalled || st.Identity != "" {
			t.Errorf("role %v: row after disconnect = %q as %q, want installed with no identity", role, st.Status, st.Identity)
		}
		got := f.notes.updated()
		if len(got) != 1 || got[0].Params["status"] != "installed" || got[0].To.Kind != rpc.AudienceAdmins {
			t.Errorf("role %v: events = %+v, want one status installed to the admins", role, got)
		}
	}
	f := newS56(t)
	f.seed(integration.ScopeServer, f.serverID, integration.StatusConnected, "shared", "")
	a := f.call(f.principal(rpc.RoleViewer), "integration.disconnect", `{"id":"stubint","scope":"server"}`)
	if a.Code != "permission_denied" || f.calls("stublogout") != 0 {
		t.Errorf("viewer: code %q, logout calls %d; want permission_denied and no logout", a.Code, f.calls("stublogout"))
	}
}

// F-24 edge: a member calling disconnect for a server-scope connection is denied by the
// object-level rule: no logout, no change, no event.
func TestF24_edge_memberDisconnectServerScopePermissionDenied(t *testing.T) {
	f := newS56(t)
	f.seed(integration.ScopeServer, f.serverID, integration.StatusConnected, "shared", "")
	a := f.call(f.principal(rpc.RoleMember), "integration.disconnect", `{"id":"stubint","scope":"server"}`)
	if a.Code != "permission_denied" {
		t.Fatalf("code = %q, want permission_denied", a.Code)
	}
	if n := f.calls("stublogout"); n != 0 {
		t.Errorf("logout ran %d times for a denied call", n)
	}
	if st := f.stored(integration.ScopeServer, f.serverID); st.Status != integration.StatusConnected {
		t.Errorf("row = %q, want it unchanged (connected)", st.Status)
	}
	if n := len(f.notes.updated()); n != 0 {
		t.Errorf("%d events for a denied call", n)
	}
}

// F-24 edge: a member disconnects their own member-scope connection: logout, then the
// status refresh; the row ends installed even though status now fails; another member's
// row is untouched.
func TestF24_edge_disconnectMemberScopeRunsLogoutThenInstalled(t *testing.T) {
	f := newS56(t)
	a, b := f.principal(rpc.RoleMember), f.principal(rpc.RoleMember)
	f.seed(integration.ScopeMember, a.member, integration.StatusConnected, "octocat", "")
	f.seed(integration.ScopeMember, b.member, integration.StatusConnected, "bob", "")
	f.statusFail()

	if r := f.call(a, "integration.disconnect", `{"id":"stubint","scope":"member"}`); r.Code != "" {
		t.Fatalf("disconnect failed with %q", r.Code)
	}
	if n := f.calls("stublogout"); n != 1 {
		t.Errorf("logout ran %d times, want 1", n)
	}
	if st := f.stored(integration.ScopeMember, a.member); st.Status != integration.StatusInstalled || st.Identity != "" {
		t.Errorf("row after disconnect = %q as %q, want installed with no identity", st.Status, st.Identity)
	}
	if st := f.stored(integration.ScopeMember, b.member); st.Status != integration.StatusConnected || st.Identity != "bob" {
		t.Errorf("another member's row = %+v, want it untouched", st)
	}
	got := f.notes.updated()
	if len(got) != 1 || got[0].Params["status"] != "installed" || got[0].To.Kind != rpc.AudienceMember || got[0].To.MemberID != a.member {
		t.Errorf("events = %+v, want one status installed to the disconnecting member only", got)
	}
}

// F-24: an integration id no manifest has is an error that names no internal detail.
func TestF24_edge_disconnectUnknownIntegrationIsNotInternal(t *testing.T) {
	f := newS56(t)
	a := f.call(f.principal(rpc.RoleMember), "integration.disconnect", `{"id":"no-such-tool","scope":"member"}`)
	if a.Code != "not_found" && a.Code != "invalid_argument" {
		t.Errorf("code = %q, want not_found or invalid_argument", a.Code)
	}
	if n := f.calls("stublogout"); n != 0 {
		t.Errorf("logout ran %d times for an unknown integration", n)
	}
}
