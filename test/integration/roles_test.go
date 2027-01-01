//go:build integration

package integration_test

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/integrations"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/push"
	"github.com/shipafk/shipafk/internal/push/pushtest"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/test/harness"
)

// F-27: every method of the schema, called as every role on a whole daemon with every switch
// on, against a table written by hand. A row that fails is a finding: it is reported, and
// neither the row nor the code is changed to make it pass.
//
// One daemon, one project under test (A), a second project (B) and six callers. All resources
// a row names are in project A. "outsider" is a member with access to B only, so it is the
// member without access; for the terminal methods it always aims at another member's agent
// terminal in A, because those methods check access per terminal.

// The callers, in the order of the answers of a row.
const (
	f27Owner = iota
	f27Admin
	f27Member
	f27Outsider
	f27Viewer
	f27Revoked
	f27Callers
)

var f27CallerNames = [f27Callers]string{"owner", "admin", "member", "member without access", "viewer", "revoked device"}

// An answer is success, permission_denied, or the one error code a row names because the
// stubs cannot finish the call.
const (
	f27Yes = "allowed"
	f27No  = "refused"
)

type f27Answers [f27Callers]string

//nolint:gochecknoglobals // the columns of the table
var (
	//                          owner   admin   member  outsider viewer  revoked
	f27Everyone       = f27Answers{f27Yes, f27Yes, f27Yes, f27Yes, f27Yes, f27No}
	f27Access         = f27Answers{f27Yes, f27Yes, f27Yes, f27No, f27Yes, f27No}
	f27Workers        = f27Answers{f27Yes, f27Yes, f27Yes, f27Yes, f27No, f27No}
	f27ProjectWorkers = f27Answers{f27Yes, f27Yes, f27Yes, f27No, f27No, f27No}
	f27Admins         = f27Answers{f27Yes, f27Yes, f27No, f27No, f27No, f27No}
	f27OwnerOnly      = f27Answers{f27Yes, f27No, f27No, f27No, f27No, f27No}
	f27Nobody         = f27Answers{f27No, f27No, f27No, f27No, f27No, f27No}
)

// f27Code is a with code in the place of success.
func f27Code(code string, a f27Answers) f27Answers {
	for i := range a {
		if a[i] == f27Yes {
			a[i] = code
		}
	}
	return a
}

// f27OwnDevice are the only changing methods a viewer may call: each touches only the
// caller's own device or a one-time challenge.
//
//nolint:gochecknoglobals // the exception list of F27.3
var f27OwnDevice = []string{"device.invite", "device.revoke", "device.push.register", "notify.settings.set", "auth.challenge"}

// f27Call is one call as a row makes it. after, when set, sees the answer of every caller.
type f27Call struct {
	params map[string]any
	proof  bool
	after  func(got string, raw json.RawMessage)
}

type f27Set func(t *testing.T, w *f27World, as int) f27Call

type f27Row struct {
	method, variant string
	changes         bool
	want            f27Answers
	set             f27Set
}

const (
	f27ProjectB = "01J0000000000000000000000R"
	f27Push     = "pr_01J0000000000000000000004A"
	f27Tool     = "f27tool"
	f27Field    = "F27_TOKEN"
	f27Marker   = "f27-stubs"
	f27EnvKey   = "KEY"
)

// A copy of the test binary named gh or docker, beside the marker file, is a stub of this
// file. Variables are set before any init function runs, so this comes before the gh stub of
// github_test.go, which still serves every folder without the marker.
var _ = func() bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	name := strings.TrimSuffix(filepath.Base(exe), ".exe")
	if name != "gh" && name != "docker" {
		return false
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(exe), f27Marker)); err != nil {
		return false
	}
	os.Exit(f27Stub(name, os.Args[1:]))
	return true
}()

func f27Stub(name string, args []string) int {
	say := func(s string) int {
		_, _ = io.WriteString(os.Stdout, s+"\n")
		return 0
	}
	first, two := "", ""
	if len(args) > 0 {
		first = args[0]
	}
	if len(args) > 1 {
		two = args[0] + " " + args[1]
	}
	if name == "docker" {
		switch {
		case first == "--version":
			return say("Docker version 27.0.0, build stub")
		case first == "info":
			return say("27.0.0")
		case two == "container inspect", two == "volume inspect":
			_, _ = io.WriteString(os.Stderr, "Error: no such object\n")
			return 1
		}
		return 0
	}
	switch {
	case first == "--version":
		return say("gh version 2.0.0")
	case two == "auth status":
		return say("Logged in to github.com account octo")
	case two == "pr list", two == "run list":
		return say("[]")
	case two == "pr view":
		return say(`{"number":12,"title":"t","state":"OPEN","headRefName":"h","baseRefName":"main","author":{"login":"octo"},` +
			`"url":"https://github.com/octo/widget/pull/12","body":"","headRefOid":"0123456789","statusCheckRollup":[],` +
			`"reviews":[],"comments":[],"mergeCommit":null}`)
	case two == "run view":
		return say(`{"databaseId":1,"name":"ci","workflowName":"ci","status":"completed","conclusion":"success","jobs":[]}`)
	case two == "api graphql" && strings.Contains(strings.Join(args, " "), "eviewThread"):
		return say(`{"data":{"repository":{"id":"R1","pullRequest":{"reviewThreads":{"nodes":[]}}},` +
			`"node":{"pullRequest":{"number":12,"repository":{"id":"R1"}}}}}`)
	case two == "api graphql":
		return say(`{"data":{"repository":{}}}`)
	case two == "api repos/{owner}/{repo}":
		return say(`{"allow_merge_commit":true,"allow_squash_merge":true,"allow_rebase_merge":true}`)
	case first == "api":
		return say("[]")
	}
	return 0
}

// f27World is one whole daemon with its callers and projects.
type f27World struct {
	r                  *harness.Rig
	agent              integration.Manifest
	base, mainA, mainB string
	tokenFile          string
	owner, peer        *harness.Device
	peerSpare          *harness.Device // a second device of peer
	callers            [f27Callers]*harness.Device
	ids                *id.Generator
	seq                int
}

func f27Copy(t *testing.T, dir, name string) {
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

// f27Stubs puts a stub of every program the daemon may start on PATH, so that no real tool of
// this machine runs and nothing leaves it.
func f27Stubs(t *testing.T, w *f27World) {
	t.Helper()
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	stubs := harness.NewStubs(t)
	own := []string{"git", "gh", "docker", "podman", "sh", "bash", "zsh", "cmd", "powershell", "pwsh", "cat", "mv", w.agent.Detect.Command[0]}
	plain := regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	for _, m := range integration.Load(integrations.FS, "", nil) {
		for _, c := range m24Commands(m) {
			if plain.MatchString(c[0]) && !slices.Contains(own, c[0]) {
				stubs.Add(c[0], testkit.StubSpec{Exit: 1})
			}
		}
	}
	stubs.Add(f27Tool, testkit.StubSpec{Stdout: f27Tool + " 1.0.0\n"})
	approvalStub(t, stubs.Dir, w.agent.Detect.Command[0], w.tokenFile)
	f27Copy(t, stubs.Dir, "gh")
	f27Copy(t, stubs.Dir, "docker")
	if err := os.WriteFile(filepath.Join(stubs.Dir, f27Marker), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	stubs.Install()
}

// f27ProjectFile is the project file of a repository, with a database only when db is set.
func f27ProjectFile(t *testing.T, db bool) string {
	t.Helper()
	wait, stream, shell := "sleep 300", "echo first-line; sleep 3; echo last-line", ""
	if runtime.GOOS == "windows" {
		wait, shell = "ping -n 300 127.0.0.1 >NUL", "cmd"
		stream = "echo first-line& ping -n 4 127.0.0.1 >NUL& echo last-line"
	}
	file := map[string]any{
		"schema": 1,
		"environments": map[string]any{
			"production": map[string]any{"protected": true, "env_file": ".env.production"},
			"restricted": map[string]any{"min_role": "admin", "env_file": ".env.restricted"},
			"lowered":    map[string]any{"min_role": "viewer", "env_file": ".env.lowered"},
		},
		"actions": []map[string]any{
			{"id": "stream", "label": "Stream", "kind": "task", "command": stream},
			{"id": "wait", "label": "Wait", "kind": "task", "command": wait},
			{"id": "deploy-prod", "label": "Deploy", "kind": "task", "command": "echo deployed",
				"environment": "production", "require_clean_main": true},
			{"id": "dev", "label": "Dev", "kind": "service", "command": wait},
			{"id": "prod", "label": "Prod", "kind": "service", "command": wait, "environment": "production"},
		},
	}
	if shell != "" {
		file["shell"] = shell
	}
	if db {
		file["databases"] = []map[string]any{{"id": "main", "engine": "postgres",
			"env": map[string]string{"DATABASE_URL": "postgres://{user}:{password}@127.0.0.1:{port}/{database}"}}}
	}
	b, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func f27Write(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// f27Repo is a repository on main with a.txt, the project file and a bare repository on disk
// as origin.
func f27Repo(t *testing.T, base, name string, db bool) string {
	t.Helper()
	dir, origin := filepath.Join(base, name), filepath.Join(base, name+".git")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sessionGit(t, base, "init", "--bare", "-b", "main", origin)
	sessionGit(t, dir, "init", "-b", "main")
	f27Write(t, dir, "a.txt", "one\n")
	f27Write(t, dir, ".gitignore", ".env*\n")
	f27Write(t, dir, brand.ProjectFile, f27ProjectFile(t, db))
	sessionGit(t, dir, "add", "-A")
	sessionGit(t, dir, "commit", "-m", "first")
	sessionGit(t, dir, "remote", "add", "origin", origin)
	sessionGit(t, dir, "push", "-u", "origin", "main")
	sessionGit(t, dir, "branch", "side")
	return dir
}

// f27GitOps is fileGitOps with the git.* and member.profile.* methods on the router, as the
// daemon's own gitops module has them.
func f27GitOps() daemon.Module {
	m := fileGitOps()
	start := m.Init
	m.Init = func(d *daemon.Deps) error {
		if err := start(d); err != nil {
			return err
		}
		svc, ok1 := daemon.Lookup[*gitops.Service](d)
		router, ok2 := daemon.Lookup[*rpc.Router](d)
		features, ok3 := daemon.Lookup[*feature.Set](d)
		if !ok1 || !ok2 || !ok3 {
			return errors.New("the core and gitops modules do not provide their services")
		}
		svc.Register(router, features)
		return nil
	}
	return m
}

func newF27World(t *testing.T) *f27World {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := &f27World{agent: agentManifest(t), base: base, tokenFile: filepath.Join(base, "token"), ids: id.NewGenerator(time.Now)}
	f27Stubs(t, w)

	root := ""
	if runtime.GOOS != "windows" {
		root = "/tmp" // short enough for a Unix socket
	}
	home, err := os.MkdirTemp(root, "ro")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	// The daemon and its tools keep every setting and every trashed file below home.
	for k, v := range map[string]string{
		"HOME": home, "USERPROFILE": home, "USERNAME": filepath.Base(home),
		"APPDATA": filepath.Join(home, "AppData", "Roaming"), "LOCALAPPDATA": filepath.Join(home, "AppData", "Local"),
		"XDG_DATA_HOME": "", "XDG_CONFIG_HOME": filepath.Join(home, "config"),
		"GH_CONFIG_DIR": "", "GH_TOKEN": "", "GITHUB_TOKEN": "",
	} {
		t.Setenv(k, v)
	}

	l := platform.Paths(runtime.GOOS, func(string) string { return "" }, home)
	cfg, err := json.Marshal(map[string]any{
		"features": feature.Known(), "update_check": false, "workspace_root": filepath.Join(base, "workspace"),
	})
	if err != nil {
		t.Fatal(err)
	}
	manifestDir := filepath.Join(l.Data, "integrations", f27Tool)
	for _, dir := range []string{filepath.Dir(l.Config), manifestDir, filepath.Join(base, "workspace")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	f27Write(t, filepath.Dir(l.Config), filepath.Base(l.Config), string(cfg))
	f27Write(t, manifestDir, integration.FileName, f27Manifest(t))

	gw := pushtest.New(t, clock.Real{})
	sender := daemon.Module{Name: "push-fake", Order: daemon.OrderPush, Init: func(d *daemon.Deps) error {
		db, ok1 := daemon.Lookup[*sql.DB](d)
		srv, ok2 := daemon.Lookup[*identity.Server](d)
		if !ok1 || !ok2 {
			return errors.New("the core module does not provide its services")
		}
		n, err := push.NewNotifier(push.NotifierConfig{
			DB: db, Server: srv, Clock: clock.Real{}, Logger: d.Log, GatewayURL: gw.URL, RootCAs: gw.RootCAs(),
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
		case m.Order == daemon.OrderGitOps:
			mods = append(mods, f27GitOps()) // origin is a folder on disk
		default:
			mods = append(mods, m)
		}
	}
	w.r = harness.Start(agentTB{t, home}, harness.Options{Modules: mods})

	w.mainA = f27Repo(t, base, "a", true)
	w.mainB = f27Repo(t, base, "b", false)
	for _, p := range [][3]string{{sessionProject, "p", w.mainA}, {f27ProjectB, "q", w.mainB}} {
		f27Exec(t, w, `INSERT INTO projects (id, slug, name, path, default_branch, remote_url, created_at)
			VALUES (?, ?, ?, ?, 'main', 'https://github.com/octo/widget.git', 1)`, p[0], p[1], p[1], p[2])
	}
	w.envFiles(t)

	w.owner = w.r.PairOwner(t)
	w.callers[f27Owner] = w.owner
	w.callers[f27Admin] = w.r.PairMember(t, "admin")
	w.callers[f27Member] = w.r.PairMember(t, "member")
	w.callers[f27Outsider] = w.r.PairMember(t, "member")
	w.callers[f27Viewer] = w.r.PairMember(t, "viewer")
	w.callers[f27Revoked] = w.r.PairMember(t, "member")
	w.peer = w.r.PairMember(t, "member")
	w.peerSpare = w.r.PairDevice(t, w.peer)
	for _, d := range []*harness.Device{w.callers[f27Member], w.callers[f27Viewer], w.callers[f27Revoked], w.peer} {
		w.grant(t, sessionProject, d.MemberID)
	}
	w.grant(t, f27ProjectB, w.callers[f27Outsider].MemberID)
	f27Exec(t, w, `UPDATE members SET git_name = 't', git_email = 't@example.invalid'`)
	for _, d := range append(slices.Clone(w.callers[:]), w.peer) {
		f27Exec(t, w, `INSERT INTO integration_state (integration_id, scope, scope_id, status, checked_at)
			VALUES ('github', 'member', ?, 'connected', ?)`, d.MemberID, time.Now().UnixMilli())
	}
	second := w.r.PairDevice(t, w.callers[f27Revoked])
	sessionOK(t, second.Client, "device.revoke", map[string]any{"device_id": w.callers[f27Revoked].DeviceID}, nil)
	return w
}

// f27Manifest is a local integration with both kinds of sign-in, in both scopes.
func f27Manifest(t *testing.T) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"schema": 1, "id": f27Tool, "name": "Role Tool", "category": "cloud",
		"detect":  map[string]any{"command": []string{f27Tool, "version"}, "version_regex": `f27tool (\d+\.\d+\.\d+)`},
		"install": map[string]any{runtime.GOOS: map[string]any{"command": []string{f27Tool, "install"}}},
		"auth": map[string]any{
			"scope": []string{"member", "server"},
			"methods": []any{
				map[string]any{"id": "interactive", "type": "pty", "command": []string{f27Tool, "login"}},
				map[string]any{"id": "token", "type": "secret",
					"fields": []any{map[string]any{"key": f27Field, "label": "Token", "secret": true}}},
			},
			"status": map[string]any{"command": []string{f27Tool, "status"}, "ok_exit": 0},
			"logout": map[string]any{"command": []string{f27Tool, "logout"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func f27Exec(t *testing.T, w *f27World, query string, args ...any) {
	t.Helper()
	if _, err := w.r.DB.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func (w *f27World) grant(t *testing.T, projectID, memberID string) {
	t.Helper()
	f27Exec(t, w, `INSERT OR IGNORE INTO project_access(project_id, member_id) VALUES (?, ?)`, projectID, memberID)
}

func (w *f27World) next() int {
	w.seq++
	return w.seq
}

// memberOf is the member that owns a resource of the case: the caller for "own", else peer.
func (w *f27World) memberOf(as int, own bool) string {
	if own {
		return w.callers[as].MemberID
	}
	return w.peer.MemberID
}

// clean puts the main checkout of A back on a clean main.
func (w *f27World) clean(t *testing.T) {
	t.Helper()
	sessionGit(t, w.mainA, "reset", "-q", "--hard")
	sessionGit(t, w.mainA, "clean", "-q", "-fd")
	sessionGit(t, w.mainA, "checkout", "-q", "main")
}

// envFiles writes the env files of A afresh, so that the key a row names is there.
func (w *f27World) envFiles(t *testing.T) {
	t.Helper()
	for _, name := range []string{".env", ".env.production", ".env.restricted", ".env.lowered"} {
		f27Write(t, w.mainA, name, f27EnvKey+"=plain\n")
	}
}

// proven calls method as d with a proof and decodes the result into into.
func (w *f27World) proven(t *testing.T, d *harness.Device, method string, params map[string]any, into any) {
	t.Helper()
	p := actParams(t, params)
	raw, refused := actCall(t, d.Client, method, p, actProof(t, d, method, p))
	if refused != nil {
		t.Fatalf("%s: code %q", method, refused.DataCode)
	}
	if into != nil {
		if err := json.Unmarshal(raw, into); err != nil {
			t.Fatal(err)
		}
	}
}

// call makes one call and names the answer.
func (w *f27World) call(t *testing.T, as int, method string, c f27Call) (string, json.RawMessage) {
	t.Helper()
	d := w.callers[as]
	params := c.params
	if params == nil {
		params = map[string]any{}
	}
	p := actParams(t, params)
	var signed json.RawMessage
	if c.proof && as != f27Revoked {
		signed = actProof(t, d, method, p)
	}
	ctx, cancel := context.WithTimeout(context.Background(), sessionWait)
	defer cancel()
	raw, err := d.Client.Call(ctx, method, p, signed)
	var refused *client.CallError
	switch {
	case err == nil:
		return f27Yes, raw
	case errors.As(err, &refused):
		switch refused.DataCode {
		case "permission_denied":
			return f27No, nil
		case "":
			return fmt.Sprintf("error %d", refused.Code), nil
		}
		return refused.DataCode, nil
	case as == f27Revoked && ctx.Err() == nil:
		return f27No, nil // the connection of a revoked device is closed
	}
	return "no answer", nil
}

func f27UUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// treeSession stores an ended session of member with a worktree and branch of its own.
func (w *f27World) treeSession(t *testing.T, member string) (sessionID, dir string) {
	t.Helper()
	return w.treeSessionIn(t, sessionProject, w.mainA, member)
}

// treeSessionIn is treeSession for the project whose main checkout is main.
func (w *f27World) treeSessionIn(t *testing.T, projectID, main, member string) (sessionID, dir string) {
	t.Helper()
	n := w.next()
	// The daemon removes only folders directly below this one, and git records real paths.
	root := filepath.Join(w.r.Layout.Data, "worktrees", projectID)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	dir = filepath.Join(root, fmt.Sprintf("tree%d", n))
	branch := fmt.Sprintf("%sf27-%d", brand.BranchPrefix, n)
	sessionGit(t, main, "worktree", "add", "-b", branch, dir)
	sessionID, now := f27UUID(), time.Now().UnixMilli()
	f27Exec(t, w, `INSERT INTO sessions (id, project_id, member_id, agent, name, state, workdir, isolated, branch,
		base_branch, created_at, updated_at) VALUES (?, ?, ?, ?, 's', 'ended', ?, 1, ?, 'main', ?, ?)`,
		sessionID, projectID, member, w.agent.Adapter, dir, branch, now, now)
	return sessionID, dir
}

func (w *f27World) startParams(projectID string) map[string]any {
	p := sessionStart(nil, "main")
	p["project_id"] = projectID
	return p
}

// token waits for the hook token of the agent that started last.
func (w *f27World) token(t *testing.T) string {
	t.Helper()
	for deadline := time.Now().Add(sessionWait); ; time.Sleep(20 * time.Millisecond) {
		if b, err := os.ReadFile(w.tokenFile); err == nil && strings.TrimSpace(string(b)) != "" {
			token := strings.TrimSpace(string(b))
			w.r.Secrets.Add(t, "hook token", token)
			return token
		}
		if time.Now().After(deadline) {
			t.Fatal("the agent did not start")
		}
	}
}

func (w *f27World) end(sessionID string) {
	_, _, _ = sessionCall(w.owner.Client, "session.end", map[string]any{"session_id": sessionID})
}

// liveSession starts an idle session, gives it to member and ends it with the test.
func (w *f27World) liveSession(t *testing.T, projectID, member string) (sessionID, token string) {
	t.Helper()
	_ = os.Remove(w.tokenFile)
	var started sessionInfo
	sessionOK(t, w.owner.Client, "session.start", w.startParams(projectID), &started)
	sessionID = started.Session.ID
	t.Cleanup(func() { w.end(sessionID) })
	token = w.token(t)
	if _, err := sendHook(w.r.Layout.Hook, token, sessionID, map[string]any{"hook_event_name": "SessionStart", "source": "startup"}); err != nil {
		t.Fatal(err)
	}
	waitSession(t, w.owner.Client, sessionID, "awaiting_input")
	f27Exec(t, w, `UPDATE sessions SET member_id = ? WHERE id = ?`, member, sessionID)
	return sessionID, token
}

// approval is a pending approval of a live session of member, with its hook waiting.
func (w *f27World) approval(t *testing.T, projectID, member string) (approvalID, sessionID string) {
	t.Helper()
	sessionID, token := w.liveSession(t, projectID, member)
	done := make(chan struct{})
	go func() {
		defer close(done)
		// The reply, or the end of the session, is all that matters.
		_, _ = sendHook(w.r.Layout.Hook, token, sessionID, map[string]any{
			"hook_event_name": "PermissionRequest", "tool_name": "Bash", "tool_input": map[string]any{"command": "true"},
		})
	}()
	t.Cleanup(func() { w.end(sessionID); <-done })
	for deadline := time.Now().Add(sessionWait); ; time.Sleep(20 * time.Millisecond) {
		err := w.r.DB.QueryRow(`SELECT id FROM approvals WHERE session_id = ? AND state = 'pending'`, sessionID).Scan(&approvalID)
		if err == nil {
			return approvalID, sessionID
		}
		if time.Now().After(deadline) {
			t.Fatalf("no approval: %v", err)
		}
	}
}

// terminal opens a shell and makes it a terminal of kind of member.
func (w *f27World) terminal(t *testing.T, member, kind string) string {
	t.Helper()
	var out struct {
		TerminalID string `json:"terminal_id"`
	}
	sessionOK(t, w.owner.Client, "terminal.open", map[string]any{
		"project_id": sessionProject, "root": "main", "shell": nil, "cols": 80, "rows": 24,
	}, &out)
	t.Cleanup(func() { w.closeTerminal(out.TerminalID) })
	var project any = sessionProject
	if kind == "login" {
		project = nil
	}
	f27Exec(t, w, `UPDATE terminals SET member_id = ?, kind = ?, project_id = ? WHERE id = ?`, member, kind, project, out.TerminalID)
	return out.TerminalID
}

func (w *f27World) closeTerminal(terminalID string) {
	_, _, _ = sessionCall(w.owner.Client, "terminal.close", map[string]any{"terminal_id": terminalID})
}

// size is the size of a terminal as the owner's list shows it.
func (w *f27World) size(t *testing.T, terminalID string) [2]int {
	t.Helper()
	var out struct {
		Terminals []struct {
			ID   string `json:"id"`
			Cols int    `json:"cols"`
			Rows int    `json:"rows"`
		} `json:"terminals"`
	}
	sessionOK(t, w.owner.Client, "terminal.list", map[string]any{"project_id": nil}, &out)
	for _, x := range out.Terminals {
		if x.ID == terminalID {
			return [2]int{x.Cols, x.Rows}
		}
	}
	t.Fatal("the terminal is not listed")
	return [2]int{}
}

// landing stores an entry in state for a new session of member and removes it with the test.
func (w *f27World) landing(t *testing.T, member, mode, state string, pr any) (landingID, sessionID string) {
	t.Helper()
	sessionID, _ = w.treeSession(t, member)
	landingID, now := w.ids.ULID(), time.Now().UnixMilli()
	f27Exec(t, w, `INSERT INTO landings (id, project_id, session_id, mode, state, pr_number, detail, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, '{}', ?, ?)`, landingID, sessionProject, sessionID, mode, state, pr, now, now)
	w.dropLandings(t, sessionID)
	return landingID, sessionID
}

func (w *f27World) dropLandings(t *testing.T, sessionID string) {
	t.Helper()
	t.Cleanup(func() { _, _ = w.r.DB.Exec(`DELETE FROM landings WHERE session_id = ?`, sessionID) })
}

// pullRequests makes A land by pull request until the test ends.
func (w *f27World) pullRequests(t *testing.T) {
	t.Helper()
	f27Exec(t, w, `UPDATE projects SET landing = 'pr' WHERE id = ?`, sessionProject)
	t.Cleanup(func() { _, _ = w.r.DB.Exec(`UPDATE projects SET landing = 'queue' WHERE id = ?`, sessionProject) })
}

// run stores nothing: it starts the waiting action as the owner and gives it to member.
func (w *f27World) run(t *testing.T, projectID, member string) string {
	t.Helper()
	var out struct {
		RunID string `json:"run_id"`
	}
	sessionOK(t, w.owner.Client, "action.run", map[string]any{"project_id": projectID, "action_id": "wait", "root": "main"}, &out)
	t.Cleanup(func() { w.cancelRun(out.RunID) })
	f27Exec(t, w, `UPDATE action_runs SET member_id = ? WHERE id = ?`, member, out.RunID)
	return out.RunID
}

func (w *f27World) cancelRun(runID string) {
	_, _, _ = sessionCall(w.owner.Client, "action.cancel", map[string]any{"run_id": runID})
}

func (w *f27World) stopService(actionID string) {
	_, _, _ = sessionCall(w.owner.Client, "service.stop", map[string]any{"project_id": sessionProject, "action_id": actionID, "root": "main"})
}

// confirm is what action.list shows of an action, as a protected run or start sends it back.
func (w *f27World) confirm(t *testing.T, actionID string) map[string]any {
	t.Helper()
	var list struct {
		Branch  *string `json:"branch"`
		Commit  *string `json:"commit_sha"`
		Actions []struct {
			ID          string  `json:"id"`
			Command     string  `json:"command"`
			Environment *string `json:"environment"`
		} `json:"actions"`
	}
	sessionOK(t, w.owner.Client, "action.list", map[string]any{"project_id": sessionProject, "root": "main"}, &list)
	for _, a := range list.Actions {
		if a.ID == actionID {
			return map[string]any{"command": a.Command, "environment": a.Environment, "branch": list.Branch, "commit_sha": list.Commit}
		}
	}
	t.Fatalf("action.list has no %s", actionID)
	return nil
}

// remoteDB saves a connection to a port where nothing listens.
func (w *f27World) remoteDB(t *testing.T) string {
	t.Helper()
	var out struct {
		Connection struct {
			ID string `json:"id"`
		} `json:"connection"`
	}
	sessionOK(t, w.owner.Client, "db.connections.create", w.newConnection(), &out)
	return out.Connection.ID
}

func (w *f27World) newConnection() map[string]any {
	return map[string]any{
		"project_id": sessionProject, "name": fmt.Sprintf("db%d", w.next()), "engine": "postgres", "kind": "remote",
		"host": "127.0.0.1", "port": 1, "database": "d", "username": "u", "password": "p", "ssl_mode": "disable",
	}
}

// localDB is the connection of the database of the project file, with a port where nothing
// listens, so that a statement gets past the check of whether it runs.
func (w *f27World) localDB(t *testing.T) string {
	t.Helper()
	var out struct {
		Connections []struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		} `json:"connections"`
	}
	sessionOK(t, w.owner.Client, "db.connections.list", map[string]any{"project_id": sessionProject}, &out)
	for _, c := range out.Connections {
		if c.Kind == "local" {
			f27Exec(t, w, `UPDATE db_connections SET port = 1 WHERE id = ?`, c.ID)
			return c.ID
		}
	}
	t.Fatal("no local database")
	return ""
}

func (w *f27World) spareMember(t *testing.T) string {
	t.Helper()
	memberID := w.ids.ULID()
	f27Exec(t, w, `INSERT INTO members (id, display_name, role, created_at) VALUES (?, 'Spare', 'member', 1)`, memberID)
	t.Cleanup(func() { _, _ = w.r.DB.Exec(`UPDATE members SET removed_at = 1 WHERE id = ?`, memberID) })
	return memberID
}

func (w *f27World) spareProject(t *testing.T) string {
	t.Helper()
	projectID, n := w.ids.ULID(), w.next()
	dir := filepath.Join(w.base, fmt.Sprintf("spare%d", n))
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f27Exec(t, w, `INSERT INTO projects (id, slug, name, path, default_branch, created_at) VALUES (?, ?, 'S', ?, 'main', 1)`,
		projectID, fmt.Sprintf("s%d", n), dir)
	w.grant(t, projectID, w.callers[f27Member].MemberID)
	w.grant(t, projectID, w.callers[f27Viewer].MemberID)
	return projectID
}

// archivedProject is a spareProject that is archived and whose folder is a repository.
func (w *f27World) archivedProject(t *testing.T) string {
	t.Helper()
	projectID := w.spareProject(t)
	var path string
	if err := w.r.DB.QueryRow(`SELECT path FROM projects WHERE id = ?`, projectID).Scan(&path); err != nil {
		t.Fatal(err)
	}
	sessionGit(t, path, "init", "-b", "main")
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	f27Exec(t, w, `UPDATE projects SET path = ?, archived_at = 2 WHERE id = ?`, real, projectID)
	return projectID
}

func (w *f27World) serverConnection(t *testing.T) {
	t.Helper()
	w.proven(t, w.owner, "integration.connect.submit", map[string]any{
		"id": f27Tool, "method": "token", "values": map[string]string{f27Field: "x"}, "scope": "server",
	}, nil)
}

// closeAnswered closes the terminal an answer names.
func (w *f27World) closeAnswered(got string, raw json.RawMessage) {
	var out struct {
		TerminalID string `json:"terminal_id"`
	}
	if got == f27Yes && json.Unmarshal(raw, &out) == nil && out.TerminalID != "" {
		w.closeTerminal(out.TerminalID)
	}
}

// f27Params is a case whose params need nothing made first.
func f27Params(params map[string]any) f27Set {
	return func(*testing.T, *f27World, int) f27Call { return f27Call{params: params} }
}

// f27In is params plus project A.
func f27In(params map[string]any) f27Set {
	out := map[string]any{"project_id": sessionProject}
	maps.Copy(out, params)
	return f27Params(out)
}

// f27Root is params in the main checkout of A.
func f27Root(params map[string]any) f27Set {
	out := map[string]any{"root": "main"}
	maps.Copy(out, params)
	return f27In(out)
}

// f27Sessions are the two rows, own and other's, of a method that names a session.
func f27Sessions(method string, changes bool, own, others f27Answers, set func(t *testing.T, w *f27World, member string) f27Call) []f27Row {
	row := func(variant string, mine bool, want f27Answers) f27Row {
		return f27Row{method, variant, changes, want, func(t *testing.T, w *f27World, as int) f27Call {
			return set(t, w, w.memberOf(as, mine))
		}}
	}
	return []f27Row{row("own", true, own), row("other's", false, others)}
}

// f27LiveSession is a case on a live session of project A.
func f27LiveSession(params map[string]any) func(*testing.T, *f27World, string) f27Call {
	return func(t *testing.T, w *f27World, member string) f27Call {
		sessionID, _ := w.liveSession(t, sessionProject, member)
		p := map[string]any{"session_id": sessionID}
		maps.Copy(p, params)
		return f27Call{params: p}
	}
}

// f27EndedSession is a case on an ended session with a worktree.
func f27EndedSession(params map[string]any) func(*testing.T, *f27World, string) f27Call {
	return func(t *testing.T, w *f27World, member string) f27Call {
		sessionID, _ := w.treeSession(t, member)
		p := map[string]any{"session_id": sessionID}
		maps.Copy(p, params)
		return f27Call{params: p, after: func(string, json.RawMessage) { w.end(sessionID) }}
	}
}

// f27Target names the terminal of a case. The member without access always gets another
// member's agent terminal of the project it cannot see.
func f27Target(t *testing.T, w *f27World, as int, mine bool, kind string) string {
	t.Helper()
	if as == f27Outsider {
		return w.terminal(t, w.peer.MemberID, "agent")
	}
	return w.terminal(t, w.memberOf(as, mine), kind)
}

func f27TerminalRows() []f27Row {
	terminals := []struct {
		variant               string
		mine                  bool
		kind                  string
		attach, resize, close f27Answers
	}{
		{"own shell", true, "shell", f27ProjectWorkers, f27ProjectWorkers, f27ProjectWorkers},
		// Read-only for everyone with access; a viewer may never resize.
		{"other's agent", false, "agent", f27Access, f27ProjectWorkers, f27Admins},
		{"other's shell", false, "shell", f27Nobody, f27Nobody, f27Admins},
		{"other's login", false, "login", f27Nobody, f27Nobody, f27Admins},
		{"other's action", false, "action", f27Nobody, f27Nobody, f27Admins},
		{"other's service", false, "service", f27Nobody, f27Nobody, f27Admins},
	}
	var rows []f27Row
	for _, x := range terminals {
		attach := func(t *testing.T, w *f27World, as int) f27Call {
			return f27Call{params: map[string]any{
				"terminal_id": f27Target(t, w, as, x.mine, x.kind), "cols": 100, "rows": 30, "replay": false,
			}}
		}
		resize := func(t *testing.T, w *f27World, as int) f27Call {
			terminalID := f27Target(t, w, as, x.mine, x.kind)
			// Attached first, so that a refusal is about the role. Its answer is the attach row's.
			w.call(t, as, "terminal.attach", f27Call{params: map[string]any{
				"terminal_id": terminalID, "cols": 80, "rows": 24, "replay": false,
			}})
			before := w.size(t, terminalID)
			return f27Call{
				params: map[string]any{"terminal_id": terminalID, "cols": 101, "rows": 31},
				after: func(string, json.RawMessage) {
					// Only the device that typed last sets the size, and a read-only one cannot type.
					if x.variant == "other's agent" {
						if after := w.size(t, terminalID); after != before {
							t.Errorf("terminal.resize (%s), role %s: expected size %v, actual %v", x.variant, f27CallerNames[as], before, after)
						}
					}
				},
			}
		}
		closing := func(t *testing.T, w *f27World, as int) f27Call {
			return f27Call{params: map[string]any{"terminal_id": f27Target(t, w, as, x.mine, x.kind)}}
		}
		rows = append(rows,
			f27Row{"terminal.attach", x.variant, false, x.attach, attach},
			f27Row{"terminal.resize", x.variant, true, x.resize, resize},
			f27Row{"terminal.close", x.variant, true, x.close, closing},
		)
	}
	return rows
}

// f27Env is a case of an env method on file, with the version of an earlier change for
// env.restore.
func f27Env(method, file string) f27Set {
	return func(t *testing.T, w *f27World, _ int) f27Call {
		w.envFiles(t)
		p := map[string]any{"project_id": sessionProject, "path": file}
		proof := false
		switch method {
		case "env.reveal":
			p["key"], proof = f27EnvKey, true
		case "env.set":
			p["key"], p["value"], p["apply_to_worktrees"], proof = f27EnvKey, "next", false, true
		case "env.unset":
			p["key"], p["apply_to_worktrees"], proof = f27EnvKey, false, true
		case "env.restore":
			w.proven(t, w.owner, "env.set", map[string]any{
				"project_id": sessionProject, "path": file, "key": f27EnvKey, "value": "other", "apply_to_worktrees": false,
			}, nil)
			var history struct {
				Versions []struct {
					ID string `json:"id"`
				} `json:"versions"`
			}
			sessionOK(t, w.owner.Client, "env.history", map[string]any{"project_id": sessionProject, "path": file}, &history)
			if len(history.Versions) == 0 {
				t.Fatal("no version to restore")
			}
			p["version_id"], proof = history.Versions[0].ID, true
		}
		return f27Call{params: p, proof: proof}
	}
}

// f27Service is a case of a service method. A stop and a restart find it running.
func f27Service(method, actionID string, protected bool) f27Set {
	return func(t *testing.T, w *f27World, _ int) f27Call {
		p := map[string]any{"project_id": sessionProject, "action_id": actionID, "root": "main"}
		proof := protected && method != "service.stop"
		if proof {
			p["confirm"] = w.confirm(t, actionID)
		}
		if method != "service.start" {
			start := map[string]any{"project_id": sessionProject, "action_id": actionID, "root": "main"}
			if protected {
				start["confirm"] = w.confirm(t, actionID)
				w.proven(t, w.owner, "service.start", start, nil)
			} else {
				sessionOK(t, w.owner.Client, "service.start", start, nil)
			}
		}
		t.Cleanup(func() { w.stopService(actionID) })
		return f27Call{params: p, proof: proof}
	}
}

// f27Connect is a case of an integration method that has a scope.
func f27Connect(method, scope string) f27Set {
	return func(t *testing.T, w *f27World, _ int) f27Call {
		p := map[string]any{"id": f27Tool, "scope": scope}
		if method == "integration.connect.submit" {
			p["method"], p["values"] = "token", map[string]string{f27Field: "x"}
			return f27Call{params: p, proof: true}
		}
		if scope == "server" {
			w.serverConnection(t)
		}
		return f27Call{params: p}
	}
}

// configLanded waits until the landing that an agent.config answer names has landed. An answer
// without one has nothing to wait for.
func (w *f27World) configLanded(t *testing.T, raw json.RawMessage) {
	t.Helper()
	var out struct {
		LandingID *string `json:"landing_id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out.LandingID == nil {
		return
	}
	for deadline := time.Now().Add(sessionWait); ; time.Sleep(50 * time.Millisecond) {
		var state, detail string
		if err := w.r.DB.QueryRow(`SELECT state, detail FROM landings WHERE id = ?`, *out.LandingID).Scan(&state, &detail); err != nil {
			t.Fatal(err)
		}
		if state == "landed" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the landing of the configuration is %s: %s", state, detail)
		}
	}
}

// f27Config is a case of an agent.config method, on a rule of its own. A read and a delete
// find the file there.
func f27Config(method, scope string) f27Set {
	return func(t *testing.T, w *f27World, as int) f27Call {
		p := map[string]any{"agent": w.agent.Adapter, "scope": scope}
		if scope == "project" {
			p["project_id"] = sessionProject
			w.clean(t)
		}
		if method == "agent.config.list" {
			return f27Call{params: p}
		}
		p["id"] = fmt.Sprintf("rule:case%d", w.next())
		// The global file is the caller's own; the project's is written by the owner.
		by := as
		if scope == "project" {
			by = f27Owner
		}
		if method != "agent.config.write" && by != f27Revoked {
			written := maps.Clone(p)
			written["content"] = "seed\n"
			got, raw := w.call(t, by, "agent.config.write", f27Call{params: written})
			if scope == "project" {
				if got != f27Yes {
					t.Fatalf("the file of the case was not written: %s", got)
				}
				w.configLanded(t, raw)
			}
		}
		if method == "agent.config.write" {
			p["content"] = "text\n"
		}
		c := f27Call{params: p}
		if scope == "project" && method != "agent.config.read" {
			// No landing runs on into the next case.
			c.after = func(got string, raw json.RawMessage) {
				if got == f27Yes {
					w.configLanded(t, raw)
				}
			}
		}
		return c
	}
}

// f27Rows is the table, written from SPEC 4.6 and the decisions on what it does not say.
func f27Rows() []f27Row {
	// Fixed params.
	var (
		none      = f27Params(map[string]any{})
		project   = f27In(map[string]any{})
		rootOnly  = f27Root(map[string]any{})
		notify    = map[string]any{}
		agentName = func(method string) f27Set {
			return func(_ *testing.T, w *f27World, _ int) f27Call {
				c := f27Call{params: map[string]any{"agent": w.agent.Adapter}}
				if method == "agent.auth.login.start" {
					c.after = w.closeAnswered
				}
				return c
			}
		}
	)
	for _, category := range []string{"approval", "needs_input", "finished", "failed", "landing", "action", "agent_auth", "member"} {
		notify[category] = true
	}

	rows := []f27Row{
		// Connection, devices, members.
		{"hello", "", false, f27Everyone, none},
		{"auth.challenge", "", true, f27Everyone, none},
		{"pair.complete", "", true, f27Nobody, func(t *testing.T, w *f27World, as int) f27Call {
			d := w.callers[as]
			der := func(key any) string {
				b, err := x509.MarshalPKIXPublicKey(key)
				if err != nil {
					t.Fatal(err)
				}
				return base64.StdEncoding.EncodeToString(b)
			}
			return f27Call{params: map[string]any{
				"device_name": "Again", "platform": "ios", "display_name": "Again",
				"sign_pubkey": der(&d.SignKey.PublicKey), "proof_pubkey": der(&d.ProofKey.PublicKey),
			}}
		}},
		{"device.list", "", false, f27Everyone, none},
		{"device.invite", "", true, f27Everyone, none},
		{"device.revoke", "own", true, f27Everyone, func(t *testing.T, w *f27World, as int) f27Call {
			if as == f27Revoked {
				return f27Call{params: map[string]any{"device_id": w.peerSpare.DeviceID}}
			}
			d := w.r.PairDevice(t, w.callers[as])
			t.Cleanup(func() {
				_, _ = w.r.DB.Exec(`UPDATE devices SET revoked_at = 1 WHERE id = ? AND revoked_at IS NULL`, d.DeviceID)
			})
			return f27Call{params: map[string]any{"device_id": d.DeviceID}}
		}},
		{"device.revoke", "other's", true, f27Nobody, func(_ *testing.T, w *f27World, _ int) f27Call {
			return f27Call{params: map[string]any{"device_id": w.peerSpare.DeviceID}}
		}},
		{"device.push.register", "", true, f27Everyone, f27Params(map[string]any{"push_reg_id": f27Push})},
		{"notify.settings.get", "", false, f27Everyone, none},
		{"notify.settings.set", "", true, f27Everyone, f27Params(map[string]any{
			"categories": notify, "quiet": nil, "lock_screen_actions": false, "tz": "UTC",
		})},
		{"member.list", "", false, f27Admins, none},
		{"member.invite", "", true, f27Admins, f27Params(map[string]any{"role": "viewer", "project_ids": []string{}})},
		{"member.update", "", true, f27Admins, func(t *testing.T, w *f27World, _ int) f27Call {
			return f27Call{params: map[string]any{"member_id": w.spareMember(t), "role": "viewer"}}
		}},
		{"member.remove", "", true, f27Admins, func(t *testing.T, w *f27World, _ int) f27Call {
			return f27Call{params: map[string]any{"member_id": w.spareMember(t)}}
		}},
		{"member.profile.get", "", false, f27Everyone, none},
		{"member.profile.set", "", true, f27Workers, f27Params(map[string]any{"git_name": "t", "git_email": "t@example.invalid"})},

		// Server.
		{"server.status", "", false, f27Admins, none},
		// The harness reaches no release host, so a start stops there.
		{"server.update.start", "", true, f27Code("unavailable", f27Admins), none},
		// This daemon is not hosted, so these answer unavailable once the role check has passed.
		{"server.packages.get", "", false, f27Code("unavailable", f27Admins), none},
		{"server.packages.set", "", true, f27Code("unavailable", f27OwnerOnly), f27Params(map[string]any{"packages": []string{}})},
		{"server.restart", "", true, f27Code("unavailable", f27OwnerOnly), none},
		{"audit.list", "", false, f27Admins, f27Params(map[string]any{"before_id": nil, "limit": 50})},

		// Terminals.
		{"terminal.list", "", false, f27Workers, f27Params(map[string]any{"project_id": nil})},
		{"terminal.open", "", true, f27ProjectWorkers, func(_ *testing.T, w *f27World, _ int) f27Call {
			return f27Call{params: map[string]any{
				"project_id": sessionProject, "root": "main", "shell": nil, "cols": 80, "rows": 24,
			}, after: w.closeAnswered}
		}},

		// Projects.
		{"project.list", "", false, f27Everyone, none},
		{"project.get", "", false, f27Access, project},
		{"project.create", "", true, f27Admins, func(_ *testing.T, w *f27World, _ int) f27Call {
			return f27Call{params: map[string]any{"source": "empty", "name": fmt.Sprintf("new%d", w.next())}}
		}},
		{"project.update", "", true, f27Admins, f27In(map[string]any{"landing": "queue"})},
		{"project.archive", "", true, f27Admins, func(t *testing.T, w *f27World, _ int) f27Call {
			return f27Call{params: map[string]any{"project_id": w.spareProject(t)}}
		}},
		{"project.restore", "", true, f27Admins, func(t *testing.T, w *f27World, _ int) f27Call {
			return f27Call{params: map[string]any{"project_id": w.archivedProject(t)}}
		}},

		// Integrations and the agent's sign-in.
		{"github.repos.list", "", false, f27Workers, none},
		{"integration.list", "", false, f27Everyone, none},
		{"integration.install", "", true, f27Workers, func(_ *testing.T, w *f27World, _ int) f27Call {
			return f27Call{params: map[string]any{"id": f27Tool}, after: w.closeAnswered}
		}},
		{"integration.connect.start", "", true, f27Workers, func(_ *testing.T, w *f27World, _ int) f27Call {
			return f27Call{params: map[string]any{"id": f27Tool, "method": "interactive"}, after: w.closeAnswered}
		}},
		{"integration.connect.submit", "member scope", true, f27Workers, f27Connect("integration.connect.submit", "member")},
		{"integration.connect.submit", "server scope", true, f27Admins, f27Connect("integration.connect.submit", "server")},
		{"integration.check", "member scope", true, f27Workers, f27Connect("integration.check", "member")},
		{"integration.check", "server scope", true, f27Admins, f27Connect("integration.check", "server")},
		{"integration.disconnect", "member scope", true, f27Workers, f27Connect("integration.disconnect", "member")},
		{"integration.disconnect", "server scope", true, f27Admins, f27Connect("integration.disconnect", "server")},
		{"agent.auth.status", "", false, f27Workers, agentName("agent.auth.status")},
		{"agent.auth.login.start", "", true, f27Workers, agentName("agent.auth.login.start")},

		// Files.
		{"fs.list", "", false, f27Access, f27Root(map[string]any{"path": ""})},
		{"fs.read", "", false, f27Access, f27Root(map[string]any{"path": "a.txt"})},
		{"fs.search", "name", false, f27Access, f27Root(map[string]any{"query": "a", "mode": "name", "limit": 10})},
		{"fs.search", "content", false, f27Access, f27Root(map[string]any{"query": "one", "mode": "content", "limit": 10})},
		{"fs.download.begin", "", false, f27Access, f27Root(map[string]any{"path": "a.txt", "offset": 0})},

		// Git.
		{"git.status", "", false, f27Access, rootOnly},
		{"git.diff", "", false, f27Access, f27Root(map[string]any{"path": "a.txt", "staged": false})},
		{"git.log", "", false, f27Access, f27Root(map[string]any{"limit": 10})},
		{"git.changes", "", false, f27Access, f27Root(map[string]any{"since_seq": nil})},
		{"git.changes.diff", "", false, f27Access, f27Root(map[string]any{"since_seq": nil, "path": "a.txt"})},
		{"git.branches", "", false, f27Access, project},

		// Sessions.
		{"session.start", "", true, f27ProjectWorkers, func(t *testing.T, w *f27World, _ int) f27Call {
			_ = os.Remove(w.tokenFile)
			return f27Call{params: w.startParams(sessionProject), after: func(got string, raw json.RawMessage) {
				var started sessionInfo
				if got == f27Yes && json.Unmarshal(raw, &started) == nil {
					w.token(t) // the agent has started, so it cannot write its token into a later case
					w.end(started.Session.ID)
				}
			}}
		}},
		{"agent.commands", "", false, f27ProjectWorkers, func(_ *testing.T, w *f27World, _ int) f27Call {
			return f27Call{params: map[string]any{"agent": w.agent.Adapter, "project_id": sessionProject}}
		}},
		{"session.list", "", false, f27Everyone, f27Params(map[string]any{"project_id": nil, "states": []string{"ended"}})},

		// Landings, pull requests, runs.
		{"landing.list", "", false, f27Access, project},
		{"github.pr.list", "", false, f27Access, project},
		{"github.pr.get", "", false, f27Access, f27In(map[string]any{"number": pullHubNumber})},
		{"github.pr.review", "", true, f27ProjectWorkers, f27In(map[string]any{"number": pullHubNumber, "event": "approve", "body": nil})},
		{"github.pr.files", "", false, f27Access, f27In(map[string]any{"number": pullHubNumber})},
		{"github.pr.threads", "", false, f27Access, f27In(map[string]any{"number": pullHubNumber})},
		{"github.pr.thread.reply", "", true, f27ProjectWorkers, f27In(map[string]any{"number": pullHubNumber, "thread_id": "T1", "body": "ok"})},
		{"github.pr.thread.resolve", "", true, f27ProjectWorkers, f27In(map[string]any{"number": pullHubNumber, "thread_id": "T1", "resolved": true})},
		{"github.pr.merge", "", true, f27ProjectWorkers, func(t *testing.T, w *f27World, as int) f27Call {
			if as != f27Revoked { // a merge is of a pull request its member has looked at
				w.call(t, as, "github.pr.get", f27Call{params: map[string]any{"project_id": sessionProject, "number": pullHubNumber}})
			}
			return f27Call{params: map[string]any{"project_id": sessionProject, "number": pullHubNumber, "method": "merge"}}
		}},
		{"github.runs.list", "", false, f27Access, f27In(map[string]any{"branch": nil})},
		{"github.runs.get", "", false, f27Access, f27In(map[string]any{"run_id": 1})},
		{"github.runs.rerun", "", true, f27ProjectWorkers, f27In(map[string]any{"run_id": 1})},

		// Env. A protected environment and a min_role raise the role; neither lowers it.
		{"env.files", "", false, f27ProjectWorkers, project},
		{"env.get", "", false, f27ProjectWorkers, f27Env("env.get", ".env")},
		{"env.history", "", false, f27ProjectWorkers, f27Env("env.history", ".env")},
		{"env.reveal", "", false, f27ProjectWorkers, f27Env("env.reveal", ".env")},
		{"env.reveal", "protected", false, f27Admins, f27Env("env.reveal", ".env.production")},
		{"env.reveal", "min_role admin", false, f27Admins, f27Env("env.reveal", ".env.restricted")},
		{"env.reveal", "min_role viewer", false, f27ProjectWorkers, f27Env("env.reveal", ".env.lowered")},
		{"env.set", "", true, f27ProjectWorkers, f27Env("env.set", ".env")},
		{"env.set", "protected", true, f27Admins, f27Env("env.set", ".env.production")},
		{"env.unset", "", true, f27ProjectWorkers, f27Env("env.unset", ".env")},
		{"env.unset", "protected", true, f27Admins, f27Env("env.unset", ".env.production")},
		{"env.restore", "", true, f27ProjectWorkers, f27Env("env.restore", ".env")},
		{"env.restore", "protected", true, f27Admins, f27Env("env.restore", ".env.production")},

		// Actions and services.
		{"action.list", "", false, f27Access, project},
		{"action.runs", "", false, f27Access, f27In(map[string]any{"action_id": nil})},
		{"action.run", "", true, f27ProjectWorkers, func(_ *testing.T, w *f27World, _ int) f27Call {
			return f27Call{params: map[string]any{"project_id": sessionProject, "action_id": "stream", "root": "main"},
				after: func(got string, raw json.RawMessage) {
					var out struct {
						RunID string `json:"run_id"`
					}
					if got == f27Yes && json.Unmarshal(raw, &out) == nil {
						w.cancelRun(out.RunID)
					}
				}}
		}},
		{"action.run", "protected", true, f27Admins, func(t *testing.T, w *f27World, _ int) f27Call {
			w.clean(t)
			return f27Call{proof: true, params: map[string]any{
				"project_id": sessionProject, "action_id": "deploy-prod", "root": "main", "confirm": w.confirm(t, "deploy-prod"),
			}}
		}},
		{"action.cancel", "own", true, f27ProjectWorkers, func(t *testing.T, w *f27World, as int) f27Call {
			return f27Call{params: map[string]any{"run_id": w.run(t, sessionProject, w.memberOf(as, true))}}
		}},
		{"action.cancel", "other's", true, f27Admins, func(t *testing.T, w *f27World, _ int) f27Call {
			return f27Call{params: map[string]any{"run_id": w.run(t, sessionProject, w.peer.MemberID)}}
		}},
		{"service.list", "", false, f27Access, project},
		{"service.start", "", true, f27ProjectWorkers, f27Service("service.start", "dev", false)},
		{"service.start", "protected", true, f27Admins, f27Service("service.start", "prod", true)},
		{"service.stop", "", true, f27ProjectWorkers, f27Service("service.stop", "dev", false)},
		{"service.stop", "protected", true, f27Admins, f27Service("service.stop", "prod", true)},
		{"service.restart", "", true, f27ProjectWorkers, f27Service("service.restart", "dev", false)},
		{"service.restart", "protected", true, f27Admins, f27Service("service.restart", "prod", true)},

		// Previews. Nothing of the project listens, so there is nothing to dial.
		{"preview.ports", "", false, f27Access, project},
		{"preview.dial", "", false, f27Code("not_found", f27Access), f27In(map[string]any{"port": 1})},

		// Databases. Nothing listens at the saved connection.
		{"db.connections.list", "", false, f27Access, project},
		{"db.connections.create", "", true, f27ProjectWorkers, func(_ *testing.T, w *f27World, _ int) f27Call {
			return f27Call{params: w.newConnection()}
		}},
		{"db.connections.update", "", true, f27ProjectWorkers, func(t *testing.T, w *f27World, _ int) f27Call {
			return f27Call{params: map[string]any{"connection_id": w.remoteDB(t), "name": fmt.Sprintf("renamed%d", w.next())}}
		}},
		{"db.connections.delete", "", true, f27ProjectWorkers, func(t *testing.T, w *f27World, _ int) f27Call {
			return f27Call{params: map[string]any{"connection_id": w.remoteDB(t)}}
		}},
		{"db.connections.test", "", true, f27Code("failed_precondition", f27ProjectWorkers), func(t *testing.T, w *f27World, _ int) f27Call {
			return f27Call{params: map[string]any{"connection_id": w.remoteDB(t)}}
		}},
		{"db.local.status", "", false, f27Access, func(t *testing.T, w *f27World, _ int) f27Call {
			return f27Call{params: map[string]any{"connection_id": w.localDB(t)}}
		}},
		{"db.local.start", "", true, f27ProjectWorkers, func(t *testing.T, w *f27World, _ int) f27Call {
			connectionID := w.localDB(t)
			return f27Call{params: map[string]any{"connection_id": connectionID}, after: func(string, json.RawMessage) {
				_, _, _ = sessionCall(w.owner.Client, "db.local.stop", map[string]any{"connection_id": connectionID})
			}}
		}},
		{"db.local.stop", "", true, f27ProjectWorkers, func(t *testing.T, w *f27World, _ int) f27Call {
			return f27Call{params: map[string]any{"connection_id": w.localDB(t)}}
		}},
		{"db.schema", "", false, f27Code("failed_precondition", f27Access), func(t *testing.T, w *f27World, _ int) f27Call {
			return f27Call{params: map[string]any{"connection_id": w.remoteDB(t)}}
		}},
		{"db.table.rows", "", false, f27Code("failed_precondition", f27Access), func(t *testing.T, w *f27World, _ int) f27Call {
			return f27Call{params: map[string]any{"connection_id": w.remoteDB(t), "table": "t", "limit": 10, "offset": 0, "order_by": nil}}
		}},
		{"db.query", "", false, f27Code("unavailable", f27Access), func(t *testing.T, w *f27World, _ int) f27Call {
			return f27Call{params: map[string]any{"connection_id": w.remoteDB(t), "sql": "SELECT 1"}}
		}},
		// A cancel reaches only a query of the same device, and no query can be kept running
		// without a database: not_found says that the role check passed.
		{"db.query.cancel", "", false, f27Code("not_found", f27Access), func(t *testing.T, w *f27World, _ int) f27Call {
			return f27Call{params: map[string]any{"connection_id": w.remoteDB(t), "query_id": "q1"}}
		}},
		{"db.unlock", "", true, f27Admins, func(t *testing.T, w *f27World, _ int) f27Call {
			return f27Call{proof: true, params: map[string]any{"connection_id": w.remoteDB(t), "minutes": 1}}
		}},
		// No container runs, so an export and an import stop where they would start one program.
		{"db.export", "", true, f27Code("failed_precondition", f27ProjectWorkers), func(t *testing.T, w *f27World, _ int) f27Call {
			return f27Call{params: map[string]any{"connection_id": w.localDB(t), "path": fmt.Sprintf("out%d.sql", w.next())}}
		}},
		{"db.import", "", true, f27Code("failed_precondition", f27ProjectWorkers), func(t *testing.T, w *f27World, _ int) f27Call {
			name := fmt.Sprintf("in%d.sql", w.next())
			f27Write(t, w.mainA, name, "SELECT 1;\n")
			return f27Call{params: map[string]any{"connection_id": w.localDB(t), "path": name}}
		}},
	}

	// The agent's configuration: the caller's own, and the project's.
	for _, method := range []string{"agent.config.list", "agent.config.read", "agent.config.write", "agent.config.delete"} {
		changes := method == "agent.config.write" || method == "agent.config.delete"
		rows = append(rows,
			f27Row{method, "global", changes, f27Workers, f27Config(method, "global")},
			f27Row{method, "project", changes, f27ProjectWorkers, f27Config(method, "project")},
		)
	}

	// Files that change. Every case uses a name of its own.
	file := func(method string, set func(t *testing.T, w *f27World, name string) map[string]any) f27Row {
		return f27Row{method, "", true, f27ProjectWorkers, func(t *testing.T, w *f27World, _ int) f27Call {
			p := set(t, w, fmt.Sprintf("file%d", w.next()))
			p["project_id"], p["root"] = sessionProject, "main"
			return f27Call{params: p}
		}}
	}
	rows = append(rows,
		file("fs.write", func(_ *testing.T, _ *f27World, name string) map[string]any {
			return map[string]any{"path": name, "content": "x", "if_match": nil}
		}),
		file("fs.write.begin", func(_ *testing.T, _ *f27World, name string) map[string]any {
			return map[string]any{"path": name, "size": 1, "if_match": nil}
		}),
		file("fs.upload.begin", func(_ *testing.T, _ *f27World, name string) map[string]any {
			return map[string]any{"path": name, "size": 1, "offset": 0}
		}),
		file("fs.mkdir", func(_ *testing.T, _ *f27World, name string) map[string]any { return map[string]any{"path": name} }),
		file("fs.delete", func(t *testing.T, w *f27World, name string) map[string]any {
			f27Write(t, w.mainA, name, "x")
			return map[string]any{"path": name}
		}),
		file("fs.rename", func(t *testing.T, w *f27World, name string) map[string]any {
			f27Write(t, w.mainA, name, "x")
			return map[string]any{"path": name, "to": name + "-moved"}
		}),
		file("git.stage", func(t *testing.T, w *f27World, name string) map[string]any {
			f27Write(t, w.mainA, name, "x")
			return map[string]any{"paths": []string{name}}
		}),
		file("git.unstage", func(t *testing.T, w *f27World, name string) map[string]any {
			f27Write(t, w.mainA, name, "x")
			sessionGit(t, w.mainA, "add", name)
			return map[string]any{"paths": []string{name}}
		}),
		file("git.discard", func(t *testing.T, w *f27World, name string) map[string]any {
			f27Write(t, w.mainA, "a.txt", name+"\n")
			return map[string]any{"paths": []string{"a.txt"}}
		}),
	)
	git := func(method string, rooted bool, set func(t *testing.T, w *f27World) map[string]any) f27Row {
		return f27Row{method, "", true, f27ProjectWorkers, func(t *testing.T, w *f27World, _ int) f27Call {
			w.clean(t)
			p := set(t, w)
			p["project_id"] = sessionProject
			if rooted {
				p["root"] = "main"
			}
			return f27Call{params: p}
		}}
	}
	empty := func(*testing.T, *f27World) map[string]any { return map[string]any{} }
	rows = append(rows,
		git("git.commit", true, func(t *testing.T, w *f27World) map[string]any {
			name := fmt.Sprintf("commit%d", w.next())
			f27Write(t, w.mainA, name, "x")
			sessionGit(t, w.mainA, "add", name)
			return map[string]any{"message": "change"}
		}),
		git("git.branch.create", false, func(_ *testing.T, w *f27World) map[string]any {
			return map[string]any{"name": fmt.Sprintf("branch%d", w.next())}
		}),
		git("git.checkout", false, func(t *testing.T, w *f27World) map[string]any {
			t.Cleanup(func() { w.clean(t) })
			return map[string]any{"name": "side"}
		}),
		git("git.fetch", true, empty),
		git("git.pull", true, empty),
		git("git.push", true, empty),
	)

	// Sessions, own and other's.
	rows = append(rows, f27Sessions("session.get", false, f27Access, f27Access, f27EndedSession(nil))...)
	rows = append(rows, f27Sessions("session.events", false, f27Access, f27Access,
		f27EndedSession(map[string]any{"after_seq": 0, "limit": 10}))...)
	// The session has no event with a long field, so there is no blob to give.
	rows = append(rows, f27Sessions("session.event.blob", false, f27Code("not_found", f27Access), f27Code("not_found", f27Access),
		f27EndedSession(map[string]any{"seq": 1, "field": "output"}))...)
	rows = append(rows, f27Sessions("session.prompt", true, f27ProjectWorkers, f27Nobody,
		f27LiveSession(map[string]any{"text": "go on", "attachments": []string{}}))...)
	rows = append(rows, f27Sessions("session.attach.begin", true, f27ProjectWorkers, f27Nobody,
		f27LiveSession(map[string]any{"name": "a.png", "size": 10}))...)
	rows = append(rows, f27Sessions("session.rename", true, f27ProjectWorkers, f27Nobody,
		f27EndedSession(map[string]any{"name": "renamed"}))...)
	rows = append(rows, f27Sessions("session.configure", true, f27ProjectWorkers, f27Nobody,
		f27EndedSession(map[string]any{"model": "opus"}))...)
	// The sessions of these cases have no conversation, which is refused after the role.
	rows = append(rows, f27Sessions("session.fork", true, f27Code("failed_precondition", f27ProjectWorkers), f27Nobody,
		f27EndedSession(map[string]any{"seq": nil, "name": "copy", "prompt": nil}))...)
	rows = append(rows, f27Sessions("session.rewind", true, f27Code("failed_precondition", f27ProjectWorkers), f27Nobody,
		f27EndedSession(map[string]any{"seq": 1, "conversation": true, "files": true}))...)
	rows = append(rows, f27Sessions("session.review", true, f27Code("failed_precondition", f27ProjectWorkers), f27Nobody,
		f27EndedSession(map[string]any{"summary": "look again", "comments": []any{}}))...)
	rows = append(rows, f27Sessions("session.resume", true, f27ProjectWorkers, f27Nobody, f27EndedSession(nil))...)
	rows = append(rows, f27Sessions("session.interrupt", true, f27ProjectWorkers, f27Admins, f27LiveSession(nil))...)
	rows = append(rows, f27Sessions("session.end", true, f27ProjectWorkers, f27Admins, f27LiveSession(nil))...)
	rows = append(rows, f27Sessions("session.worktree.remove", true, f27ProjectWorkers, f27Admins,
		f27EndedSession(map[string]any{"confirm": true}))...)
	rows = append(rows, f27Sessions("approval.decide", true, f27ProjectWorkers, f27Nobody,
		func(t *testing.T, w *f27World, member string) f27Call {
			approvalID, _ := w.approval(t, sessionProject, member)
			return f27Call{params: map[string]any{"approval_id": approvalID, "decision": "allow"}}
		})...)

	// Landings and pull requests of a session, own and other's.
	rows = append(rows, f27Sessions("landing.enqueue", true, f27ProjectWorkers, f27Nobody,
		func(t *testing.T, w *f27World, member string) f27Call {
			sessionID, _ := w.treeSession(t, member)
			w.dropLandings(t, sessionID)
			return f27Call{params: map[string]any{"session_id": sessionID}}
		})...)
	entry := func(state string, params map[string]any) func(*testing.T, *f27World, string) f27Call {
		return func(t *testing.T, w *f27World, member string) f27Call {
			landingID, _ := w.landing(t, member, "queue", state, nil)
			p := map[string]any{"landing_id": landingID}
			maps.Copy(p, params)
			return f27Call{params: p}
		}
	}
	rows = append(rows, f27Sessions("landing.cancel", true, f27ProjectWorkers, f27Admins, entry("needs_attention", nil))...)
	rows = append(rows, f27Sessions("landing.retry", true, f27ProjectWorkers, f27Nobody, entry("checks_failed", nil))...)
	// The entry has no resolution to review and no dirty main checkout to continue from, so
	// its own member gets failed_precondition, after the role check.
	rows = append(rows, f27Sessions("landing.resolution.approve", true, f27Code("failed_precondition", f27ProjectWorkers), f27Nobody,
		entry("needs_attention", map[string]any{"approve": false}))...)
	rows = append(rows, f27Sessions("landing.continue", true, f27Code("failed_precondition", f27ProjectWorkers), f27Nobody,
		entry("needs_attention", map[string]any{"stash": true}))...)
	rows = append(rows, f27Sessions("github.pr.create", true, f27ProjectWorkers, f27Nobody,
		func(t *testing.T, w *f27World, member string) f27Call {
			w.pullRequests(t)
			sessionID, _ := w.treeSession(t, member)
			w.dropLandings(t, sessionID)
			return f27Call{params: map[string]any{"session_id": sessionID, "title": "t", "body": ""}}
		})...)
	rows = append(rows, f27Sessions("github.pr.update_branch", true, f27ProjectWorkers, f27Nobody,
		func(t *testing.T, w *f27World, member string) f27Call {
			w.pullRequests(t)
			_, sessionID := w.landing(t, member, "pr", "pr_open", pullHubNumber)
			// The branch of an open pull request is on origin and holds a commit.
			var dir, branch string
			if err := w.r.DB.QueryRow(`SELECT workdir, branch FROM sessions WHERE id = ?`, sessionID).Scan(&dir, &branch); err != nil {
				t.Fatal(err)
			}
			name := fmt.Sprintf("update%d.txt", w.next())
			f27Write(t, dir, name, "x\n")
			sessionGit(t, dir, "add", name)
			sessionGit(t, dir, "commit", "-m", "to update")
			sessionGit(t, dir, "push", "origin", branch)
			return f27Call{params: map[string]any{"project_id": sessionProject, "number": pullHubNumber}}
		})...)

	return append(rows, f27TerminalRows()...)
}

// F27.1: the table has a row for every method of the schema, and every row six answers.
func TestF27_1_everyMethodHasARowWithSixAnswers(t *testing.T) {
	rows := f27Rows()
	for _, method := range rpc.Names() {
		if !slices.ContainsFunc(rows, func(r f27Row) bool { return r.method == method }) {
			t.Errorf("method %s has no row", method)
		}
	}
	for _, r := range rows {
		if !slices.Contains(rpc.Names(), r.method) {
			t.Errorf("row %s is no method of the schema", r.method)
		}
		for as, want := range r.want {
			if want == "" {
				t.Errorf("row %s (%s) has no answer for %s", r.method, r.variant, f27CallerNames[as])
			}
		}
	}
}

// f27Check makes the call of one row as one caller and reports a difference.
func f27Check(t *testing.T, w *f27World, row f27Row, as int) {
	t.Helper()
	c := row.set(t, w, as)
	got, raw := w.call(t, as, row.method, c)
	// One fetch, pull or push of a project runs at a time.
	for deadline := time.Now().Add(sessionWait); got == "conflict" && slices.Contains([]string{"git.fetch", "git.pull", "git.push"}, row.method) && time.Now().Before(deadline); {
		time.Sleep(100 * time.Millisecond)
		got, raw = w.call(t, as, row.method, c)
	}
	if got != row.want[as] {
		t.Errorf("method %s (%s), role %s: expected %s, actual %s", row.method, row.variant, f27CallerNames[as], row.want[as], got)
	}
	if c.after != nil {
		c.after(got, raw)
	}
}

// F27.1: all methods and roles match the table.
func TestF27_1_allMethodsAndRolesMatchTheTable(t *testing.T) {
	w := newF27World(t)

	// A revoked device cannot connect again either.
	d := w.callers[f27Revoked]
	ctx, cancel := context.WithTimeout(context.Background(), sessionWait)
	defer cancel()
	again, err := client.Dial(ctx, client.Config{
		URL: w.r.URL, ServerStatic: w.r.Server.NoisePublic(), ServerID: w.r.Server.ID(),
		Static: d.Key, DeviceID: d.DeviceID, AppVersion: "1.0.0", Logger: w.r.Logs.Logger(),
	})
	if err == nil {
		_ = again.Close()
		t.Error("a revoked device connected again")
	}

	for _, row := range f27Rows() {
		for as := range f27Callers {
			t.Run(row.method+"/"+row.variant+"/"+f27CallerNames[as], func(t *testing.T) {
				f27Check(t, w, row, as)
			})
		}
	}

	// Nobody else changes or removes the owner.
	for _, as := range []int{f27Admin, f27Member, f27Outsider, f27Viewer, f27Revoked} {
		for method, params := range map[string]map[string]any{
			"member.update": {"member_id": w.owner.MemberID, "role": "viewer"},
			"member.remove": {"member_id": w.owner.MemberID},
		} {
			if got, _ := w.call(t, as, method, f27Call{params: params}); got != f27No {
				t.Errorf("method %s (the owner), role %s: expected %s, actual %s", method, f27CallerNames[as], f27No, got)
			}
		}
	}

	// The owner cannot change their own role either: ownership moves only by the transfer
	// command on the server.
	if got, _ := w.call(t, f27Owner, "member.update", f27Call{params: map[string]any{"member_id": w.owner.MemberID, "role": "admin"}}); got != f27No {
		t.Errorf("method member.update (self), role owner: expected %s, actual %s", f27No, got)
	}

	// Nobody removes themself, the owner included. This comes last: a removal that wrongly
	// succeeded would leave no owner for the cases above.
	if got, _ := w.call(t, f27Owner, "member.remove", f27Call{params: map[string]any{"member_id": w.owner.MemberID}}); got != f27No {
		t.Errorf("method member.remove (self), role owner: expected %s, actual %s", f27No, got)
	}
}

// F27.3: a viewer gets permission_denied from every method that changes something, apart
// from the ones that touch only its own device.
func TestF27_3_aViewerChangesNothing(t *testing.T) {
	excepted := map[string]bool{}
	var changing []f27Row
	for _, r := range f27Rows() {
		switch {
		case !r.changes:
		// The exception is for the caller's own device: another's stays refused.
		case slices.Contains(f27OwnDevice, r.method) && r.variant != "other's":
			excepted[r.method] = true
		default:
			if r.want[f27Viewer] != f27No {
				t.Errorf("row %s (%s) lets a viewer change something", r.method, r.variant)
			}
			changing = append(changing, r)
		}
	}
	if len(f27OwnDevice) != 5 || len(excepted) != len(f27OwnDevice) {
		t.Errorf("the exception list has %d methods, %d of them in the table, want 5", len(f27OwnDevice), len(excepted))
	}

	w := newF27World(t)
	for _, row := range changing {
		t.Run(row.method+"/"+row.variant, func(t *testing.T) {
			c := row.set(t, w, f27Viewer)
			got, raw := w.call(t, f27Viewer, row.method, c)
			if got != f27No {
				t.Errorf("method %s (%s), role viewer: expected %s, actual %s", row.method, row.variant, f27No, got)
			}
			if c.after != nil {
				c.after(got, raw)
			}
		})
	}

	// A viewer's write is refused by the database console itself, on a local and on a remote
	// connection, also while an admin holds an unlock of the remote one. A read gets as far
	// as the connection, where nothing listens.
	remote, local := w.remoteDB(t), w.localDB(t)
	w.proven(t, w.callers[f27Admin], "db.unlock", map[string]any{"connection_id": remote, "minutes": 5}, nil)
	for name, connectionID := range map[string]string{"local": local, "remote": remote} {
		for statement, want := range map[string]string{"DELETE FROM t": "failed_precondition", "SELECT 1": "unavailable"} {
			got, _ := w.call(t, f27Viewer, "db.query", f27Call{params: map[string]any{"connection_id": connectionID, "sql": statement}})
			if got != want {
				t.Errorf("method db.query (%s, %s), role viewer: expected %s, actual %s", name, statement, want, got)
			}
		}
	}
}

// f27List calls a list method as one caller and returns the whole answer as text.
func f27List(t *testing.T, w *f27World, as int, method string, params map[string]any) (string, string) {
	t.Helper()
	got, raw := w.call(t, as, method, f27Call{params: params})
	return got, string(raw)
}

// F27.2: project B is in no list and no event for a member of A.
func TestF27_2_projectBIsInNoListAndNoEventForAMemberOfA(t *testing.T) {
	w := newF27World(t)
	owner := envListen(t, w.owner.Client)
	heard := map[int]*envEvents{}
	for _, as := range []int{f27Member, f27Viewer} {
		heard[as] = envListen(t, w.callers[as].Client)
	}

	// Activity in B, all of it kept until the checks are done.
	approvalID, sessionB := w.approval(t, f27ProjectB, w.owner.MemberID)
	sessionOK(t, w.owner.Client, "session.rename", map[string]any{"session_id": sessionB, "name": "in b"}, nil)
	var run struct {
		RunID string `json:"run_id"`
	}
	sessionOK(t, w.owner.Client, "action.run", map[string]any{"project_id": f27ProjectB, "action_id": "stream", "root": "main"}, &run)
	service := map[string]any{"project_id": f27ProjectB, "action_id": "dev", "root": "main"}
	var started struct {
		Service struct {
			ID string `json:"id"`
		} `json:"service"`
	}
	sessionOK(t, w.owner.Client, "service.start", service, &started)
	t.Cleanup(func() { _, _, _ = sessionCall(w.owner.Client, "service.stop", service) })
	var terminal struct {
		TerminalID string `json:"terminal_id"`
	}
	sessionOK(t, w.owner.Client, "terminal.open", map[string]any{
		"project_id": f27ProjectB, "root": "main", "shell": nil, "cols": 80, "rows": 24,
	}, &terminal)
	t.Cleanup(func() { w.closeTerminal(terminal.TerminalID) })
	var landed struct {
		Landing struct {
			ID string `json:"id"`
		} `json:"landing"`
	}
	// A landing needs committed work, so it has an ended session and a worktree of its own.
	landingSession, tree := w.treeSessionIn(t, f27ProjectB, w.mainB, w.owner.MemberID)
	f27Write(t, tree, "b.txt", "b\n")
	sessionGit(t, tree, "add", "b.txt")
	sessionGit(t, tree, "commit", "-m", "in b")
	sessionOK(t, w.owner.Client, "landing.enqueue", map[string]any{"session_id": landingSession}, &landed)
	secrets := map[string]string{
		"project": f27ProjectB, "session": sessionB, "landed session": landingSession, "approval": approvalID, "run": run.RunID,
		"service": started.Service.ID, "terminal": terminal.TerminalID, "landing": landed.Landing.ID,
	}

	// The owner hears of B, so silence elsewhere means something.
	wanted := []string{"session.updated", "session.event", "approval.requested", "action.finished", "service.updated", "landing.updated"}
	for deadline := time.Now().Add(sessionWait); len(wanted) > 0; time.Sleep(50 * time.Millisecond) {
		lines := strings.Split(string(owner.bytes()), "\n")
		wanted = slices.DeleteFunc(wanted, func(event string) bool {
			return slices.ContainsFunc(lines, func(line string) bool {
				if !strings.HasPrefix(line, event+" ") {
					return false
				}
				for _, v := range secrets {
					if v != "" && strings.Contains(line, v) {
						return true
					}
				}
				return false
			})
		})
		if time.Now().After(deadline) {
			t.Errorf("the owner heard nothing of B in %v", wanted)
			break
		}
	}
	time.Sleep(time.Second) // for an event that would go to the others just after the owner

	leaks := func(where, text string, ids map[string]string) {
		t.Helper()
		for name, v := range ids {
			if v != "" && strings.Contains(text, v) {
				t.Errorf("%s names the %s of a project without access", where, name)
			}
		}
	}
	for as, events := range heard {
		for line := range strings.SplitSeq(string(events.bytes()), "\n") {
			event, _, _ := strings.Cut(line, " ")
			leaks("event "+event+" for "+f27CallerNames[as], line, secrets)
		}
	}

	// The lists. A is what the member without access must not see.
	sessionA, _ := w.treeSession(t, w.owner.MemberID)
	landingA, _ := w.landing(t, w.owner.MemberID, "queue", "needs_attention", nil)
	shellA := w.terminal(t, w.peer.MemberID, "shell")
	agentA := w.terminal(t, w.peer.MemberID, "agent")
	runA := w.run(t, sessionProject, w.owner.MemberID)
	inA := map[string]string{"project": sessionProject, "session": sessionA, "landing": landingA, "terminal": agentA, "run": runA}
	states := []string{"starting", "working", "awaiting_approval", "awaiting_input", "parked", "ended", "failed"}
	everywhere := map[string]map[string]any{
		"project.list":  {},
		"session.list":  {"project_id": nil, "states": states},
		"terminal.list": {"project_id": nil},
	}
	perProject := map[string]map[string]any{
		"session.list":  {"states": states},
		"terminal.list": {},
		"service.list":  {},
		"landing.list":  {},
		"action.runs":   {"action_id": nil},
	}
	for _, c := range []struct {
		as     int
		hidden map[string]string
		other  string // the project this caller has no access to
		own    string // the project this caller has access to
	}{
		{f27Member, secrets, f27ProjectB, sessionProject},
		{f27Viewer, secrets, f27ProjectB, sessionProject},
		{f27Outsider, inA, sessionProject, f27ProjectB},
	} {
		role := f27CallerNames[c.as]
		for method, params := range everywhere {
			got, text := f27List(t, w, c.as, method, params)
			// A viewer has no terminal list.
			want := f27Yes
			if method == "terminal.list" && c.as == f27Viewer {
				want = f27No
			}
			if got != want {
				t.Errorf("method %s, role %s: expected %s, actual %s", method, role, want, got)
			}
			leaks(method+" for "+role, text, c.hidden)
		}
		for method, params := range perProject {
			for _, projectID := range []string{c.other, c.own} {
				p := maps.Clone(params)
				p["project_id"] = projectID
				got, text := f27List(t, w, c.as, method, p)
				leaks(method+" for "+role, text, c.hidden)
				// terminal.list is checked per terminal, so it may answer with nothing.
				if projectID == c.other && method != "terminal.list" && got != f27No {
					t.Errorf("method %s (no access), role %s: expected %s, actual %s", method, role, f27No, got)
				}
			}
		}
		if got, _ := f27List(t, w, c.as, "audit.list", map[string]any{"before_id": nil, "limit": 50}); got != f27No {
			t.Errorf("method audit.list, role %s: expected %s, actual %s", role, f27No, got)
		}
	}

	// A member sees their own terminals and the agent terminals of their projects.
	ownShell := w.terminal(t, w.callers[f27Member].MemberID, "shell")
	_, listed := f27List(t, w, f27Member, "terminal.list", map[string]any{"project_id": nil})
	if !strings.Contains(listed, ownShell) || strings.Contains(listed, shellA) || !strings.Contains(listed, agentA) {
		t.Errorf("method terminal.list, role member: own shell listed %t, another's shell listed %t, another's agent terminal listed %t, want true, false and true",
			strings.Contains(listed, ownShell), strings.Contains(listed, shellA), strings.Contains(listed, agentA))
	}
	// The owner and admins see everything, so the lists above were not empty by accident.
	for _, as := range []int{f27Owner, f27Admin} {
		role := f27CallerNames[as]
		for method, want := range map[string][]string{
			"project.list":  {sessionProject, f27ProjectB},
			"session.list":  {sessionA, sessionB},
			"terminal.list": {shellA, agentA, terminal.TerminalID},
		} {
			got, text := f27List(t, w, as, method, everywhere[method])
			for _, v := range want {
				if got != f27Yes || !strings.Contains(text, v) {
					t.Errorf("method %s, role %s: expected %s with every project, actual %s, listed %t", method, role, f27Yes, got, strings.Contains(text, v))
				}
			}
		}
		if got, _ := f27List(t, w, as, "audit.list", map[string]any{"before_id": nil, "limit": 50}); got != f27Yes {
			t.Errorf("method audit.list, role %s: expected %s, actual %s", role, f27Yes, got)
		}
	}
}
