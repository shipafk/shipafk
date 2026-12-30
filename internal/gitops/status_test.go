package gitops

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/rpc"
)

type statusNotifier struct{}

func (statusNotifier) Notify(context.Context, string, any, rpc.Audience) {}

// statusRig is a service whose one project is a fresh repository. Only the root "main" is
// used, so the database is never read.
type statusRig struct {
	t   *testing.T
	svc *Service
	dir string
}

func newStatusRig(t *testing.T) statusRig {
	t.Helper()
	rig := statusRig{t: t, dir: t.TempDir()}
	svc, err := New(Config{
		DB: &sql.DB{}, Clock: clock.Real{}, IDs: id.NewGenerator(time.Now), Jobs: &job.Registry{},
		Notifier: statusNotifier{},
		Project:  func(context.Context, string) (string, error) { return rig.dir, nil },
		Env:      func(context.Context, string) (map[string]string, error) { return nil, nil },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	rig.svc = svc
	rig.git("init", "-b", "main")
	return rig
}

// try runs git in the repository, with no system or global configuration.
func (r statusRig) try(args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = r.dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "LC_ALL=C",
		"GIT_AUTHOR_NAME=Ravi", "GIT_AUTHOR_EMAIL=ravi@example.com",
		"GIT_COMMITTER_NAME=Ravi", "GIT_COMMITTER_EMAIL=ravi@example.com")
	return cmd.Output()
}

func (r statusRig) git(args ...string) []byte {
	r.t.Helper()
	out, err := r.try(args...)
	if err != nil {
		r.t.Fatalf("git %s: %v", args[0], err)
	}
	return out
}

func (r statusRig) write(name, content string) {
	r.t.Helper()
	p := filepath.Join(r.dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r statusRig) commit() {
	r.t.Helper()
	r.git("add", "-A")
	r.git("commit", "-m", "change")
}

func statusRequest(t *testing.T, params map[string]any) *rpc.Request {
	t.Helper()
	params["project_id"], params["root"] = "project-1", "main"
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	return &rpc.Request{Params: raw}
}

func (r statusRig) status() statusReport {
	r.t.Helper()
	res, err := r.svc.status(context.Background(), statusRequest(r.t, map[string]any{}))
	if err != nil {
		r.t.Fatalf("git.status: %v", err)
	}
	return res.(statusReport)
}

func (r statusRig) diff(path string, staged bool) diffReport {
	r.t.Helper()
	res, err := r.svc.diff(context.Background(), statusRequest(r.t, map[string]any{"path": path, "staged": staged}))
	if err != nil {
		r.t.Fatalf("git.diff %q: %v", path, err)
	}
	return res.(diffReport)
}

// statusEntries is each file as "XY path".
func statusEntries(report statusReport) []string {
	out := []string{}
	for _, f := range report.Files {
		out = append(out, f.Index+f.Worktree+" "+f.Path)
	}
	return out
}

func statusBranch(report statusReport) string {
	if report.Branch == nil {
		return "<null>"
	}
	return *report.Branch
}

// statusFlat is a diff as git prints its hunks: each header, then each marked line.
func statusFlat(report diffReport) []string {
	out := []string{}
	for _, h := range report.Hunks {
		out = append(out, h.Header)
		for _, l := range h.Lines {
			out = append(out, l.T+l.S)
		}
	}
	return out
}

// printed is the hunk part of what git itself prints.
func (r statusRig) printed(args ...string) []string {
	r.t.Helper()
	out, err := r.try(append([]string{"diff", "--no-color", "-U3", "-M"}, args...)...)
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1) { // --no-index exits 1
		r.t.Fatalf("git diff: %v", err)
	}
	lines := []string{}
	in := false
	for _, l := range strings.Split(strings.TrimSuffix(string(out), "\n"), "\n") {
		switch {
		case strings.HasPrefix(l, "@@"):
			in = true
		case strings.HasPrefix(l, "diff "):
			in = false
		}
		if in && !strings.HasPrefix(l, `\`) {
			lines = append(lines, l)
		}
	}
	return lines
}

func TestF18_statusParsesEveryKindOfEntry(t *testing.T) {
	const h = "0123456789012345678901234567890123456789"
	one := "N... 100644 100644 100644 " + h + " " + h
	out := strings.Join([]string{
		"# branch.oid " + h,
		"# branch.head feature/x",
		"# branch.upstream origin/feature/x",
		"# branch.ab +2 -3",
		"1 .M " + one + " with space.txt",
		"1 A. " + one + ` "quoted" 'name'.txt`,
		"1 D. " + one + " line\nbreak.txt",
		"2 R. " + one + " R100 новое имя.txt", "старое имя.txt",
		"u UU N... 100644 100644 100644 100644 " + h + " " + h + " " + h + " 衝突 ファイル.txt",
		"? ? starts like a record.txt",
		"! ignored.txt",
		"",
	}, "\x00")
	report := parseStatus([]byte(out))
	if statusBranch(report) != "feature/x" || report.Ahead != 2 || report.Behind != 3 {
		t.Errorf("branch %q ahead %d behind %d", statusBranch(report), report.Ahead, report.Behind)
	}
	want := []string{
		`A  "quoted" 'name'.txt`,
		"?? ? starts like a record.txt",
		"D  line\nbreak.txt",
		" M with space.txt",
		"R  новое имя.txt",
		"UU 衝突 ファイル.txt",
	}
	if got := statusEntries(report); !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	for _, f := range report.Files {
		if f.Index == "R" && f.orig != "старое имя.txt" {
			t.Errorf("old path %q", f.orig)
		}
	}
}

func TestF18_statusDropsACutRecord(t *testing.T) {
	report := parseStatus([]byte("? a\x00? b"))
	if got := statusEntries(report); !slices.Equal(got, []string{"?? a"}) {
		t.Errorf("got %q", got)
	}
}

func TestF18_statusOfARepositoryWithUnusualNames(t *testing.T) {
	rig := newStatusRig(t)
	names := []string{"with space.txt", "dir/αβγ 日本語.txt"}
	if runtime.GOOS != "windows" { // Windows allows neither in a file name
		names = append(names, `qu"ote's.txt`, "new\nline.txt")
	}
	for _, n := range names {
		rig.write(n, "one\n")
	}
	slices.Sort(names)

	untracked := rig.status()
	var want []string
	for _, n := range names {
		want = append(want, "?? "+n)
	}
	if got := statusEntries(untracked); !slices.Equal(got, want) {
		t.Errorf("untracked: got %q, want %q", got, want)
	}

	rig.commit()
	for _, n := range names {
		rig.write(n, "two\n")
	}
	want = nil
	for _, n := range names {
		want = append(want, " M "+n)
	}
	if got := statusEntries(rig.status()); !slices.Equal(got, want) {
		t.Errorf("changed: got %q, want %q", got, want)
	}
}

func TestF18_statusWithoutCommitsAndWithADetachedHead(t *testing.T) {
	rig := newStatusRig(t)
	rig.write("a.txt", "one\n")
	rig.git("add", "a.txt")

	unborn := rig.status()
	if statusBranch(unborn) != "main" || unborn.Ahead != 0 || unborn.Behind != 0 {
		t.Errorf("unborn: branch %q ahead %d behind %d", statusBranch(unborn), unborn.Ahead, unborn.Behind)
	}
	if got := statusEntries(unborn); !slices.Equal(got, []string{"A  a.txt"}) {
		t.Errorf("unborn: got %q", got)
	}
	if d := rig.diff("a.txt", true); !slices.Equal(statusFlat(d), rig.printed("--cached", "--", "a.txt")) {
		t.Error("unborn: the staged diff differs from git")
	}

	rig.commit()
	rig.git("checkout", "--detach")
	detached := rig.status()
	if detached.Branch != nil || len(detached.Files) != 0 {
		t.Errorf("detached: branch %q, files %q", statusBranch(detached), statusEntries(detached))
	}
}

func TestF18_statusCountsAheadAndBehind(t *testing.T) {
	rig := newStatusRig(t)
	rig.write("a.txt", "one\n")
	rig.commit()
	rig.git("branch", "base")
	rig.git("commit", "--allow-empty", "-m", "ahead")
	rig.git("branch", "--set-upstream-to=base")
	if got := rig.status(); got.Ahead != 1 || got.Behind != 0 {
		t.Errorf("ahead %d behind %d, want 1 and 0", got.Ahead, got.Behind)
	}
	rig.git("checkout", "base")
	rig.git("branch", "--set-upstream-to=main")
	if got := rig.status(); got.Ahead != 0 || got.Behind != 1 {
		t.Errorf("ahead %d behind %d, want 0 and 1", got.Ahead, got.Behind)
	}
}

func TestF18_statusAndDiffWithAMergeInProgress(t *testing.T) {
	rig := newStatusRig(t)
	rig.write("a.txt", "base\n")
	rig.commit()
	rig.git("checkout", "-b", "other")
	rig.write("a.txt", "theirs\n")
	rig.commit()
	rig.git("checkout", "main")
	rig.write("a.txt", "ours\n")
	rig.commit()
	if _, err := rig.try("merge", "other"); err == nil {
		t.Fatal("the merge did not conflict")
	}

	report := rig.status()
	if statusBranch(report) != "main" || !slices.Equal(statusEntries(report), []string{"UU a.txt"}) {
		t.Errorf("branch %q, files %q", statusBranch(report), statusEntries(report))
	}
	d := rig.diff("a.txt", false)
	if len(d.Hunks) != 1 {
		t.Fatalf("%d hunks, want 1", len(d.Hunks))
	}
	added := map[string]bool{}
	for _, l := range d.Hunks[0].Lines {
		if l.T == "+" {
			added[l.S] = true
		}
	}
	if !added["ours"] || !added["theirs"] || !added["======="] {
		t.Error("the conflict diff does not add both sides and the separator")
	}
	if staged := rig.diff("a.txt", true); len(staged.Hunks) != 0 {
		t.Errorf("staged: %d hunks, want none", len(staged.Hunks))
	}
}

func TestF18_cleanCountsUntrackedFiles(t *testing.T) {
	rig := newStatusRig(t)
	clean := func() bool {
		t.Helper()
		ok, err := rig.svc.Clean(context.Background(), rig.dir)
		if err != nil {
			t.Fatalf("Clean: %v", err)
		}
		return ok
	}
	rig.write("a.txt", "one\n")
	rig.commit()
	if !clean() {
		t.Error("a committed checkout is not clean")
	}
	rig.write("new.txt", "one\n")
	if clean() {
		t.Error("an untracked file counts as clean")
	}
	if _, err := rig.svc.Clean(context.Background(), t.TempDir()); err == nil {
		t.Error("a folder that is no repository was answered")
	}
}

func TestF18_diffMatchesWhatGitPrints(t *testing.T) {
	rig := newStatusRig(t)
	var long strings.Builder
	for i := range 40 {
		fmt.Fprintf(&long, "line %d\n", i)
	}
	base := long.String()
	edited := strings.Replace(strings.Replace(base, "line 2\n", "second\n", 1), "line 30\n", "", 1)
	rig.write("changed.txt", base)
	rig.write("staged.txt", base)
	rig.write("gone.txt", "one\ntwo\n")
	rig.write("removed.txt", "nothing like the others\n") // or git pairs it as a rename
	rig.write("old name.txt", base+"renamed\n")
	rig.write("bin.dat", "a\x00b")
	rig.commit()

	rig.write("changed.txt", edited)
	rig.write("staged.txt", edited)
	rig.git("add", "staged.txt")
	if err := os.Remove(filepath.Join(rig.dir, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	rig.git("rm", "-q", "removed.txt")
	rig.git("mv", "old name.txt", "new name.txt")
	rig.write("new name.txt", strings.Replace(base+"renamed\n", "line 5\n", "five\n", 1))
	rig.git("add", "new name.txt")
	rig.write("added.txt", "one\ntwo")
	rig.git("add", "added.txt")
	rig.write("untracked.txt", "one\ntwo")
	rig.write("bin.dat", "a\x00c")
	rig.write("new.dat", "\x00")

	for _, c := range []struct {
		path   string
		staged bool
		args   []string
	}{
		{"changed.txt", false, []string{"--", "changed.txt"}},
		{"staged.txt", true, []string{"--cached", "--", "staged.txt"}},
		{"gone.txt", false, []string{"--", "gone.txt"}},
		{"removed.txt", true, []string{"--cached", "--", "removed.txt"}},
		{"new name.txt", true, []string{"--cached", "--", "old name.txt", "new name.txt"}},
		{"added.txt", true, []string{"--cached", "--", "added.txt"}},
		{"untracked.txt", false, []string{"--no-index", "--", "/dev/null", "untracked.txt"}},
	} {
		d := rig.diff(c.path, c.staged)
		want := rig.printed(c.args...)
		if len(want) == 0 {
			t.Fatalf("%s: git printed no hunk", c.path)
		}
		if got := statusFlat(d); d.Binary || !slices.Equal(got, want) {
			t.Errorf("%s: got %d lines (binary %v), git printed %d, or they differ", c.path, len(got), d.Binary, len(want))
		}
	}

	for _, path := range []string{"bin.dat", "new.dat"} {
		if d := rig.diff(path, false); !d.Binary || d.Hunks == nil || len(d.Hunks) != 0 {
			t.Errorf("%s: binary %v with %d hunks", path, d.Binary, len(d.Hunks))
		}
	}
	// No change on that side, no such file, and a name that is a pattern: no hunks.
	type none struct {
		path   string
		staged bool
	}
	empty := []none{{"changed.txt", true}, {"untracked.txt", true}, {"none.txt", false}, {".", false}}
	if runtime.GOOS != "windows" { // '*' is not a valid file name there, so it is refused
		empty = append(empty, none{"*.txt", false})
	}
	for _, c := range empty {
		if d := rig.diff(c.path, c.staged); d.Hunks == nil || len(d.Hunks) != 0 || d.Binary {
			t.Errorf("%s staged %v: %d hunks, binary %v", c.path, c.staged, len(d.Hunks), d.Binary)
		}
	}
}

// git reads a copy of a file it knows, which must not show in the diff.
func TestF18_diffOfACopyIsThatOfTheFile(t *testing.T) {
	rig := newStatusRig(t)
	long := strings.Repeat("a line of text\n", maxReadOutput/15+1000)
	rig.write("sub/long.txt", long)
	rig.write("sub/win.txt", "one\ntwo\nthree\n")
	rig.write("sub/run.sh", "one\n")
	rig.git("-c", "protocol.file.allow=always", "submodule", "add", "-q", moduleSource(t), "lib")
	links := os.Symlink("sub/run.sh", filepath.Join(rig.dir, "link")) == nil
	rig.commit()

	rig.write("sub/long.txt", "first\n"+long)
	// The rule is not committed: it counts because it is there.
	rig.write(".gitattributes", "win.txt text eol=crlf\n")
	rig.write("sub/win.txt", "one\r\n2\r\nthree\r\n")
	rig.write("sub/run.sh", "one\ntwo\n")
	if err := os.Chmod(filepath.Join(rig.dir, "sub", "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	module := statusRig{t: t, dir: filepath.Join(rig.dir, "lib")}
	module.git("commit", "-q", "--allow-empty", "-m", "two")
	paths := []string{"sub/long.txt", "sub/win.txt", "sub/run.sh", "lib"}
	if links {
		if os.Remove(filepath.Join(rig.dir, "link")) != nil || os.Symlink("sub/win.txt", filepath.Join(rig.dir, "link")) != nil {
			t.Fatal("the link was not changed")
		}
		paths = append(paths, "link")
	}
	for _, name := range paths {
		want := rig.printed("--", name)
		if len(want) == 0 {
			t.Fatalf("%s: git printed no hunk", name)
		}
		if got := statusFlat(rig.diff(name, false)); !slices.Equal(got, want) {
			t.Errorf("%s: got %d lines, git printed %d, or they differ", name, len(got), len(want))
		}
	}
}

func moduleSource(t *testing.T) string {
	t.Helper()
	lib := statusRig{t: t, dir: t.TempDir()}
	lib.git("init", "-q", "-b", "main")
	lib.git("commit", "-q", "--allow-empty", "-m", "one")
	return lib.dir
}

func TestF18_diffOfALongNewFileCopiesOnlyItsStart(t *testing.T) {
	rig := newStatusRig(t)
	rig.write("long.txt", strings.Repeat("a line of text\n", maxReadOutput/15+1000))
	d := rig.diff("long.txt", false)
	if n := len(d.Hunks); n != 2 || d.Hunks[1].Header != cutHeader || len(d.Hunks[0].Lines) == 0 {
		t.Fatalf("got %d hunks, want the start of the file and the note that it was cut", n)
	}

	copied, remove, err := copyForDiff(rig.dir, "long.txt", maxReadOutput)
	if err != nil {
		t.Fatal(err)
	}
	defer remove()
	info, err := os.Stat(filepath.Join(copied, "long.txt"))
	if err != nil || info.Size() != maxReadOutput {
		t.Errorf("copied %v (%v), want the first %d bytes", info, err, maxReadOutput)
	}
}

func TestF18_diffRefusesPathsOutsideTheCheckout(t *testing.T) {
	rig := newStatusRig(t)
	for _, path := range []string{
		"", "..", "../x", "a/../b", "a/..", "-x", "--output=x", "-", "/etc/hosts", filepath.Join(rig.dir, "a"), `a\..\b`,
	} {
		for _, staged := range []bool{false, true} {
			res, err := rig.svc.diff(context.Background(), statusRequest(t, map[string]any{"path": path, "staged": staged}))
			var e *rpc.Error
			if res != nil || !errors.As(err, &e) || e.DataCode != "permission_denied" {
				t.Errorf("%q staged %v: error %v, want permission_denied", path, staged, err)
			}
		}
	}
}

func TestF18_diffIsCutAtTheLineAndFrameLimits(t *testing.T) {
	// A line is at least 17 bytes of JSON, so one frame fills before maxDiffLines is
	// reached. "<" is six bytes once encoded.
	for name, line := range map[string]string{"many lines": "", "long lines": strings.Repeat("<", 500)} {
		patch := "@@ -0,0 +1,9000 @@\n" + strings.Repeat("+"+line+"\n", 9000)
		d := parseDiff([]byte(patch), false)
		if len(d.Hunks) != 2 || d.Hunks[1].Header != cutHeader || d.Hunks[1].Lines == nil || len(d.Hunks[1].Lines) != 0 {
			t.Fatalf("%s: %d hunks, the last one must be the empty cut marker", name, len(d.Hunks))
		}
		if n := len(d.Hunks[0].Lines); n == 0 || n > maxDiffLines {
			t.Errorf("%s: %d lines", name, n)
		}
		if n := jsonSize(d); n > maxGitResult {
			t.Errorf("%s: %d bytes, over %d", name, n, maxGitResult)
		}
	}
}

func TestF18_diffSaysThatGitOutputWasCut(t *testing.T) {
	d := parseDiff([]byte("@@ -1 +1 @@\n-a\n+half a li"), true)
	want := []string{"@@ -1 +1 @@", "-a", cutHeader}
	if got := statusFlat(d); !slices.Equal(got, want) {
		t.Errorf("got %d lines, want %d", len(got), len(want))
	}
}

func TestF18_diffOfALargeFileFitsOneFrame(t *testing.T) {
	rig := newStatusRig(t)
	rig.write("big.txt", strings.Repeat("a line of a large file\n", 6000))
	d := rig.diff("big.txt", false)
	if len(d.Hunks) != 2 || d.Hunks[1].Header != cutHeader {
		t.Fatalf("%d hunks, want the cut marker last", len(d.Hunks))
	}
	if n := jsonSize(d); n > maxGitResult {
		t.Errorf("%d bytes, over %d", n, maxGitResult)
	}
}

func TestF18_statusListsAtMostWhatOneFrameHolds(t *testing.T) {
	report := statusReport{Files: []statusFile{}}
	for i := range 3000 {
		report.Files = append(report.Files, statusFile{Path: fmt.Sprintf("%04d", i), Index: "?", Worktree: "?"})
	}
	report.limit()
	if n := len(report.Files); n == 0 || n > maxStatusFiles || report.Files[0].Path != "0000" {
		t.Errorf("%d files", n)
	}
	if !report.Truncated {
		t.Error("a cut list does not say so")
	}
	if n := jsonSize(report); n > maxGitResult {
		t.Errorf("%d bytes, over %d", n, maxGitResult)
	}
}

func TestF18_statusSaysThatTheFrameLimitCutTheList(t *testing.T) {
	report := statusReport{Files: []statusFile{}}
	for i := range 500 {
		path := fmt.Sprintf("%04d-%s", i, strings.Repeat("p", 300))
		report.Files = append(report.Files, statusFile{Path: path, Index: "?", Worktree: "?"})
	}
	report.limit()
	if n := len(report.Files); n == 0 || n >= 500 || !report.Truncated {
		t.Errorf("%d of 500 files, truncated %v", n, report.Truncated)
	}
	if n := jsonSize(report); n > maxGitResult {
		t.Errorf("%d bytes, over %d", n, maxGitResult)
	}
}

func TestF18_statusOfAShortListHasNoTruncatedKey(t *testing.T) {
	report := statusReport{Files: []statusFile{{Path: "a", Index: "?", Worktree: "?"}}}
	report.limit()
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if report.Truncated || len(report.Files) != 1 || bytes.Contains(raw, []byte(`"truncated"`)) {
		t.Errorf("%d files, truncated %v", len(report.Files), report.Truncated)
	}
}

// git output that was itself cut leaves files out, however few of them are left.
func TestF18_statusKeepsAnEarlierTruncated(t *testing.T) {
	report := statusReport{Files: []statusFile{{Path: "a", Index: "?", Worktree: "?"}}, Truncated: true}
	report.limit()
	if !report.Truncated || len(report.Files) != 1 {
		t.Errorf("%d files, truncated %v", len(report.Files), report.Truncated)
	}
}

func TestF18_statusAndDiffDoNotWriteToTheRepository(t *testing.T) {
	rig := newStatusRig(t)
	rig.write("a.txt", "one\n")
	rig.commit()
	// The same content with another time makes the index stale, which git would refresh.
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(rig.dir, "a.txt"), old, old); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(rig.dir, ".git", "index")
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	rig.status()
	rig.diff("a.txt", false)
	rig.diff("a.txt", true)
	if _, err := rig.svc.Clean(context.Background(), rig.dir); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("the index was written")
	}
}
