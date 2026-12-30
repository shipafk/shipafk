package integration_test

import (
	"bytes"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/integrations"
	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/integration"
)

// F-24 (slice S52b): the bundled manifests, the embed and the agent registry. Manifests are
// data (AGENT-ISOLATION): the one agent of M4 is named only in integrations/<id>/ and in
// its own adapter package. The name is built at run time so that this file does not hold it.
// The Go-file check has three exceptions: the folder test/agent/<name>code, the quoted
// switch key "agent:<id>", once, in internal/feature/feature.go, and the quoted import path
// of the adapter package, once, in internal/daemon/wire_agent.go.

var agentWord = "cl" + "aude"

func agentID() string { return agentWord + "-code" }

// isoRoot is the directory of the go.mod above the test's directory.
func isoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the test directory")
		}
		dir = parent
	}
}

// isoLoad loads the embedded manifests with an empty data directory and returns them with
// the log text.
func isoLoad(t *testing.T) ([]integration.Manifest, string) {
	t.Helper()
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return integration.Load(integrations.FS, t.TempDir(), log), logs.String()
}

func isoEmbeddedIDs(t *testing.T) []string {
	t.Helper()
	entries, err := fs.ReadDir(integrations.FS, ".")
	if err != nil {
		t.Fatalf("read the embedded integrations: %v", err)
	}
	var ids []string
	for _, e := range entries {
		if e.IsDir() {
			ids = append(ids, e.Name())
		}
	}
	return ids
}

// isoCommands returns every command of a manifest.
func isoCommands(m integration.Manifest) [][]string {
	cmds := [][]string{m.Detect.Command, m.Auth.Status.Command, m.Auth.Logout}
	for _, c := range m.Install {
		cmds = append(cmds, c)
	}
	for _, method := range m.Auth.Methods {
		cmds = append(cmds, method.Command)
	}
	for _, a := range m.Alternatives {
		cmds = append(cmds, a.Detect.Command, a.Status.Command)
	}
	return cmds
}

func isoSameArgs(got []string, want ...string) bool { return slices.Equal(got, want) }

func TestF24_A1_bundledManifestsValidateClean(t *testing.T) {
	root := isoRoot(t)
	ids := isoEmbeddedIDs(t)
	for _, want := range []string{agentID(), "github"} {
		if !slices.Contains(ids, want) {
			t.Errorf("embedded integrations %v lack %q", ids, want)
		}
	}
	for _, id := range ids {
		file := path.Join(id, integration.FileName)
		data, err := fs.ReadFile(integrations.FS, file)
		if err != nil {
			t.Errorf("%s: %v", file, err)
			continue
		}
		if _, err := integration.Parse(data); err != nil {
			t.Errorf("embedded %s does not parse: %v", file, err)
		}
		dir := filepath.Join(root, "integrations", id)
		if err := integration.Validate(filepath.Join(dir, integration.FileName)); err != nil {
			t.Errorf("Validate: %v", err)
		}
		var out bytes.Buffer
		if code := integration.RunValidate(dir, &out); code != 0 {
			t.Errorf("integration validate %s exits %d: %s", id, code, out.String())
		}
	}
	ms, logs := isoLoad(t)
	if len(ms) != len(ids) {
		t.Errorf("Load returned %d manifests for %d embedded folders %v", len(ms), len(ids), ids)
	}
	for _, id := range ids {
		if _, ok := byID(ms, id); !ok {
			t.Errorf("Load dropped the embedded integration %q", id)
		}
	}
	if strings.Contains(logs, "level=WARN") || strings.Contains(logs, "level=ERROR") {
		t.Errorf("loading the embedded manifests logged a problem:\n%s", logs)
	}
}

func TestF24_B_agentRegistryLookupByIdNoAdapterAtM3(t *testing.T) {
	ms, _ := isoLoad(t)
	m, ok := byID(ms, agentID())
	if !ok {
		t.Fatal("the agent manifest is not bundled")
	}
	if m.Category != "agent" || m.Adapter == "" {
		t.Fatalf("the agent manifest has category %q and adapter %q", m.Category, m.Adapter)
	}
	// M3 registers no adapter: the lookup of every adapter id a bundled manifest names
	// answers false. The M4 slice that registers the adapter replaces this loop.
	for _, bundled := range ms {
		if bundled.Category != "agent" {
			continue
		}
		if a, ok := agent.Lookup(bundled.Adapter); ok || a != nil {
			t.Errorf("Lookup(%q) = %v, %v; no adapter is registered at M3", bundled.Adapter, a, ok)
		}
	}
	for _, id := range []string{"", "no-such-adapter", strings.ToUpper(m.Adapter)} {
		if a, ok := agent.Lookup(id); ok || a != nil {
			t.Errorf("Lookup(%q) = %v, %v; want nil, false", id, a, ok)
		}
	}
}

func TestF24_B_agentAdapterInterfaceMatchesSpec38(t *testing.T) {
	typ := reflect.TypeFor[agent.AgentAdapter]()
	if typ.Kind() != reflect.Interface {
		t.Fatalf("AgentAdapter is a %s, want an interface", typ.Kind())
	}
	var got []string
	for i := range typ.NumMethod() {
		got = append(got, typ.Method(i).Name)
	}
	want := []string{"AuthStatus", "Commands", "ConfigFiles", "Detect", "EncodeDecision", "ForkCommand", "HookConfig", "ID",
		"InterruptBytes", "LaunchCommand", "LoginCommand", "Normalize", "PromptBytes", "ResumeCommand", "RewindDialog", "StartQuestion"}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("AgentAdapter methods %v, want the sixteen of SPEC 3.8 %v", got, want)
	}
	bytesT, stringT, errT := reflect.TypeFor[[]byte](), reflect.TypeFor[string](), reflect.TypeFor[error]()
	sig := func(name string, in, out []reflect.Type) {
		m, _ := typ.MethodByName(name)
		ft := m.Type
		if ft.NumIn() != len(in) || ft.NumOut() != len(out) {
			t.Errorf("%s has %d inputs and %d outputs, want %d and %d", name, ft.NumIn(), ft.NumOut(), len(in), len(out))
			return
		}
		for i, w := range in {
			if ft.In(i) != w {
				t.Errorf("%s input %d is %s, want %s", name, i, ft.In(i), w)
			}
		}
		for i, w := range out {
			if ft.Out(i) != w {
				t.Errorf("%s output %d is %s, want %s", name, i, ft.Out(i), w)
			}
		}
	}
	sig("ID", nil, []reflect.Type{stringT})
	sig("PromptBytes", []reflect.Type{stringT}, []reflect.Type{bytesT})
	sig("InterruptBytes", nil, []reflect.Type{bytesT})
	if m, ok := typ.MethodByName("EncodeDecision"); ok {
		if ft := m.Type; ft.NumIn() != 2 || ft.NumOut() != 2 || ft.Out(0) != bytesT || ft.Out(1) != errT {
			t.Errorf("EncodeDecision is %s, want (Decision, ApprovalRequest) ([]byte, error)", ft)
		}
	}
}

func TestF24_B_noGoFileOutsideClaudecodeNamesTheAgent(t *testing.T) {
	root := isoRoot(t)
	allowed := filepath.Join(root, "internal", "agent", agentWord+"code")
	checks := filepath.Join(root, "test", "agent", agentWord+"code")
	switchKey := []byte(strconv.Quote("agent:" + agentID()))
	needle := []byte(agentWord)
	seen := map[string]bool{}
	var hits []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p == root {
				return nil
			}
			if p == allowed || p == checks || strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			if _, err := os.Stat(filepath.Join(p, "go.mod")); err == nil {
				return filepath.SkipDir // another module (the product submodule), not this one
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		seen[rel] = true
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		// The plan fixes this test's name, which holds the word: it is the one text exempt.
		data = bytes.ReplaceAll(data, []byte(t.Name()), nil)
		if rel == "internal/feature/feature.go" {
			data = bytes.Replace(data, switchKey, nil, 1)
		}
		if rel == "internal/daemon/wire_agent.go" {
			data = bytes.Replace(data, []byte(strconv.Quote("github.com/shipafk/shipafk/internal/agent/"+agentWord+"code")), nil, 1)
		}
		for i, line := range bytes.Split(bytes.ToLower(data), []byte("\n")) {
			if bytes.Contains(line, needle) {
				hits = append(hits, rel+":"+strconv.Itoa(i+1))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk the Go files: %v", err)
	}
	// The walk must have reached the files that matter, so that it cannot pass by looking
	// at nothing.
	for _, must := range []string{"integrations/embed.go", "internal/integration/isolation_test.go"} {
		if !seen[must] {
			t.Errorf("the walk did not reach %s", must)
		}
	}
	if !slices.ContainsFunc(slices.Collect(maps.Keys(seen)), func(s string) bool { return strings.HasPrefix(s, "internal/agent/") }) {
		t.Errorf("the walk did not reach any file of internal/agent")
	}
	if len(hits) > 0 {
		t.Errorf("Go files outside internal/agent/%scode name the agent (SPEC 3.8, AGENT-ISOLATION; "+
			"the only exceptions are the folder test/agent/%scode, one quoted switch key in internal/feature/feature.go "+
			"and one quoted import path in internal/daemon/wire_agent.go): %s",
			agentWord, agentWord, strings.Join(hits, ", "))
	}

	// The manifests are data: no Go file inside an integration folder, none embedded, and
	// every folder holds its manifest.
	dir := filepath.Join(root, "integrations")
	folders, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read integrations/: %v", err)
	}
	n := 0
	for _, f := range folders {
		if !f.IsDir() {
			continue
		}
		n++
		if fi, err := os.Stat(filepath.Join(dir, f.Name(), integration.FileName)); err != nil || !fi.Mode().IsRegular() {
			t.Errorf("integrations/%s has no %s", f.Name(), integration.FileName)
		}
		_ = filepath.WalkDir(filepath.Join(dir, f.Name()), func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(strings.ToLower(d.Name()), ".go") {
				t.Errorf("%s is Go code inside an integration folder; manifests are data", p)
			}
			return nil
		})
	}
	if n == 0 {
		t.Errorf("integrations/ holds no integration folder")
	}
	_ = fs.WalkDir(integrations.FS, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(strings.ToLower(p), ".go") {
			t.Errorf("the embedded set holds the Go file %s", p)
		}
		return nil
	})
}

func TestF24_B_embedDirectiveIsAWildcardThatNamesNoAgent(t *testing.T) {
	src, err := os.ReadFile(filepath.Join(isoRoot(t), "integrations", "embed.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^package integrations$`).Match(src) {
		t.Errorf("integrations/embed.go is not package integrations")
	}
	var patterns []string
	for _, line := range strings.Split(string(src), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "//go:embed"); ok && (rest == "" || rest[0] == ' ' || rest[0] == '\t') {
			patterns = append(patterns, strings.Fields(rest)...)
		}
	}
	if len(patterns) == 0 {
		t.Fatal("integrations/embed.go has no //go:embed directive")
	}
	for _, p := range patterns {
		if !strings.Contains(p, "*") {
			t.Errorf("embed pattern %q is not a wildcard: a new integration folder must need no Go change", p)
		}
		if strings.Contains(strings.ToLower(p), agentWord) {
			t.Errorf("embed pattern %q names the agent", p)
		}
	}
}

func TestF24_B_agentManifestSignsInWithOnlyLoginStatusLogout(t *testing.T) {
	ms, _ := isoLoad(t)
	m, ok := byID(ms, agentID())
	if !ok {
		t.Fatal("the agent manifest is not bundled")
	}
	tool := agentWord
	if m.Category != "agent" || m.Adapter != agentID() {
		t.Errorf("category %q and adapter %q, want agent and the adapter id %q (SPEC 3.8 ID())", m.Category, m.Adapter, agentID())
	}
	if !isoSameArgs(m.Detect.Command, tool, "--version") {
		t.Errorf("detect command %q, want the tool's --version", m.Detect.Command)
	}
	if m.Detect.MinVersion != "2.1.295" {
		t.Errorf("detect min_version %q, want 2.1.295", m.Detect.MinVersion)
	}
	if re, err := regexp.Compile(m.Detect.VersionRegex); err != nil {
		t.Errorf("detect version_regex: %v", err)
	} else if g := re.FindStringSubmatch("2.1.295 (" + agentWord + " Code)"); len(g) < 2 || g[1] != "2.1.295" {
		t.Errorf("detect version_regex %q does not capture the version from the tool's --version output", m.Detect.VersionRegex)
	}
	if !slices.Contains(m.Auth.Scope, "member") {
		t.Errorf("auth.scope %v lacks member", m.Auth.Scope)
	}
	// D-07: one pty method running the tool's own login, no flag that restricts the sign-in
	// methods, no secret method, nothing else touches credentials.
	if len(m.Auth.Methods) != 1 || m.Auth.Methods[0].Type != "pty" ||
		!isoSameArgs(m.Auth.Methods[0].Command, tool, "auth", "login") {
		t.Errorf("auth.methods %+v, want one pty method running exactly `%s auth login`", m.Auth.Methods, tool)
	}
	if !isoSameArgs(m.Auth.Status.Command, tool, "auth", "status") || m.Auth.Status.OKExit != 0 {
		t.Errorf("auth.status %+v, want exactly `%s auth status` with ok_exit 0 (SPEC 3.8)", m.Auth.Status, tool)
	}
	if !isoSameArgs(m.Auth.Logout, tool, "auth", "logout") {
		t.Errorf("auth.logout %q, want exactly `%s auth logout`", m.Auth.Logout, tool)
	}
	// The owner-env decision: the per-member variable is set by the M4 adapter, never by the manifest.
	for k := range m.Env {
		up := strings.ToUpper(k)
		if strings.HasPrefix(up, strings.ToUpper(agentWord)+"_") || strings.HasPrefix(up, "ANTHROPIC_") {
			t.Errorf("env %q: the manifest must not set the agent's configuration or credentials", k)
		}
	}
}

func TestF24_B_githubManifestPerMemberConfigAndCredentialEnv(t *testing.T) {
	ms, _ := isoLoad(t)
	m, ok := byID(ms, "github")
	if !ok {
		t.Fatal("the github manifest is not bundled")
	}
	if m.Category == "agent" || m.Adapter != "" {
		t.Errorf("category %q and adapter %q: github is not an agent", m.Category, m.Adapter)
	}
	if !isoSameArgs(m.Detect.Command, "gh", "--version") || m.Detect.MinVersion != "" {
		t.Errorf("detect %+v, want `gh --version` and no min_version until the M5 gh pin", m.Detect)
	}
	if re, err := regexp.Compile(m.Detect.VersionRegex); err != nil {
		t.Errorf("detect version_regex: %v", err)
	} else if g := re.FindStringSubmatch("gh version 2.65.0 (2025-01-06)\nhttps://github.com/cli/cli/releases/tag/v2.65.0\n"); len(g) < 2 || g[1] != "2.65.0" {
		t.Errorf("detect version_regex %q does not capture the version from `gh --version`", m.Detect.VersionRegex)
	}
	if !slices.Contains(m.Auth.Scope, "member") {
		t.Errorf("auth.scope %v lacks member", m.Auth.Scope)
	}
	hasPrefix := func(got []string, want ...string) bool {
		return len(got) >= len(want) && slices.Equal(got[:len(want)], want)
	}
	if !slices.ContainsFunc(m.Auth.Methods, func(x integration.Method) bool {
		return x.Type == "pty" && hasPrefix(x.Command, "gh", "auth", "login")
	}) {
		t.Errorf("auth.methods %+v lack a pty method running `gh auth login`", m.Auth.Methods)
	}
	if !hasPrefix(m.Auth.Status.Command, "gh", "auth", "status") || m.Auth.Status.OKExit != 0 {
		t.Errorf("auth.status %+v, want `gh auth status` with ok_exit 0", m.Auth.Status)
	}
	if !hasPrefix(m.Auth.Logout, "gh", "auth", "logout") {
		t.Errorf("auth.logout %q, want `gh auth logout`", m.Auth.Logout)
	}
	// INTEGRATION-DETAILS: install through brew on macOS and winget on Windows, none on Linux.
	if got := slices.Sorted(maps.Keys(m.Install)); !slices.Equal(got, []string{"darwin", "windows"}) {
		t.Errorf("install has %v, want darwin and windows only", got)
	} else if m.Install["darwin"][0] != "brew" || m.Install["windows"][0] != "winget" {
		t.Errorf("install commands %q and %q, want brew and winget", m.Install["darwin"], m.Install["windows"])
	}
	for _, c := range isoCommands(m) {
		if len(c) > 0 && slices.Contains([]string{"sh", "bash", "zsh", "cmd", "powershell"}, c[0]) {
			t.Errorf("command %q goes through a shell", c)
		}
	}

	// Per-member tool state, and a per-process git credential helper without global git config.
	if got := m.Env["GH_CONFIG_DIR"]; got != "${member_dir}/gh" {
		t.Errorf("env GH_CONFIG_DIR %q, want ${member_dir}/gh", got)
	}
	n, err := strconv.Atoi(m.Env["GIT_CONFIG_COUNT"])
	if err != nil || n < 1 {
		t.Fatalf("env GIT_CONFIG_COUNT %q, want a count of at least 1", m.Env["GIT_CONFIG_COUNT"])
	}
	helper := false
	for i := range n {
		k, kok := m.Env["GIT_CONFIG_KEY_"+strconv.Itoa(i)]
		v, vok := m.Env["GIT_CONFIG_VALUE_"+strconv.Itoa(i)]
		if !kok || !vok || k == "" {
			t.Errorf("GIT_CONFIG_KEY_%d and GIT_CONFIG_VALUE_%d must both be set, the key not empty", i, i)
		}
		if strings.HasPrefix(k, "credential.") && strings.Contains(v, "git-credential") {
			helper = true
		}
	}
	if !helper {
		t.Errorf("no GIT_CONFIG_KEY_n/VALUE_n pair sets a credential helper that runs `gh auth git-credential`")
	}
	extra := regexp.MustCompile(`^GIT_CONFIG_(?:KEY|VALUE)_(\d+)$`)
	for k := range m.Env {
		if g := extra.FindStringSubmatch(k); g != nil {
			if i, _ := strconv.Atoi(g[1]); i >= n {
				t.Errorf("env %s is beyond GIT_CONFIG_COUNT=%d", k, n)
			}
		}
	}
}

func TestF24_B_bundledManifestsHoldNoCredentialsOrUserPaths(t *testing.T) {
	root := isoRoot(t)
	ms, _ := isoLoad(t)
	if len(ms) == 0 {
		t.Fatal("no bundled manifest")
	}
	banned := []string{
		"/users/", "/home/", `\users\`, "~/", "$home", "%userprofile%", "%appdata%",
		"token", "password", "api_key", "apikey", "credentials.json", "keychain",
		"." + agentWord, "-----begin",
	}
	// A declared name is plain words only: no digits, paths or other characters.
	plainName := regexp.MustCompile(`^[A-Za-z]+([ _-][A-Za-z]+)*$`)
	for _, m := range ms {
		raw, err := os.ReadFile(filepath.Join(root, "integrations", m.ID, integration.FileName))
		if err != nil {
			t.Errorf("%s: %v", m.ID, err)
			continue
		}
		low := strings.ToLower(string(raw))
		// A secret method declares the names of the values it asks for, never a value. Only
		// those names, in their own JSON members, are left out of the search.
		drop := func(member, name string) {
			if !plainName.MatchString(name) {
				return
			}
			re := regexp.MustCompile(`"` + member + `"\s*:\s*"` + regexp.QuoteMeta(strings.ToLower(name)) + `"`)
			low = re.ReplaceAllLiteralString(low, `"`+member+`": ""`)
		}
		for _, method := range m.Auth.Methods {
			if method.Type != "secret" {
				continue
			}
			drop("id", method.ID)
			for _, f := range method.Fields {
				drop("key", f.Key)
				drop("label", f.Label)
			}
		}
		for _, b := range banned {
			if strings.Contains(low, b) {
				t.Errorf("integrations/%s/%s contains %q: manifests hold no credential, token or user path", m.ID, integration.FileName, b)
			}
		}
		for _, c := range isoCommands(m) {
			for _, a := range c {
				if slices.Contains([]string{"-p", "--print", "--with-token", "--api-key"}, a) {
					t.Errorf("%s: command %q uses %s", m.ID, c, a)
				}
			}
		}
		for k := range m.Env {
			for _, w := range []string{"TOKEN", "PASSWORD", "SECRET", "APIKEY", "API_KEY"} {
				if strings.Contains(strings.ToUpper(k), w) {
					t.Errorf("%s: env %q carries a credential", m.ID, k)
				}
			}
		}
	}
}
