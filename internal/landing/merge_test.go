package landing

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
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
	"github.com/shipafk/shipafk/internal/store"
)

const (
	mergeRealGit  = "real-git" // beside the recording git: the path of the real one
	mergeArgsLog  = "args.log" // beside it too: one JSON list of arguments per line
	mergeWait     = time.Minute
	mergeSession2 = "550e8400-e29b-41d4-a716-446655440001"
)

// A copy of the test binary named git stands in front of the real git on PATH. It notes its
// arguments and runs the real one. The server's environment is built from nothing, so what it
// needs is found beside it.
func init() {
	if strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") != "git" {
		return
	}
	self, err := os.Executable()
	if err != nil {
		os.Exit(125)
	}
	found, err := os.ReadFile(filepath.Join(filepath.Dir(self), mergeRealGit))
	if err != nil {
		os.Exit(125)
	}
	line, err := json.Marshal(os.Args[1:])
	if err != nil {
		os.Exit(125)
	}
	f, err := os.OpenFile(filepath.Join(filepath.Dir(self), mergeArgsLog), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		os.Exit(125)
	}
	_, werr := f.Write(append(line, '\n'))
	if cerr := f.Close(); werr != nil || cerr != nil {
		os.Exit(125)
	}
	// Where the system can, the real git replaces this process, so that a test binary built
	// with the race detector does not wait at every exit. Exec returns only when it cannot.
	_ = syscall.Exec(string(found), append([]string{string(found)}, os.Args[1:]...), os.Environ())
	cmd := exec.Command(string(found), os.Args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err = cmd.Run()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		os.Exit(exit.ExitCode())
	}
	if err != nil {
		os.Exit(125)
	}
	os.Exit(0)
}

// mergeRig is a real main checkout on main, a session's worktree with one commit on the branch
// work, and on request a bare repository as origin. The queue runs with the real prepare and
// finish; the rebase is plain git and the checks pass.
type mergeRig struct {
	t                      *testing.T
	s                      *Service
	db                     *sql.DB
	realGit, bin           string
	base, repo, wt, origin string
	mainHead               string // the first commit of main
	rebases                atomic.Int32
}

func newMergeRig(t *testing.T, remote bool) *mergeRig {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := &mergeRig{t: t, realGit: realGit, base: base, bin: filepath.Join(base, "bin"),
		repo: filepath.Join(base, "repo"), wt: filepath.Join(base, "wt"), origin: filepath.Join(base, "origin.git")}

	for _, dir := range []string{r.repo, r.bin} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	r.git(r.repo, "init", "-q", "-b", "main")
	r.commit(r.repo, "a.txt", "one\n")
	r.git(r.repo, "worktree", "add", "-q", "-b", "work", r.wt)
	r.commit(r.wt, "b.txt", "two\n")
	r.mainHead = r.rev("main")
	if remote {
		r.git(r.base, "init", "-q", "--bare", "-b", "main", r.origin)
		r.git(r.repo, "remote", "add", "origin", r.origin)
		r.git(r.repo, "push", "-q", "-u", "origin", "main")
	}
	r.recordGit()

	db, err := store.Open(filepath.Join(base, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	r.db = db
	r.exec(`INSERT INTO meta(key, value) VALUES ('server_id', 'srv') ON CONFLICT(key) DO NOTHING`)
	for member, role := range map[string]string{resolveOwner: "member", resolveAdmin: "admin"} {
		r.exec(`INSERT INTO members(id, display_name, role, git_name, git_email, created_at)
			VALUES (?, 'Ravi', ?, 'Ravi', 'ravi@example.com', 1)`, member, role)
	}
	r.exec(`INSERT INTO projects(id, slug, name, path, default_branch, created_at) VALUES (?, 'p', 'p', ?, 'main', 1)`,
		resolveProject, r.repo)
	for _, sessionID := range []string{resolveSession, mergeSession2} {
		r.exec(`INSERT INTO sessions(id, project_id, member_id, agent, name, state, workdir, isolated, branch, base_branch,
			created_at, updated_at) VALUES (?, ?, ?, 'a', 's', 'ended', ?, 1, 'work', 'main', 1, 1)`,
			sessionID, resolveProject, resolveOwner, r.wt)
	}

	clk := clock.NewFake(time.Unix(1_800_000_000, 0))
	ids := id.NewGenerator(clk.Now)
	ctx, cancel := context.WithCancel(context.Background())
	jobs := job.New(ctx, job.Config{Notifier: resolveNotifier{}, IDs: ids})
	t.Cleanup(func() { cancel(); jobs.Wait() })
	repos, err := gitops.New(gitops.Config{
		DB: db, Clock: clk, IDs: ids, Jobs: jobs, Notifier: resolveNotifier{},
		Git:     git.Options{AllowFileProtocol: true},
		Project: func(context.Context, string) (string, error) { return r.repo, nil },
		Env:     func(context.Context, string) (map[string]string, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	sessions := &resolveSessions{v: session.Session{
		ID: resolveSession, ProjectID: resolveProject, MemberID: resolveOwner, Workdir: r.wt,
		Branch: "work", BaseBranch: "main", Isolated: true, State: session.StateEnded,
	}}
	r.s, err = New(Config{DB: db, Clock: clk, IDs: ids, Logger: slog.New(slog.DiscardHandler),
		Notifier: resolveNotifier{}, Sessions: sessions, Git: repos})
	if err != nil {
		t.Fatal(err)
	}
	// Closed before the database, because cleanups run last first.
	t.Cleanup(func() { _ = r.s.Close() })
	r.s.steps = steps{
		rebase: func(_ context.Context, _ Landing, onto string) ([]string, error) {
			r.rebases.Add(1)
			r.git(r.wt, "rebase", "-q", onto)
			return nil, nil
		},
		check: func(context.Context, Landing) (step, error) { return next, nil },
		abort: func(context.Context, Landing) error { return nil },
	}
	return r
}

// recordGit puts the recording git in front of PATH.
func (r *mergeRig) recordGit() {
	r.t.Helper()
	self, err := os.Executable()
	if err != nil {
		r.t.Fatal(err)
	}
	name := "git"
	if runtime.GOOS == "windows" {
		name = "git.exe"
	}
	in, err := os.Open(self)
	if err != nil {
		r.t.Fatal(err)
	}
	defer in.Close()
	out, err := os.OpenFile(filepath.Join(r.bin, name), os.O_CREATE|os.O_WRONLY, 0o700)
	if err != nil {
		r.t.Fatal(err)
	}
	_, cerr := io.Copy(out, in)
	if err := errors.Join(cerr, out.Close()); err != nil {
		r.t.Fatal(err)
	}
	r.write(r.bin, mergeRealGit, r.realGit)
	r.t.Setenv("PATH", r.bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// recorded is the arguments of every git the server has started.
func (r *mergeRig) recorded() [][]string {
	r.t.Helper()
	data, err := os.ReadFile(filepath.Join(r.bin, mergeArgsLog))
	if err != nil {
		r.t.Fatal(err)
	}
	var all [][]string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var args []string
		if err := json.Unmarshal([]byte(line), &args); err != nil {
			r.t.Fatal(err)
		}
		all = append(all, args)
	}
	return all
}

func (r *mergeRig) ran(sub string) bool {
	r.t.Helper()
	return slices.ContainsFunc(r.recorded(), func(args []string) bool {
		if len(args) > 1 && args[0] == "--no-optional-locks" {
			args = args[1:]
		}
		return len(args) > 0 && args[0] == sub
	})
}

// git runs the real git as the test's own setup, unrecorded.
func (r *mergeRig) git(dir string, args ...string) string {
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

func (r *mergeRig) rev(ref string) string {
	r.t.Helper()
	return r.git(r.repo, "rev-parse", ref)
}

func (r *mergeRig) originMain() string {
	r.t.Helper()
	return r.git(r.origin, "rev-parse", "main")
}

func (r *mergeRig) write(dir, name, content string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		r.t.Error(err)
	}
}

func (r *mergeRig) read(dir, name string) string {
	r.t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		r.t.Error(err)
	}
	return string(data)
}

func (r *mergeRig) commit(dir, name, content string) {
	r.t.Helper()
	r.write(dir, name, content)
	r.git(dir, "add", name)
	r.git(dir, "commit", "-q", "-m", name)
}

func (r *mergeRig) exec(query string, args ...any) {
	r.t.Helper()
	if _, err := r.db.Exec(query, args...); err != nil {
		r.t.Fatal(err)
	}
}

// rejectPushes makes origin refuse the first times pushes, and returns how many it has seen.
func (r *mergeRig) rejectPushes(times int) (seen func() int) {
	r.t.Helper()
	hooks := filepath.Join(r.origin, "hooks")
	if err := os.MkdirAll(hooks, 0o700); err != nil {
		r.t.Fatal(err)
	}
	count := filepath.Join(r.base, "pushes")
	script := "#!/bin/sh\necho x >> '" + filepath.ToSlash(count) + "'\n" +
		"if [ \"$(wc -l < '" + filepath.ToSlash(count) + "')\" -le " + strconv.Itoa(times) + " ]; then\n" +
		"  echo 'this branch is protected' >&2\n  exit 1\nfi\n"
	if err := os.WriteFile(filepath.Join(hooks, "pre-receive"), []byte(script), 0o700); err != nil {
		r.t.Fatal(err)
	}
	return func() int {
		return strings.Count(r.read(r.base, "pushes"), "\n")
	}
}

func (r *mergeRig) insert(landingID, sessionID string) {
	r.t.Helper()
	if _, err := r.s.insert(context.Background(),
		Landing{ID: landingID, ProjectID: resolveProject, SessionID: sessionID, Mode: "queue"}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *mergeRig) get(landingID string) Landing {
	r.t.Helper()
	l, err := r.s.get(context.Background(), landingID)
	if err != nil {
		r.t.Fatal(err)
	}
	return l
}

func (r *mergeRig) waitState(state string) Landing {
	r.t.Helper()
	for deadline := time.Now().Add(mergeWait); ; time.Sleep(10 * time.Millisecond) {
		l := r.get(resolveLanding)
		if l.State == state {
			return l
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("the landing is %s with %q, want %s", l.State, l.Detail.Reason, state)
		}
	}
}

// land starts the queue with the session's entry and waits until it is in the state want.
func (r *mergeRig) land(want string) Landing {
	r.t.Helper()
	if err := r.s.Start(); err != nil {
		r.t.Fatal(err)
	}
	r.insert(resolveLanding, resolveSession)
	return r.waitState(want)
}

func (r *mergeRig) stashAndContinue(memberID string) error {
	r.t.Helper()
	_, err := r.s.stashAndContinue(context.Background(), r.get(resolveLanding), memberID)
	return err
}

func (r *mergeRig) wantClean() {
	r.t.Helper()
	if got := r.git(r.repo, "status", "--porcelain"); got != "" {
		r.t.Errorf("the main checkout is not clean: %q", got)
	}
}

func mergeCode(err error) string {
	if e, ok := errors.AsType[*rpc.Error](err); ok {
		return e.DataCode
	}
	return ""
}

func TestF19_4_DirtyMainCheckoutStopsAndContinueStashesAndLands(t *testing.T) {
	r := newMergeRig(t, false)
	r.write(r.repo, "a.txt", "mine\n")
	r.write(r.repo, "new.txt", "untracked\n")

	got := r.land(StateNeedsAttention)
	if !got.Detail.Dirty || got.Detail.Reason != reasonMainDirty {
		t.Fatalf("stopped with dirty %v and %q", got.Detail.Dirty, got.Detail.Reason)
	}
	if r.rev("main") != r.mainHead || r.git(r.repo, "stash", "list") != "" {
		t.Fatal("the stop changed the repository")
	}

	if err := r.stashAndContinue(resolveAdmin); mergeCode(err) != "permission_denied" {
		t.Fatalf("another member: %v, want permission_denied", err)
	}
	if r.git(r.repo, "stash", "list") != "" {
		t.Fatal("another member's call stashed")
	}
	if err := r.stashAndContinue(resolveOwner); err != nil {
		t.Fatal(err)
	}
	got = r.waitState(StateLanded)

	name := "landing " + resolveLanding
	if !strings.Contains(got.Detail.Reason, name) {
		t.Errorf("the reason %q does not name the stash", got.Detail.Reason)
	}
	if list := r.git(r.repo, "stash", "list"); !strings.Contains(list, name) || strings.Contains(list, "\n") {
		t.Errorf("stashes: %q", list)
	}
	if r.git(r.repo, "show", "stash@{0}:a.txt") != "mine" || r.git(r.repo, "show", "stash@{0}^3:new.txt") != "untracked" {
		t.Error("the stash does not hold both changes")
	}
	if r.rev("main") != r.rev("work") {
		t.Error("main did not move to the session's branch")
	}
	r.wantClean()
	if err := r.stashAndContinue(resolveOwner); mergeCode(err) != "failed_precondition" {
		t.Errorf("a second continue: %v, want failed_precondition", err)
	}
}

func TestF19_4_ContinuePutsTheEntryFirstInTheQueue(t *testing.T) {
	r := newMergeRig(t, false)
	ctx := context.Background()
	const second = "01J0000000000000000000000E"
	// Without Start no worker runs.
	r.insert(resolveLanding, resolveSession)
	if err := r.s.move(ctx, resolveLanding, StateQueued, StateRebasing, Detail{}); err != nil {
		t.Fatal(err)
	}
	r.insert(second, mergeSession2)
	r.write(r.repo, "new.txt", "untracked\n")

	res, err := r.s.prepare(ctx, r.get(resolveLanding))
	if err != nil || res != stop {
		t.Fatalf("prepare: %v, %v", res, err)
	}
	if err := r.stashAndContinue(resolveOwner); err != nil {
		t.Fatal(err)
	}
	a, b := r.get(resolveLanding), r.get(second)
	if a.State != StateQueued || a.Position != 1 || b.Position != 2 {
		t.Errorf("%s at %d, the other at %d", a.State, a.Position, b.Position)
	}
}

func TestF19_4_AChangeMadeDuringTheChecksStopsTheEntry(t *testing.T) {
	r := newMergeRig(t, false)
	r.s.steps.check = func(context.Context, Landing) (step, error) {
		r.write(r.repo, "a.txt", "mine\n")
		return next, nil
	}
	got := r.land(StateNeedsAttention)
	if !got.Detail.Dirty || got.Detail.Reason != reasonMainDirty {
		t.Errorf("stopped with dirty %v and %q", got.Detail.Dirty, got.Detail.Reason)
	}
	if r.rev("main") != r.mainHead || r.read(r.repo, "a.txt") != "mine\n" {
		t.Error("main or the change was touched")
	}
}

func TestF19_ARejectedPushMovesMainBackAndTriesAgain(t *testing.T) {
	for _, checkedOut := range []string{"main", "other"} {
		t.Run(checkedOut, func(t *testing.T) {
			r := newMergeRig(t, true)
			if checkedOut != "main" {
				r.git(r.repo, "checkout", "-q", "-b", checkedOut)
			}
			seen := r.rejectPushes(1)
			r.land(StateLanded)

			tip := r.rev("work")
			if seen() != 2 || r.rebases.Load() != 2 {
				t.Errorf("%d pushes and %d rebases, want 2 of each", seen(), r.rebases.Load())
			}
			if r.rev("main") != tip || r.originMain() != tip {
				t.Error("main or origin is not at the session's commit")
			}
			// Forward, back to where it was, and forward again.
			want := []string{tip, r.mainHead, tip, r.mainHead}
			if got := strings.Fields(r.git(r.repo, "reflog", "show", "--format=%H", "refs/heads/main")); !slices.Equal(got, want) {
				t.Errorf("main went through %v, want %v", got, want)
			}
			r.wantClean()
		})
	}
}

func TestF19_TheThirdRejectedPushStops(t *testing.T) {
	r := newMergeRig(t, true)
	seen := r.rejectPushes(100)
	got := r.land(StateNeedsAttention)

	if seen() != mergeAttempts {
		t.Errorf("%d pushes, want %d", seen(), mergeAttempts)
	}
	if !strings.Contains(got.Detail.Reason, "this branch is protected") {
		t.Errorf("the reason %q lacks the remote's message", got.Detail.Reason)
	}
	if r.rev("main") != r.mainHead || r.originMain() != r.mainHead {
		t.Error("main or origin has moved")
	}
	r.wantClean()
}

func TestF19_APushThatFailsOtherwiseMovesMainBackAndStops(t *testing.T) {
	r := newMergeRig(t, true)
	r.git(r.repo, "config", "remote.origin.pushurl", filepath.Join(r.base, "missing.git"))
	got := r.land(StateNeedsAttention)

	if !strings.HasPrefix(got.Detail.Reason, "The push failed") || r.rebases.Load() != 1 {
		t.Errorf("%q after %d rebases", got.Detail.Reason, r.rebases.Load())
	}
	if r.rev("main") != r.mainHead {
		t.Error("main was not moved back")
	}
	r.wantClean()
}

// pushElsewhere gives origin a commit that the main checkout does not have.
func (r *mergeRig) pushElsewhere() {
	r.t.Helper()
	other := filepath.Join(r.base, "other")
	r.git(r.base, "clone", "-q", r.origin, other)
	r.commit(other, "c.txt", "theirs\n")
	r.git(other, "push", "-q", "origin", "main")
}

func TestF19_PrepareBringsMainUpToDate(t *testing.T) {
	r := newMergeRig(t, true)
	r.pushElsewhere()
	theirs := r.originMain()
	r.land(StateLanded)

	if r.rev("main~1") != theirs || r.originMain() != r.rev("work") {
		t.Error("the session's commit is not on top of the remote's")
	}
}

func TestF19_ADivergedMainNeedsAttention(t *testing.T) {
	r := newMergeRig(t, true)
	r.pushElsewhere()
	r.commit(r.repo, "d.txt", "ours\n")
	ours := r.rev("main")
	got := r.land(StateNeedsAttention)

	for _, want := range []string{"only on your branch: 1.", "only on the remote: 1."} {
		if !strings.Contains(got.Detail.Reason, want) {
			t.Errorf("the reason %q lacks %q", got.Detail.Reason, want)
		}
	}
	if r.rev("main") != ours || r.rebases.Load() != 0 {
		t.Error("the entry went on")
	}
}

func TestF19_UnpushedCommitsOfMainArePushedWithTheLanding(t *testing.T) {
	r := newMergeRig(t, true)
	r.commit(r.repo, "d.txt", "ours\n")
	ours := r.rev("main")
	r.land(StateLanded)

	if r.originMain() != r.rev("work") || r.rev("main~1") != ours {
		t.Error("the local commit was not pushed with the landing")
	}
}

func TestF19_ACommitOnMainDuringTheChecksRebasesAgain(t *testing.T) {
	r := newMergeRig(t, false)
	var ours atomic.Value
	r.s.steps.check = func(context.Context, Landing) (step, error) {
		if ours.Load() == nil {
			r.commit(r.repo, "d.txt", "ours\n")
			ours.Store(r.rev("main"))
		}
		return next, nil
	}
	r.land(StateLanded)

	if r.rebases.Load() != 2 || r.rev("main") != r.rev("work") || r.rev("main~1") != ours.Load() {
		t.Errorf("after %d rebases main does not hold both commits", r.rebases.Load())
	}
}

func TestF19_AProjectWithoutARemoteSkipsFetchAndPush(t *testing.T) {
	r := newMergeRig(t, false)
	r.land(StateLanded)

	if r.rev("main") != r.rev("work") || r.read(r.repo, "b.txt") != "two\n" {
		t.Error("main did not move")
	}
	for _, sub := range []string{"fetch", "push", "pull"} {
		if r.ran(sub) {
			t.Errorf("git %s was run", sub)
		}
	}
	if !r.ran("merge") {
		t.Error("the merge was not recorded")
	}
	r.wantClean()
}

func TestF19_AnotherBranchInTheMainCheckoutIsNotDisturbed(t *testing.T) {
	r := newMergeRig(t, true)
	r.git(r.repo, "checkout", "-q", "-b", "other")
	r.write(r.repo, "a.txt", "mine\n")
	r.write(r.repo, "new.txt", "untracked\n")
	r.land(StateLanded)

	tip := r.rev("work")
	if r.rev("main") != tip || r.originMain() != tip {
		t.Error("main or origin did not move")
	}
	if r.git(r.repo, "symbolic-ref", "HEAD") != "refs/heads/other" || r.rev("other") != r.mainHead {
		t.Error("the other branch was disturbed")
	}
	if r.read(r.repo, "a.txt") != "mine\n" || r.read(r.repo, "new.txt") != "untracked\n" ||
		r.git(r.repo, "stash", "list") != "" {
		t.Error("the uncommitted changes were touched")
	}
}

func TestF19_NoGitCommandIsForced(t *testing.T) {
	r := newMergeRig(t, true)
	r.write(r.repo, "new.txt", "untracked\n")
	r.rejectPushes(1)
	r.land(StateNeedsAttention)
	if err := r.stashAndContinue(resolveOwner); err != nil {
		t.Fatal(err)
	}
	r.waitState(StateLanded)

	for _, sub := range []string{"fetch", "merge", "push", "stash", "update-ref", "read-tree"} {
		if !r.ran(sub) {
			t.Errorf("git %s was not recorded", sub)
		}
	}
	for _, args := range r.recorded() {
		for _, a := range args {
			// A refspec that starts with '+' overwrites as --force does.
			if a == "-f" || a == "--hard" || a == "--reset" || a == "--mirror" ||
				strings.HasPrefix(a, "--force") || strings.HasPrefix(a, "+") {
				t.Errorf("git %v holds the option %q", args, a)
			}
		}
	}
}
