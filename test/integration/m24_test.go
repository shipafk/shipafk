//go:build integration

package integration_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/integrations"
	"github.com/shipafk/shipafk/internal/cli"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/test/harness"
)

// F-24 over the whole daemon, on all three systems: every bundled manifest, a manifest added
// at run time, broken manifests, two members side by side and a GitHub sign-in with a clone of
// a private repository. Every tool is a stub on PATH; nothing leaves loopback.

// A copy of the test binary named m24tool is the stub tool. Under the argument "gh" it plays
// the GitHub command line; a script named gh forwards to it.
const m24ToolName = "m24tool"

func init() {
	if strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") == m24ToolName {
		os.Exit(m24Tool(os.Args[1:]))
	}
}

// ---- the stub ----

// m24Put writes a file whole, so that no reader sees half of it.
func m24Put(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// m24User is the account signed in under dir, "" when there is none.
func m24User(dir string) string {
	if dir == "" {
		return ""
	}
	b, err := os.ReadFile(filepath.Join(dir, "user"))
	if err != nil {
		return ""
	}
	return string(b)
}

// m24Login asks for an account name on the terminal and stores it under dir.
func m24Login(dir string) int {
	if dir == "" {
		return 80
	}
	os.Stdout.WriteString("READY\n")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		return 81
	}
	if os.MkdirAll(dir, 0o700) != nil || m24Put(filepath.Join(dir, "user"), []byte(strings.TrimSpace(line))) != nil {
		return 82
	}
	return 0
}

func m24Tool(args []string) int {
	if len(args) == 0 {
		return 90
	}
	dir := os.Getenv("M24_CONFIG_DIR")
	switch args[0] {
	case "version":
		os.Stdout.WriteString("m24tool 1.2.3\n")
	case "install":
		b, err := json.Marshal(args[1:])
		if err != nil || m24Put("installed.json", b) != nil {
			return 91
		}
	case "login":
		return m24Login(dir)
	case "status":
		user := m24User(dir)
		if user == "" {
			os.Stderr.WriteString("not signed in\n")
			return 1
		}
		os.Stdout.WriteString("Logged in as " + user + "\n")
	case "logout":
		if dir != "" {
			_ = os.Remove(filepath.Join(dir, "user"))
		}
	case "whoami": // whoami OUT: what this terminal's environment signs in as
		b, err := json.Marshal([]string{dir, m24User(dir)})
		if err != nil || len(args) != 2 || m24Put(args[1], b) != nil {
			return 92
		}
	case "gh":
		return m24Gh(args[1:])
	case "probe":
		return m24Probe(args[1:])
	default:
		return 93
	}
	return 0
}

// m24Gh is the part of the GitHub command line the bundled manifest and git use.
func m24Gh(args []string) int {
	dir := os.Getenv("GH_CONFIG_DIR")
	line := strings.Join(args, " ")
	switch {
	case line == "--version":
		os.Stdout.WriteString("gh version 2.65.0 (2025-01-06)\n")
	case strings.HasPrefix(line, "auth login"):
		if dir == "" || os.MkdirAll(dir, 0o700) != nil {
			return 80
		}
		b := make([]byte, 16)
		if _, err := rand.Read(b); err != nil {
			return 83
		}
		if m24Put(filepath.Join(dir, "token"), []byte(testkit.FixturePrefix+hex.EncodeToString(b))) != nil {
			return 84
		}
		return m24Login(dir)
	case strings.HasPrefix(line, "auth status"):
		user := m24User(dir)
		if user == "" {
			os.Stderr.WriteString("You are not logged into any GitHub hosts.\n")
			return 1
		}
		os.Stdout.WriteString("Logged in to github.com account " + user + " (keyring)\n")
	case strings.HasPrefix(line, "auth logout"):
		if dir != "" {
			_ = os.Remove(filepath.Join(dir, "user"))
			_ = os.Remove(filepath.Join(dir, "token"))
		}
	case line == "auth git-credential get":
		_, _ = io.Copy(io.Discard, os.Stdin)
		token, err := os.ReadFile(filepath.Join(dir, "token"))
		if dir == "" || err != nil {
			return 1
		}
		os.Stdout.WriteString("username=x-access-token\npassword=" + string(token) + "\n")
	case strings.HasPrefix(line, "auth git-credential"):
		_, _ = io.Copy(io.Discard, os.Stdin)
	default:
		return 94
	}
	return 0
}

type m24Probed struct {
	Status int // exit code of gh auth status
	Clone  int // exit code of git clone, -2 when no clone was asked for
}

// m24Probe runs in a member's terminal: probe OUT [DEST PROXY CAFILE].
func m24Probe(args []string) int {
	if len(args) != 1 && len(args) != 4 {
		return 95
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	run := func(name string, argv ...string) int {
		cmd := exec.CommandContext(ctx, name, argv...)
		// No configuration and no credential store of the machine takes part.
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
		cmd.WaitDelay = 2 * time.Second
		err := cmd.Run()
		var exit *exec.ExitError
		switch {
		case err == nil:
			return 0
		case errors.As(err, &exit):
			return exit.ExitCode()
		}
		return -1
	}
	res := m24Probed{Status: run("gh", "auth", "status", "--hostname", "github.com"), Clone: -2}
	if len(args) == 4 {
		git := []string{"-c", "http.proxy=" + args[2], "-c", "http.sslCAInfo=" + args[3]}
		if runtime.GOOS == "windows" {
			git = append(git, "-c", "http.sslBackend=openssl")
		}
		res.Clone = run("git", append(git, "clone", "https://github.com/octo/private.git", args[1])...)
	}
	b, err := json.Marshal(res)
	if err != nil || m24Put(args[0], b) != nil {
		return 96
	}
	return 0
}

// ---- the rig ----

type m24TB struct {
	testing.TB
	dir string
}

func (m m24TB) TempDir() string { return m.dir }

type m24Rig struct {
	*harness.Rig
	stubs *harness.Stubs
}

// m24Bundled is every folder of the embedded manifests.
func m24Bundled(t *testing.T) []string {
	t.Helper()
	entries, err := fs.ReadDir(integrations.FS, ".")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, e := range entries {
		if e.IsDir() {
			ids = append(ids, e.Name())
		}
	}
	if len(ids) == 0 {
		t.Fatal("no bundled integration")
	}
	return ids
}

// m24Commands is every command of a manifest that is started without a shell.
func m24Commands(m integration.Manifest) [][]string {
	cmds := [][]string{m.Detect.Command, m.Auth.Status.Command, m.Auth.Logout}
	for _, c := range m.Install {
		cmds = append(cmds, c)
	}
	for _, method := range m.Auth.Methods {
		cmds = append(cmds, method.Command)
	}
	return slices.DeleteFunc(cmds, func(c []string) bool { return len(c) == 0 })
}

// m24Start boots a daemon with the terminal, integration and control modules. Every program a
// bundled manifest names is a stub that fails, so no real tool of this machine ever runs.
func m24Start(t *testing.T, features ...feature.Key) *m24Rig {
	t.Helper()
	// A copy of a test binary built with the race detector would wait a second at each exit.
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	stubs := harness.NewStubs(t)
	plain := regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	for _, m := range integration.Load(integrations.FS, "", nil) {
		for _, c := range m24Commands(m) {
			if plain.MatchString(c[0]) {
				stubs.Add(c[0], testkit.StubSpec{Exit: 1})
			}
		}
	}
	m24CopySelf(t, stubs.Dir)
	stubs.Install()

	root := ""
	if runtime.GOOS != "windows" {
		root = "/tmp" // short enough for a Unix socket
	}
	home, err := os.MkdirTemp(root, "m24")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	// The CLI derives the control socket from these, as the harness layout does; the rest
	// keeps the settings of this machine out of the members' environments.
	for k, v := range map[string]string{
		"HOME": home, "USERPROFILE": home, "USERNAME": filepath.Base(home),
		"APPDATA": filepath.Join(home, "AppData", "Roaming"), "LOCALAPPDATA": home + `\AppData\Local`,
		"XDG_DATA_HOME": "", "XDG_CONFIG_HOME": filepath.Join(home, "config"),
		"GH_CONFIG_DIR": "", "GH_TOKEN": "", "GITHUB_TOKEN": "", "M24_CONFIG_DIR": "",
		"GIT_CONFIG_COUNT": "", "GIT_ASKPASS": "", "SSH_ASKPASS": "", "no_proxy": "", "NO_PROXY": "",
	} {
		t.Setenv(k, v)
	}
	// Always a list, also an empty one: without it every feature is on.
	l := platform.Paths(runtime.GOOS, func(string) string { return "" }, home)
	cfg, err := json.Marshal(map[string]any{"features": append([]feature.Key{}, features...)})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(l.Config), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.Config, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	r := harness.Start(m24TB{t, home}, harness.Options{Modules: []daemon.Module{
		agentModule(t, daemon.OrderTerminal), agentModule(t, daemon.OrderIntegration), agentModule(t, daemon.OrderCtl),
	}})
	return &m24Rig{Rig: r, stubs: stubs}
}

// m24CopySelf puts a copy of the test binary into dir under the stub's name.
func m24CopySelf(t *testing.T, dir string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	name := m24ToolName
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	dst, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o700)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(dst, src)
	if err := errors.Join(err, dst.Close()); err != nil {
		t.Fatal(err)
	}
}

// m24GhStub replaces the failing gh stub by scripts that forward to the stub binary. On
// Windows the daemon finds gh.cmd, and the sh of git finds the script without an extension.
func m24GhStub(t *testing.T, dir string) {
	t.Helper()
	tool := filepath.Join(dir, m24ToolName)
	if runtime.GOOS == "windows" {
		tool += ".exe"
		if err := os.WriteFile(filepath.Join(dir, "gh.cmd"), []byte("@\""+tool+"\" gh %*\r\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	body := "#!/bin/sh\nexec '" + filepath.ToSlash(tool) + "' gh \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
}

// m24AddManifest writes <data>/integrations/<folder>/integration.json, owner-only, and
// returns the folder.
func (r *m24Rig) m24AddManifest(t *testing.T, folder, doc string) string {
	t.Helper()
	root := filepath.Join(r.Layout.Data, "integrations")
	dir := filepath.Join(root, folder)
	for _, d := range []string{root, dir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, integration.FileName), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// m24Doc is a manifest of the stub tool under id, with an install command for this system.
func m24Doc(t *testing.T, id string, installArgs ...string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"schema": 1, "id": id, "name": "Stub Demo", "category": "cloud",
		"detect":  map[string]any{"command": []string{m24ToolName, "version"}, "version_regex": `m24tool (\d+\.\d+\.\d+)`},
		"install": map[string]any{runtime.GOOS: map[string]any{"command": append([]string{m24ToolName, "install"}, installArgs...)}},
		"auth": map[string]any{
			"scope":   []string{"member"},
			"methods": []any{map[string]any{"id": "interactive", "type": "pty", "command": []string{m24ToolName, "login"}}},
			"status":  map[string]any{"command": []string{m24ToolName, "status"}, "ok_exit": 0, "identity_regex": `Logged in as (\S+)`},
			"logout":  map[string]any{"command": []string{m24ToolName, "logout"}},
		},
		"env": map[string]string{"M24_CONFIG_DIR": "${member_dir}/m24"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func m24CLI(args ...string) (stdout, stderr string, code int) {
	var out, errb bytes.Buffer
	code = cli.Main(args, &out, &errb)
	return out.String(), errb.String(), code
}

// m24Listed reports whether the table of `integration list` has a line for id.
func m24Listed(table, id string) bool {
	return slices.ContainsFunc(strings.Split(table, "\n"), func(line string) bool {
		f := strings.Fields(line)
		return len(f) > 0 && f[0] == id
	})
}

func m24Reload(t *testing.T) {
	t.Helper()
	if _, stderr, code := m24CLI("integration", "reload"); code != 0 {
		t.Fatalf("integration reload exited %d: %s", code, stderr)
	}
}

func m24Call(t *testing.T, c *client.Client, method string, params any) (json.RawMessage, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
	defer cancel()
	raw, err := c.Call(ctx, method, params, nil)
	var ce *client.CallError
	if errors.As(err, &ce) {
		return nil, ce.DataCode
	}
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	return raw, ""
}

type m24Row struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	Status    string  `json:"status"`
	Identity  *string `json:"identity"`
	Installed *string `json:"installed"`
	Scope     string  `json:"scope"`
}

func (r m24Row) who() string {
	if r.Identity == nil {
		return ""
	}
	return *r.Identity
}

// m24RowOf is the member-scope row of id.
func m24RowOf(t *testing.T, c *client.Client, id string) m24Row {
	t.Helper()
	raw, code := m24Call(t, c, "integration.list", map[string]any{})
	if code != "" {
		t.Fatalf("integration.list: %s", code)
	}
	var res struct {
		Integrations []m24Row `json:"integrations"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	for _, r := range res.Integrations {
		if r.ID == id && r.Scope == "member" {
			return r
		}
	}
	t.Fatalf("integration.list has no member row of %s", id)
	return m24Row{}
}

// m24SignIn is a sign-in terminal that waits for an account name.
type m24SignIn struct {
	c  *client.Client
	ch *client.Channel
	id string
}

func m24Connect(t *testing.T, c *client.Client, id string) m24SignIn {
	t.Helper()
	raw, code := m24Call(t, c, "integration.connect.start", map[string]any{"id": id, "method": "interactive"})
	var res struct {
		TerminalID string `json:"terminal_id"`
	}
	if code != "" || json.Unmarshal(raw, &res) != nil || res.TerminalID == "" {
		t.Fatalf("connect.start of %s: code %q", id, code)
	}
	if _, code := m24Call(t, c, "terminal.attach", map[string]any{"terminal_id": res.TerminalID, "cols": 80, "rows": 24, "replay": true}); code != "" {
		t.Fatalf("terminal.attach: %s", code)
	}
	ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
	defer cancel()
	ch, err := c.OpenChannel(ctx, "terminal", res.TerminalID)
	if err != nil {
		t.Fatalf("OpenChannel: %v", err)
	}
	var seen []byte
	for !bytes.Contains(seen, []byte("READY")) {
		p, err := ch.Read(ctx)
		if err != nil {
			t.Fatalf("the sign-in terminal ended (%v) before it asked, after %d bytes", err, len(seen))
		}
		seen = append(seen, p...)
	}
	return m24SignIn{c: c, ch: ch, id: id}
}

// as types the account name and waits for the row to turn connected.
func (s m24SignIn) as(t *testing.T, name string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
	defer cancel()
	if err := s.ch.Write(ctx, []byte(name+"\r")); err != nil {
		t.Fatalf("write: %v", err)
	}
	for {
		select {
		case n, ok := <-s.c.Notifications():
			if !ok {
				t.Fatal("notifications ended")
			}
			var p struct{ ID, Status string }
			if n.Method == "integration.updated" && json.Unmarshal(n.Params, &p) == nil && p.ID == s.id && p.Status == "connected" {
				return
			}
		case <-ctx.Done():
			t.Fatalf("%s did not turn connected", s.id)
		}
	}
}

// m24Action runs argv in a terminal of the member, with the environment the daemon gives it.
func (r *m24Rig) m24Action(t *testing.T, d *harness.Device, argv ...string) {
	t.Helper()
	m, ok := daemon.Lookup[*terminal.Manager](r.Deps)
	if !ok {
		t.Fatal("no terminal manager")
	}
	role := rpc.RoleMember
	if d.Role == "owner" {
		role = rpc.RoleOwner
	}
	ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
	defer cancel()
	if _, err := m.Open(ctx, terminal.Caller{MemberID: d.MemberID, Role: role}, terminal.OpenRequest{
		Kind: terminal.KindAction, Title: "probe", Argv: argv, Cwd: t.TempDir(), Cols: 80, Rows: 24,
	}); err != nil {
		t.Fatalf("opening a terminal: %v", err)
	}
}

// m24Read waits for a file the stub writes and decodes it into v.
func m24Read(t *testing.T, path string, v any) {
	t.Helper()
	deadline := time.Now().Add(40 * time.Second)
	for {
		b, err := os.ReadFile(path)
		if err == nil {
			if err := json.Unmarshal(b, v); err != nil {
				t.Fatal(err)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %s: %v", filepath.Base(path), err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// ---- every bundled manifest ----

func TestF24_B_everyBundledManifestKeepsTheRules(t *testing.T) {
	var logs bytes.Buffer
	ms := integration.Load(integrations.FS, "", slog.New(slog.NewTextHandler(&logs, nil)))
	if logs.Len() > 0 {
		t.Errorf("loading the bundled manifests logged a problem:\n%s", logs.String())
	}
	loaded := map[string]integration.Manifest{}
	for _, m := range ms {
		loaded[m.ID] = m
	}
	banned := []string{"sudo", "doas", "su", "pkexec", "runas"}
	shells := []string{"sh", "bash", "zsh", "dash", "fish", "cmd", "powershell", "pwsh"}
	program := func(s string) string {
		s = strings.ToLower(s[strings.LastIndexAny(s, `/\`)+1:])
		return strings.TrimSuffix(strings.TrimSuffix(s, ".exe"), ".cmd")
	}
	url := regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*)://`)

	for _, id := range m24Bundled(t) {
		data, err := fs.ReadFile(integrations.FS, id+"/"+integration.FileName)
		if err != nil {
			t.Errorf("%s: %v", id, err)
			continue
		}
		var keys map[string]any
		if err := json.Unmarshal(data, &keys); err != nil {
			t.Errorf("%s: not JSON", id)
			continue
		}
		for _, k := range []string{"schema", "id", "name", "category"} {
			if _, ok := keys[k]; !ok {
				t.Errorf("%s: the required key %q is absent", id, k)
			}
		}
		for _, u := range url.FindAllSubmatch(data, -1) {
			// git's per-host key is credential.<url>.helper, so its prefix is not part of the scheme.
			scheme := strings.TrimPrefix(strings.ToLower(string(u[1])), "credential.")
			if scheme != "https" {
				t.Errorf("%s: a URL uses %q, want https", id, scheme)
			}
		}
		m, ok := loaded[id] // the loader takes a manifest only when its id equals its folder
		if !ok {
			t.Errorf("%s: not loaded under the name of its folder", id)
			continue
		}
		for _, c := range m24Commands(m) {
			// Exec form: the first word is one program, never a line and never a shell.
			if strings.ContainsAny(c[0], " \t\n") || slices.Contains(shells, program(c[0])) {
				t.Errorf("%s: command %q is not a program with its arguments", id, c)
			}
			for _, a := range c {
				if slices.Contains(banned, program(a)) {
					t.Errorf("%s: command %q raises privileges", id, c)
				}
			}
		}
		for _, a := range m.Actions { // an action is a line for the project's shell
			words := strings.Fields(a.Command)
			if len(words) == 0 || strings.ContainsAny(a.Command, "|&;<>`$\r\n") || slices.Contains(shells, program(words[0])) {
				t.Errorf("%s: action %s is not one plain command", id, a.ID)
			}
			for _, w := range words {
				if slices.Contains(banned, program(w)) {
					t.Errorf("%s: action %s raises privileges", id, a.ID)
				}
			}
		}
	}
}

// ---- F24.1: added at run time ----

func TestF24_A1_manifestAddedAtRunTimeInstallsConnectsAndChecks(t *testing.T) {
	const id = "m24demo"
	r := m24Start(t, feature.Connect)
	owner := r.PairOwner(t)
	c := owner.Client

	before, stderr, code := m24CLI("integration", "list")
	if code != 0 {
		t.Fatalf("integration list exited %d: %s", code, stderr)
	}
	for _, bundled := range m24Bundled(t) {
		if !m24Listed(before, bundled) {
			t.Errorf("the daemon does not list the bundled integration %s", bundled)
		}
	}
	if m24Listed(before, id) {
		t.Fatal("the new integration is listed before its folder exists")
	}

	arg := "$(echo no); a | b"
	r.m24AddManifest(t, id, m24Doc(t, id, "--note", arg))
	m24Reload(t)
	if after, _, _ := m24CLI("integration", "list"); !m24Listed(after, id) {
		t.Fatalf("integration list after reload does not show %s", id)
	}
	row := m24RowOf(t, c, id)
	if row.Name != "Stub Demo" || row.Status != "installed" || row.Installed == nil || *row.Installed != "1.2.3" {
		t.Fatalf("row after reload = %+v, want installed 1.2.3", row)
	}

	if _, code := m24Call(t, c, "integration.install", map[string]any{"id": id}); code != "" {
		t.Fatalf("integration.install: %s", code)
	}
	var args []string
	m24Read(t, filepath.Join(r.Layout.Data, "members", owner.MemberID, "installed.json"), &args)
	if !slices.Equal(args, []string{"--note", arg}) {
		t.Errorf("the install command got %q, want its arguments unchanged", args)
	}

	m24Connect(t, c, id).as(t, "octocat")
	if row := m24RowOf(t, c, id); row.Status != "connected" || row.who() != "octocat" {
		t.Fatalf("row after sign-in = %+v, want connected as octocat", row)
	}

	check := func(want string) {
		t.Helper()
		raw, code := m24Call(t, c, "integration.check", map[string]any{"id": id, "scope": "member"})
		var res struct{ Status string }
		if code != "" || json.Unmarshal(raw, &res) != nil || res.Status != want {
			t.Fatalf("integration.check: code %q, status %q, want %q", code, res.Status, want)
		}
	}
	check("connected")
	// The sign-in goes away behind the daemon's back: the check says so.
	if err := os.Remove(filepath.Join(r.Layout.Data, "members", owner.MemberID, "m24", "user")); err != nil {
		t.Fatal(err)
	}
	check("error")
}

// ---- F24.3: GitHub with a stub gh ----

func TestF24_A3_githubSignInReachesTheMembersTerminalsAndClones(t *testing.T) {
	r := m24Start(t) // the connect switch is off: a terminal sign-in does not depend on it
	m24GhStub(t, r.stubs.Dir)
	a := r.PairOwner(t)
	b := r.PairMember(t, "member")

	if row := m24RowOf(t, a.Client, "github"); row.Status != "installed" {
		t.Fatalf("row before the sign-in = %+v, want installed", row)
	}
	m24Connect(t, a.Client, "github").as(t, "octocat")
	if row := m24RowOf(t, a.Client, "github"); row.Status != "connected" || row.who() != "octocat" {
		t.Fatalf("row after sign-in = %+v, want connected as octocat", row)
	}
	if _, code := m24Call(t, a.Client, "integration.check", map[string]any{"id": "github", "scope": "member"}); code != "unavailable" {
		t.Errorf("integration.check with the switch off: code %q, want unavailable", code)
	}

	tokenFile := filepath.Join(r.Layout.Data, "members", a.MemberID, "gh", "token")
	token, err := os.ReadFile(tokenFile)
	if err != nil {
		t.Fatal("the sign-in did not store a token in the member's folder")
	}
	r.Secrets.Add(t, "stub GitHub token", string(token))
	proxy, ca := m24GitHub(t, string(token))

	out := t.TempDir()
	dest := filepath.Join(out, "clone")
	r.m24Action(t, a, m24ToolName, "probe", filepath.Join(out, "a.json"), dest, proxy, ca)
	var got m24Probed
	m24Read(t, filepath.Join(out, "a.json"), &got)
	if got.Status != 0 || got.Clone != 0 {
		t.Fatalf("in the member's terminal gh auth status exits %d and git clone %d, want 0 and 0", got.Status, got.Clone)
	}
	if _, err := os.Stat(filepath.Join(dest, "README.md")); err != nil {
		t.Errorf("the private repository was not cloned: %v", err)
	}

	// Another member's terminal is not signed in. It clones nothing here: without the
	// connection's settings git could ask a credential store of this machine.
	r.m24Action(t, b, m24ToolName, "probe", filepath.Join(out, "b.json"))
	var other m24Probed
	m24Read(t, filepath.Join(out, "b.json"), &other)
	if other.Status == 0 {
		t.Error("gh auth status succeeds in the terminal of a member who did not sign in")
	}
}

// m24GitHub plays github.com for one private repository that only token opens. It returns a
// proxy that answers for https://github.com and the certificate file that trusts it.
func m24GitHub(t *testing.T, token string) (proxyURL, caFile string) {
	t.Helper()
	root := t.TempDir()
	work := filepath.Join(t.TempDir(), "work")
	bare := filepath.Join(root, "octo", "private.git")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	sessionGit(t, work, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("private\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sessionGit(t, work, "add", "-A")
	sessionGit(t, work, "commit", "-m", "first")
	sessionGit(t, root, "clone", "--bare", work, bare)

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	from, to := time.Now().Add(-time.Hour), time.Now().Add(24*time.Hour)
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test authority"}, NotBefore: from, NotAfter: to,
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "github.com"}, NotBefore: from, NotAfter: to,
		DNSNames: []string{"github.com"}, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caFile = filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}

	gitExe, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	backend := &cgi.Handler{Path: gitExe, Args: []string{"http-backend"}, Env: []string{
		"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
	}}
	site := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if _, pass, ok := req.BasicAuth(); !ok || pass != token {
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		backend.ServeHTTP(w, req)
	}))
	site.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}}}
	site.StartTLS()
	t.Cleanup(site.Close)

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodConnect || req.Host != "github.com:443" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		up, err := net.Dial("tcp", site.Listener.Addr().String())
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer up.Close()
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
			return
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = io.Copy(up, buf.Reader)
			_ = up.(*net.TCPConn).CloseWrite()
		}()
		_, _ = io.Copy(conn, up)
		_ = conn.Close()
		<-done
	}))
	t.Cleanup(proxy.Close)
	return proxy.URL, caFile
}

// ---- F24.4: broken manifests ----

func TestF24_A4_brokenManifestsFailValidateAndAreSkippedWithALogLine(t *testing.T) {
	r := m24Start(t)

	unknown := strings.Replace(m24Doc(t, "m24unknown"), `"schema":1`, `"schema":1,"colour":"blue"`, 1)
	noID := strings.Replace(m24Doc(t, "m24noid"), `"id":"m24noid",`, "", 1)
	cases := []struct{ folder, doc, finding string }{
		{"m24unknown", unknown, "colour: unknown field"},
		{"m24noid", noID, "id: required"},
	}
	for _, c := range cases {
		dir := r.m24AddManifest(t, c.folder, c.doc)
		_, stderr, code := m24CLI("integration", "validate", dir)
		if code == 0 {
			t.Errorf("integration validate %s exits 0", c.folder)
		}
		if file := filepath.Join(dir, integration.FileName); !strings.Contains(stderr, file) || !strings.Contains(stderr, c.finding) {
			t.Errorf("integration validate %s does not name the file and %q:\n%s", c.folder, c.finding, stderr)
		}
	}
	shared := r.m24AddManifest(t, "m24shared", m24Doc(t, "m24shared"))
	if err := os.Chmod(shared, 0o777); err != nil {
		t.Fatal(err)
	}
	r.m24AddManifest(t, "m24good", m24Doc(t, "m24good"))
	m24Reload(t)

	list, _, _ := m24CLI("integration", "list")
	if !m24Listed(list, "m24good") {
		t.Error("a valid manifest next to broken ones is not listed")
	}
	logged, err := os.ReadFile(r.Layout.Log)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(logged), "\n")
	skipped := func(folder, what string) bool {
		return slices.ContainsFunc(lines, func(l string) bool {
			return strings.Contains(l, "integration manifest skipped") && strings.Contains(l, folder) && strings.Contains(l, what)
		})
	}
	for _, c := range cases {
		if m24Listed(list, c.folder) {
			t.Errorf("%s is listed", c.folder)
		}
		if !skipped(c.folder, c.finding) || !skipped(c.folder, integration.FileName) {
			t.Errorf("no log line names the file of %s and %q", c.folder, c.finding)
		}
	}
	// Windows modes carry no write bits for others, so the loader refuses nothing there.
	if runtime.GOOS != "windows" {
		if m24Listed(list, "m24shared") {
			t.Error("a folder that others can write is listed")
		}
		if !skipped("m24shared", "writable by group or others") {
			t.Error("no log line names the folder that others can write")
		}
	}
}

// ---- two members ----

func TestF24_A3_twoMembersHoldTwoIdentitiesAtOnce(t *testing.T) {
	const id = "m24pair"
	r := m24Start(t, feature.Connect)
	a := r.PairOwner(t)
	b := r.PairMember(t, "member")
	r.m24AddManifest(t, id, m24Doc(t, id))
	m24Reload(t)

	// Both sign-ins are open before either one finishes.
	sa, sb := m24Connect(t, a.Client, id), m24Connect(t, b.Client, id)
	sb.as(t, "bob")
	sa.as(t, "alice")

	out := t.TempDir()
	members := []struct {
		d    *harness.Device
		name string
	}{{a, "alice"}, {b, "bob"}}
	for i, m := range members {
		if row := m24RowOf(t, m.d.Client, id); row.Status != "connected" || row.who() != m.name {
			t.Errorf("row of %s = %+v", m.name, row)
		}
		r.m24Action(t, m.d, m24ToolName, "whoami", filepath.Join(out, strconv.Itoa(i)))
	}
	for i, m := range members {
		var got []string
		m24Read(t, filepath.Join(out, strconv.Itoa(i)), &got)
		want := filepath.Join(r.Layout.Data, "members", m.d.MemberID, "m24")
		if len(got) != 2 || filepath.Clean(got[0]) != want || got[1] != m.name {
			t.Errorf("the terminal of %s sees %q, want its own folder and account", m.name, got)
		}
	}

	if _, code := m24Call(t, b.Client, "integration.disconnect", map[string]any{"id": id, "scope": "member"}); code != "" {
		t.Fatalf("integration.disconnect: %s", code)
	}
	if row := m24RowOf(t, b.Client, id); row.Status != "installed" {
		t.Errorf("row of bob after disconnect = %+v", row)
	}
	if row := m24RowOf(t, a.Client, id); row.Status != "connected" || row.who() != "alice" {
		t.Errorf("row of alice after bob's disconnect = %+v", row)
	}
}

// ---- the guide ----

func TestF24_B_theGuidesExampleManifestValidates(t *testing.T) {
	guide, err := os.ReadFile(filepath.Join("..", "..", "docs", "integrations.md"))
	if err != nil {
		t.Fatal(err)
	}
	found := regexp.MustCompile("(?s)```json\r?\n(.*?)```").FindSubmatch(guide)
	if found == nil {
		t.Fatal("the guide has no JSON example")
	}
	m, err := integration.Parse(found[1])
	if err != nil {
		t.Fatalf("the example does not parse: %v", err)
	}
	dir := filepath.Join(t.TempDir(), m.ID)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, integration.FileName), found[1], 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := integration.RunValidate(dir, &out); code != 0 {
		t.Errorf("integration validate exits %d: %s", code, out.String())
	}
}
