package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/store"
)

const treeProjectID = "01PROJECT"

// treeGit runs the test's own git, apart from any user or system configuration.
func treeGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	pre := []string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}
	cmd := exec.Command("git", append(pre, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func treeWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func treeCommit(t *testing.T, dir, file, subject string) {
	t.Helper()
	treeWrite(t, filepath.Join(dir, file), subject+"\n")
	treeGit(t, dir, "add", "-A")
	treeGit(t, dir, "commit", "-q", "-m", subject)
}

func treeRunner(t *testing.T) *git.Runner {
	t.Helper()
	r, err := git.New(git.Options{Config: []git.ConfigPair{
		{Key: "core.fsmonitor", Value: "false"},
		{Key: "core.hooksPath", Value: os.DevNull},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// treeService returns a service that sees plenty of free disk.
func treeService(t *testing.T) *Service {
	t.Helper()
	s, err := New(Config{Git: treeRunner(t), DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	s.free = func(string) (uint64, error) { return 10 * minFreeDisk, nil }
	return s
}

// treeProject makes a repository on main with one commit.
func treeProject(t *testing.T) Project {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "main")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	treeGit(t, dir, "init", "-q", "-b", "main")
	treeCommit(t, dir, "README.txt", "first")
	return Project{ID: treeProjectID, Dir: dir, DefaultBranch: "main"}
}

func treeCreate(t *testing.T, s *Service, p Project, name, base string) Tree {
	t.Helper()
	tree, err := s.Create(t.Context(), p, "01SESSION", name, base)
	if err != nil {
		t.Fatalf("Create %q from %q: %v", name, base, err)
	}
	return tree
}

// treeSuffixes makes the service draw the given suffixes in order, repeating the last one.
func treeSuffixes(s *Service, suffixes ...string) {
	s.suffix = func() (string, error) {
		next := suffixes[0]
		if len(suffixes) > 1 {
			suffixes = suffixes[1:]
		}
		return next, nil
	}
}

func treeRefused(t *testing.T, err error, code string) string {
	t.Helper()
	var e *rpc.Error
	if !errors.As(err, &e) || e.DataCode != code {
		t.Fatalf("error %v, want the code %s", err, code)
	}
	return e.Message
}

func treeBranches(t *testing.T, repo string) []string {
	t.Helper()
	return strings.Fields(treeGit(t, repo, "for-each-ref", "--format=%(refname:short)", "refs/heads"))
}

func treeEntries(t *testing.T, repo string) int {
	t.Helper()
	return strings.Count("\n"+treeGit(t, repo, "worktree", "list", "--porcelain"), "\nworktree ")
}

func treeGone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s: %v, want it gone", path, err)
	}
}

func treeKept(t *testing.T, repo string, tree Tree) {
	t.Helper()
	if _, err := os.Stat(tree.Dir); err != nil {
		t.Errorf("the folder was not kept: %v", err)
	}
	if b := treeBranches(t, repo); !slices.Contains(b, tree.Branch) {
		t.Errorf("branches %v, want %s among them", b, tree.Branch)
	}
}

func TestF17_1_treesAndMainCheckoutDoNotSeeEachOther(t *testing.T) {
	s, p := treeService(t), treeProject(t)
	a := treeCreate(t, s, p, "Alpha", "")
	b := treeCreate(t, s, p, "Beta", "")

	head := treeGit(t, p.Dir, "rev-parse", "HEAD")
	for _, tree := range []Tree{a, b} {
		if tree.BaseBranch != "main" || tree.BaseCommit != head {
			t.Errorf("base %s at %s, want main at %s", tree.BaseBranch, tree.BaseCommit, head)
		}
		if !regexp.MustCompile("^" + regexp.QuoteMeta(brand.BranchPrefix) + `(alpha|beta)-[0-9a-f]{4}$`).MatchString(tree.Branch) {
			t.Errorf("branch %q", tree.Branch)
		}
		if got := filepath.Base(filepath.Dir(tree.Dir)); got != treeProjectID {
			t.Errorf("the folder of the tree is below %q, want the project id", got)
		}
	}

	treeCommit(t, a.Dir, "a.txt", "from a")
	treeWrite(t, filepath.Join(b.Dir, "b.txt"), "from b\n")
	treeWrite(t, filepath.Join(b.Dir, "README.txt"), "changed by b\n")

	for _, path := range []string{
		filepath.Join(a.Dir, "b.txt"), filepath.Join(b.Dir, "a.txt"),
		filepath.Join(p.Dir, "a.txt"), filepath.Join(p.Dir, "b.txt"),
	} {
		treeGone(t, path)
	}
	for _, dir := range []string{p.Dir, a.Dir} {
		if got, err := os.ReadFile(filepath.Join(dir, "README.txt")); err != nil || string(got) != "first\n" {
			t.Errorf("README.txt in %s: %q, %v", dir, got, err)
		}
	}
	if got := treeGit(t, p.Dir, "status", "--porcelain"); got != "" {
		t.Errorf("the main checkout is not clean: %q", got)
	}
	for _, c := range []struct {
		tree Tree
		want []string
	}{{a, []string{"a.txt"}}, {b, []string{"README.txt", "b.txt"}}} {
		got, err := s.Changed(t.Context(), c.tree)
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("Changed: %v, %v, want %v", got, err, c.want)
		}
	}
}

func TestChangedIsSortedUniqueAndSinceTheMergeBase(t *testing.T) {
	s, p := treeService(t), treeProject(t)
	tree := treeCreate(t, s, p, "work", "")
	treeCommit(t, tree.Dir, "z.txt", "committed")
	treeCommit(t, tree.Dir, "dir/c.txt", "committed too")
	treeWrite(t, filepath.Join(tree.Dir, "z.txt"), "changed again\n")
	treeWrite(t, filepath.Join(tree.Dir, "new", "untracked.txt"), "x\n")
	treeGit(t, tree.Dir, "config", "status.showUntrackedFiles", "no") // must not hide files
	treeCommit(t, p.Dir, "only-on-main.txt", "main moves on")

	got, err := s.Changed(t.Context(), tree)
	want := []string{"dir/c.txt", "new/untracked.txt", "z.txt"}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("Changed: %v, %v, want %v", got, err, want)
	}
}

func TestF17_5_unlandedCommitRefusesRemovalUntilForced(t *testing.T) {
	s, p := treeService(t), treeProject(t)
	tree := treeCreate(t, s, p, "work", "")
	treeCommit(t, tree.Dir, "a.txt", "add the limit")
	line := treeGit(t, tree.Dir, "log", "-1", "--format=%h %s")

	got, err := s.Unlanded(t.Context(), p, tree)
	if err != nil || !slices.Equal(got, []string{line}) {
		t.Fatalf("Unlanded: %v, %v, want %q", got, err, line)
	}
	msg := treeRefused(t, s.Remove(t.Context(), p, tree, false), "failed_precondition")
	if !strings.Contains(msg, line) {
		t.Errorf("the refusal %q does not list %q", msg, line)
	}
	treeKept(t, p.Dir, tree)

	if err := s.Remove(t.Context(), p, tree, true); err != nil {
		t.Fatalf("forced Remove: %v", err)
	}
	treeGone(t, tree.Dir)
	if b := treeBranches(t, p.Dir); !slices.Equal(b, []string{"main"}) {
		t.Errorf("branches %v, want main alone", b)
	}
	if n := treeEntries(t, p.Dir); n != 1 {
		t.Errorf("%d worktree entries, want 1", n)
	}
}

func TestUnlandedListsAtMostFifty(t *testing.T) {
	s, p := treeService(t), treeProject(t)
	tree := treeCreate(t, s, p, "work", "")
	for i := range maxUnlanded + 1 {
		treeGit(t, tree.Dir, "commit", "-q", "--allow-empty", "-m", fmt.Sprintf("step %d", i))
	}
	got, err := s.Unlanded(t.Context(), p, tree)
	if err != nil || len(got) != maxUnlanded {
		t.Errorf("Unlanded: %d commits, %v, want %d", len(got), err, maxUnlanded)
	}
}

func TestUncommittedFilesRefuseRemovalAndLandedWorkIsRemoved(t *testing.T) {
	s, p := treeService(t), treeProject(t)
	tree := treeCreate(t, s, p, "work", "")
	treeWrite(t, filepath.Join(tree.Dir, "one.txt"), "1\n")
	treeWrite(t, filepath.Join(tree.Dir, "two.txt"), "2\n")

	msg := treeRefused(t, s.Remove(t.Context(), p, tree, false), "failed_precondition")
	if !strings.Contains(msg, "Uncommitted files: 2.") {
		t.Errorf("the refusal %q does not count the files", msg)
	}
	treeKept(t, p.Dir, tree)

	treeGit(t, tree.Dir, "add", "-A")
	treeGit(t, tree.Dir, "commit", "-q", "-m", "both")
	treeGit(t, p.Dir, "merge", "-q", "--ff-only", tree.Branch)
	if err := s.Remove(t.Context(), p, tree, false); err != nil {
		t.Fatalf("Remove of landed work: %v", err)
	}
	treeGone(t, tree.Dir)
	if b := treeBranches(t, p.Dir); !slices.Equal(b, []string{"main"}) {
		t.Errorf("branches %v, want main alone", b)
	}
}

func TestCommitOnADetachedHeadRefusesRemoval(t *testing.T) {
	s, p := treeService(t), treeProject(t)
	tree := treeCreate(t, s, p, "work", "")
	treeGit(t, tree.Dir, "checkout", "-q", "--detach")
	treeCommit(t, tree.Dir, "a.txt", "on no branch")

	msg := treeRefused(t, s.Remove(t.Context(), p, tree, false), "failed_precondition")
	if !strings.Contains(msg, "on no branch") {
		t.Errorf("the refusal %q does not list the commit", msg)
	}
	treeKept(t, p.Dir, tree)
}

func TestRemoveOfATreeWhoseFolderIsGone(t *testing.T) {
	s, p := treeService(t), treeProject(t)
	tree := treeCreate(t, s, p, "work", "")
	if err := os.RemoveAll(tree.Dir); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove(t.Context(), p, tree, false); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if n := treeEntries(t, p.Dir); n != 1 {
		t.Errorf("%d worktree entries, want 1", n)
	}
}

func TestForceRemovesABrokenTree(t *testing.T) {
	s, p := treeService(t), treeProject(t)
	tree := treeCreate(t, s, p, "work", "")
	if err := os.Remove(filepath.Join(tree.Dir, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove(t.Context(), p, tree, true); err != nil {
		t.Fatalf("forced Remove: %v", err)
	}
	treeGone(t, tree.Dir)
	if n := treeEntries(t, p.Dir); n != 1 {
		t.Errorf("%d worktree entries, want 1", n)
	}
}

func TestF23_BeforeRemoveRunsOnlyWhenTheTreeGoes(t *testing.T) {
	s, p := treeService(t), treeProject(t)
	var calls []string
	var fail error
	s.cfg.BeforeRemove = func(_ context.Context, projectID, dir string) error {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("the folder is gone already: %v", err)
		}
		calls = append(calls, projectID+" "+dir)
		return fail
	}
	called := func(trees ...Tree) {
		t.Helper()
		var want []string
		for _, tree := range trees {
			want = append(want, p.ID+" "+tree.Dir)
		}
		if !slices.Equal(calls, want) {
			t.Errorf("calls %v, want %v", calls, want)
		}
		calls = nil
	}

	landed := treeCreate(t, s, p, "landed", "")
	if err := s.Remove(t.Context(), p, landed, false); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	called(landed)

	tree := treeCreate(t, s, p, "work", "")
	treeWrite(t, filepath.Join(tree.Dir, "new.txt"), "x\n")
	treeRefused(t, s.Remove(t.Context(), p, tree, false), "failed_precondition") // uncommitted
	called()
	treeGit(t, tree.Dir, "add", "-A")
	treeGit(t, tree.Dir, "commit", "-q", "-m", "not landed")
	treeRefused(t, s.Remove(t.Context(), p, tree, false), "failed_precondition") // unlanded
	called()

	fail = errors.New("not stopped")
	if err := s.Remove(t.Context(), p, tree, true); !errors.Is(err, fail) {
		t.Fatalf("Remove: %v, want the error of BeforeRemove", err)
	}
	treeKept(t, p.Dir, tree)
	called(tree)

	fail = nil
	if err := s.Remove(t.Context(), p, tree, true); err != nil {
		t.Fatalf("forced Remove: %v", err)
	}
	treeGone(t, tree.Dir)
	called(tree)
}

func TestRemoveRefusesAFolderOutsideTheProject(t *testing.T) {
	s, p := treeService(t), treeProject(t)
	tree := treeCreate(t, s, p, "work", "")
	root := filepath.Dir(tree.Dir)
	other := p
	other.ID = "01OTHER"
	treeCreate(t, s, other, "work", "") // so the other project has its folder

	for name, c := range map[string]struct {
		p   Project
		dir string
	}{
		"the main checkout":    {p, p.Dir},
		"the project's folder": {p, root},
		"dot-dot":              {p, tree.Dir + string(filepath.Separator) + ".." + string(filepath.Separator) + ".."},
		"below a tree":         {p, filepath.Join(tree.Dir, "sub")},
		"another project":      {other, tree.Dir},
		"a relative path":      {p, "work"},
	} {
		bad := tree
		bad.Dir = c.dir
		for _, force := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s force=%v", name, force), func(t *testing.T) {
				treeRefused(t, s.Remove(t.Context(), c.p, bad, force), "permission_denied")
			})
		}
	}
	bad := tree
	bad.Branch = "main"
	treeRefused(t, s.Remove(t.Context(), p, bad, true), "permission_denied")
	treeKept(t, p.Dir, tree)
}

func TestNameClashesGetANewSuffix(t *testing.T) {
	s, p := treeService(t), treeProject(t)
	treeGit(t, p.Dir, "branch", brand.BranchPrefix+"work-aaaa")
	treeSuffixes(s, "aaaa", "bbbb", "cccc", "dddd")

	// A branch clash draws again.
	first := treeCreate(t, s, p, "work", "")
	if first.Branch != brand.BranchPrefix+"work-bbbb" || filepath.Base(first.Dir) != "work-bbbb" {
		t.Errorf("first tree %+v, want the second suffix", first)
	}
	second := treeCreate(t, s, p, "work", "")
	if second.Branch != brand.BranchPrefix+"work-cccc" || filepath.Base(second.Dir) != "work" {
		t.Errorf("second tree %+v, want the folder that is free", second)
	}
	// A folder clash gives the folder the suffix too.
	third := treeCreate(t, s, p, "work", "")
	if third.Branch != brand.BranchPrefix+"work-dddd" || filepath.Base(third.Dir) != "work-dddd" {
		t.Errorf("third tree %+v, want a folder with the suffix", third)
	}
}

func TestStaleRegistrationGetsANewFolder(t *testing.T) {
	s, p := treeService(t), treeProject(t)
	treeSuffixes(s, "aaaa", "bbbb", "cccc")
	first := treeCreate(t, s, p, "work", "")
	if err := os.RemoveAll(first.Dir); err != nil {
		t.Fatal(err)
	}
	second := treeCreate(t, s, p, "work", "")
	if second.Dir == first.Dir {
		t.Errorf("the folder %s is still registered and was used again", second.Dir)
	}
	// The attempt that clashed on the folder leaves no branch behind.
	want := []string{"main", first.Branch, second.Branch}
	slices.Sort(want)
	if b := treeBranches(t, p.Dir); !slices.Equal(b, want) {
		t.Errorf("branches %v, want %v", b, want)
	}
}

func TestFiveClashesAreRefused(t *testing.T) {
	s, p := treeService(t), treeProject(t)
	treeGit(t, p.Dir, "branch", brand.BranchPrefix+"work-aaaa")
	draws := 0
	s.suffix = func() (string, error) { draws++; return "aaaa", nil }

	_, err := s.Create(t.Context(), p, "01SESSION", "work", "")
	treeRefused(t, err, "failed_precondition")
	if draws != nameAttempts {
		t.Errorf("%d suffixes drawn, want %d", draws, nameAttempts)
	}
}

func TestLessThanOneGiBFreeIsRefused(t *testing.T) {
	s, p := treeService(t), treeProject(t)
	s.free = func(string) (uint64, error) { return minFreeDisk - 1, nil }

	_, err := s.Create(t.Context(), p, "01SESSION", "work", "")
	treeRefused(t, err, "resource_exhausted")
	treeGone(t, filepath.Join(s.cfg.DataDir, worktreesDir))
	if b := treeBranches(t, p.Dir); !slices.Equal(b, []string{"main"}) {
		t.Errorf("branches %v, want main alone", b)
	}

	s.free = func(string) (uint64, error) { return minFreeDisk, nil }
	treeCreate(t, s, p, "work", "")
}

func TestFreeDiskReadsTheSystem(t *testing.T) {
	if free, err := freeDisk(t.TempDir()); err != nil || free == 0 {
		t.Errorf("freeDisk: %d, %v", free, err)
	}
}

func TestUnsafeNamesGiveASafeSlug(t *testing.T) {
	long := strings.Repeat("a", 39) + " tail"
	for name, want := range map[string]string{
		"":                  "session",
		"...":               "session",
		"..":                "session",
		"../../etc/passwd":  "etc-passwd",
		`..\..\windows`:     "windows",
		"/":                 "session",
		"Привет мир":        "session",
		"日本語":               "session",
		"café":              "caf",
		"Fix  THE bug #12!": "fix-the-bug-12",
		"--force":           "force",
		"a.lock":            "a-lock",
		"CON":               "session-con",
		"lpt1":              "session-lpt1",
		long:                strings.Repeat("a", 39),
	} {
		if got := treeSlug(name); got != want {
			t.Errorf("treeSlug(%q) = %q, want %q", name, got, want)
		}
	}

	s, p := treeService(t), treeProject(t)
	root, err := filepath.EvalSymlinks(s.cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	root = filepath.Join(root, worktreesDir, treeProjectID)
	for _, name := range []string{"..", "../../x", "日本語", "CON"} {
		tree := treeCreate(t, s, p, name, "")
		if filepath.Dir(tree.Dir) != root {
			t.Errorf("name %q: folder %s is not directly below %s", name, tree.Dir, root)
		}
	}
}

func TestRepositoryHooksDoNotRun(t *testing.T) {
	s, p := treeService(t), treeProject(t)
	marker := filepath.ToSlash(filepath.Join(t.TempDir(), "ran"))
	hook := filepath.Join(p.Dir, ".git", "hooks", "post-checkout")
	treeWrite(t, hook, "#!/bin/sh\necho ran > '"+marker+"'\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	treeCreate(t, s, p, "work", "")
	treeGone(t, marker)
}

func TestRepositoryWithoutCommitsIsRefused(t *testing.T) {
	s := treeService(t)
	dir := t.TempDir()
	if err := s.cfg.Git.Init(t.Context(), dir, "main"); err != nil {
		t.Fatal(err)
	}
	p := Project{ID: treeProjectID, Dir: dir, DefaultBranch: "main"}

	for _, base := range []string{"", "main", "nowhere"} {
		_, err := s.Create(t.Context(), p, "01SESSION", "work", base)
		msg := treeRefused(t, err, "failed_precondition")
		if msg != "This project has no commits yet. Make a first commit, then start a session." {
			t.Errorf("base %q: message %q", base, msg)
		}
	}
	if b := treeBranches(t, dir); len(b) != 0 {
		t.Errorf("branches %v, want none", b)
	}
	if n := treeEntries(t, dir); n != 1 {
		t.Errorf("%d worktree entries, want 1", n)
	}
	treeGone(t, filepath.Join(s.cfg.DataDir, worktreesDir))
}

func TestMissingDefaultBranchNeedsANamedBase(t *testing.T) {
	for name, def := range map[string]string{"empty": "", "gone": "trunk"} {
		t.Run(name, func(t *testing.T) {
			s, p := treeService(t), treeProject(t)
			p.DefaultBranch = def

			_, err := s.Create(t.Context(), p, "01SESSION", "work", "")
			msg := treeRefused(t, err, "failed_precondition")
			if msg != "This project's default branch was not found. Choose a base branch, then start a session." {
				t.Errorf("message %q", msg)
			}
			treeGone(t, filepath.Join(s.cfg.DataDir, worktreesDir))

			tree := treeCreate(t, s, p, "work", "main")
			if tree.BaseBranch != "main" || tree.BaseCommit != treeGit(t, p.Dir, "rev-parse", "main") {
				t.Errorf("tree %+v, want it based on main", tree)
			}
		})
	}
}

func TestUnknownNamedBaseIsInvalid(t *testing.T) {
	s, p := treeService(t), treeProject(t)
	for _, base := range []string{"nowhere", "--all", "ma\x00in"} {
		_, err := s.Create(t.Context(), p, "01SESSION", "work", base)
		msg := treeRefused(t, err, "invalid_argument")
		if msg != "The base branch was not found in this project." {
			t.Errorf("base %q: message %q", base, msg)
		}
	}
	treeGone(t, filepath.Join(s.cfg.DataDir, worktreesDir))
}

func TestCancelledCreateIsNotReportedAsNoCommits(t *testing.T) {
	s, p := treeService(t), treeProject(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.Create(ctx, p, "01SESSION", "work", ""); !errors.Is(err, context.Canceled) {
		t.Errorf("Create: %v, want the context's error", err)
	}
}

func TestDefaultBranchGoneLater(t *testing.T) {
	s, p := treeService(t), treeProject(t)
	tree := treeCreate(t, s, p, "work", "")
	treeGit(t, p.Dir, "branch", "-m", "main", "renamed")

	got, err := s.Unlanded(t.Context(), p, tree)
	msg := treeRefused(t, err, "failed_precondition")
	if got != nil || msg != "This project's default branch was not found, so unlanded commits cannot be checked." {
		t.Errorf("Unlanded: %v, %q", got, msg)
	}
	treeRefused(t, s.Remove(t.Context(), p, tree, false), "failed_precondition")
	treeKept(t, p.Dir, tree)

	if err := s.Remove(t.Context(), p, tree, true); err != nil {
		t.Fatalf("forced Remove: %v", err)
	}
	treeGone(t, tree.Dir)
	if b := treeBranches(t, p.Dir); slices.Contains(b, tree.Branch) {
		t.Errorf("branches %v, want %s gone", b, tree.Branch)
	}
}

func TestSweepPrunesEveryProject(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s := treeService(t)
	s.cfg.DB = db

	var projects []Project
	for i, id := range []string{"01ONE", "01TWO"} {
		p := treeProject(t)
		p.ID = id
		if _, err := db.Exec(`INSERT INTO projects(id, slug, name, path, default_branch, created_at) VALUES (?,?,?,?,?,?)`,
			id, fmt.Sprintf("p%d", i), id, p.Dir, "main", 0); err != nil {
			t.Fatal(err)
		}
		tree := treeCreate(t, s, p, "work", "")
		if err := os.RemoveAll(tree.Dir); err != nil {
			t.Fatal(err)
		}
		projects = append(projects, p)
	}
	// A project whose checkout is gone does not stop the others.
	if _, err := db.Exec(`INSERT INTO projects(id, slug, name, path, default_branch, created_at) VALUES (?,?,?,?,?,?)`,
		"01GONE", "gone", "gone", filepath.Join(t.TempDir(), "gone"), "main", 0); err != nil {
		t.Fatal(err)
	}

	if err := s.Sweep(t.Context()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	for _, p := range projects {
		if n := treeEntries(t, p.Dir); n != 1 {
			t.Errorf("project %s: %d worktree entries, want 1", p.ID, n)
		}
	}
}
