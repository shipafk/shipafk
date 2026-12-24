//go:build integration

package integration_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/landing"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/push"
	"github.com/shipafk/shipafk/internal/push/pushtest"
	"github.com/shipafk/shipafk/test/harness"
)

// F-19 end to end: the real daemon with real git, real sessions in their own worktrees and a
// stub of the agent's program on PATH. The test itself does the agent's work: it edits the
// worktree and reports the end of its turn through the hook endpoint.

// landingRig starts a daemon with the session, git and landing modules, the given features
// and any further module.
func landingRig(t *testing.T, features []feature.Key, more ...daemon.Module) *harness.Rig {
	t.Helper()
	root := ""
	if runtime.GOOS != "windows" {
		root = "/tmp" // short enough for a Unix socket
	}
	home, err := os.MkdirTemp(root, "la")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	l := platform.Paths(runtime.GOOS, func(string) string { return "" }, home)
	cfg, err := json.Marshal(map[string]any{"features": features})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(l.Config), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.Config, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	return harness.Start(agentTB{t, home}, harness.Options{Modules: append([]daemon.Module{
		agentModule(t, daemon.OrderTerminal), agentModule(t, daemon.OrderAgent), agentModule(t, daemon.OrderHook),
		agentModule(t, daemon.OrderGitOps), agentModule(t, daemon.OrderSession), agentModule(t, daemon.OrderLanding),
	}, more...)})
}

type landingWorld struct {
	t         *testing.T
	r         *harness.Rig
	owner     *harness.Device
	gw        *pushtest.Gateway
	repo      string
	tokenFile string
}

type landingSession struct{ id, token, dir string }

// newLandingWorld has an owner with one push registration and a project whose main checkout
// holds a.txt and shared.txt and, with check set, a project file with that check.
func newLandingWorld(t *testing.T, check string) *landingWorld {
	t.Helper()
	m := agentManifest(t)
	stubs := harness.NewStubs(t)
	stubs.Install()
	w := &landingWorld{t: t, tokenFile: filepath.Join(t.TempDir(), "token")}
	approvalStub(t, stubs.Dir, m.Detect.Command[0], w.tokenFile)

	w.gw = pushtest.New(t, clock.Real{})
	gw := w.gw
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
	w.r = landingRig(t, []feature.Key{feature.Agent, feature.Sessions, feature.Landing}, sender)
	w.owner = w.r.PairOwner(t)
	const registration = "pr_01J0000000000000000000004A"
	w.exec(`UPDATE devices SET push_reg_id = ? WHERE id = ?`, registration, w.owner.DeviceID)
	gw.Register(registration, w.r.Server.SignPublic())

	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w.repo = repo
	sessionGit(t, repo, "init", "-b", "main")
	w.write(repo, "a.txt", "one\n")
	w.write(repo, "shared.txt", "base\n")
	if check != "" {
		shell := "bash"
		if runtime.GOOS == "windows" {
			shell = "cmd"
		}
		b, err := json.Marshal(map[string]any{"shell": shell, "check": check, "check_timeout_s": 120})
		if err != nil {
			t.Fatal(err)
		}
		w.write(repo, brand.ProjectFile, string(b))
	}
	sessionGit(t, repo, "add", "-A")
	sessionGit(t, repo, "commit", "-m", "first")
	w.exec(`INSERT INTO projects (id, slug, name, path, default_branch, created_at) VALUES (?, 'p', 'P', ?, 'main', 1)`,
		sessionProject, repo)
	return w
}

func (w *landingWorld) exec(query string, args ...any) {
	w.t.Helper()
	if _, err := w.r.DB.Exec(query, args...); err != nil {
		w.t.Fatal(err)
	}
}

func (w *landingWorld) write(dir, name, content string) {
	w.t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		w.t.Fatal(err)
	}
}

func (w *landingWorld) out(dir string, args ...string) string {
	w.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	b, err := cmd.Output()
	if err != nil {
		w.t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(strings.ReplaceAll(string(b), "\r\n", "\n"))
}

// start starts a session in its own worktree and waits until it is idle.
func (w *landingWorld) start() landingSession {
	w.t.Helper()
	_ = os.Remove(w.tokenFile)
	var started sessionInfo
	sessionOK(w.t, w.owner.Client, "session.start", sessionStart(nil, "main"), &started)
	s := landingSession{id: started.Session.ID}
	for deadline := time.Now().Add(sessionWait); s.token == ""; time.Sleep(20 * time.Millisecond) {
		if b, err := os.ReadFile(w.tokenFile); err == nil {
			s.token = strings.TrimSpace(string(b))
		}
		if s.token == "" && time.Now().After(deadline) {
			w.t.Fatal("the agent did not start")
		}
	}
	w.r.Secrets.Add(w.t, "hook token", s.token)
	w.hook(s, map[string]any{"hook_event_name": "SessionStart", "source": "startup"})
	waitSession(w.t, w.owner.Client, s.id, "awaiting_input")
	if err := w.r.DB.QueryRow(`SELECT workdir FROM sessions WHERE id = ?`, s.id).Scan(&s.dir); err != nil {
		w.t.Fatal(err)
	}
	return s
}

func (w *landingWorld) hook(s landingSession, event map[string]any) {
	w.t.Helper()
	if _, err := sendHook(w.r.Layout.Hook, s.token, s.id, event); err != nil {
		w.t.Fatal(err)
	}
}

// commit writes a file in the session's worktree and commits it.
func (w *landingWorld) commit(s landingSession, name, content, message string) {
	w.t.Helper()
	w.write(s.dir, name, content)
	sessionGit(w.t, s.dir, "add", name)
	sessionGit(w.t, s.dir, "commit", "-m", message)
}

func (w *landingWorld) enqueue(s landingSession) string {
	w.t.Helper()
	var res struct {
		Landing struct {
			ID    string `json:"id"`
			State string `json:"state"`
			Mode  string `json:"mode"`
		} `json:"landing"`
	}
	sessionOK(w.t, w.owner.Client, "landing.enqueue", map[string]any{"session_id": s.id}, &res)
	if res.Landing.State != "queued" || res.Landing.Mode != "queue" {
		w.t.Fatalf("enqueued as %s in mode %s", res.Landing.State, res.Landing.Mode)
	}
	return res.Landing.ID
}

// wait waits until the landing is in state and returns its detail. It reads the database, so
// that nothing is called meanwhile.
func (w *landingWorld) wait(id, state string) landing.Detail {
	w.t.Helper()
	for deadline := time.Now().Add(sessionWait); ; time.Sleep(20 * time.Millisecond) {
		var now, raw string
		if err := w.r.DB.QueryRow(`SELECT state, detail FROM landings WHERE id = ?`, id).Scan(&now, &raw); err != nil {
			w.t.Fatal(err)
		}
		var d landing.Detail
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			w.t.Fatal(err)
		}
		if now == state {
			return d
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("the landing is %s with %q, want %s", now, d.Reason, state)
		}
	}
}

// undone waits until the rebase of a cancelled landing has been undone, which forgets the
// saved commit.
func (w *landingWorld) undone(id string) {
	w.t.Helper()
	for deadline := time.Now().Add(sessionWait); w.wait(id, "cancelled").Commit != ""; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			w.t.Fatal("the rebase was not undone")
		}
	}
}

// prompted waits for the session's user_prompt event and returns its payload.
func (w *landingWorld) prompted(s landingSession) string {
	w.t.Helper()
	for deadline := time.Now().Add(sessionWait); ; time.Sleep(20 * time.Millisecond) {
		var payload string
		err := w.r.DB.QueryRow(`SELECT payload FROM session_events WHERE session_id = ? AND kind = 'user_prompt'`, s.id).Scan(&payload)
		if err == nil {
			return payload
		}
		if !errors.Is(err, sql.ErrNoRows) || time.Now().After(deadline) {
			w.t.Fatalf("no prompt reached the session: %v", err)
		}
	}
}

// wantUntouched checks that the session's branch is at tip and its worktree is clean, with no
// rebase left.
func (w *landingWorld) wantUntouched(s landingSession, tip string) {
	w.t.Helper()
	if got := w.out(s.dir, "rev-parse", "HEAD"); got != tip {
		w.t.Errorf("the branch is at %s, want %s", got, tip)
	}
	w.out(s.dir, "symbolic-ref", "HEAD") // fails when detached
	if got := w.out(s.dir, "status", "--porcelain"); got != "" {
		w.t.Errorf("the worktree is not clean: %q", got)
	}
	dir := w.out(s.dir, "rev-parse", "--git-path", "rebase-merge")
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(s.dir, dir)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		w.t.Errorf("a rebase is left: %v", err)
	}
}

// conflicting lands a first session and leaves a second one, which changed the same line, in
// resolving with its agent asked.
func (w *landingWorld) conflicting() (second landingSession, id, tip string) {
	w.t.Helper()
	a, b := w.start(), w.start()
	w.commit(a, "shared.txt", "from-a\n", "a work")
	w.commit(b, "shared.txt", "from-b\n", "b work")
	tip = w.out(b.dir, "rev-parse", "HEAD")
	first := w.enqueue(a)
	id = w.enqueue(b)
	w.wait(first, "landed")
	w.wait(id, "resolving")
	payload := w.prompted(b)
	if !strings.Contains(payload, "shared.txt") || strings.Contains(payload, "from-a") || strings.Contains(payload, "from-b") {
		w.t.Error("the prompt does not name the file, or holds its content")
	}
	return b, id, tip
}

// resolve does what the agent is asked to do and ends its turn.
func (w *landingWorld) resolve(s landingSession) {
	w.t.Helper()
	w.write(s.dir, "shared.txt", "from-both\n")
	sessionGit(w.t, s.dir, "add", "shared.txt")
	w.hook(s, map[string]any{"hook_event_name": "Stop"})
}

func TestF19_1_twoSessionsWithDifferentFilesBothLandInOrder(t *testing.T) {
	w := newLandingWorld(t, "")
	a, b := w.start(), w.start()
	w.commit(a, "from-a.txt", "a\n", "a work")
	w.commit(b, "from-b.txt", "b\n", "b work")

	first, second := w.enqueue(a), w.enqueue(b)
	// Nothing is called from here on.
	w.wait(first, "landed")
	if d := w.wait(second, "landed"); d.Reason != "No checks configured" {
		t.Errorf("reason %q", d.Reason)
	}
	if got := w.out(w.repo, "log", "--format=%s", "main"); got != "b work\na work\nfirst" {
		t.Errorf("main holds %q", got)
	}
	if w.out(w.repo, "rev-parse", "main") != w.out(b.dir, "rev-parse", "HEAD") {
		t.Error("main is not at the second session's commit")
	}
	if w.out(w.repo, "status", "--porcelain") != "" {
		t.Error("the main checkout is not clean")
	}
}

func TestF19_2_aConflictIsResolvedApprovedAndLanded(t *testing.T) {
	w := newLandingWorld(t, "")
	b, id, _ := w.conflicting()
	w.resolve(b)
	review := w.wait(id, "awaiting_review")
	if !strings.Contains(review.Diff, "+from-both") {
		t.Error("the diff does not show the resolution")
	}

	var listed struct {
		Landings []struct {
			ID     string         `json:"id"`
			State  string         `json:"state"`
			Detail landing.Detail `json:"detail"`
		} `json:"landings"`
	}
	sessionOK(t, w.owner.Client, "landing.list", map[string]any{"project_id": sessionProject}, &listed)
	if len(listed.Landings) != 2 || listed.Landings[0].ID != id || listed.Landings[0].Detail.Diff != review.Diff {
		t.Errorf("%d landings listed, or the open one is not first with its diff", len(listed.Landings))
	}

	var approved struct {
		State string `json:"state"`
	}
	sessionOK(t, w.owner.Client, "landing.resolution.approve", map[string]any{"landing_id": id, "approve": true}, &approved)
	if approved.State != "checking" {
		t.Errorf("approve answered %s", approved.State)
	}
	if d := w.wait(id, "landed"); d.Diff != "" {
		t.Error("the diff was kept")
	}
	if got := w.out(w.repo, "show", "main:shared.txt"); got != "from-both" {
		t.Errorf("main has %q", got)
	}
	if got := w.out(w.repo, "log", "--format=%s", "main"); got != "b work\na work\nfirst" {
		t.Errorf("main holds %q", got)
	}

	// The first landed, the review called for, its notification withdrawn, the second landed.
	var sent []string
	for _, p := range waitPushes(t, w.gw, 4) {
		sent = append(sent, p.Kind+" "+p.Category)
	}
	slices.Sort(sent)
	if want := []string{"alert approval", "alert finished", "alert finished", "withdraw approval"}; !slices.Equal(sent, want) {
		t.Errorf("pushes %v, want %v", sent, want)
	}
}

func TestF19_3_failingChecksLeaveMainAndTheTailGoesToTheAgent(t *testing.T) {
	command := "echo tail-mark-93; exit 3"
	if runtime.GOOS == "windows" {
		command = "echo tail-mark-93& exit 3"
	}
	w := newLandingWorld(t, command)
	s := w.start()
	w.commit(s, "new.txt", "new\n", "work")
	before, tip := w.out(w.repo, "rev-parse", "main"), w.out(s.dir, "rev-parse", "HEAD")

	id := w.enqueue(s)
	d := w.wait(id, "checks_failed")
	if d.ExitCode == nil || *d.ExitCode != 3 || !strings.Contains(d.LogTail, "tail-mark-93") {
		t.Errorf("exit code %v, or the tail is missing", d.ExitCode)
	}
	if w.out(w.repo, "rev-parse", "main") != before {
		t.Error("the default branch moved")
	}
	w.wantUntouched(s, tip)

	// "Ask the agent to fix".
	svc, ok := daemon.Lookup[*landing.Service](w.r.Deps)
	if !ok {
		t.Fatal("no landing service")
	}
	text := svc.FixPrompt(landing.Landing{ID: id, SessionID: s.id, Detail: d})
	sessionOK(t, w.owner.Client, "session.prompt", map[string]any{"session_id": s.id, "text": text, "attachments": []string{}}, nil)
	if !strings.Contains(w.prompted(s), "tail-mark-93") {
		t.Error("the prompt does not hold the log tail")
	}
}

func TestF19_4_aDirtyMainCheckoutStopsAndContinueStashesAndLands(t *testing.T) {
	w := newLandingWorld(t, "")
	s := w.start()
	w.commit(s, "new.txt", "new\n", "work")
	w.write(w.repo, "a.txt", "mine\n")
	before := w.out(w.repo, "rev-parse", "main")

	id := w.enqueue(s)
	d := w.wait(id, "needs_attention")
	if !d.Dirty || d.Reason != "main_checkout_dirty" || w.out(w.repo, "rev-parse", "main") != before {
		t.Fatalf("stopped with dirty %v and %q", d.Dirty, d.Reason)
	}
	sessionOK(t, w.owner.Client, "landing.continue", map[string]any{"landing_id": id, "stash": true}, nil)
	w.wait(id, "landed")

	if got := w.out(w.repo, "show", "stash@{0}:a.txt"); got != "mine" {
		t.Errorf("the stash holds %q", got)
	}
	if w.out(w.repo, "rev-parse", "main") != w.out(s.dir, "rev-parse", "HEAD") || w.out(w.repo, "status", "--porcelain") != "" {
		t.Error("main did not move, or the checkout is not clean")
	}
}

func TestF19_5_aRejectedResolutionLeavesTheBranchAsBefore(t *testing.T) {
	w := newLandingWorld(t, "")
	b, id, tip := w.conflicting()
	w.resolve(b)
	w.wait(id, "awaiting_review")
	main := w.out(w.repo, "rev-parse", "main")

	sessionOK(t, w.owner.Client, "landing.resolution.approve", map[string]any{"landing_id": id, "approve": false}, nil)
	w.wait(id, "needs_attention")
	w.wantUntouched(b, tip)
	if w.out(w.repo, "rev-parse", "main") != main {
		t.Error("the default branch moved")
	}
}

func TestF19_5_anAgentThatCannotFinishLeavesTheBranchAsBefore(t *testing.T) {
	w := newLandingWorld(t, "")
	b, id, tip := w.conflicting()
	// The turn ends with the conflict markers still there.
	w.hook(b, map[string]any{"hook_event_name": "Stop"})
	w.wait(id, "needs_attention")
	w.wantUntouched(b, tip)
}

func TestF19_aCancelDuringTheRebaseLeavesTheWorktreeClean(t *testing.T) {
	w := newLandingWorld(t, "")
	b, id, tip := w.conflicting()

	var res struct {
		Landing struct {
			State string `json:"state"`
		} `json:"landing"`
	}
	sessionOK(t, w.owner.Client, "landing.cancel", map[string]any{"landing_id": id}, &res)
	if res.Landing.State != "cancelled" {
		t.Errorf("state %s", res.Landing.State)
	}
	w.undone(id)
	w.wantUntouched(b, tip)
}

func TestF19_aCancelDuringTheChecksLeavesTheWorktreeClean(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "started")
	command := "echo changed >> a.txt; echo x > '" + marker + "'; sleep 60"
	if runtime.GOOS == "windows" {
		command = `echo changed>> a.txt& echo x>"` + marker + `"& ping -n 60 127.0.0.1 >nul`
	}
	w := newLandingWorld(t, command)
	s := w.start()
	w.commit(s, "new.txt", "new\n", "work")
	tip := w.out(s.dir, "rev-parse", "HEAD")
	// Main has moved, so the rebase rewrites the branch.
	w.write(w.repo, "other.txt", "other\n")
	sessionGit(t, w.repo, "add", "other.txt")
	sessionGit(t, w.repo, "commit", "-m", "on main")
	main := w.out(w.repo, "rev-parse", "main")

	id := w.enqueue(s)
	w.wait(id, "checking")
	for deadline := time.Now().Add(sessionWait); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the check did not start")
		}
	}
	sessionOK(t, w.owner.Client, "landing.cancel", map[string]any{"landing_id": id}, nil)
	w.undone(id)
	w.wantUntouched(s, tip)
	if w.out(w.repo, "rev-parse", "main") != main {
		t.Error("the default branch moved")
	}
}

func TestF19_withTheSwitchOffEveryMethodIsUnavailableAndNoWorkerRuns(t *testing.T) {
	const (
		member     = "01J0000000000000000000000M"
		session    = "00000000-0000-4000-8000-000000000001"
		queued     = "01J0000000000000000000000Q"
		rebasing   = "01J0000000000000000000000R"
		repository = "/nowhere"
	)
	// The rows are there before the landing module starts, as an earlier run leaves them.
	seed := daemon.Module{Name: "seed", Order: daemon.OrderLanding - 1, Init: func(d *daemon.Deps) error {
		db, ok := daemon.Lookup[*sql.DB](d)
		if !ok {
			return errors.New("no database")
		}
		for _, q := range []string{
			`INSERT INTO members (id, display_name, role, created_at) VALUES ('` + member + `', 'M', 'member', 1)`,
			`INSERT INTO projects (id, slug, name, path, default_branch, created_at)
				VALUES ('` + sessionProject + `', 'p', 'P', '` + repository + `', 'main', 1)`,
			`INSERT INTO sessions (id, project_id, member_id, agent, name, state, workdir, isolated, created_at, updated_at)
				VALUES ('` + session + `', '` + sessionProject + `', '` + member + `', 'stub-agent', 's', 'ended', '', 1, 1, 1)`,
			`INSERT INTO landings (id, project_id, session_id, mode, state, position, created_at, updated_at)
				VALUES ('` + queued + `', '` + sessionProject + `', '` + session + `', 'queue', 'queued', 1, 1, 1)`,
			`INSERT INTO landings (id, project_id, session_id, mode, state, created_at, updated_at)
				VALUES ('` + rebasing + `', '` + sessionProject + `', '` + session + `', 'queue', 'rebasing', 1, 1)`,
		} {
			if _, err := db.Exec(q); err != nil {
				return err
			}
		}
		return nil
	}}
	r := landingRig(t, []feature.Key{feature.Agent, feature.Sessions}, seed)
	c := r.PairOwner(t).Client

	one := map[string]any{"landing_id": queued}
	for method, params := range map[string]map[string]any{
		"landing.enqueue":            {"session_id": session},
		"landing.list":               {"project_id": sessionProject},
		"landing.cancel":             one,
		"landing.retry":              one,
		"landing.resolution.approve": {"landing_id": queued, "approve": true},
		"landing.continue":           {"landing_id": queued, "stash": true},
	} {
		sessionRefused(t, c, method, params, "unavailable")
	}
	time.Sleep(time.Second)
	for id, want := range map[string]string{queued: "queued", rebasing: "rebasing"} {
		var state string
		if err := r.DB.QueryRow(`SELECT state FROM landings WHERE id = ?`, id).Scan(&state); err != nil || state != want {
			t.Errorf("state %q (%v), want %q", state, err, want)
		}
	}
}
