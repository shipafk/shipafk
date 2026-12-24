package integration_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/shipafk/shipafk/integrations"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/testkit"
)

var s54T0 = time.UnixMilli(1765000000000).UTC()

// s54 is the fixture of the S54 tests: a temp database, a fake clock, a data directory.
type s54 struct {
	t       *testing.T
	db      *sql.DB
	clk     *clock.Fake
	gen     *id.Generator
	store   *integration.Store
	data    string
	secrets *testkit.Secrets
}

func newS54(t *testing.T) *s54 {
	t.Helper()
	clk := clock.NewFake(s54T0)
	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return &s54{
		t: t, db: db, clk: clk, gen: id.NewGenerator(clk.Now),
		store: integration.NewStore(db, clk), data: t.TempDir(), secrets: testkit.NewSecrets(),
	}
}

// member seeds a synthetic member row and returns its id.
func (f *s54) member(role string) string {
	f.t.Helper()
	mid := f.gen.ULID()
	if _, err := f.db.Exec(`INSERT INTO members(id, display_name, role, created_at) VALUES (?,?,?,?)`,
		mid, "m-"+role, role, s54T0.UnixMilli()); err != nil {
		f.t.Fatalf("seed member: %v", err)
	}
	return mid
}

func (f *s54) set(st integration.State) {
	f.t.Helper()
	if err := f.store.Set(context.Background(), st); err != nil {
		f.t.Fatalf("Set(%s/%s): %v", st.IntegrationID, st.Scope, err)
	}
}

func (f *s54) get(integrationID string, scope integration.Scope, scopeID string) (integration.State, bool) {
	f.t.Helper()
	st, ok, err := f.store.Get(context.Background(), integrationID, scope, scopeID)
	if err != nil {
		f.t.Fatalf("Get(%s/%s): %v", integrationID, scope, err)
	}
	return st, ok
}

// bundled returns the bundled manifest with the given id.
func s54Bundled(t *testing.T, id string) integration.Manifest {
	t.Helper()
	for _, m := range integration.Load(integrations.FS, "", nil) {
		if m.ID == id {
			return m
		}
	}
	t.Fatalf("bundled manifest %q not found", id)
	return integration.Manifest{}
}

func s54EnvMap(env []string) map[string]string {
	out := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		out[k] = v
	}
	return out
}

func s54Provider(f *s54, values func(context.Context, string) (map[string]string, error), ms ...integration.Manifest) *integration.EnvProvider {
	return integration.NewEnvProvider(integration.EnvConfig{
		DataDir: f.data, Manifests: func() []integration.Manifest { return ms }, State: f.store, Values: values,
	})
}

func samePath(a, b string) bool { return filepath.Clean(a) == filepath.Clean(b) }

// stubDir makes a directory of stub tools on PATH.
func s54Stubs(t *testing.T, specs map[string]testkit.StubSpec) string {
	t.Helper()
	dir := t.TempDir()
	for name, spec := range specs {
		testkit.StubTool(t, dir, name, spec)
	}
	testkit.UsePath(t, dir)
	return dir
}

// F-24 AC5 (precursor): one row per (integration, scope, scope_id) in integration_state;
// Set replaces and stamps checked_at from the clock; values outside SPEC 5.1 store nothing.
func TestF24_A5_statePersistsPerIntegrationScopeAndScopeID(t *testing.T) {
	f := newS54(t)
	ctx := context.Background()
	a, b := f.member("owner"), f.member("member")

	if _, ok := f.get("github", integration.ScopeMember, a); ok {
		t.Fatal("Get on an empty table reported a row")
	}
	f.set(integration.State{IntegrationID: "github", Scope: integration.ScopeMember, ScopeID: a,
		InstalledVer: "2.59.0", Status: integration.StatusConnected, Identity: "octocat", Detail: "ok"})
	got, ok := f.get("github", integration.ScopeMember, a)
	if !ok {
		t.Fatal("row not found after Set")
	}
	if got.InstalledVer != "2.59.0" || got.Status != integration.StatusConnected || got.Identity != "octocat" || got.Detail != "ok" {
		t.Errorf("round trip lost fields: %+v", got)
	}
	if got.CheckedAt.UnixMilli() != s54T0.UnixMilli() {
		t.Errorf("CheckedAt = %v, want the clock's %v", got.CheckedAt, s54T0)
	}
	var stored string
	if err := f.db.QueryRow(`SELECT status FROM integration_state WHERE integration_id=? AND scope=? AND scope_id=?`,
		"github", "member", a).Scan(&stored); err != nil || stored != "connected" {
		t.Errorf("integration_state row = %q, %v; want connected", stored, err)
	}

	// The same key again replaces the row and moves checked_at.
	f.clk.Advance(time.Minute)
	f.set(integration.State{IntegrationID: "github", Scope: integration.ScopeMember, ScopeID: a,
		Status: integration.StatusError, Detail: "token expired"})
	got, _ = f.get("github", integration.ScopeMember, a)
	if got.Status != integration.StatusError || got.Detail != "token expired" || got.Identity != "" || got.InstalledVer != "" {
		t.Errorf("replace did not replace every field: %+v", got)
	}
	if got.CheckedAt.UnixMilli() != s54T0.Add(time.Minute).UnixMilli() {
		t.Errorf("CheckedAt after replace = %v, want %v", got.CheckedAt, s54T0.Add(time.Minute))
	}

	// Another member, the server scope and another integration are other rows.
	f.set(integration.State{IntegrationID: "github", Scope: integration.ScopeMember, ScopeID: b, Status: integration.StatusInstalled})
	f.set(integration.State{IntegrationID: "github", Scope: integration.ScopeServer, ScopeID: "srv-1", Status: integration.StatusConnected})
	f.set(integration.State{IntegrationID: "other", Scope: integration.ScopeMember, ScopeID: a, Status: integration.StatusMissing})
	all, err := f.store.List(ctx)
	if err != nil || len(all) != 4 {
		t.Fatalf("List = %d rows, %v; want 4", len(all), err)
	}
	if g, _ := f.get("github", integration.ScopeMember, b); g.Status != integration.StatusInstalled {
		t.Errorf("member b row = %q, want installed", g.Status)
	}
	if g, _ := f.get("github", integration.ScopeMember, a); g.Status != integration.StatusError {
		t.Errorf("member a row changed by other keys: %q", g.Status)
	}
	// A second Store on the same database sees the rows: nothing is held in memory only.
	again := integration.NewStore(f.db, f.clk)
	if l, err := again.List(ctx); err != nil || len(l) != 4 {
		t.Errorf("a new Store lists %d rows, %v; want 4", len(l), err)
	}

	// Values outside the SPEC 5.1 enums are refused and store nothing.
	if err := f.store.Set(ctx, integration.State{IntegrationID: "x", Scope: integration.ScopeMember, ScopeID: a, Status: "disconnected"}); err == nil {
		t.Error("Set accepted the status disconnected, which SPEC 5.1 does not allow")
	}
	if err := f.store.Set(ctx, integration.State{IntegrationID: "x", Scope: "project", ScopeID: a, Status: integration.StatusInstalled}); err == nil {
		t.Error("Set accepted the scope project")
	}
	if _, ok := f.get("x", integration.ScopeMember, a); ok {
		t.Error("a refused Set stored a row")
	}
}

// F-24 AC5 (precursor): the scope id of the server scope is the meta server id (SPEC 5.1).
func TestF24_A5_serverScopeIDIsMetaServerID(t *testing.T) {
	f := newS54(t)
	ctx := context.Background()
	var n int
	if err := f.db.QueryRow(`SELECT count(*) FROM meta WHERE key='server_id'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		if got, err := f.store.ServerScopeID(ctx); err == nil {
			t.Errorf("ServerScopeID with no server id in meta = %q, want an error", got)
		}
	}
	want := f.gen.ULID()
	if _, err := f.db.Exec(`INSERT OR REPLACE INTO meta(key, value) VALUES ('server_id', ?)`, want); err != nil {
		t.Fatal(err)
	}
	if got, err := f.store.ServerScopeID(ctx); err != nil || got != want {
		t.Errorf("ServerScopeID = %q, %v; want the meta server id %q", got, err, want)
	}
}

// F-24 AC3 (precursor): ${member_dir} expands to <data>/members/<member_id> for each
// member, in the bundled github manifest's GH_CONFIG_DIR, and a member's terminals carry
// that member's directory and no other member's. The Owner is a member like any other.
func TestF24_A3_envExpansionMemberDirPerMember(t *testing.T) {
	f := newS54(t)
	ctx := context.Background()
	gh := s54Bundled(t, "github")
	owner, other := f.member("owner"), f.member("member")
	for _, m := range []string{owner, other} {
		f.set(integration.State{IntegrationID: "github", Scope: integration.ScopeMember, ScopeID: m, Status: integration.StatusConnected, Identity: "u"})
	}
	p := s54Provider(f, nil, gh)

	for _, c := range []struct{ who, notWho string }{{owner, other}, {other, owner}, {owner, other}} {
		env, err := p.Env(ctx, c.who, terminal.KindShell)
		if err != nil {
			t.Fatalf("Env(%s): %v", c.who, err)
		}
		m := s54EnvMap(env)
		want := filepath.Join(f.data, "members", c.who, "gh")
		if !samePath(m["GH_CONFIG_DIR"], want) {
			t.Errorf("GH_CONFIG_DIR = %q, want %q", m["GH_CONFIG_DIR"], want)
		}
		if m["GIT_CONFIG_COUNT"] != "2" {
			t.Errorf("GIT_CONFIG_COUNT = %q, want the manifest's 2", m["GIT_CONFIG_COUNT"])
		}
		joined := strings.Join(env, "\n")
		if strings.Contains(joined, c.notWho) {
			t.Errorf("the env of %s names the other member %s", c.who, c.notWho)
		}
		if strings.Contains(joined, "${") {
			t.Errorf("an unexpanded variable reached the env: %q", joined)
		}
	}

	// The same expansion through the functions: the directory is under <data>/members.
	dir, err := integration.MemberDir(f.data, owner)
	if err != nil || !samePath(dir, filepath.Join(f.data, "members", owner)) {
		t.Errorf("MemberDir = %q, %v", dir, err)
	}
	out, err := integration.ExpandEnv(f.data, owner, map[string]string{"A": "${member_dir}/x", "B": "plain"})
	if err != nil || !samePath(out["A"], filepath.Join(f.data, "members", owner, "x")) || out["B"] != "plain" {
		t.Errorf("ExpandEnv = %v, %v", out, err)
	}
}

// F-24 AC3 (precursor): the login terminal gets the member's env before anything is
// connected (nothing stored, or only installed), so the tool's own sign-in lands in the
// member's directory; and still never another member's.
func TestF24_A3_loginTerminalGetsMemberEnvBeforeConnected(t *testing.T) {
	f := newS54(t)
	ctx := context.Background()
	gh := s54Bundled(t, "github")
	a, b := f.member("owner"), f.member("member")
	p := s54Provider(f, nil, gh)

	check := func(when string) {
		t.Helper()
		for _, c := range []struct{ who, notWho string }{{a, b}, {b, a}} {
			env, err := p.Env(ctx, c.who, terminal.KindLogin)
			if err != nil {
				t.Fatalf("%s: Env(login): %v", when, err)
			}
			if got, want := s54EnvMap(env)["GH_CONFIG_DIR"], filepath.Join(f.data, "members", c.who, "gh"); !samePath(got, want) {
				t.Errorf("%s: login GH_CONFIG_DIR = %q, want %q", when, got, want)
			}
			if strings.Contains(strings.Join(env, "\n"), c.notWho) {
				t.Errorf("%s: the login env of %s names member %s", when, c.who, c.notWho)
			}
		}
	}
	check("no state row")
	f.set(integration.State{IntegrationID: "github", Scope: integration.ScopeMember, ScopeID: a, Status: integration.StatusInstalled})
	f.set(integration.State{IntegrationID: "github", Scope: integration.ScopeMember, ScopeID: b, Status: integration.StatusMissing})
	check("installed or missing")
}

// F-24 AC3 (precursor): no other variable expands, an unknown ${...} is an error and never
// passes through, and a hostile member id cannot leave <data>/members. Errors carry no value.
func TestF24_A3_envExpansionRejectsUnknownVariableAndHostileMemberID(t *testing.T) {
	f := newS54(t)
	good := f.gen.ULID()

	if out, err := integration.ExpandEnv(f.data, good, map[string]string{"H": "$HOME/x", "M": "$member_dir"}); err != nil || out["H"] != "$HOME/x" || out["M"] != "$member_dir" {
		t.Errorf("a $NAME without braces must stay literal: %v, %v", out, err)
	}
	secret := f.secrets.New(t, "value next to an unknown variable")
	for _, v := range []string{"${HOME}/x", "${member_dir}${other}", "${}", "tok-" + secret + "${nope}", "${MEMBER_DIR}"} {
		out, err := integration.ExpandEnv(f.data, good, map[string]string{"K": v})
		if err == nil {
			t.Errorf("ExpandEnv(%.12q...) = %v, want an error for the unknown variable", v, out)
			continue
		}
		if out != nil {
			t.Errorf("ExpandEnv returned a map next to its error: %v", out)
		}
		f.secrets.AssertAbsent(t, "ExpandEnv error", []byte(err.Error()))
	}

	hostile := []string{"", ".", "..", "../x", "..\\x", "a/b", `a\b`, strings.Repeat("A", 25) + "/", "x\x00y", " ", strings.ToLower(good), good + "/..", "/" + good}
	p := s54Provider(f, nil, s54Bundled(t, "github"))
	for _, h := range hostile {
		if dir, err := integration.MemberDir(f.data, h); err == nil {
			t.Errorf("MemberDir(%q) = %q, want an error", h, dir)
		}
		if _, err := integration.ExpandEnv(f.data, h, map[string]string{"K": "${member_dir}/x"}); err == nil {
			t.Errorf("ExpandEnv accepted the member id %q", h)
		}
		if _, err := p.Env(context.Background(), h, terminal.KindLogin); err == nil {
			t.Errorf("Env accepted the member id %q", h)
		}
	}
	dir, err := integration.MemberDir(f.data, good)
	if err != nil || !strings.HasPrefix(filepath.Clean(dir), filepath.Join(f.data, "members")+string(filepath.Separator)) {
		t.Errorf("MemberDir of a valid id = %q, %v; want a path under <data>/members", dir, err)
	}
}

// F-24 AC2 (mechanism only; the AC is M5 and manual): a token-like value set for member A
// reaches A's terminals and is absent from member B's, for every terminal kind, in any
// call order. The Owner has no special case: A is the owner and B an ordinary member.
func TestF24_A2_memberEnvIsolationMechanism(t *testing.T) {
	f := newS54(t)
	ctx := context.Background()
	a, b := f.member("owner"), f.member("member")
	token := f.secrets.New(t, "member A token")
	values := func(_ context.Context, memberID string) (map[string]string, error) {
		if memberID == a {
			return map[string]string{"SERVICE_API_TOKEN": token, "SERVICE_ACCOUNT_ID": "acct-a"}, nil
		}
		return nil, nil
	}
	gh := s54Bundled(t, "github")
	for _, m := range []string{a, b} {
		f.set(integration.State{IntegrationID: "github", Scope: integration.ScopeMember, ScopeID: m, Status: integration.StatusConnected})
	}
	p := s54Provider(f, values, gh)
	kinds := []terminal.Kind{terminal.KindShell, terminal.KindAgent, terminal.KindLogin, terminal.KindAction, terminal.KindService}

	for round := 0; round < 2; round++ {
		for _, k := range kinds {
			envB, err := p.Env(ctx, b, k)
			if err != nil {
				t.Fatalf("Env(b, %s): %v", k, err)
			}
			f.secrets.AssertAbsent(t, "member B env, kind "+string(k), []byte(strings.Join(envB, "\n")))
			if _, has := s54EnvMap(envB)["SERVICE_API_TOKEN"]; has {
				t.Errorf("member B (kind %s) has member A's variable SERVICE_API_TOKEN", k)
			}
			if _, has := s54EnvMap(envB)["SERVICE_ACCOUNT_ID"]; has {
				t.Errorf("member B (kind %s) has member A's variable SERVICE_ACCOUNT_ID", k)
			}
			envA, err := p.Env(ctx, a, k)
			if err != nil {
				t.Fatalf("Env(a, %s): %v", k, err)
			}
			if k == terminal.KindShell {
				if got := s54EnvMap(envA)["SERVICE_API_TOKEN"]; got != token {
					t.Errorf("member A's shell env lacks its own token")
				}
				if got := s54EnvMap(envA)["SERVICE_ACCOUNT_ID"]; got != "acct-a" {
					t.Errorf("member A's shell env lacks its own account id")
				}
			}
			if k == terminal.KindLogin {
				for _, name := range []string{"SERVICE_API_TOKEN", "SERVICE_ACCOUNT_ID"} {
					if _, has := s54EnvMap(envA)[name]; has {
						t.Errorf("member A's login env has the variable %s", name)
					}
				}
			}
		}
	}

	// A failing value source fails the call, and its error carries no value.
	failing := s54Provider(f, func(context.Context, string) (map[string]string, error) {
		return nil, context.DeadlineExceeded
	}, gh)
	if _, err := failing.Env(ctx, a, terminal.KindShell); err == nil {
		t.Error("Env hid a failing value source")
	}
}

// F-24 AC5 (precursor): detect reports missing, with no error, for a missing binary and for
// a version below min_version; it finds the version with version_regex; versions compare as
// dotted numbers; and a refresh of a missing tool stores missing without running status.
func TestF24_A5_detectMissingOrBelowMinVersion(t *testing.T) {
	ctx := context.Background()
	dir := s54Stubs(t, map[string]testkit.StubSpec{
		"probenew": {Stdout: "probe version 2.3.4 (build 9)\n"},
		"probeold": {Stdout: "probe version 1.9.0\n"},
		"probe10":  {Stdout: "probe version 2.10.0\n"},
		"authok":   {Stdout: "Logged in as octocat\n"},
	})
	d := func(tool, min string) integration.Detect {
		return integration.Detect{Command: []string{tool, "--version"}, VersionRegex: `version (\d+\.\d+\.\d+)`, MinVersion: min}
	}
	for _, c := range []struct {
		name    string
		d       integration.Detect
		status  integration.ConnStatus
		version string
	}{
		{"at or above the minimum", d("probenew", "2.0.0"), integration.StatusInstalled, "2.3.4"},
		{"no minimum", d("probeold", ""), integration.StatusInstalled, "1.9.0"},
		{"dotted numbers, not text (2.10.0 >= 2.9.0)", d("probe10", "2.9.0"), integration.StatusInstalled, "2.10.0"},
		{"below the minimum", d("probeold", "2.0.0"), integration.StatusMissing, ""},
		{"binary not on PATH", d("no-such-tool-for-s54", "2.0.0"), integration.StatusMissing, ""},
	} {
		got, err := integration.RunDetect(ctx, c.d)
		if err != nil {
			t.Errorf("%s: RunDetect error %v, want none (missing is a status, not an error)", c.name, err)
			continue
		}
		if got.Status != c.status || (c.version != "" && got.Version != c.version) {
			t.Errorf("%s: RunDetect = %+v, want status %q version %q", c.name, got, c.status, c.version)
		}
	}

	for _, c := range []struct {
		a, b string
		want int
	}{
		{"2.10.0", "2.9.9", 1}, {"1.2.3", "1.2.3", 0}, {"4.0", "4.0.0", 0}, {"1.9.0", "2.0.0", -1}, {"10.0.0", "9.0.0", 1}, {"1.2.4", "1.2.3", 1},
	} {
		if got, err := integration.CompareVersions(c.a, c.b); err != nil || got != c.want {
			t.Errorf("CompareVersions(%q, %q) = %d, %v; want %d", c.a, c.b, got, err, c.want)
		}
	}
	for _, bad := range [][2]string{{"1.x", "1.0"}, {"", "1.0"}, {"1.0", "abc"}} {
		if _, err := integration.CompareVersions(bad[0], bad[1]); err == nil {
			t.Errorf("CompareVersions(%q, %q) accepted a non-numeric version", bad[0], bad[1])
		}
	}

	// Through a refresh: too old is stored as missing and status is never run.
	f := newS54(t)
	chk := integration.NewChecker(f.store, f.clk)
	m := integration.Manifest{ID: "fake", Name: "Fake", Detect: d("probeold", "2.0.0"),
		Auth: integration.Auth{Status: integration.Status{Command: []string{"authok"}, IdentityRegex: `as (\S+)`}}}
	mem := f.member("member")
	st, err := chk.Check(context.Background(), m, integration.ScopeMember, mem, nil)
	if err != nil || st.Status != integration.StatusMissing {
		t.Fatalf("Check of a too old tool = %+v, %v; want missing", st, err)
	}
	if got, ok := f.get("fake", integration.ScopeMember, mem); !ok || got.Status != integration.StatusMissing {
		t.Errorf("stored row = %+v, %v; want missing", got, ok)
	}
	if calls := testkit.Calls(t, dir, "authok"); len(calls) != 0 {
		t.Errorf("status ran for a missing tool: %v", calls)
	}
	// Found and signed in: connected, with the detected version and the identity.
	m.Detect = d("probenew", "2.0.0")
	st, err = chk.Check(context.Background(), m, integration.ScopeMember, mem, nil)
	if err != nil || st.Status != integration.StatusConnected || st.InstalledVer != "2.3.4" || st.Identity != "octocat" {
		t.Errorf("Check of a signed-in tool = %+v, %v; want connected, 2.3.4, octocat", st, err)
	}
}

// F-24 AC5 (precursor): a failing status shows error with the tool's message only when the
// integration was connected before (or is already error); a never-connected integration
// stays installed (not error); the row is per member.
func TestF24_A5_statusErrorOnlyAfterPriorConnected(t *testing.T) {
	ctx := context.Background()
	s54Stubs(t, map[string]testkit.StubSpec{
		"authok":   {Stdout: "Logged in as octocat\n"},
		"authfail": {Stderr: "not logged in: run the sign-in again\n", Exit: 1},
		"authtwo":  {Stdout: "Logged in as dev\n", Exit: 2},
	})
	f := newS54(t)
	chk := integration.NewChecker(f.store, f.clk)
	manifest := func(tool string, okExit int) integration.Manifest {
		return integration.Manifest{ID: "fake", Name: "Fake", Auth: integration.Auth{Status: integration.Status{
			Command: []string{tool}, OKExit: okExit, IdentityRegex: `as (\S+)`}}}
	}
	prior, fresh := f.member("owner"), f.member("member")

	// Never connected, status fails: installed, no error status, and the message is kept.
	st, err := chk.Check(ctx, manifest("authfail", 0), integration.ScopeMember, fresh, nil)
	if err != nil || st.Status != integration.StatusInstalled {
		t.Fatalf("never-connected + failing status = %+v, %v; want installed", st, err)
	}
	if got, _ := f.get("fake", integration.ScopeMember, fresh); got.Status != integration.StatusInstalled {
		t.Errorf("stored status = %q, want installed", got.Status)
	}

	// Signed in: connected with the identity.
	st, err = chk.Check(ctx, manifest("authok", 0), integration.ScopeMember, prior, nil)
	if err != nil || st.Status != integration.StatusConnected || st.Identity != "octocat" {
		t.Fatalf("signed-in status = %+v, %v; want connected as octocat", st, err)
	}
	// ok_exit is the one accepted exit code: 2 passes when ok_exit is 2, and not when it is 0.
	if st, _ = chk.Check(ctx, manifest("authtwo", 2), integration.ScopeMember, prior, nil); st.Status != integration.StatusConnected || st.Identity != "dev" {
		t.Errorf("exit 2 with ok_exit 2 = %+v, want connected as dev", st)
	}
	if st, _ = chk.Check(ctx, manifest("authtwo", 0), integration.ScopeMember, prior, nil); st.Status != integration.StatusError {
		t.Errorf("exit 2 with ok_exit 0 after connected = %q, want error", st.Status)
	}

	// Connected before, status now fails: error with the tool's message, stored.
	f.set(integration.State{IntegrationID: "fake", Scope: integration.ScopeMember, ScopeID: prior, Status: integration.StatusConnected, Identity: "octocat"})
	f.clk.Advance(time.Minute)
	st, err = chk.Check(ctx, manifest("authfail", 0), integration.ScopeMember, prior, nil)
	if err != nil || st.Status != integration.StatusError || !strings.Contains(st.Detail, "not logged in") {
		t.Fatalf("connected + failing status = %+v, %v; want error with the tool's message", st, err)
	}
	if got, _ := f.get("fake", integration.ScopeMember, prior); got.Status != integration.StatusError || !strings.Contains(got.Detail, "not logged in") {
		t.Errorf("stored row = %+v, want error with the message", got)
	}
	// Still failing on the next refresh: the error stays until the user reconnects.
	if st, _ = chk.Check(ctx, manifest("authfail", 0), integration.ScopeMember, prior, nil); st.Status != integration.StatusError {
		t.Errorf("a second failing refresh = %q, want error to stay", st.Status)
	}
	// The other member's row is not touched by the first member's history.
	if got, _ := f.get("fake", integration.ScopeMember, fresh); got.Status != integration.StatusInstalled {
		t.Errorf("the other member's row = %q, want installed", got.Status)
	}
	// Signed in again: connected.
	if st, _ = chk.Check(ctx, manifest("authok", 0), integration.ScopeMember, prior, nil); st.Status != integration.StatusConnected {
		t.Errorf("after signing in again = %q, want connected", st.Status)
	}
}

// F-24 AC5 (precursor): the tool's message is the detail, capped at 1 KiB (valid UTF-8),
// with the values of secret-looking environment variables and token-shaped strings removed
// BEFORE the cap, so no fragment of a secret straddling the cap survives; nothing is
// stored or returned with a secret in it.
func TestF24_A5_detailCappedAt1KiBAndScrubbed(t *testing.T) {
	ctx := context.Background()
	f := newS54(t)
	apiToken := f.secrets.New(t, "env API token")
	apiSecret := f.secrets.New(t, "env secret")
	apiPass := f.secrets.New(t, "env password")
	apiKey := f.secrets.New(t, "env api key")
	ghp := f.secrets.Add(t, "ghp token", "ghp_"+"aB3dE5gH7jK9mN1pQ3sT5vW7yZ9bD1fH3jLo")
	pat := f.secrets.Add(t, "fine grained token", "github_pat_11ABCDEFG0abcdefghij12_"+strings.Repeat("kLmNoPqRsT", 6)[:59])
	env := []string{
		"SERVICE_API_TOKEN=" + apiToken, "SERVICE_SECRET=" + apiSecret, "DB_PASSWORD=" + apiPass, "VENDOR_API_KEY=" + apiKey,
		"SERVICE_ACCOUNT_ID=acct-77",
	}

	short := "status failed: " + apiToken + " and " + apiSecret + " and " + apiPass + " and " + apiKey + " and " + ghp + " and " + pat + "\n"
	// The secret starts before byte 1024 and ends after it: a cap applied first would leave its head.
	long := "x" + strings.Repeat("é", 495) + " " + apiToken + " " + ghp + strings.Repeat("é", 700)
	s54Stubs(t, map[string]testkit.StubSpec{
		"outshort": {Stdout: short, Exit: 1}, "errshort": {Stderr: short, Exit: 1},
		"outlong": {Stdout: long, Exit: 1}, "errlong": {Stderr: long, Exit: 1},
	})
	spec := func(tool string) integration.Status {
		return integration.Status{Command: []string{tool}, IdentityRegex: `as (\S+)`}
	}
	assertClean := func(name, detail string) {
		t.Helper()
		f.secrets.AssertAbsent(t, name+" detail", []byte(detail))
		if strings.Contains(detail, testkit.FixturePrefix) || strings.Contains(detail, "ghp_") || strings.Contains(detail, "github_pat_") {
			t.Errorf("%s: a fragment of a secret or token is left in the detail", name)
		}
		if len(detail) > integration.DetailMax {
			t.Errorf("%s: detail is %d bytes, want at most %d", name, len(detail), integration.DetailMax)
		}
		if !utf8.ValidString(detail) {
			t.Errorf("%s: the cap cut a character in two", name)
		}
	}
	for _, tool := range []string{"outshort", "errshort", "outlong", "errlong"} {
		res, err := integration.RunStatus(ctx, f.clk, spec(tool), env)
		if err != nil {
			t.Fatalf("%s: RunStatus: %v", tool, err)
		}
		if res.OK {
			t.Errorf("%s: exit 1 reported ok", tool)
		}
		assertClean(tool, res.Detail)
		if strings.HasSuffix(tool, "short") && !strings.Contains(res.Detail, "status failed") {
			t.Errorf("%s: the tool's message is gone from the detail: %q", tool, res.Detail)
		}
		if strings.HasSuffix(tool, "long") && !strings.HasPrefix(res.Detail, "x"+strings.Repeat("é", 100)) {
			t.Errorf("%s: the detail does not start with the tool's message", tool)
		}
	}
	if res, _ := integration.RunStatus(ctx, f.clk, spec("outlong"), env); len(res.Detail) < 900 {
		t.Errorf("a long message was cut to %d bytes, want it kept up to the cap", len(res.Detail))
	}

	// Through a refresh of a connected integration, the stored row carries the same detail.
	mem := f.member("member")
	f.set(integration.State{IntegrationID: "fake", Scope: integration.ScopeMember, ScopeID: mem, Status: integration.StatusConnected})
	chk := integration.NewChecker(f.store, f.clk)
	m := integration.Manifest{ID: "fake", Name: "Fake", Auth: integration.Auth{Status: spec("outlong")}}
	st, err := chk.Check(ctx, m, integration.ScopeMember, mem, env)
	if err != nil || st.Status != integration.StatusError {
		t.Fatalf("Check = %+v, %v; want error", st, err)
	}
	assertClean("returned state", st.Detail)
	got, _ := f.get("fake", integration.ScopeMember, mem)
	assertClean("stored state", got.Detail)
	var raw sql.NullString
	if err := f.db.QueryRow(`SELECT detail FROM integration_state WHERE integration_id='fake'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	assertClean("integration_state.detail column", raw.String)
}
