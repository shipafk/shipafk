package integration_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/testkit"
)

// F-24: the bundled Cloudflare and Firebase manifests, and the rule that a status command
// with an identity_regex is signed in only when its output matches. The tools are stubs.

const (
	cloudBanner    = " ⛅️ wrangler 4.0.0\n-------------------\nGetting User settings...\n"
	cloudSignedOut = cloudBanner + "You are not authenticated. Please run `wrangler login`.\n"
	cloudEmail     = cloudBanner + "👋 You are logged in with an OAuth Token, associated with the email ada@example.com.\n"
	cloudAccount   = cloudBanner + "👋 You are logged in with an Account API Token, associated with the account Example Team.\n"
	cloudNoEmail   = cloudBanner + "👋 You are logged in with an User API Token. Unable to retrieve email for this user. " +
		"Are you missing the `User->User Details->Read` permission?\n"

	fireSignedOut = "⚠  No authorized accounts, run firebase login\n"
	fireSignedIn  = "Logged in as ada@example.com\n"
)

var cloudTools = []struct{ id, program, signedOut, message, signedIn string }{
	{"cloudflare", "wrangler", cloudSignedOut, "not authenticated", cloudEmail},
	{"firebase", "firebase", fireSignedOut, "No authorized accounts", fireSignedIn},
}

func TestF24_A4_cloudManifestsLoadAndValidate(t *testing.T) {
	for _, c := range []struct {
		id, program, pkg string
		login, status    []string
	}{
		{"cloudflare", "wrangler", "wrangler", []string{"wrangler", "login"}, []string{"wrangler", "whoami"}},
		{"firebase", "firebase", "firebase-tools", []string{"firebase", "login", "--no-localhost"}, []string{"firebase", "login:list"}},
	} {
		file := filepath.Join("..", "..", "integrations", c.id, integration.FileName)
		if err := integration.Validate(file); err != nil {
			t.Errorf("Validate: %v", err)
		}
		m := s54Bundled(t, c.id)
		if !slices.Equal(m.Detect.Command, []string{c.program, "--version"}) {
			t.Errorf("%s: detect command %q", c.id, m.Detect.Command)
		}
		for _, goos := range []string{"linux", "darwin", "windows"} {
			if want := []string{"npm", "install", "-g", c.pkg}; !slices.Equal(m.Install[goos], want) {
				t.Errorf("%s: install on %s is %q, want %q", c.id, goos, m.Install[goos], want)
			}
		}
		if len(m.Auth.Methods) == 0 || !slices.Equal(m.Auth.Methods[0].Command, c.login) {
			t.Errorf("%s: methods %+v, want the first to run %q", c.id, m.Auth.Methods, c.login)
		}
		if !slices.Equal(m.Auth.Status.Command, c.status) || m.Auth.Status.OKExit != 0 {
			t.Errorf("%s: status %+v, want %q with ok_exit 0", c.id, m.Auth.Status, c.status)
		}
		if want := []string{c.program, "logout"}; !slices.Equal(m.Auth.Logout, want) {
			t.Errorf("%s: logout %q, want %q", c.id, m.Auth.Logout, want)
		}
	}

	cf := s54Bundled(t, "cloudflare")
	if cf.Detect.MinVersion != "4.0.0" {
		t.Errorf("cloudflare min_version %q, want 4.0.0", cf.Detect.MinVersion)
	}
	var fields []string
	for _, method := range cf.Auth.Methods {
		for _, f := range method.Fields {
			fields = append(fields, f.Key)
		}
	}
	if want := []string{"CLOUDFLARE_API_TOKEN", "CLOUDFLARE_ACCOUNT_ID"}; !slices.Equal(fields, want) {
		t.Errorf("cloudflare secret fields %q, want %q", fields, want)
	}
	for id, flags := range map[string][]string{"cloudflare": {"--env"}, "firebase": {"--only", "--project"}} {
		m := s54Bundled(t, id)
		if len(m.Actions) != 1 || m.Actions[0].ID != "deploy" {
			t.Errorf("%s: actions %+v, want one deploy", id, m.Actions)
			continue
		}
		var got []string
		for _, p := range m.Actions[0].Params {
			got = append(got, p.Flag)
		}
		if !slices.Equal(got, flags) {
			t.Errorf("%s: deploy flags %q, want %q", id, got, flags)
		}
	}
}

func TestF24_A5_cloudVersionPatterns(t *testing.T) {
	for _, c := range []struct {
		id, output, version string
		status              integration.ConnStatus
	}{
		{"cloudflare", " ⛅️ wrangler 4.171.0\n", "4.171.0", integration.StatusInstalled},
		{"cloudflare", "4.0.0\n", "4.0.0", integration.StatusInstalled},
		{"cloudflare", "3.114.0\n", "", integration.StatusMissing},
		{"cloudflare", "no version here\n", "", integration.StatusMissing},
		{"firebase", "15.38.1\n", "15.38.1", integration.StatusInstalled},
		{"firebase", "no version here\n", "", integration.StatusInstalled},
	} {
		m := s54Bundled(t, c.id)
		s54Stubs(t, map[string]testkit.StubSpec{m.Detect.Command[0]: {Stdout: c.output}})
		got, err := integration.RunDetect(context.Background(), m.Detect)
		if err != nil || got.Status != c.status || got.Version != c.version {
			t.Errorf("%s with %q: RunDetect = %+v, %v; want %q version %q", c.id, c.output, got, err, c.status, c.version)
		}
	}
}

func TestF24_A5_cloudIdentityPatterns(t *testing.T) {
	f := newS54(t)
	for _, c := range []struct {
		name, id, output string
		exit             int
		ok               bool
		identity         string
	}{
		{"email", "cloudflare", cloudEmail, 0, true, "ada@example.com"},
		{"email with CRLF", "cloudflare", strings.ReplaceAll(cloudEmail, "\n", "\r\n"), 0, true, "ada@example.com"},
		{"account token", "cloudflare", cloudAccount, 0, true, "Example Team"},
		{"email not readable", "cloudflare", cloudNoEmail, 0, true, ""},
		{"signed out", "cloudflare", cloudSignedOut, 0, false, ""},
		{"other text", "cloudflare", "something else\n", 0, false, ""},
		{"wrong exit code", "cloudflare", cloudEmail, 1, false, ""},
		{"signed in", "firebase", fireSignedIn, 0, true, "ada@example.com"},
		{"signed out", "firebase", fireSignedOut, 0, false, ""},
		{"other text", "firebase", "something else\n", 0, false, ""},
		{"wrong exit code", "firebase", fireSignedIn, 1, false, ""},
	} {
		m := s54Bundled(t, c.id)
		s54Stubs(t, map[string]testkit.StubSpec{m.Auth.Status.Command[0]: {Stdout: c.output, Exit: c.exit}})
		res, err := integration.RunStatus(context.Background(), f.clk, m.Auth.Status, nil)
		if err != nil || res.OK != c.ok || res.Identity != c.identity {
			t.Errorf("%s, %s: RunStatus = %+v, %v; want ok %v identity %q", c.id, c.name, res, err, c.ok, c.identity)
		}
	}
}

func TestF24_A5_cloudSignedOutWithExit0IsNotConnected(t *testing.T) {
	ctx := context.Background()
	for _, c := range cloudTools {
		f := newS54(t)
		chk := integration.NewChecker(f.store, f.clk)
		m := s54Bundled(t, c.id)
		m.Detect = integration.Detect{} // only the status step is under test
		was, fresh := f.member("owner"), f.member("member")
		s54Stubs(t, map[string]testkit.StubSpec{c.program: {Stdout: c.signedOut}})

		st, err := chk.Check(ctx, m, integration.ScopeMember, fresh, nil)
		if err != nil || st.Status != integration.StatusInstalled {
			t.Errorf("%s: never connected = %+v, %v; want installed", c.id, st, err)
		}
		f.set(integration.State{IntegrationID: c.id, Scope: integration.ScopeMember, ScopeID: was, Status: integration.StatusConnected})
		st, err = chk.Check(ctx, m, integration.ScopeMember, was, nil)
		if err != nil || st.Status != integration.StatusError || !strings.Contains(st.Detail, c.message) {
			t.Errorf("%s: connected before = %+v, %v; want error with the tool's message", c.id, st, err)
		}
	}
}

func TestF24_A5_cloudWrongExitCodeIsNotConnected(t *testing.T) {
	for _, c := range cloudTools {
		f := newS54(t)
		chk := integration.NewChecker(f.store, f.clk)
		m := s54Bundled(t, c.id)
		m.Detect = integration.Detect{}
		s54Stubs(t, map[string]testkit.StubSpec{c.program: {Stdout: c.signedIn, Exit: 1}})
		st, err := chk.Check(context.Background(), m, integration.ScopeMember, f.member("member"), nil)
		if err != nil || st.Status != integration.StatusInstalled {
			t.Errorf("%s: matching output with exit 1 = %+v, %v; want installed", c.id, st, err)
		}
	}
}

func TestF24_A5_statusWithoutIdentityPatternUsesExitCodeOnly(t *testing.T) {
	f := newS54(t)
	s54Stubs(t, map[string]testkit.StubSpec{"quiet": {}})
	res, err := integration.RunStatus(context.Background(), f.clk, integration.Status{Command: []string{"quiet"}}, nil)
	if err != nil || !res.OK {
		t.Errorf("no identity_regex, exit 0 = %+v, %v; want ok", res, err)
	}
}

func TestF24_A5_statusExit0WithNoOutputExplainsItself(t *testing.T) {
	f := newS54(t)
	s54Stubs(t, map[string]testkit.StubSpec{"quiet": {}})
	res, err := integration.RunStatus(context.Background(), f.clk,
		integration.Status{Command: []string{"quiet"}, IdentityRegex: `as (\S+)`}, nil)
	const want = "the status command did not report a signed-in account"
	if err != nil || res.OK || res.Detail != want {
		t.Errorf("exit 0 without output = %+v, %v; want not ok with detail %q", res, err, want)
	}
}

func TestF24_A3_githubIdentityPatternReadsBothWordings(t *testing.T) {
	f := newS54(t)
	status := s54Bundled(t, "github").Auth.Status
	for _, out := range []string{
		"github.com\n  ✓ Logged in to github.com account octocat (keyring)\n",
		"github.com\n  ✓ Logged in to github.com as octocat (hosts.yml)\n",
	} {
		s54Stubs(t, map[string]testkit.StubSpec{"gh": {Stdout: out}})
		res, err := integration.RunStatus(context.Background(), f.clk, status, nil)
		if err != nil || !res.OK || res.Identity != "octocat" {
			t.Errorf("RunStatus for %q = %+v, %v; want ok as octocat", out, res, err)
		}
	}
}

func TestF24_A2_cloudMemberConfigFolders(t *testing.T) {
	ctx := context.Background()
	own := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", own)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	cf, fb := s54Bundled(t, "cloudflare"), s54Bundled(t, "firebase")
	// The daemon merges the env of every manifest, so two values would overwrite each other.
	for _, m := range []integration.Manifest{cf, fb} {
		if len(m.Env) != 1 || m.Env["XDG_CONFIG_HOME"] != "${member_dir}/config" {
			t.Errorf("%s: env %v, want only XDG_CONFIG_HOME=${member_dir}/config", m.ID, m.Env)
		}
	}

	for _, m := range []integration.Manifest{cf, fb} {
		f := newS54(t)
		a, b, none := f.member("owner"), f.member("member"), f.member("member")
		for _, mem := range []string{a, b} {
			f.set(integration.State{IntegrationID: m.ID, Scope: integration.ScopeMember, ScopeID: mem, Status: integration.StatusConnected})
		}
		p := s54Provider(f, nil, m)
		folder := func(mem string) (string, bool) {
			env, err := p.Env(ctx, mem, terminal.KindShell)
			if err != nil {
				t.Fatalf("%s: Env: %v", m.ID, err)
			}
			v, ok := s54EnvMap(env)["XDG_CONFIG_HOME"]
			return v, ok
		}
		for _, mem := range []string{a, b} {
			got, ok := folder(mem)
			if want := filepath.Join(f.data, "members", mem, "config"); !ok || !samePath(got, want) {
				t.Errorf("%s: XDG_CONFIG_HOME = %q, want %q", m.ID, got, want)
			}
			if samePath(got, own) || samePath(got, filepath.Join(home, ".config")) {
				t.Errorf("%s: the member got the user's own folder", m.ID)
			}
		}
		first, _ := folder(a)
		second, _ := folder(b)
		if samePath(first, second) {
			t.Errorf("%s: two members share the folder %q", m.ID, first)
		}
		if got, ok := folder(none); ok {
			t.Errorf("%s: a member who is not connected got XDG_CONFIG_HOME=%q", m.ID, got)
		}
	}
}
