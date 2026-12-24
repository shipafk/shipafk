package github

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/landing"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
	"github.com/shipafk/shipafk/internal/store"
)

// A copy of the test binary named git records each call and then runs the real git.
func init() {
	if strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") == "git" {
		os.Exit(updRecordingGit(filepath.Dir(os.Args[0]), os.Args[1:]))
	}
}

// updRecordingGit runs someone else's push just before our own when the file "race" names
// the clone to push from.
func updRecordingGit(dir string, args []string) int {
	realGit, err := os.ReadFile(filepath.Join(dir, "real"))
	if err != nil {
		return 125
	}
	line, err := json.Marshal(args)
	if err != nil {
		return 125
	}
	calls, err := os.OpenFile(filepath.Join(dir, "calls"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return 125
	}
	_, err = calls.Write(append(line, '\n'))
	if closeErr := calls.Close(); err != nil || closeErr != nil {
		return 125
	}
	if len(args) > 0 && args[0] == "push" {
		if other, err := os.ReadFile(filepath.Join(dir, "race")); err == nil {
			theirs := exec.Command(string(realGit), "push", "-q", "origin", "HEAD:refs/heads/"+updBranch)
			theirs.Dir = string(other)
			if theirs.Run() != nil {
				return 125
			}
		}
	}
	cmd := exec.Command(string(realGit), args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	var exit *exec.ExitError
	if err := cmd.Run(); errors.As(err, &exit) {
		return exit.ExitCode()
	} else if err != nil {
		return 125
	}
	return 0
}

const (
	updBranch  = brand.BranchPrefix + "work-0a1b"
	updProject = "01J0000000000000000000000C"
	updEntry   = "01J0000000000000000000000D"
	updSession = "550e8400-e29b-41d4-a716-446655440000"
	updFile    = "greeting.txt"
)

// updSessions is one session whose agent resolves the conflict in updFile.
type updSessions struct {
	v      session.Session
	events []func(context.Context, session.Session, int64, agent.Event)
	solve  func()
}

func (f *updSessions) Get(context.Context, string) (session.Session, error) { return f.v, nil }

func (f *updSessions) Prompt(ctx context.Context, _, _, _ string) (int64, error) {
	f.solve()
	for _, fn := range f.events {
		fn(ctx, f.v, 2, agent.Event{Kind: "turn_finished"})
	}
	return 1, nil
}

func (f *updSessions) Resume(context.Context, string) (session.State, error) {
	return f.v.State, nil
}

func (f *updSessions) OnState(func(context.Context, session.State, session.Session)) {}

func (f *updSessions) OnEvent(fn func(context.Context, session.Session, int64, agent.Event)) {
	f.events = append(f.events, fn)
}

// updCaller is the member who answers the review.
type updCaller struct{}

func (updCaller) Pairing() bool                { return false }
func (updCaller) Role() rpc.Role               { return rpc.RoleMember }
func (updCaller) Revoked() bool                { return false }
func (updCaller) MemberID() string             { return memberA }
func (updCaller) DeviceID() string             { return "d" }
func (updCaller) HasProjectAccess(string) bool { return true }

// updRig is a main checkout with its bare remote, a session's worktree whose branch is pushed
// and has an open pull request, and a second clone that stands for another person.
type updRig struct {
	t                      *testing.T
	s                      *Service
	db                     *sql.DB
	router                 *rpc.Router
	realGit, bin           string
	bare, repo, wt, other  string
	original, originalMain string // the branch and the local main before an update
}

func newUpdRig(t *testing.T) *updRig {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := &updRig{t: t, realGit: realGit, bin: filepath.Join(base, "bin"), bare: filepath.Join(base, "bare"),
		repo: filepath.Join(base, "repo"), wt: filepath.Join(base, "wt"), other: filepath.Join(base, "other")}
	for _, d := range []string{r.bin, r.bare, r.repo, r.other} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	r.git(r.bare, "init", "-q", "--bare", "-b", "main")
	r.git(r.repo, "init", "-q", "-b", "main")
	r.git(r.repo, "remote", "add", "origin", r.bare)
	r.commit(r.repo, updFile, "BASE\n")
	r.git(r.repo, "push", "-q", "-u", "origin", "main")
	r.git(r.repo, "worktree", "add", "-q", "-b", updBranch, r.wt)
	r.commit(r.wt, updFile, "BRANCH\n")
	r.git(r.wt, "push", "-q", "origin", updBranch)
	r.git(r.other, "clone", "-q", r.bare, ".")
	r.original, r.originalMain = r.git(r.wt, "rev-parse", "HEAD"), r.git(r.repo, "rev-parse", "main")

	r.installGit()

	db, err := store.Open(filepath.Join(base, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	r.db = db
	r.exec(`INSERT INTO meta(key, value) VALUES ('server_id', 'srv') ON CONFLICT(key) DO NOTHING`)
	r.exec(`INSERT INTO members(id, display_name, role, git_name, git_email, created_at)
		VALUES (?, 'Ravi', 'member', 'Ravi', 'ravi@example.com', 1)`, memberA)
	r.exec(`INSERT INTO projects(id, slug, name, path, default_branch, remote_url, landing, created_at)
		VALUES (?, 'p', 'p', ?, 'main', ?, 'pr', 1)`, updProject, r.repo, testRemote)
	r.exec(`INSERT INTO sessions(id, project_id, member_id, agent, name, state, workdir, isolated, branch, base_branch,
		created_at, updated_at) VALUES (?, ?, ?, 'a', 's', 'awaiting_input', ?, 1, ?, 'main', 1, 1)`,
		updSession, updProject, memberA, r.wt, updBranch)
	r.exec(`INSERT INTO landings(id, project_id, session_id, mode, state, pr_number, created_at, updated_at)
		VALUES (?, ?, ?, 'pr', 'pr_open', 7, 1, 1)`, updEntry, updProject, updSession)

	sessions := &updSessions{
		v: session.Session{ID: updSession, ProjectID: updProject, MemberID: memberA, Workdir: r.wt,
			Branch: updBranch, BaseBranch: "main", Isolated: true, State: session.StateAwaitingInput},
		solve: func() {
			r.write(r.wt, updFile, "RESOLVED\n")
			r.git(r.wt, "add", updFile)
		},
	}
	quiet := slog.New(slog.DiscardHandler)
	clk := clock.NewFake(time.Unix(1_800_000_000, 0))
	ids := id.NewGenerator(clk.Now)
	ctx, stop := context.WithCancel(context.Background())
	jobs := job.New(ctx, job.Config{Notifier: runsNotifier{}, IDs: ids})
	t.Cleanup(func() { stop(); jobs.Wait() })
	repos, err := gitops.New(gitops.Config{
		DB: db, Clock: clk, IDs: ids, Jobs: jobs, Notifier: runsNotifier{},
		Git:     git.Options{AllowFileProtocol: true},
		Project: func(context.Context, string) (string, error) { return r.repo, nil },
		Env:     func(context.Context, string) (map[string]string, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	queue, err := landing.New(landing.Config{
		DB: db, Clock: clk, IDs: ids, Logger: quiet, Notifier: runsNotifier{},
		Features: feature.New([]string{string(feature.Landing)}, quiet),
		Sessions: sessions, Git: repos, DataDir: filepath.Join(base, "data"),
	})
	if err != nil {
		t.Fatal(err)
	}
	r.s, err = New(Config{
		DB: db, Git: repos, Landing: queue, Sessions: sessions, Clock: clk, Notifier: runsNotifier{},
		Projects: func(context.Context, string) (Project, error) { return Project{}, nil },
		Env: func(_ context.Context, memberID string) (map[string]string, error) {
			return map[string]string{"GH_CONFIG_DIR": filepath.Join(base, memberID, "gh")}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	queue.RegisterMode(ModeName, r.s.Mode())
	r.router = rpc.NewRouter(quiet)
	r.router.SetResolver("project_id", func(_ context.Context, id string) (rpc.Target, error) {
		return rpc.Target{ProjectID: id}, nil
	})
	r.router.SetResolver("session_id", func(_ context.Context, id string) (rpc.Target, error) {
		return rpc.Target{ProjectID: updProject, SessionID: id}, nil
	})
	queue.Register(r.router)
	if err := queue.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = queue.Close() })
	return r
}

// installGit puts the recording git first on PATH.
func (r *updRig) installGit() {
	r.t.Helper()
	exe, err := os.Executable()
	if err != nil {
		r.t.Fatal(err)
	}
	src, err := os.Open(exe)
	if err != nil {
		r.t.Fatal(err)
	}
	defer src.Close()
	name := "git"
	if runtime.GOOS == "windows" {
		name = "git.exe"
	}
	dst, err := os.OpenFile(filepath.Join(r.bin, name), os.O_CREATE|os.O_WRONLY, 0o700)
	if err != nil {
		r.t.Fatal(err)
	}
	_, err = io.Copy(dst, src)
	if err := errors.Join(err, dst.Close()); err != nil {
		r.t.Fatal(err)
	}
	r.write(r.bin, "real", r.realGit)
	r.t.Setenv("PATH", r.bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	r.t.Setenv("GORACE", "atexit_sleep_ms=0")
}

// git runs the real git as the test's own setup. It is also used off the test's goroutine.
func (r *updRig) git(dir string, args ...string) string {
	r.t.Helper()
	cmd := exec.Command(r.realGit, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Seed", "GIT_AUTHOR_EMAIL=seed@example.com",
		"GIT_COMMITTER_NAME=Seed", "GIT_COMMITTER_EMAIL=seed@example.com")
	out, err := cmd.Output()
	if err != nil {
		r.t.Errorf("git %s: %v", args[0], err)
	}
	return strings.TrimSpace(string(out))
}

func (r *updRig) write(dir, name, content string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		r.t.Error(err)
	}
}

func (r *updRig) commit(dir, name, content string) {
	r.t.Helper()
	r.write(dir, name, content)
	r.git(dir, "add", name)
	r.git(dir, "commit", "-q", "-m", "change "+name)
}

// advanceMain moves the remote's main, and returns its new commit.
func (r *updRig) advanceMain(name, content string) string {
	r.t.Helper()
	r.commit(r.other, name, content)
	r.git(r.other, "push", "-q", "origin", "main")
	return r.git(r.other, "rev-parse", "HEAD")
}

// theirCommit is a commit of another person on the session's branch, not pushed yet.
func (r *updRig) theirCommit() string {
	r.t.Helper()
	r.git(r.other, "fetch", "-q", "origin")
	r.git(r.other, "checkout", "-q", "-b", "theirs", "origin/"+updBranch)
	r.commit(r.other, "theirs.txt", "theirs\n")
	return r.git(r.other, "rev-parse", "HEAD")
}

func (r *updRig) exec(query string, args ...any) {
	r.t.Helper()
	if _, err := r.db.Exec(query, args...); err != nil {
		r.t.Fatal(err)
	}
}

// row is the entry as stored.
func (r *updRig) row() (state, reason string, number int) {
	r.t.Helper()
	if err := r.db.QueryRow(`SELECT state, COALESCE(json_extract(detail, '$.reason'), ''), pr_number
		FROM landings WHERE id = ?`, updEntry).Scan(&state, &reason, &number); err != nil {
		r.t.Fatal(err)
	}
	return state, reason, number
}

func (r *updRig) waitState(want string) {
	r.t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		state, _, _ := r.row()
		if state == want {
			return
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("the entry is %s, want %s", state, want)
		}
	}
}

// commands returns the calls of the git subcommand sub that the server made.
func (r *updRig) commands(sub string) [][]string {
	r.t.Helper()
	b, err := os.ReadFile(filepath.Join(r.bin, "calls"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		r.t.Fatal(err)
	}
	var out [][]string
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var args []string
		if err := json.Unmarshal([]byte(line), &args); err != nil {
			r.t.Fatal(err)
		}
		if len(args) > 0 && args[0] == sub {
			out = append(out, args)
		}
	}
	return out
}

func (r *updRig) update() (landing.Landing, error) {
	return r.s.UpdateBranch(context.Background(), memberA, updProject, 7)
}

func (r *updRig) answer(approve bool) {
	r.t.Helper()
	msg, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "landing.resolution.approve",
		"params": map[string]any{"landing_id": updEntry, "approve": approve}})
	if err != nil {
		r.t.Fatal(err)
	}
	var a struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(r.router.Serve(context.Background(), updCaller{}, msg), &a); err != nil {
		r.t.Fatal(err)
	}
	if a.Error != nil {
		r.t.Fatalf("landing.resolution.approve: %s", a.Error.Message)
	}
}

// wantPush checks that there was one push, with the lease on the commit want and no other
// way of forcing.
func (r *updRig) wantPush(want string) {
	r.t.Helper()
	pushes := r.commands("push")
	if len(pushes) != 1 {
		r.t.Fatalf("%d pushes, want 1", len(pushes))
	}
	lease := "--force-with-lease=refs/heads/" + updBranch + ":" + want
	if !slices.Contains(pushes[0], lease) {
		r.t.Errorf("push %v has no %q", pushes[0], lease)
	}
	for _, a := range pushes[0] {
		if a == "-f" || a == "--mirror" || strings.HasPrefix(a, "+") || a != lease && strings.HasPrefix(a, "--force") {
			r.t.Errorf("git push got the force option %q", a)
		}
	}
}

// wantUntouched checks that the local branch is as before and the worktree is clean.
func (r *updRig) wantUntouched() {
	r.t.Helper()
	if got := r.git(r.wt, "rev-parse", "refs/heads/"+updBranch); got != r.original {
		r.t.Errorf("the local branch is at %s, want %s", got, r.original)
	}
	if got := r.git(r.wt, "symbolic-ref", "HEAD"); got != "refs/heads/"+updBranch {
		r.t.Errorf("HEAD is %s", got)
	}
	if r.git(r.wt, "status", "--porcelain") != "" {
		r.t.Error("the worktree is not clean")
	}
}

func (r *updRig) remoteBranch() string {
	r.t.Helper()
	return r.git(r.bare, "rev-parse", "refs/heads/"+updBranch)
}

func TestF20_UpdateBranchPushesWithTheExactLease(t *testing.T) {
	r := newUpdRig(t)
	newest := r.advanceMain("main.txt", "newer\n")

	got, err := r.update()
	if err != nil {
		t.Fatal(err)
	}
	if got.State != landing.StatePROpen || got.PRNumber != 7 {
		t.Errorf("%s with number %d", got.State, got.PRNumber)
	}
	r.wantPush(r.original)
	local := r.git(r.wt, "rev-parse", "HEAD")
	if local == r.original || r.remoteBranch() != local {
		t.Errorf("the remote has %s, the branch %s", r.remoteBranch(), local)
	}
	if parent := r.git(r.wt, "rev-parse", "HEAD^"); parent != newest {
		t.Errorf("rebased onto %s, want %s", parent, newest)
	}
	if main := r.git(r.repo, "rev-parse", "main"); main != r.originalMain {
		t.Error("the local default branch moved")
	}
}

func TestF20_UpdateBranchDoesNotOverwriteAPushInBetween(t *testing.T) {
	r := newUpdRig(t)
	r.advanceMain("main.txt", "newer\n")
	theirs := r.theirCommit()
	r.write(r.bin, "race", r.other)

	_, err := r.update()
	if e := wantCode(t, err, "conflict"); e.Message != "Someone pushed to this branch." {
		t.Errorf("message %q", e.Message)
	}
	r.wantPush(r.original)
	if got := r.remoteBranch(); got != theirs {
		t.Errorf("the remote has %s, want their %s", got, theirs)
	}
	r.wantUntouched()
	if state, reason, number := r.row(); state != landing.StatePROpen || reason != "Someone pushed to this branch." || number != 7 {
		t.Errorf("%s, %q, %d", state, reason, number)
	}
}

func TestF20_UpdateBranchRefusesAPushBeforeTheFetch(t *testing.T) {
	r := newUpdRig(t)
	r.advanceMain("main.txt", "newer\n")
	theirs := r.theirCommit()
	r.git(r.other, "push", "-q", "origin", "HEAD:refs/heads/"+updBranch)

	_, err := r.update()
	if e := wantCode(t, err, "conflict"); e.Message != "Someone pushed to this branch." {
		t.Errorf("message %q", e.Message)
	}
	if n := len(r.commands("push")); n != 0 {
		t.Errorf("%d pushes", n)
	}
	if got := r.remoteBranch(); got != theirs {
		t.Errorf("the remote has %s, want their %s", got, theirs)
	}
	r.wantUntouched()
}

func TestF20_UpdateBranchConflictIsReviewed(t *testing.T) {
	for _, approve := range []bool{false, true} {
		name := "rejected"
		if approve {
			name = "approved"
		}
		t.Run(name, func(t *testing.T) {
			r := newUpdRig(t)
			r.advanceMain(updFile, "MAIN\n")

			got, err := r.update()
			if err != nil {
				t.Fatal(err)
			}
			if got.State != landing.StateConflict || !slices.Contains(got.Detail.Files, updFile) {
				t.Fatalf("%s with files %v", got.State, got.Detail.Files)
			}
			r.waitState(landing.StateAwaitingReview)
			if n := len(r.commands("push")); n != 0 {
				t.Fatalf("%d pushes before the review", n)
			}
			r.answer(approve)
			r.waitState(landing.StatePROpen)

			if !approve {
				r.wantUntouched()
				if r.remoteBranch() != r.original || len(r.commands("push")) != 0 {
					t.Error("the remote was touched")
				}
				return
			}
			r.wantPush(r.original)
			if local := r.git(r.wt, "rev-parse", "HEAD"); local == r.original || r.remoteBranch() != local {
				t.Errorf("the remote has %s, the branch %s", r.remoteBranch(), local)
			}
		})
	}
}

func TestF20_UpdateBranchRefusesABranchNoSessionMade(t *testing.T) {
	r := newUpdRig(t)
	const sentence = "Only branches made by a session can be updated here."
	for _, branch := range []string{"main", "feature/mine", ""} {
		r.exec(`UPDATE sessions SET branch = ? WHERE id = ?`, branch, updSession)
		_, err := r.update()
		if e := wantCode(t, err, "failed_precondition"); e.Message != sentence {
			t.Errorf("%q: message %q", branch, e.Message)
		}
	}
	// A pull request that no landing of this server opened.
	_, err := r.s.UpdateBranch(context.Background(), memberA, updProject, 8)
	if e := wantCode(t, err, "failed_precondition"); e.Message != sentence {
		t.Errorf("message %q", e.Message)
	}
	// Only the session's member may update its branch.
	r.exec(`UPDATE sessions SET branch = ? WHERE id = ?`, updBranch, updSession)
	_, err = r.s.UpdateBranch(context.Background(), memberB, updProject, 7)
	wantCode(t, err, "permission_denied")

	if n := len(r.commands("fetch")) + len(r.commands("push")); n != 0 {
		t.Errorf("git reached the remote %d times", n)
	}
	r.wantUntouched()
	if state, _, _ := r.row(); state != landing.StatePROpen {
		t.Errorf("the entry is %s", state)
	}
}
