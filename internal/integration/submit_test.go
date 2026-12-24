package integration_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/secret"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/vault"
)

// F-24 (slice M24-S2): signing in with a secret. The stub tool is this test binary running
// TestM24S2HelperTool, so it reads its environment the same way on every system. The token
// fixtures are deliberately not token-shaped: the general scrubber must not be what keeps
// them out of an answer.

// TestM24S2HelperTool is the stub tool. It does nothing in an ordinary test run. As a child
// process it accepts the token in M24S2_GOOD and otherwise prints what it was given.
func TestM24S2HelperTool(t *testing.T) {
	if os.Getenv("M24S2_HELPER") != "1" {
		return
	}
	got := os.Getenv("STUB_TOKEN")
	if got != "" && got == os.Getenv("M24S2_GOOD") {
		fmt.Println("account octocat")
		os.Exit(0)
	}
	fmt.Println("token rejected: " + got + " for " + os.Getenv("STUB_ACCOUNT"))
	os.Exit(1)
}

const (
	s2m24ID      = "stubsecret"
	s2m24Account = "acct.fixture.77"
	s2m24Proof   = `{"nonce":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=","sig":"MEQCIBERERERERERERERERERERERERERERERERERERERERERAiAiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIg=="}`
)

type s2m24Accept struct{}

func (s2m24Accept) CheckProof(context.Context, *rpc.Request) error { return nil }

type s2m24 struct {
	t       *testing.T
	dir     string // the database, its keys and nothing else
	data    string
	db      *sql.DB
	clk     *clock.Fake
	gen     *id.Generator
	store   *integration.Store
	vault   *vault.Vault
	values  *integration.Values
	envs    *integration.EnvProvider
	svc     *integration.Service
	router  *rpc.Router
	notes   *s56Notifier
	secrets *testkit.Secrets
	logs    *testkit.Capture
	exe     string
	good    string
	answers []byte // every answer so far, for the leak search
	next    int
}

type s2m24Opts struct {
	off      bool // the connect switch is off
	noAudit  bool
	noStatus bool
}

func newS2M24(t *testing.T, o s2m24Opts) *s2m24 {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	status := ""
	if !o.noStatus {
		command, err := json.Marshal([]string{exe, "-test.run=^TestM24S2HelperTool$"})
		if err != nil {
			t.Fatal(err)
		}
		status = `,"status":{"command":` + string(command) + `,"ok_exit":0,"identity_regex":"account (\\S+)"}`
	}
	manifest := s56Parse(t, `{"schema":1,"id":"stubsecret","name":"Stub Secret","category":"cloud",
	 "auth":{"scope":["member","server"],"methods":[
	  {"id":"interactive","type":"pty","command":["stubconnect"]},
	  {"id":"token","type":"secret","fields":[
	   {"key":"STUB_TOKEN","label":"API token","secret":true},
	   {"key":"STUB_ACCOUNT","label":"Account ID","secret":false}]}]`+status+`},
	 "env":{"STUB_CONFIG_DIR":"${member_dir}/stub"}}`)

	r := &s2m24{
		t: t, dir: t.TempDir(), data: t.TempDir(), clk: clock.NewFake(s54T0),
		notes: &s56Notifier{}, secrets: testkit.NewSecrets(), exe: exe,
	}
	r.logs = r.secrets.NewCapture()
	r.gen = id.NewGenerator(r.clk.Now)
	r.db, err = store.Open(filepath.Join(r.dir, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { r.db.Close() })
	keys, err := secret.New(secret.NewFileProvider(filepath.Join(r.dir, "master.key")))
	if err != nil {
		t.Fatalf("secret.New: %v", err)
	}
	if r.vault, err = vault.New(r.db, keys, r.clk, r.gen); err != nil {
		t.Fatalf("vault.New: %v", err)
	}
	if _, err := r.db.Exec(`INSERT OR REPLACE INTO meta(key, value) VALUES ('server_id', ?)`, r.gen.ULID()); err != nil {
		t.Fatalf("seed meta.server_id: %v", err)
	}
	r.store = integration.NewStore(r.db, r.clk)

	on := []string{string(feature.Connect)}
	if o.off {
		on = nil
	}
	cfg := integration.ServiceConfig{
		Store: r.store, Manifests: func() []integration.Manifest { return []integration.Manifest{manifest} },
		DataDir: r.data, Notifier: r.notes, Clock: r.clk, Logger: r.logs.Logger(),
		Vault: r.vault, Features: feature.New(on, nil),
	}
	if !o.noAudit {
		cfg.Audit = audit.New(r.db, r.clk)
	}
	r.svc = integration.NewService(cfg)
	r.router = rpc.NewRouter(r.logs.Logger())
	r.router.SetProofChecker(s2m24Accept{})
	r.svc.Register(r.router)
	r.values = &integration.Values{Vault: r.vault, State: r.store, Manifests: r.svc.Manifests}
	r.envs = integration.NewEnvProvider(integration.EnvConfig{
		DataDir: r.data, Manifests: r.svc.Manifests, State: r.store, Values: r.values.For,
	})

	t.Setenv("M24S2_HELPER", "1")
	r.good = r.secrets.Add(t, "good token", "tok.good.fixture.0001")
	r.accept(r.good)
	return r
}

// accept makes token the only one the stub tool takes.
func (r *s2m24) accept(token string) { r.t.Setenv("M24S2_GOOD", token) }

func (r *s2m24) member(role string) *s56Principal {
	r.t.Helper()
	p := &s56Principal{member: r.gen.ULID(), device: r.gen.ULID()}
	switch role {
	case "admin":
		p.role = rpc.RoleAdmin
	case "viewer":
		p.role = rpc.RoleViewer
	default:
		p.role = rpc.RoleMember
	}
	if _, err := r.db.Exec(`INSERT INTO members(id, display_name, role, created_at) VALUES (?, 'm', ?, 1)`, p.member, role); err != nil {
		r.t.Fatalf("seed member: %v", err)
	}
	return p
}

// call returns the error code ("" for a result) and the message of an error.
func (r *s2m24) call(p *s56Principal, method, params string) (code, message string, result json.RawMessage) {
	r.t.Helper()
	r.next++
	proof := ""
	if method == "integration.connect.submit" {
		proof = `,"proof":` + s2m24Proof
	}
	msg := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s%s}`, r.next, method, params, proof)
	raw := r.router.Serve(context.Background(), p, []byte(msg))
	r.answers = append(r.answers, raw...)
	var env struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
			Data    struct {
				Code string `json:"code"`
			} `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		r.t.Fatalf("%s: the answer is not JSON", method)
	}
	if env.Error != nil {
		return env.Error.Data.Code, env.Error.Message, nil
	}
	return "", "", env.Result
}

func (r *s2m24) submit(p *s56Principal, scope string, values map[string]string) (code, message string, result json.RawMessage) {
	r.t.Helper()
	b, err := json.Marshal(map[string]any{"id": s2m24ID, "method": "token", "values": values, "scope": scope})
	if err != nil {
		r.t.Fatal(err)
	}
	return r.call(p, "integration.connect.submit", string(b))
}

func s2m24Values(token string) map[string]string {
	return map[string]string{"STUB_TOKEN": token, "STUB_ACCOUNT": s2m24Account}
}

func (r *s2m24) connect(p *s56Principal, scope, token string) {
	r.t.Helper()
	r.accept(token)
	code, _, result := r.submit(p, scope, s2m24Values(token))
	if code != "" || string(result) != `{"status":"connected"}` {
		r.t.Fatalf("submit: code %q, result %s, want connected", code, result)
	}
}

func (r *s2m24) env(p *s56Principal, kind terminal.Kind) []string {
	r.t.Helper()
	env, err := r.envs.Env(context.Background(), p.member, kind)
	if err != nil {
		r.t.Fatalf("Env: %v", err)
	}
	return env
}

// toolAccepts runs the stub tool as a process of p's terminal would.
func (r *s2m24) toolAccepts(p *s56Principal) bool {
	r.t.Helper()
	cmd := exec.Command(r.exe, "-test.run=^TestM24S2HelperTool$")
	cmd.Env = append(os.Environ(), r.env(p, terminal.KindShell)...)
	out, err := cmd.Output()
	return err == nil && strings.Contains(string(out), "account octocat")
}

func s2m24HasToken(env []string) bool {
	return slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "STUB_TOKEN=") })
}

func (r *s2m24) count(query string) int {
	r.t.Helper()
	var n int
	if err := r.db.QueryRow(query).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *s2m24) auditText() string {
	r.t.Helper()
	rows, err := r.db.Query(`SELECT action, COALESCE(target, ''), detail FROM audit_log ORDER BY id`)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var action, target, detail string
		if err := rows.Scan(&action, &target, &detail); err != nil {
			r.t.Fatal(err)
		}
		fmt.Fprintf(&b, "%s %s %s\n", action, target, detail)
	}
	if err := rows.Err(); err != nil {
		r.t.Fatal(err)
	}
	return b.String()
}

// searchLeaks looks for every registered value in the database files, the log, the events,
// the audit log and the answers.
func (r *s2m24) searchLeaks() {
	r.t.Helper()
	err := filepath.WalkDir(r.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		r.secrets.AssertAbsent(r.t, "file "+d.Name(), b)
		return nil
	})
	if err != nil {
		r.t.Fatal(err)
	}
	events, err := json.Marshal(r.notes.updated())
	if err != nil {
		r.t.Fatal(err)
	}
	r.logs.AssertNoSecrets(r.t)
	r.secrets.AssertAbsent(r.t, "events", events)
	r.secrets.AssertAbsent(r.t, "audit log", []byte(r.auditText()))
	r.secrets.AssertAbsent(r.t, "answers", r.answers)
}

func TestF24_A2_submittedTokenReachesOnlyThatMembersTerminal(t *testing.T) {
	r := newS2M24(t, s2m24Opts{})
	a, b := r.member("member"), r.member("member")
	r.connect(a, "member", r.good)

	env := r.env(a, terminal.KindShell)
	if !slices.Contains(env, "STUB_TOKEN="+r.good) || !slices.Contains(env, "STUB_ACCOUNT="+s2m24Account) {
		t.Fatal("the member's terminal does not have the submitted variables")
	}
	if !r.toolAccepts(a) {
		t.Error("the tool does not accept the sign-in in the member's terminal")
	}
	if s2m24HasToken(r.env(b, terminal.KindShell)) || r.toolAccepts(b) {
		t.Error("another member's terminal has the token")
	}
	if s2m24HasToken(r.env(a, terminal.KindLogin)) {
		t.Error("a login terminal has the token")
	}

	st, ok, err := r.store.Get(context.Background(), s2m24ID, integration.ScopeMember, a.member)
	if err != nil || !ok || st.Status != integration.StatusConnected || st.Identity != "octocat" {
		t.Errorf("state = %q as %q (found %v, %v), want connected as octocat", st.Status, st.Identity, ok, err)
	}
	notes := r.notes.updated()
	if len(notes) != 1 || notes[0].Params["status"] != "connected" || notes[0].To.MemberID != a.member {
		t.Errorf("events = %+v, want one connected event to the member", notes)
	}
	log := r.auditText()
	if !strings.Contains(log, "integration.connect "+s2m24ID) || !strings.Contains(log, "STUB_TOKEN,STUB_ACCOUNT") {
		t.Errorf("audit log = %q, want integration.connect with the field names", log)
	}

	// The later status check runs with the stored values, so the row stays connected.
	r.clk.Advance(61 * time.Second)
	r.call(a, "integration.list", `{}`)
	st, _, err = r.store.Get(context.Background(), s2m24ID, integration.ScopeMember, a.member)
	if err != nil || st.Status != integration.StatusConnected {
		t.Errorf("state after a new check = %q (%v), want connected", st.Status, err)
	}
	r.searchLeaks()
}

func TestF24_A2_wrongTokenStoresNothingAndIsNotInTheError(t *testing.T) {
	r := newS2M24(t, s2m24Opts{})
	a := r.member("member")
	bad := r.secrets.Add(t, "wrong token", "tok.bad.fixture.0002")

	code, message, _ := r.submit(a, "member", s2m24Values(bad))
	if code != "failed_precondition" {
		t.Fatalf("code = %q, want failed_precondition", code)
	}
	if !strings.Contains(message, "token rejected") {
		t.Error("the error does not carry the tool's message")
	}
	if strings.Contains(message, bad) || strings.Contains(message, s2m24Account) {
		t.Error("the error carries a submitted value")
	}
	if n := r.count(`SELECT COUNT(*) FROM secrets`); n != 0 {
		t.Errorf("%d secrets stored, want none", n)
	}
	if n := r.count(`SELECT COUNT(*) FROM integration_state`); n != 0 {
		t.Errorf("%d state rows stored, want none", n)
	}
	if r.auditText() != "" || len(r.notes.updated()) != 0 || s2m24HasToken(r.env(a, terminal.KindShell)) {
		t.Error("a refused token left an audit entry, an event or a variable")
	}
	r.searchLeaks()
}

func TestF24_A2_unknownMissingAndBadFieldsAreRefused(t *testing.T) {
	r := newS2M24(t, s2m24Opts{})
	a := r.member("member")
	for name, values := range map[string]map[string]string{
		"missing field": {"STUB_TOKEN": r.good},
		"unknown field": {"STUB_TOKEN": r.good, "STUB_ACCOUNT": s2m24Account, "OTHER": "x"},
		"other name":    {"STUB_TOKEN": r.good, "OTHER": "x"},
		"no fields":     {},
		"empty value":   {"STUB_TOKEN": "", "STUB_ACCOUNT": s2m24Account},
		"control":       {"STUB_TOKEN": r.good + "\n", "STUB_ACCOUNT": s2m24Account},
		"too long":      {"STUB_TOKEN": strings.Repeat("a.", 4096) + "a", "STUB_ACCOUNT": s2m24Account},
	} {
		if code, _, _ := r.submit(a, "member", values); code != "invalid_argument" {
			t.Errorf("%s: code %q, want invalid_argument", name, code)
		}
	}
	for _, method := range []string{"interactive", "nosuch"} {
		params := fmt.Sprintf(`{"id":%q,"method":%q,"values":{},"scope":"member"}`, s2m24ID, method)
		if code, _, _ := r.call(a, "integration.connect.submit", params); code != "invalid_argument" {
			t.Errorf("method %s: code %q, want invalid_argument", method, code)
		}
	}
	if n := r.count(`SELECT COUNT(*) FROM secrets`); n != 0 {
		t.Errorf("%d secrets stored by refused calls, want none", n)
	}
	// 8,192 characters is still accepted.
	r.connect(a, "member", strings.Repeat("a.", 4096))
}

func TestF24_A2_disconnectRemovesRowsAndNothingLeaks(t *testing.T) {
	r := newS2M24(t, s2m24Opts{})
	a, b := r.member("member"), r.member("member")
	r.connect(a, "member", r.good)
	other := r.secrets.Add(t, "second token", "tok.other.fixture.0003")
	r.connect(b, "member", other)

	// A check that fails while connected keeps a message without the token, and the value is
	// no longer given out.
	r.accept("tok.revoked")
	r.clk.Advance(61 * time.Second)
	r.call(a, "integration.list", `{}`)
	st, _, err := r.store.Get(context.Background(), s2m24ID, integration.ScopeMember, a.member)
	if err != nil || st.Status != integration.StatusError {
		t.Fatalf("state = %q (%v), want error", st.Status, err)
	}
	if s2m24HasToken(r.env(a, terminal.KindShell)) {
		t.Error("an integration that is not connected gives its values out")
	}

	if code, _, _ := r.call(a, "integration.disconnect", `{"id":"stubsecret","scope":"member"}`); code != "" {
		t.Fatalf("disconnect: %q", code)
	}
	if n := r.count(`SELECT COUNT(*) FROM secrets`); n != 2 {
		t.Errorf("%d secrets left, want only the other member's two", n)
	}
	if s2m24HasToken(r.env(a, terminal.KindShell)) {
		t.Error("the token is still given out after disconnect")
	}
	if !slices.Contains(r.env(b, terminal.KindShell), "STUB_TOKEN="+other) {
		t.Error("disconnect removed another member's values")
	}
	st, _, err = r.store.Get(context.Background(), s2m24ID, integration.ScopeMember, a.member)
	if err != nil || st.Status != integration.StatusInstalled {
		t.Errorf("state after disconnect = %q (%v), want installed", st.Status, err)
	}
	r.searchLeaks()
}

func (r *s2m24) status(scope integration.Scope, scopeID string) integration.ConnStatus {
	r.t.Helper()
	st, ok, err := r.store.Get(context.Background(), s2m24ID, scope, scopeID)
	if err != nil || !ok {
		r.t.Fatalf("state row: found %v, %v", ok, err)
	}
	return st.Status
}

func TestF24_A2_rowInErrorRecoversWhenTheToolAcceptsTheStoredTokenAgain(t *testing.T) {
	r := newS2M24(t, s2m24Opts{})
	a := r.member("member")
	r.connect(a, "member", r.good)

	r.accept("tok.revoked")
	r.clk.Advance(61 * time.Second)
	r.call(a, "integration.list", `{}`)
	if got := r.status(integration.ScopeMember, a.member); got != integration.StatusError {
		t.Fatalf("state = %q, want error", got)
	}

	r.accept(r.good)
	r.clk.Advance(61 * time.Second)
	r.call(a, "integration.list", `{}`)
	if got := r.status(integration.ScopeMember, a.member); got != integration.StatusConnected {
		t.Errorf("state = %q, want connected again", got)
	}
	if !r.toolAccepts(a) {
		t.Error("the recovered connection does not give its token out")
	}
}

func TestF24_A2_serverScopeCheckNeverSeesAMembersToken(t *testing.T) {
	r := newS2M24(t, s2m24Opts{})
	a := r.member("member")
	r.connect(a, "member", r.good)
	server, err := r.store.ServerScopeID(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// A shared row with nothing stored for it: the tool accepts only the member's token.
	if err := r.store.Set(context.Background(), integration.State{
		IntegrationID: s2m24ID, Scope: integration.ScopeServer, ScopeID: server, Status: integration.StatusConnected,
	}); err != nil {
		t.Fatal(err)
	}

	r.clk.Advance(61 * time.Second)
	r.call(a, "integration.list", `{}`)
	if got := r.status(integration.ScopeServer, server); got != integration.StatusError {
		t.Errorf("server state = %q, want error", got)
	}
	if got := r.status(integration.ScopeMember, a.member); got != integration.StatusConnected {
		t.Errorf("member state = %q, want connected", got)
	}
}

func TestF24_A2_disconnectWithTheSwitchOffStillDeletesTheStoredRows(t *testing.T) {
	r := newS2M24(t, s2m24Opts{off: true})
	a := r.member("member")
	// What is left when the switch is turned off after a sign-in.
	if _, err := r.vault.Put(context.Background(), vault.Scope("member"), a.member, s2m24ID+"/STUB_TOKEN", r.good); err != nil {
		t.Fatal(err)
	}
	if err := r.store.Set(context.Background(), integration.State{
		IntegrationID: s2m24ID, Scope: integration.ScopeMember, ScopeID: a.member, Status: integration.StatusConnected,
	}); err != nil {
		t.Fatal(err)
	}

	if code, _, _ := r.call(a, "integration.disconnect", `{"id":"stubsecret","scope":"member"}`); code != "" {
		t.Fatalf("disconnect: %q", code)
	}
	if n := r.count(`SELECT COUNT(*) FROM secrets`); n != 0 {
		t.Errorf("%d secrets left, want none", n)
	}
	r.searchLeaks()
}

func TestF24_A2_serverValuesAreJoinedMembersWinAndViewersGetNone(t *testing.T) {
	r := newS2M24(t, s2m24Opts{})
	admin, a, b, viewer := r.member("admin"), r.member("member"), r.member("member"), r.member("viewer")
	shared := r.secrets.Add(t, "shared token", "tok.shared.fixture.0004")

	r.accept(shared)
	if code, _, _ := r.submit(a, "server", s2m24Values(shared)); code != "permission_denied" {
		t.Fatalf("a member submitting for the server: code %q, want permission_denied", code)
	}
	r.connect(admin, "server", shared)
	r.connect(a, "member", r.good)

	for name, want := range map[string]struct {
		p     *s56Principal
		token string
	}{"the member's own wins": {a, r.good}, "the server's otherwise": {b, shared}, "a viewer": {viewer, ""}} {
		got, err := r.values.For(context.Background(), want.p.member)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got["STUB_TOKEN"] != want.token {
			t.Errorf("%s: the token is not the expected one", name)
		}
	}
	if got, err := r.values.For(context.Background(), r.gen.ULID()); err != nil || len(got) != 0 {
		t.Errorf("an unknown member gets %d values (%v), want none", len(got), err)
	}
	r.searchLeaks()
}

func TestF24_A2_manifestWithoutStatusCommandConnectsWithoutATrial(t *testing.T) {
	r := newS2M24(t, s2m24Opts{noStatus: true})
	a := r.member("member")
	r.connect(a, "member", r.good)
	if !slices.Contains(r.env(a, terminal.KindShell), "STUB_TOKEN="+r.good) {
		t.Error("the token is not given out")
	}
}

func TestF24_A2_submitWithoutAuditRecorderStoresNothing(t *testing.T) {
	r := newS2M24(t, s2m24Opts{noAudit: true})
	a := r.member("member")
	if code, _, _ := r.submit(a, "member", s2m24Values(r.good)); code != "unavailable" {
		t.Fatalf("code = %q, want unavailable", code)
	}
	if n := r.count(`SELECT COUNT(*) FROM secrets`); n != 0 {
		t.Errorf("%d secrets stored, want none", n)
	}
}

func TestF24_A2_connectStartAnswersFieldsOnlyWithTheSwitchOn(t *testing.T) {
	const start = `{"id":"stubsecret","method":"token"}`

	on := newS2M24(t, s2m24Opts{})
	code, _, result := on.call(on.member("member"), "integration.connect.start", start)
	want := `{"fields":[{"key":"STUB_TOKEN","label":"API token","secret":true},{"key":"STUB_ACCOUNT","label":"Account ID","secret":false}]}`
	if code != "" || string(result) != want {
		t.Errorf("switch on: code %q, result %s, want the fields", code, result)
	}

	off := newS2M24(t, s2m24Opts{off: true})
	a := off.member("member")
	if code, _, _ := off.call(a, "integration.connect.start", start); code != "failed_precondition" {
		t.Errorf("switch off, connect.start: code %q, want failed_precondition", code)
	}
	if code, _, _ := off.submit(a, "member", s2m24Values(off.good)); code != "unavailable" {
		t.Errorf("switch off, submit: code %q, want unavailable", code)
	}
	if n := off.count(`SELECT COUNT(*) FROM secrets`); n != 0 {
		t.Errorf("%d secrets stored with the switch off", n)
	}
}
