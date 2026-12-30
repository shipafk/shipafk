package worktree

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/git"
)

// snapFiles is every file of dir with its content, the git folder left out.
func snapFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.Name() == ".git" {
			if e.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if e.IsDir() {
			return nil
		}
		b, err := os.ReadFile(p)
		rel, _ := filepath.Rel(dir, p)
		out[filepath.ToSlash(rel)] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func snapSame(t *testing.T, what string, got, want map[string]string) {
	t.Helper()
	for name, content := range want {
		if g, ok := got[name]; !ok || g != content {
			t.Errorf("%s: %s = %q (there: %v), want %q", what, name, g, ok, content)
		}
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			t.Errorf("%s: %s is there and should not be", what, name)
		}
	}
}

func snapTake(t *testing.T, s *Service, dir string) string {
	t.Helper()
	c, err := s.Snapshot(t.Context(), dir)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	return c
}

func snapTree(t *testing.T) (*Service, Project, Tree) {
	t.Helper()
	s, p := treeService(t), treeProject(t)
	treeCommit(t, p.Dir, "src/a.txt", "a")
	treeWrite(t, filepath.Join(p.Dir, ".gitignore"), ".env\nbuild/\n")
	treeGit(t, p.Dir, "add", "-A")
	treeGit(t, p.Dir, "commit", "-q", "-m", "ignore")
	return s, p, treeCreate(t, s, p, "snap", "")
}

func TestF39_1_restoreBringsBackEveryKindOfChange(t *testing.T) {
	s, _, tree := snapTree(t)
	d := tree.Dir
	treeWrite(t, filepath.Join(d, "src/a.txt"), "changed, not staged\n")
	treeWrite(t, filepath.Join(d, "new.txt"), "untracked\n")
	treeWrite(t, filepath.Join(d, ".env"), "SECRET=1\n")
	treeWrite(t, filepath.Join(d, "staged.txt"), "staged\n")
	treeGit(t, d, "add", "staged.txt")
	before, status := snapFiles(t, d), treeGit(t, d, "status", "--porcelain")
	then := snapTake(t, s, d)
	snapSame(t, "after the snapshot", snapFiles(t, d), before)
	if got := treeGit(t, d, "status", "--porcelain"); got != status {
		t.Errorf("a snapshot changed the status from\n%s\nto\n%s", status, got)
	}

	// The next turn edits, deletes, renames, adds and commits.
	treeWrite(t, filepath.Join(d, "src/a.txt"), "second turn\n")
	if err := os.Remove(filepath.Join(d, "README.txt")); err != nil {
		t.Fatal(err)
	}
	treeGit(t, d, "mv", "staged.txt", "moved.txt")
	treeCommit(t, d, "deep/er/late.txt", "late")
	treeWrite(t, filepath.Join(d, ".env"), "SECRET=2\n")
	treeWrite(t, filepath.Join(d, "build/out"), "ignored\n")
	after, head := snapFiles(t, d), treeGit(t, d, "rev-parse", "HEAD")

	now := snapTake(t, s, d)
	n, err := s.Restore(t.Context(), d, now, then)
	if err != nil || n == 0 {
		t.Fatalf("Restore = %d, %v", n, err)
	}
	// What git ignores belongs to nobody's turn and stays as it is.
	want := map[string]string{".env": "SECRET=2\n", "build/out": "ignored\n"}
	for k, v := range before {
		if k != ".env" {
			want[k] = v
		}
	}
	snapSame(t, "after the rewind", snapFiles(t, d), want)
	if got := treeGit(t, d, "rev-parse", "HEAD"); got == head {
		t.Error("the commit of the second turn is still on the branch")
	}
	if b := treeGit(t, d, "symbolic-ref", "--short", "HEAD"); b != tree.Branch {
		t.Errorf("the worktree is on %q, want %q", b, tree.Branch)
	}

	// The undo: the state before the rewind, with its commit.
	again := snapTake(t, s, d)
	if _, err := s.Restore(t.Context(), d, again, now); err != nil {
		t.Fatalf("undo: %v", err)
	}
	snapSame(t, "after the undo", snapFiles(t, d), after)
	if got := treeGit(t, d, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD after the undo = %s, want %s", got, head)
	}
}

func TestF39_snapshotHoldsNoIgnoredAndNoLargeFile(t *testing.T) {
	s, _, tree := snapTree(t)
	treeWrite(t, filepath.Join(tree.Dir, ".env"), "SECRET=1\n")
	treeWrite(t, filepath.Join(tree.Dir, "small.bin"), "x")
	if err := os.WriteFile(filepath.Join(tree.Dir, "large.bin"), bytes.Repeat([]byte("x"), maxSnapshotFile+1), 0o644); err != nil {
		t.Fatal(err)
	}
	c := snapTake(t, s, tree.Dir)
	names := strings.Fields(treeGit(t, tree.Dir, "ls-tree", "-r", "--name-only", c))
	got := strings.Join(names, " ")
	if strings.Contains(got, ".env") || strings.Contains(got, "large.bin") || !strings.Contains(got, "small.bin") {
		t.Errorf("the snapshot holds %q, want small.bin and neither .env nor large.bin", got)
	}
	// A large file that nobody tracks is left alone by a rewind.
	treeWrite(t, filepath.Join(tree.Dir, "later.txt"), "later\n")
	if _, err := s.Restore(t.Context(), tree.Dir, snapTake(t, s, tree.Dir), c); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(tree.Dir, "large.bin")); err != nil {
		t.Errorf("the rewind removed the large file: %v", err)
	}
	treeGone(t, filepath.Join(tree.Dir, "later.txt"))
}

func TestF39_6_aRebasedBranchIsRefused(t *testing.T) {
	s, p, tree := snapTree(t)
	treeCommit(t, tree.Dir, "mine.txt", "mine")
	then := snapTake(t, s, tree.Dir)
	treeCommit(t, p.Dir, "theirs.txt", "theirs")
	treeGit(t, tree.Dir, "rebase", "-q", "main")
	files := snapFiles(t, tree.Dir)
	_, err := s.Restore(t.Context(), tree.Dir, snapTake(t, s, tree.Dir), then)
	if msg := treeRefused(t, err, "failed_precondition"); !strings.Contains(msg, "rebased") {
		t.Errorf("the refusal says %q", msg)
	}
	snapSame(t, "after the refusal", snapFiles(t, tree.Dir), files)
}

func TestF39_anUnfinishedMergeIsRefused(t *testing.T) {
	s, p, tree := snapTree(t)
	then := snapTake(t, s, tree.Dir)
	treeCommit(t, tree.Dir, "src/a.txt", "ours")
	treeCommit(t, p.Dir, "src/a.txt", "theirs")
	if _, err := s.cfg.Git.Run(t.Context(), git.Cmd{Dir: tree.Dir, Sub: "merge", Args: []string{"main"}, Author: snapshotAuthor}); err == nil {
		t.Fatal("the merge has no conflict")
	}
	_, err := s.Restore(t.Context(), tree.Dir, snapTake(t, s, tree.Dir), then)
	treeRefused(t, err, "failed_precondition")
}

func TestF39_anIgnoredFileInTheWayChangesNothing(t *testing.T) {
	s, _, tree := snapTree(t)
	treeWrite(t, filepath.Join(tree.Dir, "out"), "tracked later\n")
	then := snapTake(t, s, tree.Dir)
	if err := os.Remove(filepath.Join(tree.Dir, "out")); err != nil {
		t.Fatal(err)
	}
	treeWrite(t, filepath.Join(tree.Dir, ".gitignore"), "out\n")
	treeWrite(t, filepath.Join(tree.Dir, "out"), "mine, ignored\n")
	files := snapFiles(t, tree.Dir)
	_, err := s.Restore(t.Context(), tree.Dir, snapTake(t, s, tree.Dir), then)
	if err == nil {
		// Some versions of git treat an ignored file as expendable. This package must not.
		t.Fatalf("the ignored file was overwritten: %q", snapFiles(t, tree.Dir)["out"])
	}
	treeRefused(t, err, "failed_precondition")
	snapSame(t, "after the refusal", snapFiles(t, tree.Dir), files)
}

func TestF39_keptSnapshotsAreBoundedAndGoWithTheTree(t *testing.T) {
	s, p, tree := snapTree(t)
	c := snapTake(t, s, tree.Dir)
	for seq := int64(1); seq <= maxSnapshots+3; seq++ {
		if err := s.KeepSnapshot(t.Context(), tree.Dir, seq, c); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.SnapshotOf(t.Context(), tree.Dir, 3); err == nil {
		t.Error("the third snapshot is still there")
	}
	if got, err := s.SnapshotOf(t.Context(), tree.Dir, 4); err != nil || got != c {
		t.Errorf("SnapshotOf(4) = %q, %v; want %q", got, err, c)
	}
	if out := treeGit(t, p.Dir, "for-each-ref", "--format=%(refname)"); strings.Contains(out, "refs/worktree") {
		t.Errorf("the main checkout sees the snapshots:\n%s", out)
	}
	if err := s.Remove(t.Context(), p, tree, true); err != nil {
		t.Fatal(err)
	}
	if out := treeGit(t, p.Dir, "for-each-ref", "--format=%(refname)"); strings.Contains(out, "refs/worktree") {
		t.Errorf("snapshots are left after the removal:\n%s", out)
	}
}

func TestF39_3_aCopyHasTheFilesAndItsOwnBranch(t *testing.T) {
	s, p, tree := snapTree(t)
	treeCommit(t, tree.Dir, "done.txt", "done")
	treeWrite(t, filepath.Join(tree.Dir, "src/a.txt"), "half done\n")
	treeWrite(t, filepath.Join(tree.Dir, "new.txt"), "new\n")
	copied, err := s.CreateFrom(t.Context(), p, "01COPY", "snap copy", tree, snapTake(t, s, tree.Dir))
	if err != nil {
		t.Fatal(err)
	}
	snapSame(t, "the copy", snapFiles(t, copied.Dir), snapFiles(t, tree.Dir))
	if copied.Branch == tree.Branch || copied.BaseCommit != tree.BaseCommit || copied.BaseBranch != tree.BaseBranch {
		t.Errorf("the copy is %+v of %+v", copied, tree)
	}
	treeWrite(t, filepath.Join(copied.Dir, "new.txt"), "only here\n")
	if got := snapFiles(t, tree.Dir)["new.txt"]; got != "new\n" {
		t.Errorf("the original changed with the copy: %q", got)
	}
}

func TestF39_aLinkIsKeptAsALink(t *testing.T) {
	s, _, tree := snapTree(t)
	link := filepath.Join(tree.Dir, "link")
	if err := os.Symlink("README.txt", link); err != nil {
		if runtime.GOOS == "windows" {
			return // a link needs a privilege there
		}
		t.Fatal(err)
	}
	then := snapTake(t, s, tree.Dir)
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Restore(t.Context(), tree.Dir, snapTake(t, s, tree.Dir), then); err != nil {
		t.Fatal(err)
	}
	if got, err := os.Readlink(link); err != nil || got != "README.txt" {
		t.Errorf("the link is %q, %v", got, err)
	}
}
