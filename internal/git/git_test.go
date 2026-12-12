package git

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/testkit"
)

// requireGit fails (never skips) when git is missing: git 2.40 or newer is a hard
// requirement of the product, so a machine without it must not pass these tests.
func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("git is required (the product needs git 2.40 or newer) and is not in PATH: %v", err)
	}
}

// setup runs the real git for fixtures, apart from any user or system configuration.
func setup(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{
		"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false",
		"-c", "protocol.file.allow=always", "-c", "init.defaultBranch=main",
	}, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("fixture git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// workRepo makes a work tree on branch with one commit and returns its path.
func workRepo(t *testing.T, branch string) string {
	t.Helper()
	work := filepath.Join(t.TempDir(), "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	setup(t, work, "init", "-q", "-b", branch)
	write(t, filepath.Join(work, "README.txt"), "hello\n")
	setup(t, work, "add", "README.txt")
	setup(t, work, "commit", "-q", "-m", "first")
	return work
}

// bareRepo makes a bare repository whose default branch is branch and returns it with the
// commit HEAD names.
func bareRepo(t *testing.T, branch string) (bare, commit string) {
	t.Helper()
	work := workRepo(t, branch)
	bare = filepath.Join(t.TempDir(), "remote.git")
	setup(t, filepath.Dir(bare), "clone", "-q", "--bare", work, bare)
	return bare, setup(t, work, "rev-parse", "HEAD")
}

func newRunner(t *testing.T, o Options) *Runner {
	t.Helper()
	r, err := New(o)
	if err != nil {
		t.Fatalf("New(%+v) = %v", o, err)
	}
	return r
}

func TestF10_A4_versionCheckAgainstRealGit(t *testing.T) {
	requireGit(t)
	v, err := newRunner(t, Options{}).Version(t.Context())
	if err != nil {
		t.Fatalf("Version() = %v", err)
	}
	if !v.AtLeast(2, 40) {
		t.Errorf("Version() = %v, want 2.40 or newer", v)
	}
}

func TestF10_A4_versionParseAndLfsDetection_tooOldGitRunsNothing(t *testing.T) {
	dir := t.TempDir()
	testkit.StubTool(t, dir, "git", testkit.StubSpec{Stdout: "git version 2.39.5 (Apple Git-154)\n"})
	testkit.UsePath(t, dir)
	r := newRunner(t, Options{})
	v, err := r.Version(t.Context())
	if !errors.Is(err, ErrGitTooOld) || v != (Version{2, 39, 5}) {
		t.Errorf("Version() = %v, %v; want 2.39.5 and ErrGitTooOld", v, err)
	}
	if err := r.Init(t.Context(), t.TempDir(), "main"); !errors.Is(err, ErrGitTooOld) {
		t.Errorf("Init with git 2.39 = %v, want ErrGitTooOld", err)
	}
	for _, call := range testkit.Calls(t, dir, "git") {
		if call != "--version" {
			t.Errorf("git 2.39 was asked to run %q; only --version may run", call)
		}
	}
}

func TestF10_A4_versionParseAndLfsDetection_missingGit(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	r := newRunner(t, Options{})
	if _, err := r.Version(t.Context()); !errors.Is(err, ErrGitNotFound) {
		t.Errorf("Version() without git = %v, want ErrGitNotFound", err)
	}
	if err := r.Init(t.Context(), t.TempDir(), "main"); !errors.Is(err, ErrGitNotFound) {
		t.Errorf("Init without git = %v, want ErrGitNotFound", err)
	}
}

func TestF10_A4_workingDirectoryMustBeAbsoluteAndExisting(t *testing.T) {
	r := newRunner(t, Options{})
	file := filepath.Join(t.TempDir(), "file")
	write(t, file, "x")
	for _, dir := range []string{"", ".", "relative/dir", filepath.Join(t.TempDir(), "missing"), file} {
		_, err := r.Run(t.Context(), Cmd{Dir: dir, Sub: "status", ReadOnly: true})
		if !errors.Is(err, ErrInvalidDir) {
			t.Errorf("Run in %q = %v, want ErrInvalidDir", dir, err)
		}
		if err := r.Init(t.Context(), dir, "main"); !errors.Is(err, ErrInvalidDir) {
			t.Errorf("Init in %q = %v, want ErrInvalidDir", dir, err)
		}
		if _, err := r.Clone(t.Context(), CloneRequest{Dir: dir, Name: "p", URL: "https://example.invalid/o/r.git"}); !errors.Is(err, ErrInvalidDir) {
			t.Errorf("Clone in %q = %v, want ErrInvalidDir", dir, err)
		}
	}
}

func TestF10_A4_subcommandWordIsNeverAFlagOrAShellLine(t *testing.T) {
	r := newRunner(t, Options{})
	dir := t.TempDir()
	for _, sub := range []string{"", "--upload-pack=x", "-c", "status -s", "status;id", "$(id)", "../git", "sta tus"} {
		if _, err := r.Run(t.Context(), Cmd{Dir: dir, Sub: sub}); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("Run with subcommand %q = %v, want ErrInvalidArgument", sub, err)
		}
	}
}

func TestF10_A1_lsRemoteSymrefFindsNonMainDefaultBranch(t *testing.T) {
	requireGit(t)
	bare, commit := bareRepo(t, "trunk")
	r := newRunner(t, Options{AllowFileProtocol: true})
	got, err := r.LsRemoteSymref(t.Context(), t.TempDir(), bare)
	if err != nil {
		t.Fatalf("LsRemoteSymref = %v", err)
	}
	if got.Branch != "trunk" || got.Commit != commit {
		t.Errorf("LsRemoteSymref = %+v, want branch trunk and commit %s", got, commit)
	}
	if _, err := r.LsRemoteSymref(t.Context(), t.TempDir(), "--upload-pack=x"); !errors.Is(err, ErrInvalidURL) {
		t.Errorf("LsRemoteSymref of a flag-like URL = %v, want ErrInvalidURL", err)
	}
}

func TestF10_A1_cloneOpensWithDefaultBranchDetected(t *testing.T) {
	requireGit(t)
	bare, _ := bareRepo(t, "trunk")
	parent := t.TempDir()
	r := newRunner(t, Options{AllowFileProtocol: true})
	res, err := r.Clone(t.Context(), CloneRequest{Dir: parent, Name: "proj", URL: bare})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("Clone = %+v, %v", res, err)
	}
	if b, err := os.ReadFile(filepath.Join(parent, "proj", "README.txt")); err != nil || string(b) != "hello\n" {
		t.Errorf("cloned file = %q, %v", b, err)
	}
	branch, err := r.SymbolicRef(t.Context(), filepath.Join(parent, "proj"))
	if err != nil || branch != "trunk" {
		t.Errorf("SymbolicRef of the clone = %q, %v; want trunk", branch, err)
	}
}

func TestF10_A4_localSourceRefusedUnlessFileProtocolAllowed(t *testing.T) {
	requireGit(t)
	bare, _ := bareRepo(t, "main")
	parent := t.TempDir()
	r := newRunner(t, Options{})
	for _, u := range []string{bare, "file://" + filepath.ToSlash(bare)} {
		if _, err := r.Clone(t.Context(), CloneRequest{Dir: parent, Name: "p", URL: u}); !errors.Is(err, ErrInvalidURL) {
			t.Errorf("Clone of %q = %v, want ErrInvalidURL", u, err)
		}
	}
	// The environment must refuse the file transport as well, not only the URL check:
	// a submodule URL never passes through ValidateURL.
	_, err := r.Run(t.Context(), Cmd{Dir: parent, Sub: "clone", Args: []string{"--", bare, "p"}})
	var ge *Error
	if !errors.As(err, &ge) || ge.ExitCode == 0 {
		t.Fatalf("a direct clone of a local path = %v, want a *Error (protocol.file.allow=never)", err)
	}
	if _, statErr := os.Stat(filepath.Join(parent, "p")); statErr == nil {
		t.Error("a clone over the file transport succeeded although protocol.file.allow must be never")
	}
}

func TestF10_A4_cloneNameIsOneSafePathComponent(t *testing.T) {
	r := newRunner(t, Options{AllowFileProtocol: true})
	parent := t.TempDir()
	for _, name := range []string{"", ".", "..", "a/b", `a\b`, "-x", "--template=/etc", "a\nb"} {
		_, err := r.Clone(t.Context(), CloneRequest{Dir: parent, Name: name, URL: "https://example.invalid/o/r.git"})
		if !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("Clone into %q = %v, want ErrInvalidArgument", name, err)
		}
	}
}

func TestF10_A4_gitRunnerCauseExtractionFromRealClone(t *testing.T) {
	requireGit(t)
	parent := t.TempDir()
	r := newRunner(t, Options{AllowFileProtocol: true})
	_, err := r.Clone(t.Context(), CloneRequest{Dir: parent, Name: "p", URL: filepath.Join(t.TempDir(), "no-such-repo.git")})
	var ge *Error
	if !errors.As(err, &ge) {
		t.Fatalf("Clone of a missing repository = %v, want a *Error", err)
	}
	if ge.Cause != CauseNotFound || ge.ExitCode == 0 {
		t.Errorf("Error = %+v, want cause not_found and a non-zero exit code", ge)
	}
	if !strings.HasPrefix(err.Error(), "not_found: ") {
		t.Errorf("error text = %q, want it to start with \"not_found: \"", err.Error())
	}
}

func TestF10_edge_cloneRecursesIntoSubmodules(t *testing.T) {
	requireGit(t)
	lib := workRepo(t, "main")
	super := workRepo(t, "main")
	setup(t, super, "submodule", "add", "-q", lib, "lib")
	setup(t, super, "commit", "-q", "-m", "add the submodule")
	bare := filepath.Join(t.TempDir(), "super.git")
	setup(t, filepath.Dir(bare), "clone", "-q", "--bare", super, bare)

	parent := t.TempDir()
	r := newRunner(t, Options{AllowFileProtocol: true})
	if _, err := r.Clone(t.Context(), CloneRequest{Dir: parent, Name: "proj", URL: bare}); err != nil {
		t.Fatalf("Clone = %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(parent, "proj", "lib", "README.txt")); err != nil || string(b) != "hello\n" {
		t.Errorf("submodule file = %q, %v; the clone must recurse into submodules", b, err)
	}
}

func TestF10_edge_initEmptyRepositoryOnMainWithNoCommit(t *testing.T) {
	requireGit(t)
	r := newRunner(t, Options{})
	dir := t.TempDir()
	if err := r.Init(t.Context(), dir, "main"); err != nil {
		t.Fatalf("Init = %v", err)
	}
	if b, err := r.SymbolicRef(t.Context(), dir); err != nil || b != "main" {
		t.Errorf("SymbolicRef = %q, %v; want main", b, err)
	}
	if gd, err := r.RevParse(t.Context(), dir, "--git-dir"); err != nil || gd != ".git" {
		t.Errorf("RevParse --git-dir = %q, %v; want .git", gd, err)
	}
	var ge *Error
	if _, err := r.RevParse(t.Context(), dir, "--verify", "-q", "HEAD"); !errors.As(err, &ge) || ge.ExitCode == 0 {
		t.Errorf("RevParse HEAD of an empty repository = %v, want a *Error (no initial commit)", err)
	}
	bad := t.TempDir()
	for _, branch := range []string{"", "-b", "--bare", "a b", "a\nb"} {
		if err := r.Init(t.Context(), bad, branch); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("Init with branch %q = %v, want ErrInvalidArgument", branch, err)
		}
	}
	if _, err := os.Stat(filepath.Join(bad, ".git")); err == nil {
		t.Error("a refused Init still created a repository")
	}
}

// F-10 AC2: adopting a repository changes nothing in it, so the read commands the runner
// offers must not refresh the index or take optional locks.
func TestF10_A2_readCommandsNeverWriteTheRepository(t *testing.T) {
	requireGit(t)
	work := workRepo(t, "main")
	index := filepath.Join(work, ".git", "index")
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	// Stale stat information: a plain `git status` would rewrite the index to refresh it.
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(work, "README.txt"), future, future); err != nil {
		t.Fatal(err)
	}
	r := newRunner(t, Options{})
	res, err := r.Run(t.Context(), Cmd{Dir: work, Sub: "status", Args: []string{"--porcelain=v1"}, ReadOnly: true})
	if err != nil || len(bytes.TrimSpace(res.Stdout)) != 0 {
		t.Fatalf("status of an untouched repository = %q, %v", res.Stdout, err)
	}
	if _, err := r.RevParse(t.Context(), work, "HEAD"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.SymbolicRef(t.Context(), work); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(index)
	if err != nil || !bytes.Equal(before, after) {
		t.Errorf("the index changed during read-only commands (err %v)", err)
	}

	// Uncommitted changes are visible to S-16 through the same read command.
	write(t, filepath.Join(work, "README.txt"), "changed\n")
	write(t, filepath.Join(work, "new.txt"), "new\n")
	res, err = r.Run(t.Context(), Cmd{Dir: work, Sub: "status", Args: []string{"--porcelain=v1"}, ReadOnly: true})
	if err != nil || !strings.Contains(string(res.Stdout), "README.txt") || !strings.Contains(string(res.Stdout), "new.txt") {
		t.Errorf("status = %q, %v; want both the modified and the untracked file", res.Stdout, err)
	}
	after, _ = os.ReadFile(index)
	if !bytes.Equal(before, after) {
		t.Error("the index changed after status of a modified work tree")
	}
}

// F-10 AC4: with prompts disabled, a server that asks for credentials fails the command
// quickly and names an authentication cause; nothing waits for a person.
func TestF10_A4_promptNeverHangsGitTerminalPromptZero(t *testing.T) {
	requireGit(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("WWW-Authenticate", `Basic realm="repo"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("GIT_TERMINAL_PROMPT", "1") // an inherited setting must not win
	r := newRunner(t, Options{Timeout: 30 * time.Second})
	start := time.Now()
	_, err := r.Run(t.Context(), Cmd{Dir: t.TempDir(), Sub: "ls-remote", Args: []string{"--", srv.URL + "/o/r.git"}})
	var ge *Error
	if !errors.As(err, &ge) {
		t.Fatalf("ls-remote against a server that wants credentials = %v, want a *Error", err)
	}
	if ge.Cause != CauseAuthentication {
		t.Errorf("cause = %q (%v), want authentication", ge.Cause, err)
	}
	if time.Since(start) > 15*time.Second || hits.Load() == 0 {
		t.Errorf("took %v with %d server hits; it must fail fast after asking once", time.Since(start), hits.Load())
	}
}

func TestF10_A4_environmentVariablesOutsideTheAllowListRefused(t *testing.T) {
	for _, name := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_EXEC_PATH", "GIT_SSH_COMMAND", "GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS", "GIT_TERMINAL_PROMPT", "PATH", "HOME", "LD_PRELOAD", "DYLD_INSERT_LIBRARIES", "LC_ALL", "PAGER", "lower_case", "BAD=NAME", ""} {
		if _, err := New(Options{Env: map[string]string{name: "x"}}); !errors.Is(err, ErrEnvNotAllowed) {
			t.Errorf("New with env %q = %v, want ErrEnvNotAllowed", name, err)
		}
	}
	for _, name := range []string{"GIT_ASKPASS", "SSH_ASKPASS", "ASKPASS_TOKEN_FILE"} {
		if _, err := New(Options{Env: map[string]string{name: "x"}}); err != nil {
			t.Errorf("New with env %q = %v, want nil", name, err)
		}
	}
	for _, key := range []string{"protocol.ext.allow", "protocol.file.allow", "protocol.allow", "", "core hooksPath", "-c"} {
		if _, err := New(Options{Config: []ConfigPair{{Key: key, Value: "x"}}}); err == nil {
			t.Errorf("New with config key %q succeeded, want an error (the runner owns protocol.* and keys must be well formed)", key)
		}
	}
	if _, err := New(Options{Config: []ConfigPair{{Key: "credential.helper", Value: "!f() { :; }; f"}}}); err != nil {
		t.Errorf("New with a credential.helper pair = %v, want nil", err)
	}
}

// F-10 AC3 (runner leg): adopt asks git whether the folder is a repository, and a folder
// that is not one comes back as a git error the caller can turn into invalid_argument.
func TestF10_A3_revParseOnNonRepositoryFailsWithGitError(t *testing.T) {
	requireGit(t)
	r := newRunner(t, Options{})
	_, err := r.RevParse(t.Context(), t.TempDir(), "--show-toplevel")
	var ge *Error
	if !errors.As(err, &ge) || ge.ExitCode == 0 {
		t.Fatalf("RevParse in a plain folder = %v, want a *Error with a non-zero exit code", err)
	}
}
