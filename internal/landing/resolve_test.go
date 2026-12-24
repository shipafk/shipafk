package landing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
	"github.com/shipafk/shipafk/internal/store"
)

const (
	resolveOwner   = "01J0000000000000000000000A"
	resolveAdmin   = "01J0000000000000000000000B"
	resolveProject = "01J0000000000000000000000C"
	resolveLanding = "01J0000000000000000000000D"
	resolveSession = "550e8400-e29b-41d4-a716-446655440000"

	resolveFile   = "greeting.txt"
	// What the two sides wrote; neither may show up in a prompt.
	resolveMain   = "MAINLINE-7f3a"
	resolveBranch = "BRANCHLINE-91cc"
)

type resolveNotifier struct{}

func (resolveNotifier) Notify(context.Context, string, any, rpc.Audience) {}

// resolveSessions is one session whose agent is a function of the test.
type resolveSessions struct {
	v         session.Session
	events    []func(context.Context, session.Session, int64, agent.Event)
	prompts   []string
	resumed   int
	resumeErr error
	seq       int64
	// agent does its work for the n-th prompt and returns the kind of event that ends its
	// turn, or "" when none comes.
	agent     func(n int) string
}

func (f *resolveSessions) Get(context.Context, string) (session.Session, error) { return f.v, nil }

func (f *resolveSessions) Prompt(ctx context.Context, _, text, _ string) (int64, error) {
	f.prompts = append(f.prompts, text)
	f.seq += 10
	sent := f.seq
	if kind := f.agent(len(f.prompts)); kind != "" {
		for _, fn := range f.events {
			fn(ctx, f.v, sent+1, agent.Event{Kind: kind})
		}
	}
	return sent, nil
}

func (f *resolveSessions) Resume(context.Context, string) (session.State, error) {
	f.resumed++
	if f.resumeErr != nil {
		return f.v.State, f.resumeErr
	}
	f.v.State = session.StateAwaitingInput
	return f.v.State, nil
}

func (f *resolveSessions) OnState(func(context.Context, session.State, session.Session)) {}

func (f *resolveSessions) OnEvent(fn func(context.Context, session.Session, int64, agent.Event)) {
	f.events = append(f.events, fn)
}

type resolveRig struct {
	t                  *testing.T
	s                  *Service
	sessions           *resolveSessions
	clk                *clock.Fake
	repo, wt           string
	mainHead, original string // the tips of main and of the session's branch
}

// newResolveRig makes a main branch and a session branch with the given number of commits,
// each of which conflicts with main.
func newResolveRig(t *testing.T, commits int) *resolveRig {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := &resolveRig{t: t, clk: clock.NewFake(time.Unix(1_800_000_000, 0)),
		repo: filepath.Join(base, "repo"), wt: filepath.Join(base, "wt")}
	if err := os.MkdirAll(r.repo, 0o700); err != nil {
		t.Fatal(err)
	}
	r.git(r.repo, "init", "-q", "-b", "main")
	r.commit(r.repo, "BASE\n", "base")
	r.git(r.repo, "worktree", "add", "-q", "-b", "work", r.wt)
	for i := range commits {
		r.commit(r.wt, fmt.Sprintf("%s %d\n", resolveBranch, i+1), fmt.Sprintf("work %d", i+1))
	}
	r.commit(r.repo, resolveMain+"\n", "on main")
	r.mainHead, r.original = r.git(r.repo, "rev-parse", "HEAD"), r.git(r.wt, "rev-parse", "HEAD")

	db, err := store.Open(filepath.Join(base, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO meta(key, value) VALUES ('server_id', 'srv') ON CONFLICT(key) DO NOTHING`)
	for member, role := range map[string]string{resolveOwner: "member", resolveAdmin: "admin"} {
		exec(`INSERT INTO members(id, display_name, role, git_name, git_email, created_at)
			VALUES (?, 'Ravi', ?, 'Ravi', 'ravi@example.com', 1)`, member, role)
	}
	exec(`INSERT INTO projects(id, slug, name, path, default_branch, created_at) VALUES (?, 'p', 'p', ?, 'main', 1)`,
		resolveProject, r.repo)
	exec(`INSERT INTO sessions(id, project_id, member_id, agent, name, state, workdir, isolated, branch, base_branch,
		created_at, updated_at) VALUES (?, ?, ?, 'a', 's', 'awaiting_input', ?, 1, 'work', 'main', 1, 1)`,
		resolveSession, resolveProject, resolveOwner, r.wt)

	ids := id.NewGenerator(r.clk.Now)
	ctx, cancel := context.WithCancel(context.Background())
	jobs := job.New(ctx, job.Config{Notifier: resolveNotifier{}, IDs: ids})
	t.Cleanup(func() { cancel(); jobs.Wait() })
	repos, err := gitops.New(gitops.Config{
		DB: db, Clock: r.clk, IDs: ids, Jobs: jobs, Notifier: resolveNotifier{},
		Project: func(context.Context, string) (string, error) { return r.repo, nil },
		Env:     func(context.Context, string) (map[string]string, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	r.sessions = &resolveSessions{v: session.Session{
		ID: resolveSession, ProjectID: resolveProject, MemberID: resolveOwner, Workdir: r.wt,
		Branch: "work", BaseBranch: "main", Isolated: true, State: session.StateAwaitingInput,
	}}
	r.sessions.agent = func(n int) string {
		r.solve(fmt.Sprintf("RESOLVED %d\n", n))
		return "turn_finished"
	}
	r.s, err = New(Config{
		DB: db, Clock: r.clk, IDs: ids, Logger: slog.New(slog.DiscardHandler), Notifier: resolveNotifier{},
		Sessions: r.sessions, Git: repos, DataDir: filepath.Join(base, "data"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// git runs git as the test's own setup and as the stub agent. It prints no output.
func (r *resolveRig) git(dir string, args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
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

func (r *resolveRig) write(dir, name, content string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		r.t.Error(err)
	}
}

func (r *resolveRig) commit(dir, content, message string) {
	r.t.Helper()
	r.write(dir, resolveFile, content)
	r.git(dir, "add", resolveFile)
	r.git(dir, "commit", "-q", "-m", message)
}

// solve is what a well-behaved agent does.
func (r *resolveRig) solve(content string) {
	r.t.Helper()
	r.write(r.wt, resolveFile, content)
	r.git(r.wt, "add", resolveFile)
}

func (r *resolveRig) get() Landing {
	r.t.Helper()
	l, err := r.s.get(context.Background(), resolveLanding)
	if err != nil {
		r.t.Fatal(err)
	}
	return l
}

// conflict brings an entry to the state conflict the way the worker does.
func (r *resolveRig) conflict() Landing {
	r.t.Helper()
	ctx := context.Background()
	if _, err := r.s.cfg.DB.Exec(`INSERT INTO landings(id, project_id, session_id, mode, state, created_at, updated_at)
		VALUES (?, ?, ?, 'queue', 'rebasing', 1, 1)`, resolveLanding, resolveProject, resolveSession); err != nil {
		r.t.Fatal(err)
	}
	files, err := r.s.Rebase(ctx, r.get(), r.mainHead)
	if err != nil || len(files) == 0 {
		r.t.Fatalf("Rebase: %d conflicts, %v", len(files), err)
	}
	detail := r.get().Detail
	detail.Files = files
	if err := r.s.move(ctx, resolveLanding, StateRebasing, StateConflict, detail); err != nil {
		r.t.Fatal(err)
	}
	return r.get()
}

func (r *resolveRig) resolve(l Landing) step {
	r.t.Helper()
	got, err := r.s.resolve(context.Background(), l)
	if err != nil {
		r.t.Fatalf("resolve: %v", err)
	}
	return got
}

func (r *resolveRig) approve(member string, yes bool) step {
	r.t.Helper()
	got, err := r.s.approve(context.Background(), r.get(), member, yes)
	if err != nil {
		r.t.Fatalf("approve: %v", err)
	}
	return got
}

func (r *resolveRig) rebasing() bool {
	r.t.Helper()
	g, err := r.s.worktreeGit(r.wt)
	if err != nil {
		r.t.Fatal(err)
	}
	running, err := g.rebasing(context.Background())
	if err != nil {
		r.t.Fatal(err)
	}
	return running
}

// wantAbandoned checks that the entry needs attention and the branch is as it was.
func (r *resolveRig) wantAbandoned() {
	r.t.Helper()
	l := r.get()
	if l.State != StateNeedsAttention || l.Detail.Reason == "" {
		r.t.Errorf("state %q, has a reason: %t", l.State, l.Detail.Reason != "")
	}
	if l.Detail.Diff != "" || l.Detail.DiffCut {
		r.t.Error("the diff was kept")
	}
	if !slices.Contains(l.Detail.Files, resolveFile) {
		r.t.Error("the other detail fields were lost")
	}
	if r.rebasing() {
		r.t.Error("a rebase is still in progress")
	}
	if got := r.git(r.wt, "rev-parse", "HEAD"); got != r.original {
		r.t.Errorf("HEAD is %s, want %s", got, r.original)
	}
	if got := r.git(r.wt, "symbolic-ref", "--short", "HEAD"); got != "work" {
		r.t.Errorf("on branch %q", got)
	}
	if r.git(r.wt, "status", "--porcelain") != "" {
		r.t.Error("the worktree is not clean")
	}
}

func TestF19_2_conflictIsResolvedReviewedAndApproved(t *testing.T) {
	r := newResolveRig(t, 1)
	l := r.conflict()
	states := []string{l.State}
	r.sessions.agent = func(int) string {
		states = append(states, r.get().State)
		r.solve("BOTH\n")
		return "turn_finished"
	}
	if got := r.resolve(l); got != wait {
		t.Fatalf("resolve said %d, want wait", got)
	}
	review := r.get()
	states = append(states, review.State)
	if !strings.Contains(review.Detail.Diff, "+BOTH") || !strings.Contains(review.Detail.Diff, resolveFile) {
		t.Error("the diff does not show the resolution")
	}
	if review.Detail.DiffCut {
		t.Error("a short diff is marked as cut")
	}
	if r.rebasing() || r.git(r.wt, "rev-parse", "HEAD^") != r.mainHead {
		t.Error("the branch is not on top of main")
	}
	if got := r.git(r.wt, "log", "-1", "--format=%an/%cn"); got != "Seed/Ravi" {
		t.Errorf("author and committer are %q", got)
	}
	if got := r.approve(resolveOwner, true); got != next {
		t.Errorf("approve said %d, want next", got)
	}
	after := r.get()
	states = append(states, after.State)
	want := []string{StateConflict, StateResolving, StateAwaitingReview, StateChecking}
	if !slices.Equal(states, want) {
		t.Errorf("states %q, want %q", states, want)
	}
	if after.Detail.Diff != "" || after.Detail.DiffCut || !slices.Equal(after.Detail.Files, []string{resolveFile}) {
		t.Error("after approval the diff must be gone and the files kept")
	}
}

func TestF19_2_promptNamesTheFilesAndHoldsNoContent(t *testing.T) {
	r := newResolveRig(t, 1)
	r.resolve(r.conflict())
	if len(r.sessions.prompts) != 1 {
		t.Fatalf("%d prompts", len(r.sessions.prompts))
	}
	p := r.sessions.prompts[0]
	for _, want := range []string{resolveFile, "rebase", "git add", "git rebase --continue", "commit", "push"} {
		if !strings.Contains(p, want) {
			t.Errorf("the prompt does not mention %q", want)
		}
	}
	for _, content := range []string{resolveMain, resolveBranch, "<<<<<<<"} {
		if strings.Contains(p, content) {
			t.Error("the prompt holds file content")
		}
	}
}

func TestF19_5_rejectionAbortsAndRestoresTheBranch(t *testing.T) {
	r := newResolveRig(t, 1)
	r.resolve(r.conflict())
	if got := r.approve(resolveOwner, false); got != stop {
		t.Errorf("approve said %d, want stop", got)
	}
	r.wantAbandoned()
}

func TestF19_5_anAgentThatDoesNotFinishAbortsAndRestoresTheBranch(t *testing.T) {
	for name, act := range map[string]func(r *resolveRig) string{
		"timeout": func(r *resolveRig) string {
			r.clk.Advance(resolveWait)
			return ""
		},
		"leftover markers": func(r *resolveRig) string {
			r.git(r.wt, "add", resolveFile)
			return "turn_finished"
		},
		"one marker left": func(r *resolveRig) string {
			r.solve("BOTH\n>>>>>>> theirs\n")
			return "turn_finished"
		},
		"not staged": func(r *resolveRig) string {
			r.write(r.wt, resolveFile, "BOTH\n")
			return "turn_finished"
		},
		"failed turn": func(*resolveRig) string { return "turn_failed" },
		"ended session": func(*resolveRig) string {
			return "session_ended"
		},
		"rebase gone": func(r *resolveRig) string {
			r.git(r.wt, "rebase", "--abort")
			return "turn_finished"
		},
		"agent committed": func(r *resolveRig) string {
			r.solve("BOTH\n")
			r.git(r.wt, "commit", "-q", "-m", "by the agent")
			return "turn_finished"
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newResolveRig(t, 1)
			l := r.conflict()
			r.sessions.agent = func(int) string { return act(r) }
			if got := r.resolve(l); got != stop {
				t.Errorf("resolve said %d, want stop", got)
			}
			r.wantAbandoned()
		})
	}
}

func TestF19_5_aParkedSessionIsResumedFirst(t *testing.T) {
	r := newResolveRig(t, 1)
	l := r.conflict()
	r.sessions.v.State = session.StateParked
	if got := r.resolve(l); got != wait || r.sessions.resumed != 1 {
		t.Errorf("resolve said %d after %d resumes", got, r.sessions.resumed)
	}
}

func TestF19_5_aSessionThatCannotBeResumedNeedsAttention(t *testing.T) {
	r := newResolveRig(t, 1)
	l := r.conflict()
	r.sessions.v.State = session.StateEnded
	r.sessions.resumeErr = errors.New("no")
	if got := r.resolve(l); got != stop || len(r.sessions.prompts) != 0 {
		t.Errorf("resolve said %d with %d prompts", got, len(r.sessions.prompts))
	}
	r.wantAbandoned()
}

func TestF19_5_eachConflictingCommitIsAskedAboutAtMostFiveTimes(t *testing.T) {
	t.Run("three rounds", func(t *testing.T) {
		r := newResolveRig(t, 3)
		if got := r.resolve(r.conflict()); got != wait || len(r.sessions.prompts) != 3 {
			t.Fatalf("resolve said %d with %d prompts", got, len(r.sessions.prompts))
		}
		if got := r.git(r.wt, "rev-list", "--count", r.mainHead+"..HEAD"); got != "3" {
			t.Errorf("%s commits on top of main", got)
		}
		for _, want := range []string{"+RESOLVED 1", "+RESOLVED 2", "+RESOLVED 3"} {
			if !strings.Contains(r.get().Detail.Diff, want) {
				t.Errorf("the diff lacks a round")
			}
		}
	})
	t.Run("six conflicts", func(t *testing.T) {
		r := newResolveRig(t, 6)
		if got := r.resolve(r.conflict()); got != stop || len(r.sessions.prompts) != resolveRounds {
			t.Fatalf("resolve said %d with %d prompts", got, len(r.sessions.prompts))
		}
		r.wantAbandoned()
	})
}

func TestF19_2_onlyTheSessionsMemberCanAnswer(t *testing.T) {
	r := newResolveRig(t, 1)
	r.resolve(r.conflict())
	before, head := r.get(), r.git(r.wt, "rev-parse", "HEAD")
	for _, member := range []string{resolveAdmin, ""} {
		for _, yes := range []bool{true, false} {
			_, err := r.s.approve(context.Background(), before, member, yes)
			if refused, ok := errors.AsType[*rpc.Error](err); !ok || refused.DataCode != "permission_denied" {
				t.Errorf("member %q, approve %t: %v", member, yes, err)
			}
		}
	}
	after := r.get()
	if after.State != StateAwaitingReview || after.Detail.Diff != before.Detail.Diff {
		t.Error("a refused answer changed the entry")
	}
	if r.git(r.wt, "rev-parse", "HEAD") != head || r.rebasing() {
		t.Error("a refused answer changed the branch")
	}
}

func TestF19_2_aLongDiffIsCut(t *testing.T) {
	r := newResolveRig(t, 1)
	l := r.conflict()
	r.sessions.agent = func(int) string {
		var b strings.Builder
		for i := range 3000 {
			fmt.Fprintf(&b, "<line %04d é>\n", i)
		}
		r.solve(b.String())
		return "turn_finished"
	}
	r.resolve(l)
	detail := r.get().Detail
	encoded, err := json.Marshal(detail.Diff)
	if err != nil {
		t.Fatal(err)
	}
	if !detail.DiffCut || len(encoded) > maxDiff {
		t.Errorf("cut: %t, %d bytes encoded", detail.DiffCut, len(encoded))
	}
	if !strings.HasSuffix(detail.Diff, "\n") || !utf8.ValidString(detail.Diff) {
		t.Error("the diff is not cut at a line end")
	}
}

func TestF19_2_secretsInTheDiffAreMasked(t *testing.T) {
	const secret = "not-a-real-secret-0123"
	r := newResolveRig(t, 1)
	r.s.cfg.Masker.SetSource("env", func(context.Context, string, string) []string { return []string{secret} })
	l := r.conflict()
	r.sessions.agent = func(int) string {
		r.solve(secret + "\n")
		return "turn_finished"
	}
	r.resolve(l)
	diff := r.get().Detail.Diff
	if strings.Contains(diff, secret) || !strings.Contains(diff, "••••") {
		t.Error("the secret was not masked")
	}
}

func TestF19_2_allTheAgentChangedIsReviewedAndStrayFilesAreTrashed(t *testing.T) {
	r := newResolveRig(t, 1)
	l := r.conflict()
	r.sessions.agent = func(int) string {
		r.solve("BOTH\n")
		r.write(r.wt, "extra.txt", "EXTRA\n")
		r.git(r.wt, "add", "extra.txt")
		r.write(r.wt, "scratch.txt", "SCRATCH\n")
		return "turn_finished"
	}
	r.resolve(l)
	if !strings.Contains(r.get().Detail.Diff, "extra.txt") {
		t.Error("a staged file that had no conflict is not in the diff")
	}
	if r.git(r.wt, "status", "--porcelain") != "" {
		t.Error("the worktree is not clean")
	}
	kept, err := filepath.Glob(filepath.Join(r.s.cfg.DataDir, "trash", resolveProject, "*-scratch.txt"))
	if err != nil || len(kept) != 1 {
		t.Errorf("%d files in the trash, %v", len(kept), err)
	}
}
