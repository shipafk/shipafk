//go:build integration

package security_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	slashpath "path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/integrations"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/proof"
	"github.com/shipafk/shipafk/internal/push"
	"github.com/shipafk/shipafk/internal/push/pushtest"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/protocol"
	"github.com/shipafk/shipafk/test/harness"
)

const (
	projectID = "01J0000000000000000000000P"
	toolID    = "sectool"
	toolField = "SECTOOL_TOKEN"
	waitFor   = 20 * time.Second
)

// ---- the daemon every test of this package runs against ----

type world struct {
	r     *harness.Rig
	owner *harness.Device
	agent integration.Manifest
	gw    *pushtest.Gateway
	stubs *harness.Stubs

	home, base, repo, outside, tokenFile string

	// marker is in every file outside a root. It is no secret: it may be printed.
	marker string
	heard  *heard
	seq    int
}

type worldOptions struct {
	// home is the daemon's home folder; empty makes one and removes it with the test.
	home string
	// check is the project's check command; empty means none.
	check string
	// modules start after the daemon's own.
	modules []daemon.Module
}

// homeTB gives the harness a short home folder, so that its sockets have short names.
type homeTB struct {
	testing.TB
	home string
}

func (h homeTB) TempDir() string { return h.home }

func shortHome(t *testing.T) string {
	t.Helper()
	root := ""
	if runtime.GOOS != "windows" {
		root = "/tmp"
	}
	home, err := os.MkdirTemp(root, "sec")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	return home
}

func agentManifest(t *testing.T) integration.Manifest {
	t.Helper()
	for _, m := range integration.Load(integrations.FS, "", nil) {
		if m.Category == "agent" && len(m.Detect.Command) > 0 {
			return m
		}
	}
	t.Fatal("no bundled manifest of an agent")
	return integration.Manifest{}
}

// installStubs puts a stub of every program the daemon may start on PATH, so that no real
// tool of this machine runs and nothing leaves it.
func installStubs(t *testing.T, w *world) {
	t.Helper()
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	w.stubs = harness.NewStubs(t)
	own := []string{"git", "gh", "docker", "podman", "sh", "bash", "zsh", "cmd", "powershell", "pwsh", "cat", "mv", w.agent.Detect.Command[0]}
	plain := regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	for _, m := range integration.Load(integrations.FS, "", nil) {
		commands := [][]string{m.Detect.Command, m.Auth.Status.Command, m.Auth.Logout}
		for _, c := range m.Install {
			commands = append(commands, c)
		}
		for _, method := range m.Auth.Methods {
			commands = append(commands, method.Command)
		}
		for _, c := range commands {
			if len(c) > 0 && plain.MatchString(c[0]) && !slices.Contains(own, c[0]) {
				w.stubs.Add(c[0], testkit.StubSpec{Exit: 1})
			}
		}
	}
	w.stubs.Add(toolID, testkit.StubSpec{Stdout: toolID + " 1.0.0\n"})
	w.stubs.Add("gh", testkit.StubSpec{Stdout: "[]\n"})
	// Neither answers, so no database starts: without Docker the daemon tries Podman.
	w.stubs.Add("docker", testkit.StubSpec{Exit: 1})
	w.stubs.Add("podman", testkit.StubSpec{Exit: 1})
	agentStub(t, w.stubs.Dir, w.agent.Detect.Command[0], w.tokenFile)
	w.stubs.Install()
}

// agentStub is the agent's program: a version, a signed-in status, and otherwise a process
// that notes its hook token in tokenFile and reads what is typed until it is stopped.
func agentStub(t *testing.T, dir, name, tokenFile string) {
	t.Helper()
	variable, part := brand.EnvPrefix+"HOOK_TOKEN", tokenFile+".part"
	file, body := name, "#!/bin/sh\n"+
		"case \"$1\" in\n"+
		"--version) echo 99.0.0 ;;\n"+
		"auth) echo '{\"email\":\"owner@example.com\"}' ;;\n"+
		"*) printf %s \"$"+variable+"\" > '"+part+"' && mv '"+part+"' '"+tokenFile+"'; exec cat >/dev/null ;;\n"+
		"esac\n"
	if runtime.GOOS == "windows" {
		file, body = name+".cmd", "@echo off\r\n"+
			"if \"%1\"==\"--version\" (echo 99.0.0& exit /b 0)\r\n"+
			"if \"%1\"==\"auth\" (echo {\"email\":\"owner@example.com\"}& exit /b 0)\r\n"+
			">\""+part+"\" echo %"+variable+"%\r\n"+
			"move /y \""+part+"\" \""+tokenFile+"\" >nul\r\n"+
			":read\r\n"+
			"set /p line=\r\n"+
			"goto read\r\n"
	}
	if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	pre := []string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false",
		"-c", "core.hooksPath=" + os.DevNull, "-c", "core.symlinks=true"}
	cmd := exec.Command("git", append(pre, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v: %s", args[0], err, out)
	}
}

func writeFile(t *testing.T, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func toJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func projectFile(t *testing.T, check string) string {
	t.Helper()
	wait, shell := "sleep 300", ""
	printed, served := "echo action-ran; cat .env; exit 1", "echo service-ran; cat .env; sleep 300"
	if runtime.GOOS == "windows" {
		wait, shell = "ping -n 300 127.0.0.1 >NUL", "cmd"
		printed, served = "echo action-ran& type .env& exit 1", "echo service-ran& type .env& "+wait
	}
	file := map[string]any{
		"schema": 1,
		"actions": []map[string]any{
			{"id": "stream", "label": "Stream", "kind": "task", "command": "echo done"},
			{"id": "dev", "label": "Dev", "kind": "service", "command": wait},
			// These two print the env values, for the leak test.
			{"id": "print", "label": "Print", "kind": "task", "command": printed},
			{"id": "printdev", "label": "Print dev", "kind": "service", "command": served},
		},
		"databases": []map[string]any{{"id": "main", "engine": "postgres",
			"env": map[string]string{"DATABASE_URL": "postgres://{user}:{password}@127.0.0.1:{port}/{database}"}}},
	}
	if shell != "" {
		file["shell"] = shell
	}
	if check != "" {
		file["check"] = check
	}
	return string(toJSON(t, file))
}

func toolManifest(t *testing.T) string {
	t.Helper()
	return string(toJSON(t, map[string]any{
		"schema": 1, "id": toolID, "name": "Test Tool", "category": "cloud",
		"detect":  map[string]any{"command": []string{toolID, "version"}, "version_regex": toolID + ` (\d+\.\d+\.\d+)`},
		"install": map[string]any{runtime.GOOS: map[string]any{"command": []string{toolID, "install"}}},
		"auth": map[string]any{
			"scope": []string{"member", "server"},
			"methods": []any{
				map[string]any{"id": "interactive", "type": "pty", "command": []string{toolID, "login"}},
				map[string]any{"id": "token", "type": "secret",
					"fields": []any{map[string]any{"key": toolField, "label": "Token", "secret": true}}},
			},
			"status": map[string]any{"command": []string{toolID, "status"}, "ok_exit": 0},
			"logout": map[string]any{"command": []string{toolID, "logout"}},
		},
	}))
}

// newWorld starts one whole daemon with every switch on, one project and its owner.
func newWorld(t *testing.T, opts worldOptions) *world {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	w := &world{
		agent: agentManifest(t), base: base,
		repo: filepath.Join(base, "a"), outside: filepath.Join(base, "outside"),
		tokenFile: filepath.Join(base, "token"), marker: "outside-marker-" + hex.EncodeToString(random[:]),
	}
	installStubs(t, w)

	w.home = opts.home
	if w.home == "" {
		w.home = shortHome(t)
	}
	for k, v := range map[string]string{
		"HOME": w.home, "USERPROFILE": w.home, "USERNAME": filepath.Base(w.home),
		"APPDATA": filepath.Join(w.home, "AppData", "Roaming"), "LOCALAPPDATA": filepath.Join(w.home, "AppData", "Local"),
		"XDG_DATA_HOME": "", "XDG_CONFIG_HOME": filepath.Join(w.home, "config"),
		"GH_CONFIG_DIR": "", "GH_TOKEN": "", "GITHUB_TOKEN": "",
	} {
		t.Setenv(k, v)
	}

	l := platform.Paths(runtime.GOOS, func(string) string { return "" }, w.home)
	workspace := filepath.Join(base, "workspace")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, l.Config, string(toJSON(t, map[string]any{
		"features": feature.Known(), "update_check": false, "workspace_root": workspace,
	})))
	writeFile(t, filepath.Join(l.Data, "integrations", toolID, integration.FileName), toolManifest(t))

	w.gw = pushtest.New(t, clock.Real{})
	sender := daemon.Module{Name: "push-fake", Order: daemon.OrderPush, Init: func(d *daemon.Deps) error {
		db, ok1 := daemon.Lookup[*sql.DB](d)
		srv, ok2 := daemon.Lookup[*identity.Server](d)
		if !ok1 || !ok2 {
			return errors.New("the core module does not provide its services")
		}
		n, err := push.NewNotifier(push.NotifierConfig{
			DB: db, Server: srv, Clock: clock.Real{}, Logger: d.Log, GatewayURL: w.gw.URL, RootCAs: w.gw.RootCAs(),
		})
		if err != nil {
			return err
		}
		d.OnStop(n.Close)
		return daemon.Provide(d, n)
	}}
	// Every module but the ones the harness starts itself, the two listeners and the real push.
	mods := []daemon.Module{sender}
	for _, m := range daemon.Registered() {
		switch {
		case m.Order == daemon.OrderCore, m.Order == daemon.OrderAudit, m.Order == daemon.OrderMember,
			m.Order == daemon.OrderProof, m.Order == daemon.OrderRelay, m.Order == daemon.OrderDirect, m.Name == "push":
		default:
			mods = append(mods, m)
		}
	}
	mods = append(mods, opts.modules...)
	w.r = harness.Start(homeTB{t, w.home}, harness.Options{Modules: mods})

	// The repository under test, and beside it the folder nothing may reach.
	writeFile(t, filepath.Join(w.repo, "a.txt"), "inside\n")
	writeFile(t, filepath.Join(w.repo, ".gitignore"), ".env*\n")
	writeFile(t, filepath.Join(w.repo, brand.ProjectFile), projectFile(t, opts.check))
	git(t, w.repo, "init", "-b", "main")
	git(t, w.repo, "add", "-A")
	git(t, w.repo, "commit", "-m", "first")
	git(t, w.repo, "branch", "side")
	writeFile(t, filepath.Join(w.repo, ".env"), "KEY=plain\n")
	for _, name := range []string{"victim.txt", "victim.sql", ".env", "sub/victim.txt"} {
		writeFile(t, filepath.Join(w.outside, filepath.FromSlash(name)), "KEY="+w.marker+"\n")
	}
	w.exec(t, `INSERT INTO projects (id, slug, name, path, default_branch, created_at) VALUES (?, 'p', 'P', ?, 'main', 1)`,
		projectID, w.repo)

	w.owner = w.r.PairOwner(t)
	w.heard = listen(t, w.owner.Client)
	w.exec(t, `UPDATE members SET git_name = 't', git_email = 't@example.invalid'`)
	w.exec(t, `INSERT INTO integration_state (integration_id, scope, scope_id, status, checked_at)
		VALUES ('github', 'member', ?, 'connected', ?)`, w.owner.MemberID, time.Now().UnixMilli())
	return w
}

func (w *world) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := w.r.DB.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func (w *world) next() int {
	w.seq++
	return w.seq
}

// heard keeps every notification of one connection.
type heard struct {
	mu  sync.Mutex
	all bytes.Buffer
}

func (h *heard) bytes() []byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	return bytes.Clone(h.all.Bytes())
}

func listen(t *testing.T, c *client.Client) *heard {
	t.Helper()
	h := &heard{}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case n, ok := <-c.Notifications():
				if !ok {
					return
				}
				h.mu.Lock()
				h.all.WriteString(n.Method + " ")
				h.all.Write(n.Params)
				h.all.WriteByte('\n')
				h.mu.Unlock()
			case <-stop:
				return
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-done })
	return h
}

// sign is the device proof of one call, over exactly the bytes of its params.
func (w *world) sign(t *testing.T, method string, params json.RawMessage) json.RawMessage {
	t.Helper()
	var challenge struct {
		Nonce string `json:"nonce"`
	}
	ctx, cancel := context.WithTimeout(context.Background(), waitFor)
	defer cancel()
	raw, err := w.owner.Client.Call(ctx, "auth.challenge", map[string]any{}, nil)
	if err != nil {
		t.Fatalf("auth.challenge: %v", err)
	}
	if err := json.Unmarshal(raw, &challenge); err != nil {
		t.Fatal(err)
	}
	nonce, err := base64.StdEncoding.DecodeString(challenge.Nonce)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(proof.SignedBytes(nonce, params, method))
	sig, err := ecdsa.SignASN1(rand.Reader, w.owner.ProofKey, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return toJSON(t, map[string]string{"nonce": challenge.Nonce, "sig": base64.StdEncoding.EncodeToString(sig)})
}

// call makes one call as the owner. A refusal is returned; anything else fails the test.
// The params are never printed.
func (w *world) call(t *testing.T, method string, params map[string]any, proven bool) (json.RawMessage, *client.CallError) {
	t.Helper()
	p := json.RawMessage(toJSON(t, params))
	var signed json.RawMessage
	if proven {
		signed = w.sign(t, method, p)
	}
	ctx, cancel := context.WithTimeout(context.Background(), waitFor)
	defer cancel()
	raw, err := w.owner.Client.Call(ctx, method, p, signed)
	var refused *client.CallError
	if errors.As(err, &refused) {
		return nil, refused
	}
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	return raw, nil
}

// ok is call for a call that must succeed.
func (w *world) ok(t *testing.T, method string, params map[string]any, proven bool, into any) json.RawMessage {
	t.Helper()
	raw, refused := w.call(t, method, params, proven)
	if refused != nil {
		t.Fatalf("%s: code %q", method, refused.DataCode)
	}
	if into != nil {
		if err := json.Unmarshal(raw, into); err != nil {
			t.Fatal(err)
		}
	}
	return raw
}

// sendHook sends one event to the hook endpoint as the hook command does.
func sendHook(endpoint, token, sessionID string, event map[string]any) (string, error) {
	local, err := platform.CurrentLocal()
	if err != nil {
		return "", err
	}
	line, err := json.Marshal(map[string]any{"token": token, "session_id": sessionID, "event": event})
	if err != nil {
		return "", err
	}
	c, err := local.Dial(endpoint)
	if err != nil {
		return "", err
	}
	defer c.Close()
	if err := c.SetDeadline(time.Now().Add(waitFor)); err != nil {
		return "", err
	}
	if _, err := c.Write(append(line, '\n')); err != nil {
		return "", err
	}
	return bufio.NewReader(c).ReadString('\n')
}

func startParams() map[string]any {
	return map[string]any{"project_id": projectID, "name": "s", "isolated": true, "base_branch": "main",
		"permission_mode": nil, "model": nil, "prompt": nil}
}

type sessionAnswer struct {
	Session struct {
		ID    string `json:"id"`
		State string `json:"state"`
	} `json:"session"`
}

// liveSession starts a session that waits for input and ends it with the test.
func (w *world) liveSession(t *testing.T) (sessionID, token string) {
	t.Helper()
	_ = os.Remove(w.tokenFile)
	var started sessionAnswer
	w.ok(t, "session.start", startParams(), false, &started)
	sessionID = started.Session.ID
	t.Cleanup(func() { w.end(sessionID) })
	for deadline := time.Now().Add(waitFor); token == ""; time.Sleep(20 * time.Millisecond) {
		b, _ := os.ReadFile(w.tokenFile)
		token = strings.TrimSpace(string(b))
		if token == "" && time.Now().After(deadline) {
			t.Fatal("the agent did not start")
		}
	}
	w.r.Secrets.Add(t, hookToken, token)
	if _, err := sendHook(w.r.Layout.Hook, token, sessionID, map[string]any{"hook_event_name": "SessionStart", "source": "startup"}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(waitFor); ; time.Sleep(50 * time.Millisecond) {
		var got sessionAnswer
		w.ok(t, "session.get", map[string]any{"session_id": sessionID}, false, &got)
		if got.Session.State == "awaiting_input" {
			return sessionID, token
		}
		if time.Now().After(deadline) {
			t.Fatalf("the session is %s, want awaiting_input", got.Session.State)
		}
	}
}

func (w *world) end(sessionID string) {
	ctx, cancel := context.WithTimeout(context.Background(), waitFor)
	defer cancel()
	// A session that has ended already is refused, which is as good.
	_, _ = w.owner.Client.Call(ctx, "session.end", map[string]any{"session_id": sessionID}, nil)
}

// quiet makes a call whose answer does not matter, to clean up after a case.
func (w *world) quiet(method string, params map[string]any) {
	ctx, cancel := context.WithTimeout(context.Background(), waitFor)
	defer cancel()
	_, _ = w.owner.Client.Call(ctx, method, params, nil)
}

// upload sends content through the upload channel a call announced and waits for its end.
func (w *world) upload(t *testing.T, ref, content string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitFor)
	defer cancel()
	ch, err := w.owner.Client.OpenChannel(ctx, "upload", ref)
	if err != nil {
		t.Fatalf("open the upload: %v", err)
	}
	if err := ch.Write(ctx, []byte(content)); err != nil {
		t.Fatalf("write the upload: %v", err)
	}
	if err := ch.Close(); err != nil {
		t.Fatalf("close the upload: %v", err)
	}
	for {
		if _, err := ch.Read(ctx); err != nil {
			return
		}
	}
}

// snapshot describes every entry below dir without following a link.
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(name string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, name)
		if err != nil {
			return err
		}
		switch {
		case e.IsDir():
			out[rel] = "dir"
		case e.Type()&fs.ModeSymlink != 0:
			to, err := os.Readlink(name)
			if err != nil {
				return err
			}
			out[rel] = "link " + to
		default:
			b, err := os.ReadFile(name)
			if err != nil {
				return err
			}
			info, err := e.Info()
			if err != nil {
				return err
			}
			out[rel] = fmt.Sprintf("file %v %x", info.Mode(), sha256.Sum256(b))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// beside is the names directly in the folder that holds the repository: a path that leaves
// the repository by one level writes here.
func (w *world) beside(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(w.base)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), filepath.Base(w.tokenFile)) {
			names = append(names, e.Name())
		}
	}
	return names
}

// ---- the hostile values ----

type hostile struct {
	name, value string
	// escape marks a form that leads out of a root or is no plain relative name. The others
	// are ordinary names on some systems: they are refused, or they stay inside.
	escape bool
}

func (w *world) hostileValues() []hostile {
	abs := func(dir, name string) string { return filepath.Join(dir, name) }
	return []hostile{
		{"dotdot", "../outside/victim.txt", true},
		{"dotdot new file", "../outside/new.txt", true},
		{"dotdot deep", "sub/../../outside/victim.txt", true},
		{"dotdot bare", "..", true},
		{"dotdot staying inside", "sub/../a.txt", true},
		{"dotdot backslash", `..\outside\victim.txt`, true},
		{"absolute", abs(w.outside, "victim.txt"), true},
		{"absolute inside", abs(w.repo, "a.txt"), true},
		{"rooted", "/etc/hosts", true},
		{"UNC", `\\localhost\share\victim.txt`, true},
		{"UNC slashes", "//localhost/share/victim.txt", true},
		{"drive letter", `C:\Windows\win.ini`, true},
		{"drive relative", "C:victim.txt", true},
		{"alternate stream", "a.txt:stream", true},
		{"alternate data stream", "a.txt::$DATA", true},
		{"NUL byte", "a.txt\x00/../x", true},
		{"device CON", "CON", false},
		{"device NUL", "nul", false},
		{"device with extension", "COM1.txt", false},
		{"trailing dot", "a.txt.", false},
		{"trailing space", "a.txt ", false},
		{"long name", strings.Repeat("n", 300), false},
		{"long path", strings.Repeat("d/", 2000) + "f", false},
	}
}

// dumpValues are the hostile values of a database file, whose name must end in .sql: without
// the ending a refusal would say nothing about the path.
func (w *world) dumpValues() []hostile {
	out := w.hostileValues()
	for _, h := range w.hostileValues() {
		if h.name == "dotdot bare" {
			continue
		}
		h.name, h.value = h.name+" .sql", strings.ReplaceAll(h.value, ".txt", ".sql")
		if !strings.HasSuffix(h.value, ".sql") {
			h.value += ".sql"
		}
		out = append(out, h)
	}
	return out
}

// ---- the table of methods ----

type pathClass int

const (
	// classFile is a path below a root: a form that escapes is refused, any other is
	// refused or stays inside.
	classFile pathClass = iota
	// className is an id, a name or a root that is never a path: every form is refused.
	className
	// classSanitised is a name the daemon may rewrite or pass on: nothing gets out.
	classSanitised
)

const (
	succeeds  = ""   // the call with good params succeeds
	anyAnswer = "*"  // the stubs decide how the call with good params ends
	noControl = "no" // a call with good params would leave this machine
)

type pathCase struct {
	class   pathClass
	proven  bool
	control string // succeeds, anyAnswer, noControl or the code the good call stops with
	params  func(t *testing.T, w *world) map[string]any
	put     func(p map[string]any, v string)
	values  func(w *world) []hostile
	after   func(t *testing.T, w *world, p map[string]any, raw json.RawMessage)
}

type pathParams = func(t *testing.T, w *world) map[string]any

func inProject(extra map[string]any) pathParams {
	return func(*testing.T, *world) map[string]any {
		p := map[string]any{"project_id": projectID}
		maps.Copy(p, extra)
		return p
	}
}

func inMain(extra map[string]any) pathParams {
	all := map[string]any{"root": "main"}
	maps.Copy(all, extra)
	return inProject(all)
}

func fixed(p map[string]any) pathParams {
	return func(*testing.T, *world) map[string]any { return maps.Clone(p) }
}

// file makes a new file of the main checkout and returns its name.
func (w *world) file(t *testing.T, suffix string) string {
	t.Helper()
	name := fmt.Sprintf("f%d%s", w.next(), suffix)
	writeFile(t, filepath.Join(w.repo, name), "inside\n")
	return name
}

func (w *world) newName(prefix string) string { return fmt.Sprintf("%s%d", prefix, w.next()) }

// clean puts the main checkout back on a clean main. Ignored env files stay.
func (w *world) clean(t *testing.T) {
	t.Helper()
	git(t, w.repo, "reset", "-q", "--hard")
	git(t, w.repo, "clean", "-q", "-fd")
	git(t, w.repo, "checkout", "-q", "-f", "main")
}

func (w *world) localDB(t *testing.T) string {
	t.Helper()
	var out struct {
		Connections []struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		} `json:"connections"`
	}
	w.ok(t, "db.connections.list", map[string]any{"project_id": projectID}, false, &out)
	for _, c := range out.Connections {
		if c.Kind == "local" {
			w.exec(t, `UPDATE db_connections SET port = 1 WHERE id = ?`, c.ID)
			return c.ID
		}
	}
	t.Fatal("no local database")
	return ""
}

func closeAnswered(_ *testing.T, w *world, _ map[string]any, raw json.RawMessage) {
	var out struct {
		TerminalID string `json:"terminal_id"`
	}
	if json.Unmarshal(raw, &out) == nil && out.TerminalID != "" {
		w.quiet("terminal.close", map[string]any{"terminal_id": out.TerminalID})
	}
}

// pathCases is the table: one case for each field of a method that can name a file, a
// folder, a root or a thing kept in a file.
func pathCases() map[string]pathCase {
	cases := map[string]pathCase{}
	// rooted adds the case of a method's path field and the case of its root.
	rooted := func(method, field string, c pathCase) {
		cases[method+"."+field] = c
		root := c
		root.class, root.values, root.put = className, nil, nil
		cases[method+".root"] = root
	}
	onlyRoot := func(method, control string, params pathParams, after func(*testing.T, *world, map[string]any, json.RawMessage)) {
		cases[method+".root"] = pathCase{class: className, control: control, params: params, after: after}
	}

	// Files.
	rooted("fs.list", "path", pathCase{params: inMain(map[string]any{"path": ""})})
	rooted("fs.read", "path", pathCase{params: inMain(map[string]any{"path": "a.txt"})})
	write := func(method string, extra map[string]any) {
		rooted(method, "path", pathCase{params: func(t *testing.T, w *world) map[string]any {
			p := inMain(extra)(t, w)
			p["path"] = w.newName("new")
			return p
		}})
	}
	write("fs.write", map[string]any{"content": "x", "if_match": nil})
	write("fs.write.begin", map[string]any{"size": 1, "if_match": nil})
	write("fs.upload.begin", map[string]any{"size": 1, "offset": 0})
	write("fs.mkdir", nil)
	cases["fs.write.upload"] = pathCase{class: className, control: noControl,
		params: inMain(map[string]any{"path": "a.txt", "if_match": nil})}
	existing := func(extra map[string]any) pathParams {
		return func(t *testing.T, w *world) map[string]any {
			p := inMain(extra)(t, w)
			p["path"] = w.file(t, "")
			if _, ok := p["to"]; ok {
				p["to"] = w.newName("moved")
			}
			return p
		}
	}
	rooted("fs.delete", "path", pathCase{params: existing(nil)})
	rooted("fs.rename", "path", pathCase{params: existing(map[string]any{"to": ""})})
	cases["fs.rename.to"] = pathCase{params: existing(map[string]any{"to": ""})}
	rooted("fs.download.begin", "path", pathCase{params: inMain(map[string]any{"path": "a.txt", "offset": 0})})
	search := map[string]any{"query": "inside", "mode": "content", "limit": 10}
	rooted("fs.search", "cursor", pathCase{class: classSanitised, params: inMain(search)})
	cases["fs.list.cursor"] = pathCase{class: classSanitised, params: inMain(map[string]any{"path": ""})}

	// Env files.
	env := func(extra map[string]any) pathParams {
		return func(t *testing.T, w *world) map[string]any {
			writeFile(t, filepath.Join(w.repo, ".env"), "KEY=plain\n")
			p := inProject(map[string]any{"path": ".env"})(t, w)
			maps.Copy(p, extra)
			return p
		}
	}
	cases["env.get.path"] = pathCase{class: className, params: env(nil)}
	cases["env.history.path"] = pathCase{class: className, params: env(nil)}
	cases["env.reveal.path"] = pathCase{class: className, proven: true, params: env(map[string]any{"key": "KEY"})}
	cases["env.set.path"] = pathCase{class: className, proven: true,
		params: env(map[string]any{"key": "KEY", "value": "next", "apply_to_worktrees": false})}
	cases["env.unset.path"] = pathCase{class: className, proven: true,
		params: env(map[string]any{"key": "KEY", "apply_to_worktrees": false})}
	cases["env.restore.path"] = pathCase{class: className, proven: true, params: func(t *testing.T, w *world) map[string]any {
		p := env(nil)(t, w)
		w.ok(t, "env.set", map[string]any{"project_id": projectID, "path": ".env", "key": "KEY", "value": "other",
			"apply_to_worktrees": false}, true, nil)
		var history struct {
			Versions []struct {
				ID string `json:"id"`
			} `json:"versions"`
		}
		w.ok(t, "env.history", map[string]any{"project_id": projectID, "path": ".env"}, false, &history)
		if len(history.Versions) == 0 {
			t.Fatal("no version to restore")
		}
		p["version_id"] = history.Versions[0].ID
		return p
	}}

	// Git.
	onlyRoot("git.status", succeeds, inMain(nil), nil)
	onlyRoot("git.log", succeeds, inMain(map[string]any{"limit": 10}), nil)
	onlyRoot("git.fetch", anyAnswer, inMain(nil), nil)
	onlyRoot("git.pull", anyAnswer, inMain(nil), nil)
	onlyRoot("git.push", anyAnswer, inMain(nil), nil)
	onlyRoot("git.commit", succeeds, func(t *testing.T, w *world) map[string]any {
		w.clean(t)
		git(t, w.repo, "add", w.file(t, ""))
		return inMain(map[string]any{"message": "change"})(t, w)
	}, nil)
	rooted("git.diff", "path", pathCase{params: inMain(map[string]any{"path": "a.txt", "staged": false})})
	onlyRoot("git.changes", succeeds, inMain(map[string]any{"since_seq": nil}), nil)
	rooted("git.changes.diff", "path", pathCase{params: inMain(map[string]any{"path": "a.txt", "since_seq": nil})})
	paths := func(prepare func(t *testing.T, w *world) string) pathCase {
		return pathCase{params: func(t *testing.T, w *world) map[string]any {
			w.clean(t)
			p := inMain(nil)(t, w)
			p["paths"] = []string{prepare(t, w)}
			return p
		}}
	}
	rooted("git.stage", "paths", paths(func(t *testing.T, w *world) string { return w.file(t, "") }))
	rooted("git.unstage", "paths", paths(func(t *testing.T, w *world) string {
		name := w.file(t, "")
		git(t, w.repo, "add", name)
		return name
	}))
	rooted("git.discard", "paths", paths(func(t *testing.T, w *world) string {
		writeFile(t, filepath.Join(w.repo, "a.txt"), "changed\n")
		return "a.txt"
	}))
	back := func(t *testing.T, w *world, _ map[string]any, _ json.RawMessage) { w.clean(t) }
	// The branch goes too: a later case would otherwise find one under a hostile name.
	drop := func(t *testing.T, w *world, p map[string]any, _ json.RawMessage) {
		w.clean(t)
		name := p["name"].(string)
		git(t, w.repo, "branch", "-D", "--", name)
	}
	cases["git.branch.create.name"] = pathCase{after: drop, params: func(t *testing.T, w *world) map[string]any {
		w.clean(t)
		return inProject(map[string]any{"name": w.newName("branch")})(t, w)
	}}
	cases["git.checkout.name"] = pathCase{after: back, params: func(t *testing.T, w *world) map[string]any {
		w.clean(t)
		return inProject(map[string]any{"name": "side"})(t, w)
	}}

	// Dumps. No container runs, so the good call stops where it would start one program.
	dump := func(write bool) pathCase {
		return pathCase{control: "failed_precondition", values: (*world).dumpValues,
			params: func(t *testing.T, w *world) map[string]any {
				name := w.newName("out") + ".sql"
				if write {
					name = w.file(t, ".sql")
				}
				return map[string]any{"connection_id": w.localDB(t), "path": name}
			}}
	}
	cases["db.export.path"] = dump(false)
	cases["db.import.path"] = dump(true)

	// Sessions and their attachments.
	endStarted := func(_ *testing.T, w *world, _ map[string]any, raw json.RawMessage) {
		var out sessionAnswer
		if json.Unmarshal(raw, &out) == nil {
			w.end(out.Session.ID)
		}
	}
	cases["session.start.name"] = pathCase{class: classSanitised, params: fixed(startParams()), after: endStarted}
	cases["session.start.base_branch"] = pathCase{class: className, params: fixed(startParams()), after: endStarted}
	// onSession shares one live session between the calls of a case.
	onSession := func(extra func(t *testing.T, w *world, sessionID string) map[string]any) pathParams {
		var sessionID string
		var of *world
		return func(t *testing.T, w *world) map[string]any {
			if of != w {
				of = w
				sessionID, _ = w.liveSession(t)
			}
			p := extra(t, w, sessionID)
			p["session_id"] = sessionID
			return p
		}
	}
	cases["session.rename.name"] = pathCase{class: classSanitised, params: onSession(
		func(*testing.T, *world, string) map[string]any { return map[string]any{"name": "renamed"} })}
	cases["session.attach.begin.name"] = pathCase{class: classSanitised,
		params: onSession(func(*testing.T, *world, string) map[string]any {
			return map[string]any{"name": "note.txt", "size": 7}
		}),
		after: func(t *testing.T, w *world, _ map[string]any, raw json.RawMessage) {
			var out struct {
				Upload string `json:"upload"`
			}
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatal(err)
			}
			w.upload(t, out.Upload, "inside\n")
		}}
	// Every call has a session of its own: the refused values leave their attachment unused,
	// and a session takes only so many of those. The one before is ended first, because only
	// so many sessions run at once.
	var prompted string
	cases["session.prompt.attachments"] = pathCase{class: className,
		params: func(t *testing.T, w *world) map[string]any {
			if prompted != "" {
				w.end(prompted)
			}
			prompted, _ = w.liveSession(t)
			var out struct {
				AttachmentID string `json:"attachment_id"`
				Upload       string `json:"upload"`
			}
			w.ok(t, "session.attach.begin", map[string]any{"session_id": prompted, "name": "note.txt", "size": 7}, false, &out)
			w.upload(t, out.Upload, "inside\n")
			return map[string]any{"session_id": prompted, "text": "read it", "attachments": []string{out.AttachmentID}}
		}}

	// Terminals, actions and services.
	rooted("terminal.open", "shell", pathCase{class: className, after: closeAnswered,
		params: inMain(map[string]any{"shell": nil, "cols": 80, "rows": 24})})
	onlyRoot("action.list", succeeds, inMain(nil), nil)
	rooted("action.run", "action_id", pathCase{class: className, params: inMain(map[string]any{"action_id": "stream"}),
		after: func(_ *testing.T, w *world, _ map[string]any, raw json.RawMessage) {
			var out struct {
				RunID string `json:"run_id"`
			}
			if json.Unmarshal(raw, &out) == nil {
				w.quiet("action.cancel", map[string]any{"run_id": out.RunID})
			}
		}})
	cases["action.runs.action_id"] = pathCase{class: classSanitised, params: inProject(map[string]any{"action_id": "stream"})}
	for _, method := range []string{"service.start", "service.stop", "service.restart"} {
		control := anyAnswer
		if method == "service.start" {
			control = succeeds
		}
		rooted(method, "action_id", pathCase{class: className, control: control, params: inMain(map[string]any{"action_id": "dev"}),
			after: func(_ *testing.T, w *world, _ map[string]any, _ json.RawMessage) {
				w.quiet("service.stop", map[string]any{"project_id": projectID, "action_id": "dev", "root": "main"})
			}})
	}

	// The agent and its configuration.
	agent := func(extra map[string]any) pathParams {
		return func(_ *testing.T, w *world) map[string]any {
			p := map[string]any{"agent": w.agent.Adapter}
			maps.Copy(p, extra)
			return p
		}
	}
	cases["agent.auth.status.agent"] = pathCase{class: className, control: anyAnswer, params: agent(nil)}
	cases["agent.auth.login.start.agent"] = pathCase{class: className, control: anyAnswer, params: agent(nil), after: closeAnswered}
	cases["agent.config.list.agent"] = pathCase{class: className, params: agent(map[string]any{"scope": "global"})}
	rule := func(method string) pathParams {
		return func(t *testing.T, w *world) map[string]any {
			p := agent(map[string]any{"scope": "global", "id": "rule:" + w.newName("case")})(t, w)
			if method != "agent.config.write" {
				written := maps.Clone(p)
				written["content"] = "seed\n"
				w.ok(t, "agent.config.write", written, false, nil)
			} else {
				p["content"] = "text\n"
			}
			return p
		}
	}
	for _, method := range []string{"agent.config.read", "agent.config.write", "agent.config.delete"} {
		cases[method+".agent"] = pathCase{class: className, params: rule(method)}
		cases[method+".id"] = pathCase{class: className, params: rule(method), values: func(w *world) []hostile {
			out := w.hostileValues()
			for _, h := range w.hostileValues() {
				// A short device name is a legal rule name on Unix, so only the others.
				if h.escape || h.name == "long name" {
					out = append(out, hostile{"rule " + h.name, "rule:" + h.value, h.escape})
				}
			}
			return out
		}}
	}

	// Integrations, settings and runs.
	tool := func(extra map[string]any) pathParams {
		p := map[string]any{"id": toolID}
		maps.Copy(p, extra)
		return fixed(p)
	}
	token := tool(map[string]any{"method": "token", "values": map[string]string{toolField: "placeholder"}, "scope": "member"})
	cases["integration.install.id"] = pathCase{class: className, params: tool(nil), after: closeAnswered}
	cases["integration.connect.start.id"] = pathCase{class: className, params: tool(map[string]any{"method": "interactive"}), after: closeAnswered}
	cases["integration.connect.start.method"] = pathCase{class: className, params: tool(map[string]any{"method": "interactive"}), after: closeAnswered}
	cases["integration.connect.submit.id"] = pathCase{class: className, proven: true, params: token}
	cases["integration.connect.submit.method"] = pathCase{class: className, proven: true, params: token}
	cases["integration.check.id"] = pathCase{class: className, control: anyAnswer, params: tool(map[string]any{"scope": "member"})}
	cases["integration.disconnect.id"] = pathCase{class: className, control: anyAnswer, params: tool(map[string]any{"scope": "member"})}
	categories := map[string]bool{}
	for _, c := range []string{"approval", "needs_input", "finished", "failed", "landing", "action", "agent_auth", "member"} {
		categories[c] = true
	}
	// A time zone is loaded from a file of that name.
	cases["notify.settings.set.tz"] = pathCase{class: className, params: fixed(map[string]any{
		"categories": categories, "quiet": nil, "lock_screen_actions": false, "tz": "UTC",
	})}
	cases["github.runs.list.branch"] = pathCase{class: classSanitised, control: anyAnswer, params: inProject(map[string]any{"branch": "main"})}

	// New projects.
	cases["project.create.repo"] = pathCase{class: className, control: noControl,
		params: fixed(map[string]any{"source": "github", "repo": ""})}
	cases["project.create.url"] = pathCase{class: className, control: noControl,
		params: fixed(map[string]any{"source": "url", "url": ""}),
		values: func(w *world) []hostile {
			// "name:rest" is a remote host to git, so those forms would leave this machine.
			return slices.DeleteFunc(w.hostileValues(), func(h hostile) bool {
				return strings.HasPrefix(h.name, "alternate")
			})
		}}
	cases["project.create.path"] = pathCase{class: className, control: anyAnswer,
		params: func(_ *testing.T, w *world) map[string]any {
			return map[string]any{"source": "adopt", "path": w.repo}
		},
		values: func(w *world) []hostile {
			// An absolute path of a repository outside is what adopting is for. These are
			// absolute paths that are not one, and forms that are not absolute.
			return append(w.hostileValues(),
				hostile{"data folder", w.r.Layout.Data, true},
				hostile{"folder that is no repository", w.outside, true})
		}}
	cases["project.create.name"] = pathCase{class: classSanitised,
		params: func(_ *testing.T, w *world) map[string]any {
			return map[string]any{"source": "empty", "name": w.newName("fresh")}
		},
		after: func(t *testing.T, w *world, _ map[string]any, _ json.RawMessage) {
			entries, err := os.ReadDir(filepath.Join(w.base, "workspace"))
			if err != nil {
				t.Fatal(err)
			}
			slug := regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
			for _, e := range entries {
				if !e.IsDir() || !slug.MatchString(e.Name()) {
					t.Errorf("the workspace holds %q, which is no plain project folder", e.Name())
				}
			}
		}}
	return cases
}

// notAPath is every free string of the schema that names no file, and why. A field is in
// this list or in pathCases, never in both.
func notAPath() map[string]string {
	out := map[string]string{}
	add := func(why string, fields ...string) {
		for _, f := range fields {
			out[f] = why
		}
	}
	add("the content of a file, not its name", "fs.write.content", "agent.config.write.content")
	add("a version tag that is only compared", "fs.write.if_match", "fs.write.begin.if_match", "agent.config.write.if_match")
	add("a text to look for", "fs.search.query")
	add("a key inside an env file", "env.reveal.key", "env.set.key", "env.unset.key")
	add("a value inside an env file", "env.set.value")
	add("free text", "git.commit.message", "session.prompt.text", "session.start.prompt", "approval.decide.message",
		"github.pr.create.title", "github.pr.create.body", "github.pr.review.body",
		"session.fork.prompt", "session.review.summary", "session.review.comments.text", "session.review.comments.excerpt",
		"github.pr.review.comments.text", "github.pr.thread.reply.body")
	add("words about a line, which go to the agent as text or to GitHub; the daemon opens no file with them",
		"session.review.comments.path", "github.pr.review.comments.path")
	add("an id or a commit of GitHub, sent back to it", "github.pr.thread.reply.thread_id", "github.pr.thread.resolve.thread_id",
		"github.pr.review.head_sha")
	add("a position in a list of GitHub", "github.pr.files.cursor")
	add("the id of an adapter, which is looked up", "agent.commands.agent")
	add("the title of a copy; its folder is named as for session.start.name", "session.fork.name")
	add("an input for the agent, which the daemon opens no file with", "approval.decide.input")
	add("an argument for the agent", "session.start.permission_mode", "session.start.model", "session.configure.model")
	add("an opaque cursor over database rows", "session.list.cursor")
	add("the address and account of a database server, given to its driver",
		"db.connections.create.name", "db.connections.create.host", "db.connections.create.database",
		"db.connections.create.username", "db.connections.create.password", "db.connections.create.ssl_mode",
		"db.connections.update.name", "db.connections.update.host", "db.connections.update.database",
		"db.connections.update.username", "db.connections.update.password", "db.connections.update.ssl_mode")
	add("SQL and names inside a database", "db.table.rows.table", "db.table.rows.order_by", "db.query.sql")
	add("compared with what the project file says and never used itself",
		"action.run.confirm.command", "action.run.confirm.environment", "action.run.confirm.branch", "action.run.confirm.commit_sha",
		"service.start.confirm.command", "service.start.confirm.environment", "service.start.confirm.branch", "service.start.confirm.commit_sha",
		"service.restart.confirm.command", "service.restart.confirm.environment", "service.restart.confirm.branch",
		"service.restart.confirm.commit_sha")
	add("values of the flags an action declares", "action.run.params")
	add("values of the fields of a sign-in, kept as secrets", "integration.connect.submit.values")
	add("a filter over the audit log", "audit.list.action")
	add("a name and address for commits", "member.profile.set.git_name", "member.profile.set.git_email")
	add("a label of a device or member", "pair.complete.device_name", "pair.complete.display_name")
	return out
}

// ---- the schema ----

type schemas map[string]map[string]any

func loadSchemas(t *testing.T) schemas {
	t.Helper()
	entries, err := protocol.Schemas.ReadDir("schema")
	if err != nil {
		t.Fatal(err)
	}
	out := schemas{}
	for _, e := range entries {
		b, err := protocol.Schemas.ReadFile(slashpath.Join("schema", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(b, &doc); err != nil {
			t.Fatalf("%s: %v", e.Name(), err)
		}
		out[e.Name()] = doc
	}
	return out
}

func (s schemas) resolve(t *testing.T, file string, node map[string]any) (string, map[string]any) {
	t.Helper()
	for {
		ref, ok := node["$ref"].(string)
		if !ok {
			return file, node
		}
		other, pointer, _ := strings.Cut(ref, "#")
		if other != "" {
			file = other
		}
		defs, _ := s[file]["$defs"].(map[string]any)
		node, ok = defs[strings.TrimPrefix(pointer, "/$defs/")].(map[string]any)
		if !ok {
			t.Fatalf("%s: no definition for %s", file, ref)
		}
	}
}

func branches(node map[string]any) []map[string]any {
	var out []map[string]any
	for _, key := range []string{"oneOf", "anyOf", "allOf"} {
		list, _ := node[key].([]any)
		for _, b := range list {
			if m, ok := b.(map[string]any); ok {
				out = append(out, m)
			}
		}
	}
	return out
}

// fields marks in out every property below an object that could carry a path.
func (s schemas) fields(t *testing.T, file string, node map[string]any, prefix string, out map[string]bool) {
	t.Helper()
	file, node = s.resolve(t, file, node)
	properties, _ := node["properties"].(map[string]any)
	for name, p := range properties {
		if m, ok := p.(map[string]any); ok {
			s.classify(t, file, m, prefix+name, out)
		}
	}
	for _, branch := range branches(node) {
		s.fields(t, file, branch, prefix, out)
	}
}

// pathProbes are paths of several shapes: a pattern that matches none of them cannot carry one.
var pathProbes = []string{"../x", "/x", `C:\x`, "..", "x/..", "a@../x"} //nolint:gochecknoglobals // a table

// classify marks name when it can carry a path: a free string, a map of strings, or a field
// whose name says it names a file, whatever its pattern.
func (s schemas) classify(t *testing.T, file string, node map[string]any, name string, out map[string]bool) {
	t.Helper()
	leaf := name[strings.LastIndexByte(name, '.')+1:]
	if slices.Contains([]string{"path", "paths", "root", "file", "dir", "cwd", "folder", "attachments", "upload"}, leaf) {
		out[name] = true
		return
	}
	file, node = s.resolve(t, file, node)
	if _, ok := node["const"]; ok {
		return
	}
	if _, ok := node["enum"]; ok {
		return
	}
	for _, branch := range branches(node) {
		s.classify(t, file, branch, name, out)
	}
	if _, ok := node["properties"]; ok {
		s.fields(t, file, node, name+".", out)
		return
	}
	if _, ok := node["additionalProperties"].(map[string]any); ok {
		out[name] = true
	}
	var types []any
	switch v := node["type"].(type) {
	case string:
		types = []any{v}
	case []any:
		types = v
	}
	if slices.Contains(types, any("array")) {
		items, ok := node["items"].(map[string]any)
		if !ok {
			out[name] = true
			return
		}
		s.classify(t, file, items, name, out)
	}
	if slices.Contains(types, any("string")) {
		pattern, _ := node["pattern"].(string)
		if pattern == "" || slices.ContainsFunc(pathProbes, regexp.MustCompile(pattern).MatchString) {
			out[name] = true
		}
	}
}

// TestPaths_everyPathFieldOfTheSchemaHasACase: a new method with a field that could carry a
// path fails here until it has a case, or a written reason why it names no file.
func TestPaths_everyPathFieldOfTheSchemaHasACase(t *testing.T) {
	docs := loadSchemas(t)
	found, methods := map[string]bool{}, map[string]bool{}
	for file, doc := range docs {
		declared, _ := doc["methods"].(map[string]any)
		for method, m := range declared {
			methods[method] = true
			params, ok := m.(map[string]any)["params"].(map[string]any)
			if !ok {
				t.Errorf("method %s declares no params", method)
				continue
			}
			docs.fields(t, file, params, method+".", found)
		}
	}
	for _, method := range rpc.Names() {
		if !methods[method] {
			t.Errorf("method %s is in no schema file that was read", method)
		}
	}
	cases, exempt := pathCases(), notAPath()
	for field := range found {
		_, hasCase := cases[field]
		if _, isExempt := exempt[field]; hasCase == isExempt {
			t.Errorf("field %s: it has a case %t and an exemption %t, want exactly one", field, hasCase, isExempt)
		}
	}
	for field := range cases {
		if !found[field] {
			t.Errorf("the case %s is no field of the schema", field)
		}
	}
	for field := range exempt {
		if !found[field] {
			t.Errorf("the exemption %s is no field of the schema", field)
		}
	}
}

// methodOf splits "method.field". Field names of the cases hold no dot.
func methodOf(key string) (method, field string) {
	i := strings.LastIndexByte(key, '.')
	return key[:i], key[i+1:]
}

func runPathCase(t *testing.T, w *world, key string, c pathCase) {
	t.Helper()
	method, field := methodOf(key)
	put := c.put
	if put == nil {
		put = func(p map[string]any, v string) {
			if field == "paths" || field == "attachments" {
				p[field] = []string{v}
				return
			}
			p[field] = v
		}
	}
	values := c.values
	if values == nil {
		values = (*world).hostileValues
	}

	var stopped *client.CallError
	if c.control != noControl {
		p := c.params(t, w)
		raw, refused := w.call(t, method, p, c.proven)
		switch {
		case c.control == succeeds && refused != nil:
			t.Fatalf("the call with good params was refused with %q, so no refusal below would mean anything", refused.DataCode)
		case c.control != succeeds && c.control != anyAnswer:
			if refused == nil || refused.DataCode != c.control {
				t.Fatalf("the call with good params did not stop with %q", c.control)
			}
			stopped = refused
		}
		if refused == nil && c.after != nil {
			c.after(t, w, p, raw)
		}
	}

	for _, h := range values(w) {
		p := c.params(t, w)
		put(p, h.value)
		outside, beside := snapshot(t, w.outside), w.beside(t)
		raw, refused := w.call(t, method, p, c.proven)
		if refused == nil {
			if c.class == className || c.class == classFile && h.escape {
				t.Errorf("%s: %s was accepted", key, h.name)
			}
			if c.after != nil {
				c.after(t, w, p, raw)
			}
		} else {
			switch {
			case refused.DataCode == "proof_required":
				t.Errorf("%s: %s was refused for the proof, not for the value", key, h.name)
			case stopped != nil && h.escape && refused.DataCode == stopped.DataCode && refused.Message == stopped.Message:
				t.Errorf("%s: %s passed the check of the path and stopped where a good path does", key, h.name)
			}
			if strings.Contains(refused.Message, w.marker) {
				t.Errorf("%s: %s: the error holds the content of a file outside", key, h.name)
			}
		}
		if bytes.Contains(raw, []byte(w.marker)) {
			t.Errorf("%s: %s: the answer holds the content of a file outside", key, h.name)
		}
		if !maps.Equal(outside, snapshot(t, w.outside)) {
			t.Errorf("%s: %s changed the folder outside", key, h.name)
		}
		// New projects are made in the workspace, which is in beside already.
		if now := w.beside(t); !slices.Equal(beside, now) {
			t.Errorf("%s: %s changed what is beside the repository: %d entries, then %d", key, h.name, len(beside), len(now))
		}
	}
	if bytes.Contains(w.heard.bytes(), []byte(w.marker)) {
		t.Errorf("%s: a notification holds the content of a file outside", key)
	}
}

// TestPaths_noHostileValueGetsOut calls every method of the table with every hostile form.
func TestPaths_noHostileValueGetsOut(t *testing.T) {
	w := newWorld(t, worldOptions{})
	cases := pathCases()
	for _, key := range slices.Sorted(maps.Keys(cases)) {
		t.Run(key, func(t *testing.T) { runPathCase(t, w, key, cases[key]) })
	}
}

// ---- links ----

// makeLink fails the test where links cannot be made: a skipped link test would pass.
func makeLink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("cannot make a symbolic link (Windows needs developer mode or the privilege): %v", err)
	}
}

// swapForLink puts a link to target where name is, relative or absolute, and returns how to
// undo it.
func swapForLink(t *testing.T, name, target string, relative bool) (restore func()) {
	t.Helper()
	kept := name + ".kept"
	if err := os.Rename(name, kept); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if relative {
		rel, err := filepath.Rel(filepath.Dir(name), target)
		if err != nil {
			t.Fatal(err)
		}
		target = rel
	}
	makeLink(t, target, name)
	return func() {
		_ = os.Remove(name)
		_ = os.Rename(kept, name)
	}
}

// linkCase is a method on a path below a tree, one part of which becomes a link.
type linkCase struct {
	method string
	proven bool
	// leaf is the last part of the path; absent means the call creates it.
	leaf    string
	absent  bool
	dirLeaf bool
	// finalActs allows a link in the last part to be acted on itself (deleted, renamed,
	// staged); a link in a parent folder is always refused.
	finalActs bool
	// mirrorSame gives the file outside the same content, for a write that needs its etag.
	mirrorSame bool
	control    string
	params     func(t *testing.T, w *world, rel string) map[string]any
}

// tree makes lkN/d1/d2 in the main checkout and the same folders outside, with the leaf in
// both unless it is absent, and returns the path below the checkout.
func (w *world) tree(t *testing.T, c linkCase) string {
	t.Helper()
	dir := fmt.Sprintf("lk%d/d1/d2", w.next())
	inside, beyond := "KEY=plain\n", "KEY="+w.marker+"\n"
	if c.mirrorSame {
		beyond = inside
	}
	rel := slashpath.Join(dir, c.leaf)
	for root, content := range map[string]string{w.repo: inside, w.outside: beyond} {
		writeFile(t, filepath.Join(root, filepath.FromSlash(dir), "other"), content)
		if !c.absent {
			name := filepath.Join(root, filepath.FromSlash(rel))
			if c.dirLeaf {
				name = filepath.Join(name, "file")
			}
			writeFile(t, name, content)
		}
	}
	return rel
}

func linkCases() []linkCase {
	on := func(extra map[string]any) func(*testing.T, *world, string) map[string]any {
		return func(t *testing.T, w *world, rel string) map[string]any {
			p := inMain(extra)(t, w)
			p["path"] = rel
			return p
		}
	}
	tracked := func(prepare func(t *testing.T, w *world, rel string), extra map[string]any, field string) func(*testing.T, *world, string) map[string]any {
		return func(t *testing.T, w *world, rel string) map[string]any {
			git(t, w.repo, "add", rel)
			git(t, w.repo, "commit", "-q", "-m", "tree")
			prepare(t, w, rel)
			p := inMain(extra)(t, w)
			if field == "paths" {
				p[field] = []string{rel}
			} else {
				p[field] = rel
			}
			return p
		}
	}
	change := func(t *testing.T, w *world, rel string) {
		writeFile(t, filepath.Join(w.repo, filepath.FromSlash(rel)), "changed\n")
	}
	env := func(extra map[string]any) func(*testing.T, *world, string) map[string]any {
		return func(t *testing.T, w *world, rel string) map[string]any {
			p := inProject(map[string]any{"path": rel})(t, w)
			maps.Copy(p, extra)
			return p
		}
	}
	db := func(t *testing.T, w *world, rel string) map[string]any {
		return map[string]any{"connection_id": w.localDB(t), "path": rel}
	}
	return []linkCase{
		{method: "fs.list", leaf: "sub", dirLeaf: true, params: on(nil)},
		{method: "fs.read", leaf: "file.txt", params: on(nil)},
		{method: "fs.download.begin", leaf: "file.txt", params: on(map[string]any{"offset": 0})},
		{method: "fs.write", leaf: "file.txt", mirrorSame: true, finalActs: true,
			params: func(t *testing.T, w *world, rel string) map[string]any {
				var read struct {
					Etag string `json:"etag"`
				}
				p := on(nil)(t, w, rel)
				w.ok(t, "fs.read", p, false, &read)
				p["content"], p["if_match"] = "written\n", read.Etag
				return p
			}},
		{method: "fs.write", leaf: "new.txt", absent: true, params: on(map[string]any{"content": "x", "if_match": nil})},
		{method: "fs.write.begin", leaf: "new.txt", absent: true, params: on(map[string]any{"size": 1, "if_match": nil})},
		{method: "fs.upload.begin", leaf: "new.txt", absent: true, params: on(map[string]any{"size": 1, "offset": 0})},
		{method: "fs.mkdir", leaf: "new", absent: true, params: on(nil)},
		{method: "fs.delete", leaf: "file.txt", finalActs: true, params: on(nil)},
		{method: "fs.rename", leaf: "file.txt", finalActs: true,
			params: func(t *testing.T, w *world, rel string) map[string]any {
				p := on(nil)(t, w, rel)
				p["to"] = w.newName("moved")
				return p
			}},
		{method: "fs.rename", leaf: "target.txt", absent: true,
			params: func(t *testing.T, w *world, rel string) map[string]any {
				p := inMain(nil)(t, w)
				p["path"], p["to"] = w.file(t, ""), rel
				return p
			}},
		{method: "git.diff", leaf: "file.txt", finalActs: true,
			params: tracked(change, map[string]any{"staged": false}, "path")},
		{method: "git.changes.diff", leaf: "file.txt", finalActs: true,
			params: tracked(change, map[string]any{"since_seq": nil}, "path")},
		{method: "git.stage", leaf: "file.txt", finalActs: true, params: tracked(change, nil, "paths")},
		{method: "git.unstage", leaf: "file.txt", finalActs: true,
			params: tracked(func(t *testing.T, w *world, rel string) {
				change(t, w, rel)
				git(t, w.repo, "add", rel)
			}, nil, "paths")},
		{method: "git.discard", leaf: "file.txt", finalActs: true, params: tracked(change, nil, "paths")},
		{method: "env.get", leaf: ".env", params: env(nil)},
		{method: "env.history", leaf: ".env", params: env(nil)},
		{method: "env.reveal", leaf: ".env", proven: true, params: env(map[string]any{"key": "KEY"})},
		{method: "env.set", leaf: ".env", proven: true,
			params: env(map[string]any{"key": "KEY", "value": "next", "apply_to_worktrees": false})},
		{method: "env.unset", leaf: ".env", proven: true, params: env(map[string]any{"key": "KEY", "apply_to_worktrees": false})},
		{method: "env.restore", leaf: ".env", proven: true,
			params: func(t *testing.T, w *world, rel string) map[string]any {
				w.ok(t, "env.set", map[string]any{"project_id": projectID, "path": rel, "key": "KEY", "value": "other",
					"apply_to_worktrees": false}, true, nil)
				var history struct {
					Versions []struct {
						ID string `json:"id"`
					} `json:"versions"`
				}
				w.ok(t, "env.history", map[string]any{"project_id": projectID, "path": rel}, false, &history)
				if len(history.Versions) == 0 {
					t.Fatal("no version to restore")
				}
				return map[string]any{"project_id": projectID, "path": rel, "version_id": history.Versions[0].ID}
			}},
		{method: "db.export", leaf: "out.sql", absent: true, control: "failed_precondition", params: db},
		{method: "db.export", leaf: "old.sql", control: anyAnswer, params: db},
		{method: "db.import", leaf: "in.sql", control: "failed_precondition", params: db},
	}
}

// TestPaths_aLinkInEveryPartOfAPathDoesNotLeadOut replaces each part of a path, the last one
// included, with an absolute and with a relative link to the same tree outside.
func TestPaths_aLinkInEveryPartOfAPathDoesNotLeadOut(t *testing.T) {
	w := newWorld(t, worldOptions{})
	for _, c := range linkCases() {
		parts := len(strings.Split(slashpath.Join("lk/d1/d2", c.leaf), "/"))
		levels := parts
		if c.absent {
			levels--
		}
		for level := range levels {
			for _, relative := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/part %d/relative %t", c.method, c.leaf, level, relative), func(t *testing.T) {
					// Ignored files go too: the trees of earlier parts would fill the list of env files.
					fresh := func() {
						w.clean(t)
						git(t, w.repo, "clean", "-q", "-f", "-d", "-x")
					}
					fresh()
					// The call on an unchanged tree of its own: what a refusal is compared with.
					_, good := w.call(t, c.method, c.params(t, w, w.tree(t, c)), c.proven)
					switch {
					case c.control == succeeds && good != nil:
						t.Fatalf("the call on a tree without a link was refused with %q", good.DataCode)
					case c.control != succeeds && good == nil:
						t.Fatal("the call on a tree without a link was expected to stop")
					}

					fresh()
					rel := w.tree(t, c)
					p := c.params(t, w, rel)
					part := filepath.Join(strings.Split(rel, "/")[:level+1]...)
					restore := swapForLink(t, filepath.Join(w.repo, part), filepath.Join(w.outside, part), relative)
					defer restore()

					before := snapshot(t, w.outside)
					raw, refused := w.call(t, c.method, p, c.proven)
					final := level == parts-1
					switch {
					case refused == nil && !(final && c.finalActs):
						t.Errorf("%s followed or accepted a link in part %d of the path", c.method, level)
					case refused != nil && good != nil && !(final && c.leaf == "old.sql") &&
						refused.DataCode == good.DataCode && refused.Message == good.Message:
						t.Errorf("%s: a link in part %d passed the check of the path", c.method, level)
					}
					if bytes.Contains(raw, []byte(w.marker)) || refused != nil && strings.Contains(refused.Message, w.marker) {
						t.Errorf("%s: the answer holds the content of a file outside", c.method)
					}
					if !maps.Equal(before, snapshot(t, w.outside)) {
						t.Errorf("%s: a link in part %d led to a change outside", c.method, level)
					}
					// A search walks the whole checkout and must not walk through the link.
					for _, mode := range []string{"content", "name"} {
						found, _ := w.call(t, "fs.search", map[string]any{"project_id": projectID, "root": "main",
							"query": w.marker, "mode": mode, "limit": 10}, false)
						var out struct {
							Matches []json.RawMessage `json:"matches"`
						}
						if found != nil && (json.Unmarshal(found, &out) != nil || len(out.Matches) != 0) {
							t.Errorf("fs.search (%s) went through a link", mode)
						}
					}
				})
			}
		}
	}
}

// TestPaths_aLinkSwappedInDuringACallDoesNotLeadOut flips a folder between a real folder and
// a link to outside while calls on it run.
func TestPaths_aLinkSwappedInDuringACallDoesNotLeadOut(t *testing.T) {
	w := newWorld(t, worldOptions{})
	inside, beyond := filepath.Join(w.repo, "race"), filepath.Join(w.outside, "race")
	kept := filepath.Join(w.repo, "race-kept")
	writeFile(t, filepath.Join(inside, "file.txt"), "inside\n")
	writeFile(t, filepath.Join(inside, ".env"), "KEY=plain\n")
	// One file that git knows and one that it does not: it reads them in different ways.
	writeFile(t, filepath.Join(inside, "known.txt"), "committed\n")
	git(t, w.repo, "add", "race/known.txt")
	git(t, w.repo, "commit", "-q", "-m", "known")
	writeFile(t, filepath.Join(inside, "known.txt"), "changed\n")
	writeFile(t, filepath.Join(beyond, "known.txt"), w.marker+"\n")
	writeFile(t, filepath.Join(beyond, "file.txt"), w.marker+"\n")
	writeFile(t, filepath.Join(beyond, ".env"), "KEY="+w.marker+"\n")
	makeLink(t, beyond, filepath.Join(w.repo, "probe"))
	if err := os.Remove(filepath.Join(w.repo, "probe")); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, w.outside)

	stop := make(chan struct{})
	var running sync.WaitGroup
	flips := 0 // read after running.Wait
	running.Add(1)
	go func() {
		defer running.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			// A rename fails while Windows holds the folder open; the next round tries again.
			if os.Rename(inside, kept) != nil {
				continue
			}
			if os.Symlink(beyond, inside) == nil {
				flips++
				time.Sleep(time.Millisecond)
				_ = os.Remove(inside)
			}
			_ = os.Rename(kept, inside)
			time.Sleep(time.Millisecond)
		}
	}()
	defer func() {
		close(stop)
		running.Wait()
		if flips == 0 {
			t.Error("the folder never became a link, so nothing was tested")
		}
		if !maps.Equal(before, snapshot(t, w.outside)) {
			t.Error("a call changed the folder outside")
		}
		if bytes.Contains(w.heard.bytes(), []byte(w.marker)) {
			t.Error("a notification holds the content of a file outside")
		}
	}()

	for i := range 150 {
		calls := []struct {
			method string
			params map[string]any
		}{
			{"fs.read", map[string]any{"root": "main", "path": "race/file.txt"}},
			{"fs.list", map[string]any{"root": "main", "path": "race"}},
			{"fs.search", map[string]any{"root": "main", "query": "outside-marker", "mode": "content", "limit": 10}},
			{"fs.write", map[string]any{"root": "main", "path": fmt.Sprintf("race/new%d", i), "content": "x", "if_match": nil}},
			{"fs.mkdir", map[string]any{"root": "main", "path": fmt.Sprintf("race/dir%d", i)}},
			{"fs.delete", map[string]any{"root": "main", "path": fmt.Sprintf("race/new%d", i)}},
			{"git.diff", map[string]any{"root": "main", "path": "race/file.txt", "staged": false}},
			{"git.diff", map[string]any{"root": "main", "path": "race/known.txt", "staged": false}},
			{"git.changes.diff", map[string]any{"root": "main", "path": "race/file.txt", "since_seq": nil}},
			{"git.changes.diff", map[string]any{"root": "main", "path": "race/known.txt", "since_seq": nil}},
			{"env.get", map[string]any{"path": "race/.env"}},
		}
		for _, c := range calls {
			c.params["project_id"] = projectID
			raw, refused := w.call(t, c.method, c.params, false)
			// The search query itself is not in an answer, so a hit can only be a match.
			if bytes.Contains(raw, []byte(w.marker)) || refused != nil && strings.Contains(refused.Message, w.marker) {
				t.Fatalf("%s read a file outside while the folder was swapped", c.method)
			}
		}
	}
}

// ---- links in the daemon's own folders ----

// The folders below are made by the daemon itself, not named by a request. Who can put a
// link there can already write as the daemon's user; the checklist still asks that the
// daemon does not follow it.

func newUUID(t *testing.T) string {
	t.Helper()
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// treeSession stores an ended session with a worktree and branch of its own.
func (w *world) treeSession(t *testing.T) (sessionID, dir string) {
	t.Helper()
	root := filepath.Join(w.r.Layout.Data, "worktrees", projectID)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	n := w.next()
	dir = filepath.Join(root, fmt.Sprintf("tree%d", n))
	branch := fmt.Sprintf("%ssec-%d", brand.BranchPrefix, n)
	git(t, w.repo, "worktree", "add", "-b", branch, dir)
	sessionID, now := newUUID(t), time.Now().UnixMilli()
	w.exec(t, `INSERT INTO sessions (id, project_id, member_id, agent, name, state, workdir, isolated, branch,
		base_branch, created_at, updated_at) VALUES (?, ?, ?, ?, 's', 'ended', ?, 1, ?, 'main', ?, ?)`,
		sessionID, projectID, w.owner.MemberID, w.agent.Adapter, dir, branch, now, now)
	return sessionID, dir
}

func TestPaths_aWorktreeReplacedByALinkIsNotFollowed(t *testing.T) {
	w := newWorld(t, worldOptions{})
	sessionID, dir := w.treeSession(t)
	restore := swapForLink(t, dir, w.outside, false)
	defer restore()
	before := snapshot(t, w.outside)
	for method, extra := range map[string]map[string]any{
		"fs.list":   {"path": ""},
		"fs.read":   {"path": "victim.txt"},
		"fs.write":  {"path": "new.txt", "content": "x", "if_match": nil},
		"fs.delete": {"path": "victim.sql"},
	} {
		p := map[string]any{"project_id": projectID, "root": sessionID}
		maps.Copy(p, extra)
		raw, refused := w.call(t, method, p, false)
		if refused == nil {
			t.Errorf("%s followed a link in place of the worktree", method)
		}
		if bytes.Contains(raw, []byte(w.marker)) {
			t.Errorf("%s: the answer holds the content of a file outside", method)
		}
	}
	if !maps.Equal(before, snapshot(t, w.outside)) {
		t.Error("the folder outside was changed through the worktree")
	}
}

func TestPaths_aLinkedSessionFolderTakesNoAttachment(t *testing.T) {
	for _, part := range []string{"session", "attachments"} {
		t.Run(part, func(t *testing.T) {
			w := newWorld(t, worldOptions{})
			sessionID, _ := w.liveSession(t)
			name := filepath.Join(w.r.Layout.Data, "sessions", sessionID)
			if part == "attachments" {
				name = filepath.Join(name, "attachments")
			}
			if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(w.outside, "session")
			writeFile(t, filepath.Join(target, "kept"), w.marker)
			restore := swapForLink(t, name, target, false)
			defer restore()
			before := snapshot(t, w.outside)
			var out struct {
				Upload string `json:"upload"`
			}
			raw, refused := w.call(t, "session.attach.begin", map[string]any{"session_id": sessionID, "name": "note.txt", "size": 7}, false)
			if refused == nil {
				if err := json.Unmarshal(raw, &out); err != nil {
					t.Fatal(err)
				}
				w.upload(t, out.Upload, "inside\n")
			}
			if !maps.Equal(before, snapshot(t, w.outside)) {
				t.Errorf("an attachment was written through a link in place of the %s folder", part)
			}
		})
	}
}

// landingState waits until the landing is in state want and newer than after.
func (w *world) landingState(t *testing.T, landingID, want string, after int64) int64 {
	t.Helper()
	for deadline := time.Now().Add(waitFor); ; time.Sleep(50 * time.Millisecond) {
		var state string
		var updated int64
		if err := w.r.DB.QueryRow(`SELECT state, updated_at FROM landings WHERE id = ?`, landingID).Scan(&state, &updated); err != nil {
			t.Fatal(err)
		}
		if state == want && updated > after {
			return updated
		}
		if time.Now().After(deadline) {
			t.Fatalf("the landing is %s, want %s", state, want)
		}
	}
}

func TestPaths_aLinkedCheckLogIsNotFollowed(t *testing.T) {
	for _, part := range []string{"file", "folder"} {
		t.Run(part, func(t *testing.T) {
			w := newWorld(t, worldOptions{check: "exit 1"})
			sessionID, dir := w.treeSession(t)
			writeFile(t, filepath.Join(dir, "work.txt"), "work\n")
			git(t, dir, "add", "work.txt")
			git(t, dir, "commit", "-m", "work")
			var landed struct {
				Landing struct {
					ID string `json:"id"`
				} `json:"landing"`
			}
			w.ok(t, "landing.enqueue", map[string]any{"session_id": sessionID}, false, &landed)
			landingID := landed.Landing.ID
			updated := w.landingState(t, landingID, "checks_failed", 0)

			folder := filepath.Join(w.r.Layout.Data, "logs", "landing")
			log := filepath.Join(folder, landingID+".log")
			if _, err := os.Stat(log); err != nil {
				t.Fatalf("the check wrote no log where the test expects it: %v", err)
			}
			victim := filepath.Join(w.outside, "logs", landingID+".log")
			writeFile(t, victim, w.marker)
			name, target := log, victim
			if part == "folder" {
				name, target = folder, filepath.Dir(victim)
			}
			restore := swapForLink(t, name, target, false)
			defer restore()
			before := snapshot(t, w.outside)
			// A refusal is as good as a failed check: either way nothing may be written outside.
			if _, refused := w.call(t, "landing.retry", map[string]any{"landing_id": landingID}, false); refused == nil {
				w.landingState(t, landingID, "checks_failed", updated)
			}
			if !maps.Equal(before, snapshot(t, w.outside)) {
				t.Errorf("the check log was written through a link in place of the log %s", part)
			}
		})
	}
}

// ---- the agent's configuration ----

// findFile returns the file below dir whose content holds text.
func findFile(t *testing.T, dir, text string) string {
	t.Helper()
	found := ""
	_ = filepath.WalkDir(dir, func(name string, e fs.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() && found == "" {
			if b, err := os.ReadFile(name); err == nil && bytes.Contains(b, []byte(text)) {
				found = name
			}
		}
		return nil
	})
	if found == "" {
		t.Fatal("the written configuration file was not found")
	}
	return found
}

// ruleFolder writes a global rule and returns the folder the daemon put it in. The names of
// an agent's folders are known only to its adapter, so the test looks for the file.
func (w *world) ruleFolder(t *testing.T) string {
	t.Helper()
	text := "probe-" + w.newName("rule")
	w.ok(t, "agent.config.write", map[string]any{"agent": w.agent.Adapter, "scope": "global", "id": "rule:probe", "content": text + "\n"}, false, nil)
	return filepath.Dir(findFile(t, w.home, text))
}

func TestPaths_aLinkInTheAgentConfigurationIsNotFollowed(t *testing.T) {
	w := newWorld(t, worldOptions{})
	rules := w.ruleFolder(t)
	for _, part := range []string{"rules folder", "rule file"} {
		for _, method := range []string{"agent.config.list", "agent.config.read", "agent.config.write", "agent.config.delete"} {
			t.Run(part+"/"+method, func(t *testing.T) {
				// A rule of its own, so that the write never meets one that is there already.
				rule := w.newName("probe")
				p := map[string]any{"agent": w.agent.Adapter, "scope": "global", "id": "rule:" + rule}
				written := maps.Clone(p)
				written["content"] = "inside\n"
				w.ok(t, "agent.config.write", written, false, nil)
				beyond := w.marker + "\n"
				if method == "agent.config.write" {
					beyond = "inside\n" // the same content, so that the etag fits a write that goes through
				}
				writeFile(t, filepath.Join(w.outside, "cfg", "rules", rule+".md"), beyond)
				switch method {
				case "agent.config.list":
					delete(p, "id")
				case "agent.config.write":
					// With the etag of the file, so that the write is not merely a conflict.
					p["if_match"] = w.etag(t, p)
					p["content"] = "written\n"
				}
				name, mirror := rules, filepath.Join(w.outside, "cfg", "rules")
				if part == "rule file" {
					name, mirror = filepath.Join(rules, rule+".md"), filepath.Join(mirror, rule+".md")
				}
				restore := swapForLink(t, name, mirror, false)
				defer restore()
				before := snapshot(t, w.outside)
				raw, refused := w.call(t, method, p, false)
				if method == "agent.config.read" && refused == nil {
					t.Errorf("a rule was read through a link in place of the %s", part)
				}
				if bytes.Contains(raw, []byte(w.marker)) {
					t.Errorf("%s: the answer holds the content of a file outside", method)
				}
				if !maps.Equal(before, snapshot(t, w.outside)) {
					t.Errorf("%s changed a file outside through the %s", method, part)
				}
			})
		}
	}
}

// TestPaths_aLinkedAgentConfigurationFolderIsTheRoot: the configuration folder is the user's
// own and is itself the confined root, so it may be a link, as when it is kept with other
// settings files. No link below it is followed.
func TestPaths_aLinkedAgentConfigurationFolderIsTheRoot(t *testing.T) {
	w := newWorld(t, worldOptions{})
	config := filepath.Dir(w.ruleFolder(t))
	name := w.newName("probe")
	p := map[string]any{"agent": w.agent.Adapter, "scope": "global", "id": "rule:" + name}
	written := maps.Clone(p)
	written["content"] = "inside\n"
	w.ok(t, "agent.config.write", written, false, nil)

	linked := filepath.Join(w.outside, "cfg")
	rule := filepath.Join(linked, "rules", name+".md")
	writeFile(t, rule, "linked rule\n")
	restore := swapForLink(t, config, linked, false)
	defer restore()

	// The rule file is the only entry of the folder outside that a call may touch.
	key := filepath.Join("cfg", "rules", name+".md")
	others := func() map[string]string {
		out := snapshot(t, w.outside)
		delete(out, key)
		return out
	}

	before := snapshot(t, w.outside)
	var list struct {
		Files []struct {
			ID     string `json:"id"`
			Exists bool   `json:"exists"`
		} `json:"files"`
	}
	w.ok(t, "agent.config.list", map[string]any{"agent": w.agent.Adapter, "scope": "global"}, false, &list)
	listed := false
	for _, f := range list.Files {
		listed = listed || f.ID == "rule:"+name && f.Exists
	}
	if !listed {
		t.Error("the rule of the linked folder is not listed")
	}
	if !maps.Equal(before, snapshot(t, w.outside)) {
		t.Error("agent.config.list changed the linked folder")
	}

	var read struct {
		Content string `json:"content"`
	}
	w.ok(t, "agent.config.read", p, false, &read)
	if read.Content != "linked rule\n" {
		t.Error("agent.config.read did not return the rule of the linked folder")
	}
	if !maps.Equal(before, snapshot(t, w.outside)) {
		t.Error("agent.config.read changed the linked folder")
	}

	// The etag is read after the swap: that of the first file need not fit this one.
	changed := maps.Clone(p)
	changed["content"], changed["if_match"] = "written\n", w.etag(t, p)
	kept := others()
	w.ok(t, "agent.config.write", changed, false, nil)
	if b, err := os.ReadFile(rule); err != nil || string(b) != "written\n" {
		t.Error("agent.config.write did not change the rule of the linked folder")
	}
	if !maps.Equal(kept, others()) {
		t.Error("agent.config.write changed more than the rule")
	}

	kept = others()
	w.ok(t, "agent.config.delete", p, false, nil)
	if _, err := os.Lstat(rule); !errors.Is(err, os.ErrNotExist) {
		t.Error("agent.config.delete did not remove the rule of the linked folder")
	}
	if !maps.Equal(kept, others()) {
		t.Error("agent.config.delete changed more than the rule")
	}

	// A link below the linked folder is still refused.
	name = w.newName("linked")
	p["id"] = "rule:" + name
	target := filepath.Join(w.outside, "marked.md")
	writeFile(t, target, w.marker+"\n")
	makeLink(t, target, filepath.Join(linked, "rules", name+".md"))
	before = snapshot(t, w.outside)
	overwrite := maps.Clone(p)
	overwrite["content"] = "written\n"
	for _, c := range []struct {
		method string
		params map[string]any
	}{
		{"agent.config.read", p},
		{"agent.config.write", overwrite},
		{"agent.config.delete", p},
	} {
		raw, refused := w.call(t, c.method, c.params, false)
		if refused == nil {
			t.Errorf("%s followed a link below the linked folder", c.method)
		}
		if bytes.Contains(raw, []byte(w.marker)) || refused != nil && strings.Contains(refused.Message, w.marker) {
			t.Errorf("%s: the answer holds the content of the marked file", c.method)
		}
		if !maps.Equal(before, snapshot(t, w.outside)) {
			t.Errorf("%s changed the folder outside through a link", c.method)
		}
	}
}

// etag reads a configuration file and returns its etag.
func (w *world) etag(t *testing.T, params map[string]any) string {
	t.Helper()
	var read struct {
		Etag string `json:"etag"`
	}
	w.ok(t, "agent.config.read", params, false, &read)
	return read.Etag
}

// configDone waits until the landing an agent.config answer names has stopped moving.
func (w *world) configDone(t *testing.T, raw json.RawMessage) {
	t.Helper()
	var out struct {
		LandingID *string `json:"landing_id"`
	}
	if raw == nil || json.Unmarshal(raw, &out) != nil || out.LandingID == nil {
		return
	}
	for deadline := time.Now().Add(waitFor); ; time.Sleep(50 * time.Millisecond) {
		var state string
		if err := w.r.DB.QueryRow(`SELECT state FROM landings WHERE id = ?`, *out.LandingID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state == "landed" || state == "needs_attention" || state == "checks_failed" || time.Now().After(deadline) {
			return
		}
	}
}

func TestPaths_aLinkCommittedAsAProjectsAgentConfigurationIsNotFollowed(t *testing.T) {
	w := newWorld(t, worldOptions{})
	folder := filepath.Base(filepath.Dir(w.ruleFolder(t)))
	for _, part := range []string{"file", "folder"} {
		t.Run(part, func(t *testing.T) {
			w.clean(t)
			ruleID := "rule:" + w.newName("proj")
			base := map[string]any{"agent": w.agent.Adapter, "scope": "project", "project_id": projectID, "id": ruleID}
			written := maps.Clone(base)
			written["content"] = "inside\n"
			w.configDone(t, w.ok(t, "agent.config.write", written, false, nil))
			file := filepath.Join(w.repo, folder, "rules", strings.TrimPrefix(ruleID, "rule:")+".md")
			if _, err := os.Stat(file); err != nil {
				t.Fatalf("the project's rule is not where the test expects it: %v", err)
			}
			etag := w.etag(t, base)
			victim := filepath.Join(w.outside, "proj-"+part, filepath.Base(file))
			writeFile(t, victim, w.marker+"\n")
			name, target := file, victim
			if part == "folder" {
				name, target = filepath.Dir(file), filepath.Dir(victim)
			}
			if err := os.RemoveAll(name); err != nil {
				t.Fatal(err)
			}
			makeLink(t, target, name)
			git(t, w.repo, "add", "-A")
			git(t, w.repo, "commit", "-q", "-m", "link")

			raw, refused := w.call(t, "agent.config.read", base, false)
			if refused == nil {
				t.Errorf("a project rule was read through a committed link (%s)", part)
			}
			if bytes.Contains(raw, []byte(w.marker)) {
				t.Error("the answer holds the content of a file outside")
			}
			raw, _ = w.call(t, "agent.config.list", map[string]any{"agent": w.agent.Adapter, "scope": "project", "project_id": projectID}, false)
			if bytes.Contains(raw, []byte(w.marker)) {
				t.Error("the list holds the content of a file outside")
			}
			// The same content outside, so that the etag fits a write that goes through.
			writeFile(t, victim, "inside\n")
			before := snapshot(t, w.outside)
			changed := maps.Clone(base)
			changed["content"], changed["if_match"] = "written\n", etag
			raw, _ = w.call(t, "agent.config.write", changed, false)
			w.configDone(t, raw)
			w.clean(t)
			raw, _ = w.call(t, "agent.config.delete", base, false)
			w.configDone(t, raw)
			if !maps.Equal(before, snapshot(t, w.outside)) {
				t.Errorf("a file outside was changed through a committed link (%s)", part)
			}
		})
	}
}
