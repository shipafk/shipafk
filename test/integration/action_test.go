//go:build integration

package integration_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/proof"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/test/harness"
)

// F-23 end to end: the real daemon with the actions switch on, real git, real terminals and
// real devices that sign their proofs.

const (
	actProject = "01J0000000000000000000000Q"
	actSession = "6f1a2c34-9b5d-4e8f-a1b2-c3d4e5f60718"
	actWait    = 40 * time.Second
)

// actFile is a project file whose commands the default shell of each system runs. The dev
// service declares port.
func actFile(t *testing.T, port int) string {
	t.Helper()
	stream := "echo first-line; sleep 3; echo last-line"
	wait := "sleep 300"
	file := map[string]any{"schema": 1}
	if runtime.GOOS == "windows" {
		stream = "echo first-line& ping -n 4 127.0.0.1 >NUL& echo last-line"
		wait = "ping -n 300 127.0.0.1 >NUL"
		file["shell"] = "cmd"
	}
	file["environments"] = map[string]any{"production": map[string]any{"protected": true}}
	file["actions"] = []map[string]any{
		{"id": "stream", "label": "Stream", "kind": "task", "command": stream},
		{"id": "wait", "label": "Wait", "kind": "task", "command": wait},
		{"id": "deploy-prod", "label": "Deploy to production", "kind": "task", "command": "echo deployed",
			"environment": "production", "require_clean_main": true},
		{"id": "dev", "label": "Dev server", "kind": "service", "command": wait, "port": port},
		{"id": "prod", "label": "Production server", "kind": "service", "command": wait, "environment": "production"},
	}
	b, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// actModules are the modules an action needs, besides those the harness always starts.
func actModules(t *testing.T) []daemon.Module {
	t.Helper()
	var mods []daemon.Module
	for _, order := range []int{
		daemon.OrderVault, daemon.OrderTerminal, daemon.OrderAgent, daemon.OrderHook, daemon.OrderGitOps,
		daemon.OrderEnv, daemon.OrderSession,
	} {
		mods = append(mods, agentModule(t, order))
	}
	// Another module shares this order, so the action module is found by its name.
	for _, m := range daemon.Registered() {
		if m.Name == "action" {
			return append(mods, m)
		}
	}
	t.Fatal("there is no action module")
	return nil
}

// actHome is a data folder, short enough for a Unix socket, with a config.json of features.
func actHome(t *testing.T, features ...feature.Key) (string, platform.Layout) {
	t.Helper()
	root := ""
	if runtime.GOOS != "windows" {
		root = "/tmp"
	}
	home, err := os.MkdirTemp(root, "ac")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	l := platform.Paths(runtime.GOOS, func(string) string { return "" }, home)
	actConfig(t, l, features...)
	return home, l
}

func actConfig(t *testing.T, l platform.Layout, features ...feature.Key) {
	t.Helper()
	cfg, err := json.Marshal(map[string]any{"features": append([]feature.Key{}, features...)})
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{l.Data, filepath.Dir(l.Config)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(l.Config, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
}

// actRepo is a repository on main that holds the project file.
func actRepo(t *testing.T, content string) string {
	t.Helper()
	// git records real paths.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sessionGit(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, brand.ProjectFile), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	sessionGit(t, dir, "add", "-A")
	sessionGit(t, dir, "commit", "-m", "project file")
	return dir
}

type actWorld struct {
	t    *testing.T
	r    *harness.Rig
	main string
	port int
}

func newActWorld(t *testing.T, features ...feature.Key) *actWorld {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	home, _ := actHome(t, features...)
	w := &actWorld{t: t, port: port, main: actRepo(t, actFile(t, port))}
	w.r = harness.Start(agentTB{t, home}, harness.Options{Modules: actModules(t)})
	w.exec(`INSERT INTO projects (id, slug, name, path, default_branch, created_at) VALUES (?, 'p', 'P', ?, 'main', 1)`,
		actProject, w.main)
	return w
}

func (w *actWorld) exec(query string, args ...any) {
	w.t.Helper()
	if _, err := w.r.DB.Exec(query, args...); err != nil {
		w.t.Fatal(err)
	}
}

// pair pairs a device of role with access to the project.
func (w *actWorld) pair(role string) *harness.Device {
	w.t.Helper()
	if role == "owner" {
		return w.r.PairOwner(w.t)
	}
	d := w.r.PairMember(w.t, role)
	if role != "admin" {
		w.exec(`INSERT OR IGNORE INTO project_access(project_id, member_id) VALUES (?, ?)`, actProject, d.MemberID)
	}
	return d
}

// worktree adds a session with its own worktree and returns the folder.
func (w *actWorld) worktree(member string) string {
	w.t.Helper()
	root, err := filepath.EvalSymlinks(w.t.TempDir())
	if err != nil {
		w.t.Fatal(err)
	}
	dir := filepath.Join(root, "tree")
	sessionGit(w.t, w.main, "worktree", "add", "-b", "work", dir)
	w.exec(`INSERT INTO sessions(id, project_id, member_id, agent, name, state, workdir, isolated, created_at, updated_at)
		VALUES (?, ?, ?, 'stub', 's', 'ended', ?, 1, 1, 1)`, actSession, actProject, member, dir)
	return dir
}

// actCall sends params as they are, so that a proof can sign them, and returns the result or
// the refusal.
func actCall(t *testing.T, c *client.Client, method string, params, signed json.RawMessage) (json.RawMessage, *client.CallError) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), actWait)
	defer cancel()
	raw, err := c.Call(ctx, method, params, signed)
	var refused *client.CallError
	if errors.As(err, &refused) {
		return nil, refused
	}
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	return raw, nil
}

func actParams(t *testing.T, v map[string]any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func actCode(e *client.CallError) string {
	if e == nil {
		return ""
	}
	return e.DataCode
}

// actOK calls method without a proof and decodes the result into into.
func actOK(t *testing.T, c *client.Client, method string, params map[string]any, into any) {
	t.Helper()
	raw, refused := actCall(t, c, method, actParams(t, params), nil)
	if refused != nil {
		t.Fatalf("%s: code %q", method, refused.DataCode)
	}
	if into != nil {
		if err := json.Unmarshal(raw, into); err != nil {
			t.Fatal(err)
		}
	}
}

// actProof signs a fresh challenge for params and method with the proof key of d.
func actProof(t *testing.T, d *harness.Device, method string, params json.RawMessage) json.RawMessage {
	t.Helper()
	var challenge struct {
		Nonce string `json:"nonce"`
	}
	actOK(t, d.Client, "auth.challenge", map[string]any{}, &challenge)
	nonce, err := base64.StdEncoding.DecodeString(challenge.Nonce)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(proof.SignedBytes(nonce, params, method))
	sig, err := ecdsa.SignASN1(rand.Reader, d.ProofKey, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(map[string]string{"nonce": challenge.Nonce, "sig": base64.StdEncoding.EncodeToString(sig)})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func actRun(actionID, root string) map[string]any {
	return map[string]any{"project_id": actProject, "action_id": actionID, "root": root}
}

// confirmed is actRun in the main checkout with the confirmation of what action.list shows.
func (w *actWorld) confirmed(d *harness.Device, actionID string) map[string]any {
	w.t.Helper()
	var list struct {
		Branch  *string `json:"branch"`
		Commit  *string `json:"commit_sha"`
		Actions []struct {
			ID          string  `json:"id"`
			Command     string  `json:"command"`
			Environment *string `json:"environment"`
		} `json:"actions"`
	}
	actOK(w.t, d.Client, "action.list", map[string]any{"project_id": actProject, "root": "main"}, &list)
	for _, a := range list.Actions {
		if a.ID == actionID {
			p := actRun(actionID, "main")
			p["confirm"] = map[string]any{"command": a.Command, "environment": a.Environment, "branch": list.Branch, "commit_sha": list.Commit}
			return p
		}
	}
	w.t.Fatalf("action.list has no %s", actionID)
	return nil
}

func (w *actWorld) runState(runID string) (state string, code *int) {
	w.t.Helper()
	if err := w.r.DB.QueryRow(`SELECT state, exit_code FROM action_runs WHERE id = ?`, runID).Scan(&state, &code); err != nil {
		w.t.Fatal(err)
	}
	return state, code
}

func actUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(actWait); !ok(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

type actChannel struct {
	ch   *client.Channel
	text strings.Builder
}

func actOpenLog(t *testing.T, c *client.Client, runID string) *actChannel {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), actWait)
	defer cancel()
	ch, err := c.OpenChannel(ctx, "log", runID)
	if err != nil {
		t.Fatalf("open the log: %v", err)
	}
	t.Cleanup(func() { _ = ch.Close() })
	return &actChannel{ch: ch}
}

// read reads until the text holds until, or to the end of the channel when until is empty.
func (a *actChannel) read(until string) error {
	ctx, cancel := context.WithTimeout(context.Background(), actWait)
	defer cancel()
	for until == "" || !strings.Contains(a.text.String(), until) {
		p, err := a.ch.Read(ctx)
		a.text.Write(p)
		if errors.Is(err, io.EOF) && until == "" {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func TestF23_1_AnActionStreamsItsLogAndASecondDeviceReadsIt(t *testing.T) {
	w := newActWorld(t, feature.Actions)
	owner := w.pair("owner")
	var run struct {
		RunID string `json:"run_id"`
	}
	actOK(t, owner.Client, "action.run", actRun("stream", "main"), &run)

	first := actOpenLog(t, owner.Client, run.RunID)
	if err := first.read("first-line"); err != nil {
		t.Fatalf("the first line: %v", err)
	}
	if state, _ := w.runState(run.RunID); state != "running" {
		t.Errorf("the first line came only when the run was %s", state)
	}
	if err := first.read(""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(first.text.String(), "last-line") {
		t.Error("the log has no last line")
	}
	actUntil(t, "the end of the run", func() bool { state, _ := w.runState(run.RunID); return state != "running" })
	if state, code := w.runState(run.RunID); state != "succeeded" || code == nil || *code != 0 {
		t.Errorf("state %q, exit code %v", state, code)
	}

	// A grant is used up, and another connection has none.
	second := w.r.PairDevice(t, owner)
	if err := actOpenLog(t, second.Client, run.RunID).read(""); !errors.Is(err, client.ErrChannelReset) {
		t.Errorf("a log without a grant: %v, want a reset", err)
	}
	actOK(t, second.Client, "action.runs", map[string]any{"project_id": actProject, "action_id": nil}, nil)
	same := actOpenLog(t, second.Client, run.RunID)
	if err := same.read(""); err != nil {
		t.Fatal(err)
	}
	if same.text.String() != first.text.String() {
		t.Errorf("the second device reads %q, the first %q", same.text.String(), first.text.String())
	}

	// The access is checked again when the channel opens.
	viewer := w.pair("viewer")
	actOK(t, viewer.Client, "action.runs", map[string]any{"project_id": actProject, "action_id": nil}, nil)
	w.exec(`DELETE FROM project_access WHERE member_id = ?`, viewer.MemberID)
	if err := actOpenLog(t, viewer.Client, run.RunID).read(""); !errors.Is(err, client.ErrChannelReset) {
		t.Errorf("a log without access to the project: %v, want a reset", err)
	}
}

func TestF23_2_TheDevServiceOfAWorktreeIsListedWithItsPort(t *testing.T) {
	w := newActWorld(t, feature.Actions)
	owner := w.pair("owner")
	w.worktree(owner.MemberID)
	actOK(t, owner.Client, "service.start", actRun("dev", actSession), nil)
	// The port was free at the start; now something listens on it.
	l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(w.port)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	var list struct {
		Services []struct {
			ActionID string `json:"action_id"`
			Root     string `json:"root"`
			State    string `json:"state"`
			Port     *int   `json:"port"`
		} `json:"services"`
	}
	actUntil(t, "the port", func() bool {
		actOK(t, owner.Client, "service.list", map[string]any{"project_id": actProject}, &list)
		return len(list.Services) == 1 && list.Services[0].Port != nil
	})
	if v := list.Services[0]; v.ActionID != "dev" || v.Root != actSession || v.State != "running" || *v.Port != w.port {
		t.Errorf("listed %+v, want dev of the session on port %d", v, w.port)
	}
	actOK(t, owner.Client, "service.stop", actRun("dev", actSession), nil)
}

func TestF23_RemovingAWorktreeStopsItsServices(t *testing.T) {
	w := newActWorld(t, feature.Actions, feature.Sessions)
	owner := w.pair("owner")
	// Only a folder below the data folder's worktrees can be removed.
	parent := filepath.Join(w.r.Layout.Data, "worktrees", actProject)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	parent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		t.Fatal(err)
	}
	dir, branch := filepath.Join(parent, "work"), brand.BranchPrefix+"work"
	sessionGit(t, w.main, "worktree", "add", "-b", branch, dir)
	w.exec(`INSERT INTO sessions(id, project_id, member_id, agent, name, state, workdir, isolated, branch, base_branch,
		created_at, updated_at) VALUES (?, ?, ?, 'stub', 's', 'ended', ?, 1, ?, 'main', 1, 1)`,
		actSession, actProject, owner.MemberID, dir, branch)
	actOK(t, owner.Client, "service.start", actRun("dev", actSession), nil)

	running := func() bool {
		t.Helper()
		var n int
		if err := w.r.DB.QueryRow(`SELECT count(*) FROM services WHERE action_id = 'dev' AND state = 'running'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	if !running() {
		t.Fatal("the service is not running")
	}

	unlanded := filepath.Join(dir, "new.txt")
	if err := os.WriteFile(unlanded, []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	remove := map[string]any{"session_id": actSession, "confirm": false}
	if _, e := actCall(t, owner.Client, "session.worktree.remove", actParams(t, remove), nil); actCode(e) != "failed_precondition" {
		t.Fatalf("a removal with unlanded work: code %q", actCode(e))
	}
	if !running() {
		t.Error("a refused removal stopped the service")
	}

	if err := os.Remove(unlanded); err != nil {
		t.Fatal(err)
	}
	actOK(t, owner.Client, "session.worktree.remove", remove, nil)
	if running() {
		t.Error("the service of the removed worktree is still running")
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the worktree: %v, want it gone", err)
	}
}

func TestF23_3_4_AProtectedRunNeedsAnAdminAndAProof(t *testing.T) {
	w := newActWorld(t, feature.Actions)
	admin := w.pair("admin")
	member := w.pair("member")
	params := actParams(t, w.confirmed(admin, "deploy-prod"))

	_, refused := actCall(t, member.Client, "action.run", params, actProof(t, member, "action.run", params))
	if actCode(refused) != "permission_denied" {
		t.Errorf("a member: code %q", actCode(refused))
	}
	var entries int
	if err := w.r.DB.QueryRow(`SELECT count(*) FROM audit_log WHERE action = 'action.run' AND member_id = ?`,
		member.MemberID).Scan(&entries); err != nil {
		t.Fatal(err)
	}
	if entries != 1 {
		t.Errorf("%d audit entries of the member, want 1", entries)
	}

	if _, refused = actCall(t, admin.Client, "action.run", params, nil); actCode(refused) != "proof_required" {
		t.Errorf("an admin without a proof: code %q", actCode(refused))
	}
	var runs int
	if err := w.r.DB.QueryRow(`SELECT count(*) FROM action_runs`).Scan(&runs); err != nil {
		t.Fatal(err)
	}
	if runs != 0 {
		t.Fatalf("%d runs before a proof", runs)
	}

	raw, refused := actCall(t, admin.Client, "action.run", params, actProof(t, admin, "action.run", params))
	if refused != nil {
		t.Fatalf("with a proof: code %q", refused.DataCode)
	}
	var run struct {
		RunID string `json:"run_id"`
	}
	var sent struct {
		Confirm struct {
			Commit string `json:"commit_sha"`
		} `json:"confirm"`
	}
	if err := errors.Join(json.Unmarshal(raw, &run), json.Unmarshal(params, &sent)); err != nil {
		t.Fatal(err)
	}
	var commit, detail string
	if err := w.r.DB.QueryRow(`SELECT commit_sha FROM action_runs WHERE id = ?`, run.RunID).Scan(&commit); err != nil {
		t.Fatal(err)
	}
	if err := w.r.DB.QueryRow(`SELECT detail FROM audit_log WHERE action = 'action.run' AND member_id = ? ORDER BY id DESC LIMIT 1`,
		admin.MemberID).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	if commit == "" || commit != sent.Confirm.Commit || !strings.Contains(detail, commit) {
		t.Errorf("stored commit %q, shown %q", commit, sent.Confirm.Commit)
	}
}

func TestF23_5_AnUncleanMainCheckoutRefusesTheRun(t *testing.T) {
	w := newActWorld(t, feature.Actions)
	owner := w.pair("owner")
	refused := func(name, want string) {
		t.Helper()
		params := actParams(t, w.confirmed(owner, "deploy-prod"))
		_, e := actCall(t, owner.Client, "action.run", params, actProof(t, owner, "action.run", params))
		if actCode(e) != "failed_precondition" || !strings.Contains(e.Message, want) {
			t.Errorf("%s: code %q, want failed_precondition that says %q", name, actCode(e), want)
		}
	}
	extra := filepath.Join(w.main, "new.txt")
	if err := os.WriteFile(extra, []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	refused("uncommitted changes", "uncommitted")
	if err := os.Remove(extra); err != nil {
		t.Fatal(err)
	}
	sessionGit(t, w.main, "checkout", "-b", "other")
	refused("another branch", "other")
}

// SPEC 4.6: viewers see actions, runs and services. Members run, cancel their own, start and
// stop. Protected ones and the runs of others need an admin.
func TestF23_TheRoleTableOfTheEightMethods(t *testing.T) {
	w := newActWorld(t, feature.Actions)
	devices := map[string]*harness.Device{}
	for _, role := range []string{"owner", "admin", "member", "viewer"} {
		devices[role] = w.pair(role)
	}
	owner := devices["owner"]
	start := func(d *harness.Device) string {
		t.Helper()
		var run struct {
			RunID string `json:"run_id"`
		}
		actOK(t, d.Client, "action.run", actRun("wait", "main"), &run)
		return run.RunID
	}
	for _, role := range []string{"viewer", "member", "admin", "owner"} {
		t.Run(role, func(t *testing.T) {
			d := devices[role]
			runs := role != "viewer"
			protected := role == "admin" || role == "owner"
			check := func(name, method string, params map[string]any, signed, allowed bool) {
				t.Helper()
				raw := actParams(t, params)
				var p json.RawMessage
				if signed {
					p = actProof(t, d, method, raw)
				}
				want := ""
				if !allowed {
					want = "permission_denied"
				}
				if _, e := actCall(t, d.Client, method, raw, p); actCode(e) != want {
					t.Errorf("%s: code %q, want %q", name, actCode(e), want)
				}
			}
			project := map[string]any{"project_id": actProject}
			check("action.list", "action.list", map[string]any{"project_id": actProject, "root": "main"}, false, true)
			check("action.runs", "action.runs", map[string]any{"project_id": actProject, "action_id": nil}, false, true)
			check("service.list", "service.list", project, false, true)

			check("action.run", "action.run", actRun("wait", "main"), false, runs)
			check("protected action.run", "action.run", w.confirmed(d, "deploy-prod"), true, protected)
			check("action.cancel of another", "action.cancel", map[string]any{"run_id": start(owner)}, false,
				protected)
			if runs {
				check("action.cancel of one's own", "action.cancel", map[string]any{"run_id": start(d)}, false, true)
			}

			check("service.start", "service.start", actRun("dev", "main"), false, runs)
			check("service.restart", "service.restart", actRun("dev", "main"), false, runs)
			check("service.stop", "service.stop", actRun("dev", "main"), false, runs)

			check("protected service.start", "service.start", w.confirmed(d, "prod"), true, protected)
			check("protected service.restart", "service.restart", w.confirmed(d, "prod"), true, protected)
			// Stopping a protected service needs the role and no proof.
			check("protected service.stop", "service.stop", actRun("prod", "main"), false, protected)
		})
	}
}

func TestF23_TheMethodsAreUnavailableWithTheSwitchOff(t *testing.T) {
	w := newActWorld(t)
	owner := w.pair("owner")
	project := map[string]any{"project_id": actProject}
	for method, params := range map[string]map[string]any{
		"action.list":   {"project_id": actProject, "root": "main"},
		"action.run":    actRun("wait", "main"),
		"action.runs":   {"project_id": actProject, "action_id": nil},
		"service.list":  project,
		"service.start": actRun("dev", "main"),
		"service.stop":  actRun("dev", "main"),
	} {
		if _, e := actCall(t, owner.Client, method, actParams(t, params), nil); actCode(e) != "unavailable" {
			t.Errorf("%s: code %q, want unavailable", method, actCode(e))
		}
	}
}

// actServer is one data folder and the daemon that currently runs on it, so that it can be
// started again.
type actServer struct {
	t      *testing.T
	layout platform.Layout
	key    restartKey
	deps   *daemon.Deps
	stop   func()
}

func (s *actServer) start() {
	t := s.t
	t.Helper()
	platform.RegisterMasterKeyProvider(s.key)
	defer platform.RegisterMasterKeyProvider(nil) // read only while the core module starts

	var mods []daemon.Module
	for _, order := range []int{daemon.OrderCore, daemon.OrderAudit, daemon.OrderMember, daemon.OrderProof} {
		mods = append(mods, agentModule(t, order))
	}
	mods = append(mods, actModules(t)...)
	ready := make(chan struct{})
	mods = append(mods, daemon.Module{Name: "zz-action-ready", Order: 1 << 30, Init: func(d *daemon.Deps) error {
		s.deps = d
		close(ready)
		return nil
	}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	opts := daemon.Options{Layout: s.layout, Geteuid: func() int { return 1000 }}
	go func() { done <- daemon.Run(ctx, opts, mods) }()
	select {
	case <-ready:
	case err := <-done:
		cancel()
		t.Fatalf("the daemon stopped while starting: %v", err)
	case <-time.After(harness.Wait):
		cancel()
		t.Fatal("the daemon did not start")
	}
	stopped := false
	s.stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("daemon stop: %v", err)
			}
		case <-time.After(actWait):
			t.Error("the daemon did not stop")
		}
	}
}

// A start of the daemon with the switch on fails the runs that were cut off, deletes old
// logs and starts the services again. With the switch off nothing changes.
func TestF23_ARestartRecoversRunsAndServicesOnlyWithTheSwitchOn(t *testing.T) {
	for _, on := range []bool{true, false} {
		name := "switch off"
		var features []feature.Key
		if on {
			name, features = "switch on", []feature.Key{feature.Actions}
		}
		t.Run(name, func(t *testing.T) {
			_, layout := actHome(t, features...)
			s := &actServer{t: t, layout: layout, key: make(restartKey, 32)}
			if _, err := rand.Read(s.key); err != nil {
				t.Fatal(err)
			}
			main := actRepo(t, actFile(t, 3000))
			s.start()
			t.Cleanup(func() { s.stop() })

			database := func() *sql.DB {
				db, ok := daemon.Lookup[*sql.DB](s.deps)
				if !ok {
					t.Fatal("there is no database")
				}
				return db
			}
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := database().Exec(query, args...); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now()
			exec(`INSERT INTO members(id, display_name, role, created_at) VALUES ('act-member', 'One', 'owner', 1)`)
			exec(`INSERT INTO projects(id, slug, name, path, default_branch, created_at) VALUES (?, 'p', 'P', ?, 'main', 1)`,
				actProject, main)
			logs := filepath.Join(layout.Data, "logs", "actions")
			if err := os.MkdirAll(logs, 0o700); err != nil {
				t.Fatal(err)
			}
			for id, row := range map[string]struct {
				state   string
				started time.Time
			}{"act-cut": {"running", now}, "act-old": {"succeeded", now.Add(-31 * 24 * time.Hour)}} {
				exec(`INSERT INTO action_runs(id, project_id, action_id, member_id, workdir, state, started_at)
					VALUES (?, ?, 'wait', 'act-member', ?, ?, ?)`, id, actProject, main, row.state, row.started.UnixMilli())
				if err := os.WriteFile(filepath.Join(logs, id+".log"), []byte("half"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			exec(`INSERT INTO terminals(id, member_id, project_id, kind, title, cwd, cols, rows, state, created_at, exited_at)
				VALUES ('act-terminal', 'act-member', ?, 'service', 'Dev', ?, 80, 24, 'exited', ?, ?)`,
				actProject, main, now.UnixMilli(), now.UnixMilli())
			exec(`INSERT INTO services(id, project_id, action_id, workdir, state, terminal_id)
				VALUES ('act-service', ?, 'dev', ?, 'running', 'act-terminal')`, actProject, main)

			s.stop()
			s.start()

			var state, terminal string
			if err := database().QueryRow(`SELECT state FROM action_runs WHERE id = 'act-cut'`).Scan(&state); err != nil {
				t.Fatal(err)
			}
			text, err := os.ReadFile(filepath.Join(logs, "act-cut.log"))
			if err != nil {
				t.Fatal(err)
			}
			_, oldErr := os.Stat(filepath.Join(logs, "act-old.log"))
			service := func() {
				t.Helper()
				if err := database().QueryRow(`SELECT state, terminal_id FROM services WHERE id = 'act-service'`).
					Scan(&state, &terminal); err != nil {
					t.Fatal(err)
				}
			}
			if !on {
				if state != "running" || string(text) != "half" || oldErr != nil {
					t.Errorf("state %q, log %q, old log %v; want nothing changed", state, text, oldErr)
				}
				if service(); state != "running" || terminal != "act-terminal" {
					t.Errorf("service %q on %q, want nothing changed", state, terminal)
				}
				return
			}
			if state != "failed" || !strings.HasSuffix(string(text), "The server restarted.\n") {
				t.Errorf("state %q, log %q", state, text)
			}
			if !errors.Is(oldErr, os.ErrNotExist) {
				t.Errorf("the old log: %v, want it gone", oldErr)
			}
			actUntil(t, "the service to be started again", func() bool {
				service()
				return state == "running" && terminal != "act-terminal"
			})
		})
	}
}
