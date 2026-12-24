package landing

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
)

// newRebaseRig is a session branch without commits, one commit behind main, with an entry
// that is being rebased.
func newRebaseRig(t *testing.T) *resolveRig {
	t.Helper()
	r := newResolveRig(t, 0)
	r.s.lockQuiet = 20 * time.Millisecond
	if _, err := r.s.cfg.DB.Exec(`INSERT INTO landings(id, project_id, session_id, mode, state, created_at, updated_at)
		VALUES (?, ?, ?, 'queue', 'rebasing', 1, 1)`, resolveLanding, resolveProject, resolveSession); err != nil {
		t.Fatal(err)
	}
	return r
}

func rebaseCommitAll(r *resolveRig, dir, message string, args ...string) {
	r.t.Helper()
	r.git(dir, "add", "-A")
	r.git(dir, append([]string{"commit", "-q", "-m", message}, args...)...)
}

func rebaseHead(r *resolveRig) string {
	r.t.Helper()
	return r.git(r.wt, "rev-parse", "refs/heads/work")
}

// rebaseFiles is the content of every file of the worktree.
func rebaseFiles(r *resolveRig) map[string]string {
	r.t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(r.wt, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() == ".git" {
			return err
		}
		data, err := os.ReadFile(p)
		files[strings.TrimPrefix(p, r.wt)] = string(data)
		return err
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return files
}

func rebaseRun(r *resolveRig) ([]string, error) {
	r.t.Helper()
	return r.s.Rebase(context.Background(), r.get(), "refs/heads/main")
}

func rebaseAbort(r *resolveRig) {
	r.t.Helper()
	if err := r.s.abort(context.Background(), r.get()); err != nil {
		r.t.Fatalf("abort: %v", err)
	}
}

// rebaseRestored checks that the branch and the files are as they were.
func rebaseRestored(r *resolveRig, head string, files map[string]string) {
	r.t.Helper()
	if r.rebasing() {
		r.t.Error("a rebase is still in progress")
	}
	if got := rebaseHead(r); got != head {
		r.t.Errorf("the branch is at %s, want %s", got, head)
	}
	if got := r.git(r.wt, "symbolic-ref", "--short", "HEAD"); got != "work" {
		r.t.Errorf("on branch %q", got)
	}
	if r.git(r.wt, "status", "--porcelain") != "" {
		r.t.Error("the worktree is not clean")
	}
	if !maps.Equal(rebaseFiles(r), files) {
		r.t.Error("the files are not as they were")
	}
}

func rebaseRefused(t *testing.T, err error, code, message string) {
	t.Helper()
	refused, ok := errors.AsType[*rpc.Error](err)
	if !ok || refused.DataCode != code || !strings.Contains(refused.Message, message) {
		t.Errorf("got %v, want %s with %q", err, code, message)
	}
}

// rebaseConflicting adds commits on the branch that each conflict with main.
func rebaseConflicting(r *resolveRig) {
	r.t.Helper()
	r.commit(r.wt, "FIRST\n", "first")
	r.commit(r.wt, "SECOND\n", "second")
}

func TestF19_rebaseKeepsAuthorsMessagesAndOrder(t *testing.T) {
	r := newRebaseRig(t)
	r.write(r.wt, "one.txt", "one\n")
	rebaseCommitAll(r, r.wt, "add one\n\nwith a body", "--author=Ann <ann@example.com>")
	r.write(r.wt, "two.txt", "two\n")
	rebaseCommitAll(r, r.wt, "add two", "--author=Bo <bo@example.com>")
	original := rebaseHead(r)
	log := func() string { return r.git(r.wt, "log", "-2", "--format=%an <%ae>|%ad|%B") }
	before := log()

	files, err := rebaseRun(r)
	if err != nil || len(files) != 0 {
		t.Fatalf("Rebase: %d conflicts, %v", len(files), err)
	}
	if got := log(); got != before {
		t.Errorf("authors, dates, messages or order changed:\n%s\nwas:\n%s", got, before)
	}
	if r.git(r.wt, "rev-parse", "HEAD~2") != r.mainHead {
		t.Error("the branch is not on top of main")
	}
	if got := r.git(r.wt, "log", "-2", "--format=%cn <%ce>"); got != "Ravi <ravi@example.com>\nRavi <ravi@example.com>" {
		t.Errorf("committers are %q", got)
	}
	if l := r.get(); l.Detail.Commit != original || l.State != StateRebasing {
		t.Errorf("saved %q in state %s, want %q", l.Detail.Commit, l.State, original)
	}
}

func TestF19_5_abortRestoresBranchAndFiles(t *testing.T) {
	r := newRebaseRig(t)
	rebaseConflicting(r)
	head, files := rebaseHead(r), rebaseFiles(r)

	if got, err := rebaseRun(r); err != nil || !slices.Equal(got, []string{resolveFile}) {
		t.Fatalf("Rebase: %q, %v", got, err)
	}
	rebaseAbort(r)
	rebaseRestored(r, head, files)
	if r.get().Detail.Commit != "" {
		t.Error("the saved commit was kept after the abort")
	}
	rebaseAbort(r) // with no rebase running
	rebaseRestored(r, head, files)
}

func TestF19_5_abortAfterSomeConflictsWereResolved(t *testing.T) {
	r := newRebaseRig(t)
	rebaseConflicting(r)
	head, files := rebaseHead(r), rebaseFiles(r)
	if got, err := rebaseRun(r); err != nil || len(got) != 1 {
		t.Fatalf("Rebase: %q, %v", got, err)
	}
	r.solve("RESOLVED ONE\n")
	g, err := r.s.worktreeGit(r.wt)
	if err != nil {
		t.Fatal(err)
	}
	// It stops at the next conflict, which git reports as a failure.
	_, _ = g.exec(context.Background(), git.Cmd{Sub: "rebase", Args: []string{"--continue"},
		Author: &git.Signature{Name: "Ravi", Email: "ravi@example.com"}})
	if left, err := g.unmerged(context.Background()); err != nil || len(left) != 1 {
		t.Fatalf("second stop: %q, %v", left, err)
	}
	r.solve("RESOLVED TWO\n")

	rebaseAbort(r)
	rebaseRestored(r, head, files)
}

func TestF19_5_abortResetsAFinishedRebase(t *testing.T) {
	r := newRebaseRig(t)
	r.write(r.wt, "one.txt", "one\n")
	rebaseCommitAll(r, r.wt, "add one")
	head, files := rebaseHead(r), rebaseFiles(r)
	if _, err := rebaseRun(r); err != nil {
		t.Fatal(err)
	}
	if rebaseHead(r) == head {
		t.Fatal("the branch did not move")
	}
	rebaseAbort(r)
	rebaseRestored(r, head, files)

	// The commit is forgotten, so newer work survives another abort.
	r.write(r.wt, "two.txt", "two\n")
	rebaseCommitAll(r, r.wt, "add two")
	newer := rebaseHead(r)
	rebaseAbort(r)
	if rebaseHead(r) != newer {
		t.Error("a second abort took newer work away")
	}
}

func TestF19_5_abortMovesABranchThatIsNotCheckedOut(t *testing.T) {
	r := newRebaseRig(t)
	r.write(r.wt, "one.txt", "one\n")
	rebaseCommitAll(r, r.wt, "add one")
	head := rebaseHead(r)
	if _, err := rebaseRun(r); err != nil {
		t.Fatal(err)
	}
	r.git(r.wt, "checkout", "-q", "-b", "other")
	other := r.git(r.wt, "rev-parse", "HEAD")

	rebaseAbort(r)
	if rebaseHead(r) != head {
		t.Error("the branch was not reset")
	}
	if r.git(r.wt, "symbolic-ref", "--short", "HEAD") != "other" || r.git(r.wt, "rev-parse", "HEAD") != other {
		t.Error("the other branch was changed")
	}
}

func TestF19_5_abortOfAHalfWrittenRebaseState(t *testing.T) {
	r := newRebaseRig(t)
	rebaseConflicting(r)
	head, files := rebaseHead(r), rebaseFiles(r)
	if got, err := rebaseRun(r); err != nil || len(got) != 1 {
		t.Fatalf("Rebase: %q, %v", got, err)
	}
	g, err := r.s.worktreeGit(r.wt)
	if err != nil {
		t.Fatal(err)
	}
	name, err := g.gitPath(context.Background(), "rebase-merge/head-name")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	rebaseAbort(r)
	rebaseRestored(r, head, files)
}

// rebaseLock leaves a lock in the worktree's git folder, as a killed git does.
func rebaseLock(r *resolveRig, written time.Time) string {
	r.t.Helper()
	g, err := r.s.worktreeGit(r.wt)
	if err != nil {
		r.t.Fatal(err)
	}
	p, err := g.gitPath(context.Background(), "index.lock")
	if err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		r.t.Fatal(err)
	}
	if err := os.Chtimes(p, written, written); err != nil {
		r.t.Fatal(err)
	}
	return p
}

func TestF19_5_abortRemovesOnlyALockOfAnEarlierRun(t *testing.T) {
	r := newRebaseRig(t)
	rebaseConflicting(r)
	head, files := rebaseHead(r), rebaseFiles(r)
	if got, err := rebaseRun(r); err != nil || len(got) != 1 {
		t.Fatalf("Rebase: %q, %v", got, err)
	}

	lock := rebaseLock(r, time.Now().Add(time.Minute))
	rebaseRefused(t, r.s.abort(context.Background(), r.get()), "conflict", "lock")
	if _, err := os.Stat(lock); err != nil {
		t.Errorf("the new lock is gone: %v", err)
	}
	if !r.rebasing() || r.get().Detail.Commit != head {
		t.Error("a refused abort changed the rebase or forgot the commit")
	}

	rebaseLock(r, processStart.Add(-time.Hour))
	rebaseAbort(r)
	rebaseRestored(r, head, files)
}

func TestF19_5_abortRestoresTheFilesAKilledGitLeft(t *testing.T) {
	r := newRebaseRig(t)
	head, files := rebaseHead(r), rebaseFiles(r)
	if _, err := r.s.cfg.DB.Exec(`UPDATE landings SET detail = json_set(detail, '$.commit', ?) WHERE id = ?`,
		head, resolveLanding); err != nil {
		t.Fatal(err)
	}
	r.write(r.wt, resolveFile, "HALF")
	rebaseLock(r, processStart.Add(-time.Hour))

	rebaseAbort(r)
	rebaseRestored(r, head, files)
}

func TestF19_rebaseListsChangedDeletedAndRenamedConflicts(t *testing.T) {
	r := newRebaseRig(t)
	// Each file has its own lines, so git can only pair moved.txt with renamed.txt.
	body := func(file, first string) string { return first + "\n" + strings.Repeat("a line of "+file+"\n", 9) }
	names := []string{"changed.txt", "deleted.txt", "renamed.txt"}
	for _, n := range names {
		r.write(r.repo, n, body(n, "base"))
	}
	rebaseCommitAll(r, r.repo, "files")
	r.git(r.wt, "reset", "-q", "--hard", "main")
	for _, n := range names {
		r.write(r.repo, n, body(n, "main"))
	}
	rebaseCommitAll(r, r.repo, "main changes")

	r.write(r.wt, "changed.txt", body("changed.txt", "branch"))
	r.git(r.wt, "rm", "-q", "deleted.txt")
	r.git(r.wt, "mv", "renamed.txt", "moved.txt")
	r.write(r.wt, "moved.txt", body("renamed.txt", "branch moved"))
	rebaseCommitAll(r, r.wt, "branch changes")

	got, err := rebaseRun(r)
	slices.Sort(got)
	if want := []string{"changed.txt", "deleted.txt", "moved.txt"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("Rebase: %q, %v, want %q", got, err, want)
	}
	if !r.rebasing() {
		t.Error("the rebase was not left in progress")
	}
}

func TestF19_rebaseRefusesADirtyWorktreeAndABusySession(t *testing.T) {
	r := newRebaseRig(t)
	head := rebaseHead(r)
	unchanged := func() {
		t.Helper()
		if rebaseHead(r) != head || r.rebasing() || r.get().Detail.Commit != "" {
			t.Error("a refused rebase changed something")
		}
	}

	for _, state := range []session.State{session.StateWorking, session.StateAwaitingApproval} {
		r.sessions.v.State = state
		_, err := rebaseRun(r)
		rebaseRefused(t, err, "failed_precondition", "still working")
		unchanged()
	}
	r.sessions.v.State = session.StateAwaitingInput

	r.write(r.wt, resolveFile, "edited\n")
	_, err := rebaseRun(r)
	rebaseRefused(t, err, "failed_precondition", "1 uncommitted file.")
	r.write(r.wt, "new.txt", "new\n")
	_, err = rebaseRun(r)
	rebaseRefused(t, err, "failed_precondition", "2 uncommitted files.")
	unchanged()
}

func TestF19_rebaseWithNothingToLand(t *testing.T) {
	for name, set := range map[string]func(r *resolveRig){
		"no commits": func(*resolveRig) {},
		"changes that cancel out": func(r *resolveRig) {
			r.write(r.wt, "one.txt", "one\n")
			rebaseCommitAll(r, r.wt, "add one")
			r.git(r.wt, "rm", "-q", "one.txt")
			rebaseCommitAll(r, r.wt, "remove one")
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRebaseRig(t)
			set(r)
			head, files := rebaseHead(r), rebaseFiles(r)
			_, err := rebaseRun(r)
			rebaseRefused(t, err, "failed_precondition", "This session has no changes to land.")
			rebaseRestored(r, head, files)
		})
	}
}
