package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/terminal"
)

// F-12: the member-scope row of a manifest that names an adapter is answered by
// ServiceConfig.Agent, and EnvConfig.Member keeps members apart. The lookup is a fake with
// neutral names.

const (
	alID      = "stubagent"
	alAdapter = "stubadapter"
	alVar     = "STUB_MEMBER_DIR"
	alFailure = "the stub status could not be read"
)

// alDoc names the program by its bare name everywhere; it is never on PATH.
const alDoc = `{"schema":1,"id":"stubagent","name":"Stub Agent","category":"agent","adapter":"stubadapter",
 "detect":{"command":["stubagent","--version"],"version_regex":"(\\S+)"},
 "auth":{"scope":["member"],
  "methods":[{"id":"interactive","type":"pty","command":["stubagent","login"]}],
  "status":{"command":["stubagent","status"],"ok_exit":0},
  "logout":{"command":["stubagent","logout"]}}}`

// alFake is the lookup. A member whose program ran "logout" under their own environment is
// signed out from then on.
type alFake struct {
	mu      sync.Mutex
	members map[string]integration.AgentMember
	err     error
	log     string // the file the program appends "<argument> <directory>" to
}

func (a *alFake) set(member string, m integration.AgentMember) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.members[member] = m
}

func (a *alFake) fail(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.err = err
}

func (a *alFake) lines() []string {
	b, err := os.ReadFile(a.log)
	if err != nil {
		return nil
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

func (a *alFake) lookup(_ context.Context, adapterID, member string) (integration.AgentMember, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if adapterID != alAdapter {
		return integration.AgentMember{}, false, nil
	}
	if a.err != nil {
		return integration.AgentMember{}, false, a.err
	}
	m := a.members[member]
	for _, kv := range m.Env {
		if dir, ok := strings.CutPrefix(kv, alVar+"="); ok && slices.Contains(a.lines(), "logout "+dir) {
			m.SignedIn, m.Identity = false, ""
		}
	}
	return m, true, nil
}

type alRig struct {
	*s57
	fake *alFake
	path string // the program, outside PATH
}

// newAL is the S57 rig with the agent manifest and, with lookup set, the fake lookup.
func newAL(t *testing.T, lookup bool) *alRig {
	t.Helper()
	f := newS57(t, map[string]string{alID: alDoc})
	dir := t.TempDir()
	name, body := "stubagent", "#!/bin/sh\necho \"$1 $"+alVar+"\" >> \"$0.log\"\n"
	if runtime.GOOS == "windows" {
		name, body = "stubagent.cmd", "@echo off\r\n>>\"%~f0.log\" echo %1 %"+alVar+"%\r\n"
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	fake := &alFake{members: map[string]integration.AgentMember{}, log: path + ".log"}
	cfg := integration.ServiceConfig{
		Store: f.store, Embedded: f.emb, DataDir: f.data, Notifier: f.notes, Clock: f.clk,
		Logger: f.log, Terminals: f.terms,
	}
	initial := integration.Load(f.emb, f.data, f.log)
	cfg.Manifests = func() []integration.Manifest { return initial }
	if lookup {
		cfg.Agent = fake.lookup
	}
	f.router = rpc.NewRouter(f.log)
	f.svc = integration.NewService(cfg)
	f.svc.Register(f.router)
	t.Cleanup(func() { _ = f.svc.Close() })
	return &alRig{s57: f, fake: fake, path: path}
}

func (r *alRig) dirOf(member string) string { return filepath.Join(r.data, "members", member, "own") }

// signedIn is the answer for a signed-in member.
func (r *alRig) signedIn(member, identity string) integration.AgentMember {
	return integration.AgentMember{
		Env: []string{alVar + "=" + r.dirOf(member)}, Path: r.path, Version: "9.9.9",
		SignedIn: true, Identity: identity,
	}
}

func (r *alRig) signedOut(member string) integration.AgentMember {
	m := r.signedIn(member, "")
	m.SignedIn = false
	return m
}

// row is the agent row of p after the 60 s cache has passed.
func (r *alRig) row(p *s56Principal) s56Row {
	r.t.Helper()
	r.clk.Advance(61 * time.Second)
	rows := r.rowsOf(p, alID)
	if len(rows) != 1 {
		r.t.Fatalf("%d rows of the agent, want 1", len(rows))
	}
	return rows[0]
}

func (r *alRig) envProvider(member func(context.Context, string) ([]string, error)) *integration.EnvProvider {
	return integration.NewEnvProvider(integration.EnvConfig{
		DataDir: r.data, Manifests: r.svc.Manifests, State: r.store, Member: member,
	})
}

func alEntries(env []string) []string {
	var out []string
	for _, kv := range env {
		if strings.HasPrefix(kv, alVar+"=") {
			out = append(out, kv)
		}
	}
	return out
}

func TestF12_2_memberSourceReachesEveryTerminalKind(t *testing.T) {
	r := newAL(t, true)
	owner, other := r.principal(rpc.RoleOwner), r.principal(rpc.RoleMember)
	p := r.envProvider(func(_ context.Context, id string) ([]string, error) {
		if id == owner.member {
			return nil, nil
		}
		return []string{alVar + "=" + r.dirOf(id)}, nil
	})
	for _, kind := range []terminal.Kind{terminal.KindLogin, terminal.KindShell, terminal.KindAgent} {
		mine, err := p.Env(context.Background(), owner.member, kind)
		if err != nil || len(alEntries(mine)) != 0 {
			t.Errorf("%s: owner env adds %q (%v), want nothing", kind, alEntries(mine), err)
		}
		theirs, err := p.Env(context.Background(), other.member, kind)
		want := []string{alVar + "=" + r.dirOf(other.member)}
		if err != nil || !slices.Equal(alEntries(theirs), want) {
			t.Errorf("%s: member env = %q (%v), want %q", kind, alEntries(theirs), err, want)
		}
	}
}

func TestF12_2_secondMemberNeverShowsOwnersIdentityAndLogsOutWithTheirOwnEnvironment(t *testing.T) {
	r := newAL(t, true)
	owner, other := r.principal(rpc.RoleOwner), r.principal(rpc.RoleMember)
	r.fake.set(owner.member, r.signedIn(owner.member, "owner@example.com"))
	r.fake.set(other.member, r.signedOut(other.member))

	if row := r.row(owner); row.Status != "connected" || s56Str(row.Identity) != "owner@example.com" {
		t.Fatalf("owner row = %+v", row)
	}
	if row := r.row(other); row.Status != "installed" || row.Identity != nil {
		t.Fatalf("a member who is not signed in shows %+v", row)
	}
	r.fake.set(other.member, r.signedIn(other.member, "other@example.com"))
	if row := r.row(other); s56Str(row.Identity) != "other@example.com" {
		t.Fatalf("member row = %+v", row)
	}

	if a := r.call(other, "integration.disconnect", `{"id":"stubagent","scope":"member"}`); a.Code != "" {
		t.Fatalf("disconnect failed with %q", a.Code)
	}
	if got, want := r.fake.lines(), []string{"logout " + r.dirOf(other.member)}; !slices.Equal(got, want) {
		t.Fatalf("the program ran %q, want %q", got, want)
	}
	if st, _ := r.get(alID, integration.ScopeMember, other.member); st.Status != integration.StatusInstalled {
		t.Errorf("row after disconnect = %q, want installed", st.Status)
	}
	if st, _ := r.get(alID, integration.ScopeMember, owner.member); st.Status != integration.StatusConnected {
		t.Errorf("the owner's row = %q, want it untouched", st.Status)
	}
}

func TestF12_2_failingEnvironmentRunsNoLogoutAndStartsNoTerminal(t *testing.T) {
	r := newAL(t, true)
	p := r.principal(rpc.RoleMember)
	r.seedRow(alID, integration.ScopeMember, p.member, integration.StatusConnected)
	broken := errors.New("no environment")
	r.fake.fail(broken)

	if a := r.call(p, "integration.disconnect", `{"id":"stubagent","scope":"member"}`); a.Code == "" {
		t.Error("disconnect succeeded without an environment")
	}
	if a := r.call(p, "integration.connect.start", `{"id":"stubagent","method":"interactive"}`); a.Code == "" {
		t.Error("connect.start succeeded without an environment")
	}
	if err := r.svc.Refresh(context.Background(), alID, integration.ScopeMember, p.member); err == nil {
		t.Error("Refresh succeeded without an environment")
	}
	if got := r.fake.lines(); got != nil {
		t.Errorf("the program ran %q", got)
	}
	if n := len(r.terms.opened()); n != 0 {
		t.Errorf("%d terminals opened", n)
	}
	if st, _ := r.get(alID, integration.ScopeMember, p.member); st.Status != integration.StatusConnected || st.Identity != "octocat" {
		t.Errorf("the stored row changed: %+v", st)
	}
	provider := r.envProvider(func(context.Context, string) ([]string, error) { return nil, broken })
	if env, err := provider.Env(context.Background(), p.member, terminal.KindShell); !errors.Is(err, broken) || env != nil {
		t.Errorf("Env = %d entries, %v; want the error and no environment", len(env), err)
	}
}

func TestF12_4_programOutsidePATHIsInstalledAndTooOldIsMissingWithItsVersion(t *testing.T) {
	r := newAL(t, true)
	p := r.principal(rpc.RoleMember)
	r.fake.set(p.member, r.signedOut(p.member))

	if row := r.row(p); row.Status != "installed" || s56Str(row.Installed) != "9.9.9" {
		t.Fatalf("row = %+v, want installed 9.9.9", row)
	}
	s57Terminal(t, r.call(p, "integration.connect.start", `{"id":"stubagent","method":"interactive"}`))
	if argv := r.terms.opened()[0].Req.Argv; !slices.Equal(argv, []string{r.path, "login"}) {
		t.Errorf("sign-in argv = %q, want the program found", argv)
	}
	if a := r.call(p, "integration.disconnect", `{"id":"stubagent","scope":"member"}`); a.Code != "" {
		t.Fatalf("disconnect failed with %q", a.Code)
	}
	if len(r.fake.lines()) != 1 {
		t.Errorf("logout did not run the program found: %q", r.fake.lines())
	}

	r.fake.set(p.member, integration.AgentMember{Path: r.path, Version: "1.0.0", TooOld: true})
	if row := r.row(p); row.Status != "missing" || s56Str(row.Installed) != "1.0.0" {
		t.Errorf("too old row = %+v, want missing with 1.0.0", row)
	}
	r.fake.set(p.member, integration.AgentMember{Missing: true})
	if row := r.row(p); row.Status != "missing" || row.Installed != nil {
		t.Errorf("missing row = %+v, want missing with no version", row)
	}
}

func TestF12_noticeLineSurvivesEveryStateAndNeverReachesAClient(t *testing.T) {
	r := newAL(t, true)
	p := r.principal(rpc.RoleMember)
	r.fake.set(p.member, r.signedIn(p.member, "member@example.com"))
	const date = "2026-03-04"
	mark := func(d string, want bool) {
		t.Helper()
		got, err := r.svc.MarkNotice(context.Background(), alAdapter, p.member, d)
		if err != nil || got != want {
			t.Fatalf("MarkNotice(%s) = %t, %v; want %t", d, got, err, want)
		}
	}
	list := func(status, detail string) {
		t.Helper()
		row := r.row(p)
		if row.Status != status || s56Str(row.Detail) != detail {
			t.Fatalf("row = %s with detail %q, want %s with %q", row.Status, s56Str(row.Detail), status, detail)
		}
		raw, err := json.Marshal(row)
		if err != nil || strings.Contains(string(raw), date) {
			t.Fatalf("the notice date reached the list")
		}
	}

	mark(date, true) // no row yet: it is checked first
	mark(date, false)
	list("connected", "")

	failed := r.signedOut(p.member)
	failed.Failure = alFailure
	r.fake.set(p.member, failed)
	list("error", alFailure)
	mark(date, false)

	r.fake.set(p.member, r.signedIn(p.member, "member@example.com"))
	list("connected", "")
	mark(date, false)

	if a := r.call(p, "integration.disconnect", `{"id":"stubagent","scope":"member"}`); a.Code != "" {
		t.Fatalf("disconnect failed with %q", a.Code)
	}
	mark(date, false)
	mark("2026-04-05", true)

	if _, err := r.svc.MarkNotice(context.Background(), "nosuch", p.member, date); err == nil {
		t.Error("MarkNotice accepted an unknown adapter")
	}
}

// With no lookup, or one that does not apply, the manifest's commands answer and nothing is
// added to the environment.
func TestF12_noLookupLeavesRowsAndEnvironmentAsTheyWere(t *testing.T) {
	for name, apply := range map[string]bool{"no lookup": false, "does not apply": true} {
		t.Run(name, func(t *testing.T) {
			r := newAL(t, apply)
			p := r.principal(rpc.RoleMember)
			if apply {
				cfg := integration.ServiceConfig{
					Store: r.store, Manifests: r.svc.Manifests, DataDir: r.data, Notifier: r.notes, Clock: r.clk,
					Agent: func(context.Context, string, string) (integration.AgentMember, bool, error) {
						return integration.AgentMember{}, false, nil
					},
				}
				r.router = rpc.NewRouter(r.log)
				r.svc = integration.NewService(cfg)
				r.svc.Register(r.router)
			}
			// The manifest's detect command names a program that is not on PATH.
			if row := r.row(p); row.Status != "missing" || row.Installed != nil || row.Detail != nil {
				t.Errorf("row = %+v, want the manifest's own answer: missing", row)
			}
			without, err := r.envProvider(nil).Env(context.Background(), p.member, terminal.KindShell)
			if err != nil || len(alEntries(without)) != 0 {
				t.Errorf("env = %q, %v", alEntries(without), err)
			}
		})
	}
}
