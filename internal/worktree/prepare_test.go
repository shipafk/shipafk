package worktree_test

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/project"
	"github.com/shipafk/shipafk/internal/terminal"
	"github.com/shipafk/shipafk/internal/worktree"
)

// prepEnv is a main checkout, a service and, after addTree, a worktree.
type prepEnv struct {
	t    *testing.T
	svc  *worktree.Service
	logs *bytes.Buffer
	p    worktree.Project
	tree worktree.Tree
}

// newPrepEnv makes a main checkout whose .gitignore holds ignore.
func newPrepEnv(t *testing.T, ignore string) *prepEnv {
	t.Helper()
	// No ignore file or git setting of the person who runs the tests applies.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", home)

	runner, err := git.New(git.Options{})
	if err != nil {
		t.Fatal(err)
	}
	logs := &bytes.Buffer{}
	svc, err := worktree.New(worktree.Config{Git: runner, DataDir: t.TempDir(),
		Logger: slog.New(slog.NewTextHandler(logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	e := &prepEnv{t: t, svc: svc, logs: logs}
	e.p = worktree.Project{ID: "p1", Dir: t.TempDir(), DefaultBranch: "main"}
	// The shell is fixed, so the user's own shell does not decide what a command means.
	e.p.Settings = project.Settings{Shell: "bash"}
	if runtime.GOOS == "windows" {
		e.p.Settings.Shell = "cmd"
	}
	e.git(e.p.Dir, "init", "-b", "main")
	e.write(e.p.Dir, ".gitignore", ignore)
	e.git(e.p.Dir, "add", ".gitignore")
	return e
}

func (e *prepEnv) git(dir string, args ...string) string {
	e.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid",
		"-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.Output()
	if err != nil {
		e.t.Fatalf("git %s: %v", args[0], err)
	}
	return string(out)
}

func (e *prepEnv) write(dir, name, content string) {
	e.t.Helper()
	file := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

// addTree commits what is staged and adds a worktree.
func (e *prepEnv) addTree() {
	e.t.Helper()
	e.git(e.p.Dir, "commit", "-m", "start")
	dir := filepath.Join(e.t.TempDir(), "tree")
	e.git(e.p.Dir, "worktree", "add", "-b", "side", dir)
	e.tree = worktree.Tree{Dir: dir, Branch: "side", BaseBranch: "main"}
}

func (e *prepEnv) prepare(env ...string) string {
	e.t.Helper()
	warning, err := e.svc.Prepare(context.Background(), e.p, e.tree, env)
	if err != nil {
		e.t.Fatalf("Prepare: %v", err)
	}
	return warning
}

func (e *prepEnv) exists(name string) bool {
	e.t.Helper()
	_, err := os.Lstat(filepath.Join(e.tree.Dir, filepath.FromSlash(name)))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		e.t.Fatal(err)
	}
	return err == nil
}

// same reports a difference without printing any content.
func (e *prepEnv) same(name, want string) {
	e.t.Helper()
	got, err := os.ReadFile(filepath.Join(e.tree.Dir, filepath.FromSlash(name)))
	if err != nil {
		e.t.Fatalf("reading %s: %v", name, err)
	}
	if string(got) != want {
		e.t.Errorf("%s in the worktree has other content", name)
	}
}

func onWindows(windows, unix string) string {
	if runtime.GOOS == "windows" {
		return windows
	}
	return unix
}

func TestF17_A2_envIsCopiedAndStatusIsClean(t *testing.T) {
	e := newPrepEnv(t, ".env\n.env.local\n")
	e.addTree()
	const value, nested = "KEY=value\n", "OTHER=value\n"
	e.write(e.p.Dir, ".env", value)
	e.write(e.p.Dir, "config/.env.local", nested)
	e.write(e.p.Dir, "notes.txt", "not ignored\n")
	e.p.Settings.WorktreeInclude = []string{".env", "config/.env*", "notes.txt", "missing"}

	if w := e.prepare(); w != "" {
		t.Errorf("warning = %q, want none", w)
	}
	e.same(".env", value)
	e.same("config/.env.local", nested)
	if e.exists("notes.txt") {
		t.Error("a file that git does not ignore was copied")
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(filepath.Join(e.tree.Dir, ".env"))
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Errorf("mode = %o, want 600", st.Mode().Perm())
		}
	}
	if out := e.git(e.tree.Dir, "status", "--porcelain"); out != "" {
		t.Errorf("git status is not clean: %q", out)
	}
}

func TestF17_A2_trackedLinkedAndLargeFilesAreNotCopied(t *testing.T) {
	e := newPrepEnv(t, "*.env\nbig.bin\noutdir\n")
	e.write(e.p.Dir, "tracked.env", "committed\n")
	e.git(e.p.Dir, "add", "-f", "tracked.env")
	e.addTree()
	e.write(e.p.Dir, "tracked.env", "changed\n")
	e.write(e.p.Dir, "plain.env", "plain\n")
	e.write(e.p.Dir, "big.bin", strings.Repeat("x", 10<<20+1))
	outside := t.TempDir()
	e.write(outside, "secret", "outside\n")
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(e.p.Dir, "link.env")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(e.p.Dir, "outdir")); err != nil {
		t.Fatal(err)
	}
	// Two patterns match the same files: each still has one log line.
	e.p.Settings.WorktreeInclude = []string{"*.env", "*.env", "big.bin", "outdir/*"}

	e.prepare()
	e.same("plain.env", "plain\n")
	// git may have checked the file out with other line ends.
	got, err := os.ReadFile(filepath.Join(e.tree.Dir, "tracked.env"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != "committed" {
		t.Error("the tracked file of the worktree was replaced")
	}
	for _, name := range []string{"link.env", "big.bin", "outdir"} {
		if e.exists(name) {
			t.Errorf("%s was copied", name)
		}
	}
	for _, name := range []string{"tracked.env", "link.env", "big.bin", "outdir"} {
		if n := strings.Count(e.logs.String(), "path="+name+" "); n != 1 {
			t.Errorf("%d log lines for %s, want 1", n, name)
		}
	}
}

func TestF17_A4_failingSetupWarnsWithTheLogTail(t *testing.T) {
	e := newPrepEnv(t, "")
	e.addTree()
	e.p.Settings.Setup = onWindows("echo setup-log-line& exit 3", "echo setup-log-line; exit 3")

	w := e.prepare()
	if !strings.HasPrefix(w, "exit 3\n") || !strings.Contains(w, "setup-log-line") {
		t.Errorf("warning = %q, want exit 3 and the log tail", w)
	}
}

func TestF17_A4_theWarningKeepsOnlyTheEndOfTheLog(t *testing.T) {
	e := newPrepEnv(t, "")
	e.addTree()
	e.p.Settings.Setup = onWindows(
		"(for /L %i in (1,1,500) do @echo line-%i) & exit 1",
		"i=1; while [ $i -le 500 ]; do echo line-$i; i=$((i+1)); done; exit 1")

	w := e.prepare()
	tail, ok := strings.CutPrefix(w, "exit 1\n")
	if !ok || !strings.Contains(tail, "line-500") {
		t.Fatalf("warning = %q, want exit 1 and the last line", w)
	}
	if strings.Contains(tail, "line-300") {
		t.Error("the tail has more than the last 200 lines")
	}

	e.p.Settings.Setup = onWindows(
		"(for /L %i in (1,1,200) do @echo 0123456789012345678901234567890123456789) & exit 1",
		"i=0; while [ $i -lt 200 ]; do echo 0123456789012345678901234567890123456789; i=$((i+1)); done; exit 1")
	tail, ok = strings.CutPrefix(e.prepare(), "exit 1\n")
	if !ok || utf8.RuneCountInString(tail) != 4096 {
		t.Errorf("tail has %d characters, want 4096", utf8.RuneCountInString(tail))
	}
}

func TestF17_A4_setupRunsInTheWorktreeWithTheEnvironment(t *testing.T) {
	e := newPrepEnv(t, "")
	e.addTree()
	e.p.Settings.Setup = onWindows(
		`if "%PREP_MARK%"=="yes" (echo x>ran) else (exit 1)`,
		`test "$PREP_MARK" = yes && echo x > ran`)

	if w := e.prepare("PREP_MARK=yes"); w != "" {
		t.Errorf("warning = %q, want none", w)
	}
	if !e.exists("ran") {
		t.Error("the setup command did not run in the worktree")
	}
}

func TestF17_A4_setupIsStoppedWithItsChild(t *testing.T) {
	e := newPrepEnv(t, "")
	e.addTree()
	// The child writes "late" after a few seconds, unless it is stopped before.
	if runtime.GOOS == "windows" {
		e.write(e.tree.Dir, "child.cmd", "@ping -n 4 127.0.0.1 >nul\r\n@echo x>late\r\n")
		e.p.Settings.Setup = "start /b cmd /c child.cmd & echo x>started& ping -n 60 127.0.0.1 >nul"
	} else {
		e.p.Settings.Setup = "(sleep 3; echo x > late) & echo x > started; wait"
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := e.svc.Prepare(ctx, e.p, e.tree, nil)
		done <- err
	}()
	for deadline := time.Now().Add(30 * time.Second); !e.exists("started"); {
		if time.Now().After(deadline) {
			t.Fatal("the setup command did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Prepare = %v, want context.Canceled", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Prepare did not return after the cancel")
	}
	time.Sleep(5 * time.Second)
	if e.exists("late") {
		t.Error("the child of the setup command was not stopped")
	}
}

func TestF17_A4_anUnknownShellSkipsSetupAndWarns(t *testing.T) {
	e := newPrepEnv(t, ".env\n")
	e.addTree()
	e.write(e.p.Dir, ".env", "KEY=value\n")
	e.p.Settings.WorktreeInclude = []string{".env"}
	e.p.Settings.Shell = "nonsense"
	e.p.Settings.Setup = "echo x > ran"

	const want = "exit -1\nSetup did not run, because the shell set in the project file is not available on this server."
	if w := e.prepare(); w != want {
		t.Errorf("warning = %q, want %q", w, want)
	}
	e.same(".env", "KEY=value\n")
	if e.exists("ran") {
		t.Error("the setup command ran")
	}
	if log := e.logs.String(); !strings.Contains(log, "key=shell") || strings.Contains(log, "nonsense") {
		t.Errorf("log = %q, want the key and not the value", log)
	}

	e.p.Settings.Setup = ""
	if w := e.prepare(); w != "" {
		t.Errorf("without setup: warning = %q, want none", w)
	}
}

func TestF17_A4_resolveProjectShell(t *testing.T) {
	installed := terminal.Lookups{
		Getenv: func(k string) string {
			if k == "ProgramFiles" {
				return `C:\Program Files`
			}
			return ""
		},
		LookPath:   func(f string) (string, error) { return "/bin/" + f, nil },
		FileExists: func(string) bool { return true },
	}
	missing := installed
	missing.FileExists = func(string) bool { return false }

	for _, c := range []struct {
		goos, shell string
		lk          terminal.Lookups
		id          string
		err         error
	}{
		{"windows", "bash", installed, "git-bash", nil},
		{"windows", "bash", missing, "", terminal.ErrFailedPrecondition},
		{"windows", "zsh", installed, "", terminal.ErrInvalidArgument},
		{"linux", "pwsh", installed, "", terminal.ErrInvalidArgument},
		{"darwin", "pwsh", installed, "", terminal.ErrInvalidArgument},
		{"linux", "bash", installed, "bash", nil},
	} {
		got, err := worktree.ResolveProjectShell(c.goos, c.shell, c.lk)
		if !errors.Is(err, c.err) || got.ID != c.id {
			t.Errorf("ResolveProjectShell(%q, %q) = id %q, %v; want id %q, %v", c.goos, c.shell, got.ID, err, c.id, c.err)
		}
	}
}
