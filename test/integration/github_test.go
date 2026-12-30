//go:build integration

package integration_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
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

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/fs"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/rpc"
	sessionpkg "github.com/shipafk/shipafk/internal/session"
	"github.com/shipafk/shipafk/test/harness"
)

// F-20 end to end: the real daemon with real git, a bare repository on disk as the remote and
// a stub of the GitHub command line on PATH, which also plays GitHub's side.

// A copy of the test binary named gh is the stub.
func init() {
	if strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") == "gh" {
		os.Exit(pullStubGh(filepath.Dir(os.Args[0]), os.Args[1:]))
	}
}

// pullHub is what the stub knows of GitHub: its one pull request.
type pullHub struct {
	Origin string // the bare repository
	State  string // "" until the pull request is created
	Head   string
	Base   string
	Title  string
	Body   string
}

type pullHubCall struct {
	Args  []string
	Stdin string
}

const pullHubNumber = 12

var pullHubQuery = regexp.MustCompile(`pullRequest\(number:([0-9]+)\)`)

func readHub(dir string) (pullHub, error) {
	var h pullHub
	b, err := os.ReadFile(filepath.Join(dir, "hub.json"))
	if err != nil {
		return h, err
	}
	return h, json.Unmarshal(b, &h)
}

// writeHub replaces the file whole, so that no reader sees half of it.
func writeHub(dir string, h pullHub) error {
	b, err := json.Marshal(h)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, "hub.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	// Windows refuses to replace a file that someone has open, for that moment.
	for range 100 {
		if err = os.Rename(tmp, filepath.Join(dir, "hub.json")); err == nil {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return err
}

// merge does what GitHub does to the repository when a pull request is merged.
func (h pullHub) merge() error {
	cmd := exec.Command("git", "--git-dir="+h.Origin, "update-ref", "refs/heads/"+h.Base, "refs/heads/"+h.Head)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	return cmd.Run()
}

func pullStubGh(dir string, args []string) int {
	in, err := io.ReadAll(os.Stdin)
	if err != nil || len(args) < 2 {
		return 90
	}
	line, err := json.Marshal(pullHubCall{Args: args, Stdin: string(in)})
	if err != nil {
		return 91
	}
	f, err := os.OpenFile(filepath.Join(dir, "gh-calls"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return 92
	}
	_, err = f.Write(append(line, '\n'))
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return 93
	}
	h, err := readHub(dir)
	if err != nil {
		return 94
	}
	flag := func(name string) string {
		if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
			return args[i+1]
		}
		return ""
	}
	say := func(v any) int {
		if json.NewEncoder(os.Stdout).Encode(v) != nil {
			return 95
		}
		return 0
	}
	switch args[0] + " " + args[1] {
	case "repo view":
		return say(map[string]any{"isFork": false})
	case "pr list":
		found := []any{}
		if h.State == "OPEN" && flag("--head") == h.Head {
			found = append(found, map[string]any{"number": pullHubNumber, "isCrossRepository": false})
		}
		return say(found)
	case "pr create":
		h.State, h.Head, h.Base, h.Title, h.Body = "OPEN", flag("--head"), flag("--base"), flag("--title"), string(in)
		if writeHub(dir, h) != nil {
			return 96
		}
		_, _ = io.WriteString(os.Stdout, "https://github.com/octo/widget/pull/"+strconv.Itoa(pullHubNumber)+"\n")
		return 0
	case "pr view":
		return say(map[string]any{
			"number": pullHubNumber, "title": h.Title, "state": h.State, "headRefName": h.Head, "baseRefName": h.Base,
			"author": map[string]any{"login": "octo"}, "url": "https://github.com/octo/widget/pull/12", "body": h.Body,
			"headRefOid": "0123456789", "statusCheckRollup": []any{}, "reviews": []any{}, "comments": []any{},
			"mergeCommit": nil,
		})
	case "pr merge":
		if h.merge() != nil {
			return 97
		}
		h.State = "MERGED"
		if writeHub(dir, h) != nil {
			return 96
		}
		return 0
	case "api graphql":
		repository := map[string]any{}
		for _, m := range pullHubQuery.FindAllStringSubmatch(args[len(args)-1], -1) {
			repository["p"+m[1]] = map[string]any{"number": pullHubNumber, "state": h.State}
		}
		return say(map[string]any{"data": map[string]any{"repository": repository}})
	case "api repos/{owner}/{repo}":
		return say(map[string]any{"allow_merge_commit": true, "allow_squash_merge": true, "allow_rebase_merge": true})
	}
	return 98
}

// fileGitOps is the gitops module with one difference: its git may use a repository on disk
// as the remote, which the daemon's own never does.
func fileGitOps() daemon.Module {
	return daemon.Module{Name: "gitops-file", Order: daemon.OrderGitOps, Init: func(d *daemon.Deps) error {
		db, ok1 := daemon.Lookup[*sql.DB](d)
		notifier, ok2 := daemon.Lookup[rpc.Notifier](d)
		if !ok1 || !ok2 {
			return errors.New("the core module does not provide its services")
		}
		clk := clock.Real{}
		ids := id.NewGenerator(clk.Now)
		ctx, stop := context.WithCancel(context.Background())
		jobs := job.New(ctx, job.Config{Notifier: notifier, IDs: ids, Logger: d.Log})
		d.OnStop(func() error { stop(); jobs.Wait(); return nil })
		cfg := gitops.Config{
			DB: db, Clock: clk, IDs: ids, Jobs: jobs, Logger: d.Log, Notifier: notifier,
			Git: git.Options{Logger: d.Log, AllowFileProtocol: true, Config: []git.ConfigPair{
				{Key: "core.fsmonitor", Value: "false"},
				{Key: "core.hooksPath", Value: os.DevNull},
			}},
			Project: func(ctx context.Context, projectID string) (string, error) {
				var dir string
				err := db.QueryRowContext(ctx, `SELECT path FROM projects WHERE id = ?`, projectID).Scan(&dir)
				return dir, err
			},
			Env: func(context.Context, string) (map[string]string, error) { return nil, nil },
		}
		// Only a daemon with the fs module has a trash for git.discard.
		if wr, ok := daemon.Lookup[*fs.Writer](d); ok {
			cfg.Trash = wr.Trash
		}
		cfg.Changes = func(ctx context.Context, projectID, root string, since *int64) (string, string, string, error) {
			sessions, ok := daemon.Lookup[*sessionpkg.Service](d)
			if !ok {
				return "", "", "", errors.New("there is no session service")
			}
			return sessions.Changes(ctx, projectID, root, since)
		}
		svc, err := gitops.New(cfg)
		if err != nil {
			return err
		}
		return daemon.Provide(d, svc)
	}}
}

type pullWorld struct {
	*landingWorld
	origin, ghDir string
}

// newPullWorld has an owner and a project that lands by pull request. Its main checkout has a
// bare repository as origin, while the server's record of it names a repository on GitHub.
func newPullWorld(t *testing.T, connected bool, features ...feature.Key) *pullWorld {
	t.Helper()
	m := agentManifest(t)
	stubs := harness.NewStubs(t)
	stubs.Install()
	w := &pullWorld{landingWorld: &landingWorld{t: t, tokenFile: filepath.Join(t.TempDir(), "token")}, ghDir: stubs.Dir}
	approvalStub(t, stubs.Dir, m.Detect.Command[0], w.tokenFile)
	installPullStub(t, stubs.Dir)
	// A copy of a test binary built with the race detector would wait a second at each exit.
	t.Setenv("GORACE", "atexit_sleep_ms=0")

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w.repo, w.origin = filepath.Join(base, "repo"), filepath.Join(base, "origin.git")
	if err := os.Mkdir(w.repo, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeHub(w.ghDir, pullHub{Origin: w.origin}); err != nil {
		t.Fatal(err)
	}
	sessionGit(t, base, "init", "--bare", "-b", "main", w.origin)
	sessionGit(t, w.repo, "init", "-b", "main")
	w.write(w.repo, "a.txt", "one\n")
	sessionGit(t, w.repo, "add", "-A")
	sessionGit(t, w.repo, "commit", "-m", "first")
	sessionGit(t, w.repo, "remote", "add", "origin", w.origin)
	sessionGit(t, w.repo, "push", "-u", "origin", "main")

	root := ""
	if runtime.GOOS != "windows" {
		root = "/tmp" // short enough for a Unix socket
	}
	home, err := os.MkdirTemp(root, "gh")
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
	w.r = harness.Start(agentTB{t, home}, harness.Options{Modules: []daemon.Module{
		agentModule(t, daemon.OrderTerminal), agentModule(t, daemon.OrderIntegration), agentModule(t, daemon.OrderAgent),
		agentModule(t, daemon.OrderHook), fileGitOps(), agentModule(t, daemon.OrderSession),
		agentModule(t, daemon.OrderLanding), agentModule(t, daemon.OrderGitHub),
	}})
	w.owner = w.r.PairOwner(t)
	w.exec(`INSERT INTO projects (id, slug, name, path, default_branch, remote_url, landing, created_at)
		VALUES (?, 'p', 'P', ?, 'main', 'https://github.com/octo/widget.git', 'pr', 1)`, sessionProject, w.repo)
	if connected {
		w.exec(`INSERT INTO integration_state (integration_id, scope, scope_id, status, checked_at)
			VALUES ('github', 'member', ?, 'connected', 1)`, w.owner.MemberID)
	}
	return w
}

func installPullStub(t *testing.T, dir string) {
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
	name := "gh"
	if runtime.GOOS == "windows" {
		name = "gh.exe"
	}
	dst, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_WRONLY, 0o700)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(dst, src)
	if err := errors.Join(err, dst.Close()); err != nil {
		t.Fatal(err)
	}
}

// ghCalls returns the calls of one kind, such as "pr create".
func (w *pullWorld) ghCalls(kind string) []pullHubCall {
	w.t.Helper()
	b, err := os.ReadFile(filepath.Join(w.ghDir, "gh-calls"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		w.t.Fatal(err)
	}
	var out []pullHubCall
	lines := strings.Split(string(b), "\n")
	for _, line := range lines[:len(lines)-1] { // the last is empty, or still being written
		var c pullHubCall
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			w.t.Fatal(err)
		}
		if kind == "" || c.Args[0]+" "+c.Args[1] == kind {
			out = append(out, c)
		}
	}
	return out
}

// looked waits until the watcher has asked GitHub about the open entries.
func (w *pullWorld) looked() {
	w.t.Helper()
	for deadline := time.Now().Add(sessionWait); len(w.ghCalls("api graphql")) == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			w.t.Fatal("the watcher did not look")
		}
	}
}

// landedWithin waits at most limit for the entry to be landed.
func (w *pullWorld) landedWithin(id string, limit time.Duration) {
	w.t.Helper()
	for deadline := time.Now().Add(limit); ; time.Sleep(50 * time.Millisecond) {
		var state string
		if err := w.r.DB.QueryRow(`SELECT state FROM landings WHERE id = ?`, id).Scan(&state); err != nil {
			w.t.Fatal(err)
		}
		if state == "landed" {
			return
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("the landing is %s after %v, want landed", state, limit)
		}
	}
}

// updated waits for the landing.updated that says id is in state.
func (w *pullWorld) updated(id, state string) {
	w.t.Helper()
	timeout := time.After(sessionWait)
	for {
		select {
		case n, ok := <-w.owner.Client.Notifications():
			if !ok {
				w.t.Fatal("the connection ended")
			}
			var p struct {
				LandingID string `json:"landing_id"`
				State     string `json:"state"`
			}
			if n.Method == "landing.updated" && json.Unmarshal(n.Params, &p) == nil && p.LandingID == id && p.State == state {
				return
			}
		case <-timeout:
			w.t.Fatalf("no landing.updated with state %s", state)
		}
	}
}

type pullLanding struct {
	Landing struct {
		ID       string `json:"id"`
		State    string `json:"state"`
		Mode     string `json:"mode"`
		PRNumber *int   `json:"pr_number"`
	} `json:"landing"`
}

func (w *pullWorld) enqueuePull(s landingSession) string {
	w.t.Helper()
	var res pullLanding
	sessionOK(w.t, w.owner.Client, "landing.enqueue", map[string]any{"session_id": s.id}, &res)
	if res.Landing.Mode != "pr" {
		w.t.Fatalf("enqueued in mode %s", res.Landing.Mode)
	}
	return res.Landing.ID
}

var pullFeatures = []feature.Key{feature.Agent, feature.Sessions, feature.Landing, feature.GitHub}

func TestF20_1_F20_2_landOpensAPullRequestAndAMergeOnGitHubLandsIt(t *testing.T) {
	w := newPullWorld(t, true, pullFeatures...)
	s := w.start()
	w.commit(s, "new.txt", "new\n", "Add a limit")
	branch := w.out(s.dir, "symbolic-ref", "--short", "HEAD")
	tip := w.out(s.dir, "rev-parse", "HEAD")

	// F20.1
	id := w.enqueuePull(s)
	w.updated(id, "pr_open")
	var number int
	if err := w.r.DB.QueryRow(`SELECT pr_number FROM landings WHERE id = ?`, id).Scan(&number); err != nil {
		t.Fatal(err)
	}
	if number != pullHubNumber {
		t.Errorf("the number is %d", number)
	}
	if got := w.out(w.origin, "rev-parse", "refs/heads/"+branch); got != tip {
		t.Errorf("the remote has %s, want %s", got, tip)
	}
	hub, err := readHub(w.ghDir)
	if err != nil {
		t.Fatal(err)
	}
	if hub.Head != branch || hub.Base != "main" || hub.Title != "Add a limit" {
		t.Errorf("opened from %q into %q as %q", hub.Head, hub.Base, hub.Title)
	}

	// F20.2, the merge being made on GitHub's site. The first look is over, so this one is
	// found by a later one.
	w.looked()
	if err := hub.merge(); err != nil {
		t.Fatal(err)
	}
	hub.State = "MERGED"
	if err := writeHub(w.ghDir, hub); err != nil {
		t.Fatal(err)
	}
	w.landedWithin(id, 60*time.Second)
	w.updated(id, "landed")
	if w.out(w.repo, "rev-parse", "main") != tip || w.out(w.repo, "status", "--porcelain") != "" {
		t.Error("the main checkout was not fast-forwarded")
	}
}

func TestF20_createUpdateBranchAndMergeThroughRPC(t *testing.T) {
	w := newPullWorld(t, true, pullFeatures...)
	s := w.start()
	w.commit(s, "new.txt", "new\n", "work")
	branch := w.out(s.dir, "symbolic-ref", "--short", "HEAD")

	const title, body = `A "quoted" title`, "- one\n- two"
	var created pullLanding
	sessionOK(t, w.owner.Client, "github.pr.create",
		map[string]any{"session_id": s.id, "title": title, "body": body}, &created)
	id := created.Landing.ID
	w.updated(id, "pr_open")
	hub, err := readHub(w.ghDir)
	if err != nil {
		t.Fatal(err)
	}
	if hub.Title != title || hub.Body != body {
		t.Error("the edited text did not arrive unchanged")
	}

	// The base moves while the pull request waits.
	w.write(w.repo, "other.txt", "other\n")
	sessionGit(t, w.repo, "add", "other.txt")
	sessionGit(t, w.repo, "commit", "-m", "on main")
	sessionGit(t, w.repo, "push", "origin", "main")
	var updated pullLanding
	sessionOK(t, w.owner.Client, "github.pr.update_branch",
		map[string]any{"project_id": sessionProject, "number": pullHubNumber}, &updated)
	if updated.Landing.ID != id || updated.Landing.State != "pr_open" ||
		updated.Landing.PRNumber == nil || *updated.Landing.PRNumber != pullHubNumber {
		t.Errorf("update_branch answered %+v", updated.Landing)
	}
	tip := w.out(s.dir, "rev-parse", "HEAD")
	if w.out(w.origin, "rev-parse", "refs/heads/"+branch) != tip {
		t.Error("the rebased branch is not on the remote")
	}
	w.out(s.dir, "merge-base", "--is-ancestor", "main", "HEAD") // fails when not rebased

	// A merge made here does not wait for the next look, which is 30 seconds after this one.
	w.looked()
	var got struct {
		PullRequest struct {
			Number int `json:"number"`
		} `json:"pull_request"`
	}
	sessionOK(t, w.owner.Client, "github.pr.get",
		map[string]any{"project_id": sessionProject, "number": pullHubNumber}, &got)
	sessionOK(t, w.owner.Client, "github.pr.merge",
		map[string]any{"project_id": sessionProject, "number": pullHubNumber, "method": "merge"}, nil)
	w.landedWithin(id, 15*time.Second)
	w.updated(id, "landed")
	if w.out(w.repo, "rev-parse", "main") != tip {
		t.Error("the main checkout was not fast-forwarded")
	}
}

func TestF20_4_notConnectedExplainsAndPushesNothing(t *testing.T) {
	w := newPullWorld(t, false, pullFeatures...)
	s := w.start()
	w.commit(s, "new.txt", "new\n", "work")

	sessionRefused(t, w.owner.Client, "github.pr.create",
		map[string]any{"session_id": s.id, "title": "a", "body": ""}, "integration_missing")
	sessionRefused(t, w.owner.Client, "github.pr.list",
		map[string]any{"project_id": sessionProject}, "integration_missing")

	// "Land"
	id := w.enqueuePull(s)
	if d := w.wait(id, "needs_attention"); !strings.Contains(d.Reason, "GitHub is not connected") {
		t.Errorf("reason %q", d.Reason)
	}
	if got := w.out(w.origin, "for-each-ref", "--format=%(refname)", "refs/heads"); got != "refs/heads/main" {
		t.Errorf("the remote has %q", got)
	}
	if n := len(w.ghCalls("")); n != 0 {
		t.Errorf("gh was started %d times", n)
	}
}

func TestF20_withTheSwitchOffPullRequestsAreUnavailableAndTheQueueStillLands(t *testing.T) {
	w := newPullWorld(t, true, feature.Agent, feature.Sessions, feature.Landing)
	s := w.start()
	w.commit(s, "new.txt", "new\n", "work")
	tip := w.out(s.dir, "rev-parse", "HEAD")

	one := map[string]any{"project_id": sessionProject, "number": pullHubNumber}
	run := map[string]any{"project_id": sessionProject, "run_id": 1}
	for method, params := range map[string]map[string]any{
		"github.pr.list":          {"project_id": sessionProject},
		"github.pr.get":           one,
		"github.pr.create":        {"session_id": s.id, "title": "a", "body": ""},
		"github.pr.review":        {"project_id": sessionProject, "number": pullHubNumber, "event": "approve", "body": nil},
		"github.pr.merge":         {"project_id": sessionProject, "number": pullHubNumber, "method": "merge"},
		"github.pr.update_branch": one,
		"github.runs.list":        {"project_id": sessionProject, "branch": nil},
		"github.runs.get":         run,
		"github.runs.rerun":       run,
		"landing.enqueue":         {"session_id": s.id},
	} {
		sessionRefused(t, w.owner.Client, method, params, "unavailable")
	}
	if n := len(w.ghCalls("")); n != 0 {
		t.Errorf("gh was started %d times", n)
	}

	// A project that lands through the queue is not touched by the switch. It has no remote
	// here, because this test is not about pushing.
	sessionGit(t, w.repo, "remote", "remove", "origin")
	w.exec(`UPDATE projects SET landing = 'queue' WHERE id = ?`, sessionProject)
	w.wait(w.enqueue(s), "landed")
	if w.out(w.repo, "rev-parse", "main") != tip {
		t.Error("main did not move")
	}
}
