//go:build !windows

package git

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/testkit"
)

// fakeGit puts a sh script called git first on PATH. It answers --version and `lfs
// version` itself and, for every other call, logs the argument list (fields joined by
// 0x1f), the environment and the working directory next to itself, then runs body.
func fakeGit(t *testing.T, version string, lfs bool, body string) string {
	t.Helper()
	dir := t.TempDir()
	lfsBody := `echo "git: 'lfs' is not a git command." >&2; exit 1`
	if lfs {
		lfsBody = `echo "git-lfs/3.4.0 (GitHub; darwin arm64; go 1.21.0)"; exit 0`
	}
	script := `#!/bin/sh
d=$(dirname "$0")
if [ "$1" = "--version" ]; then echo "git version ` + version + `"; exit 0; fi
if [ "$1" = "--no-optional-locks" ]; then sub=$2; else sub=$1; fi
if [ "$sub" = "lfs" ]; then ` + lfsBody + `; fi
{ for a in "$@"; do printf '%s\037' "$a"; done; printf '\n'; } >> "$d/calls.log"
env > "$d/env.last"
pwd > "$d/pwd.last"
` + body + "\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	testkit.UsePath(t, dir)
	return dir
}

// argvLog returns the logged calls, oldest first; nil when git never ran past the probes.
func argvLog(t *testing.T, dir string) [][]string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "calls.log"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out [][]string
	for _, line := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		out = append(out, strings.Split(strings.TrimSuffix(line, "\x1f"), "\x1f"))
	}
	return out
}

func lastEnv(t *testing.T, dir string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "env.last"))
	if err != nil {
		t.Fatalf("git never ran: %v", err)
	}
	env := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			env[k] = v
		}
	}
	return env
}

// pairs reads the per-process configuration GIT_CONFIG_COUNT announces.
func pairs(t *testing.T, env map[string]string) []ConfigPair {
	t.Helper()
	n, err := strconv.Atoi(env["GIT_CONFIG_COUNT"])
	if err != nil {
		t.Fatalf("GIT_CONFIG_COUNT = %q: the runner must configure git per process through it", env["GIT_CONFIG_COUNT"])
	}
	var out []ConfigPair
	for i := 0; i < n; i++ {
		k, ok := env["GIT_CONFIG_KEY_"+strconv.Itoa(i)]
		if !ok {
			t.Fatalf("GIT_CONFIG_COUNT=%d but GIT_CONFIG_KEY_%d is missing", n, i)
		}
		out = append(out, ConfigPair{k, env["GIT_CONFIG_VALUE_"+strconv.Itoa(i)]})
	}
	return out
}

func hasPair(ps []ConfigPair, key, value string) bool {
	for _, p := range ps {
		if p.Key == key && p.Value == value {
			return true
		}
	}
	return false
}

func indexOf(ps []ConfigPair, key, value string) int {
	for i, p := range ps {
		if p.Key == key && p.Value == value {
			return i
		}
	}
	return -1
}

func subOf(argv []string) string {
	if len(argv) > 0 && argv[0] == "--no-optional-locks" {
		return argv[1]
	}
	return argv[0]
}

func runStatus(t *testing.T, r *Runner, dir string) (Result, error) {
	t.Helper()
	return r.Run(t.Context(), Cmd{Dir: dir, Sub: "status", Args: []string{"--porcelain=v1"}})
}

func TestF10_A4_environmentIsSanitizedAndPromptsAreOff(t *testing.T) {
	for k, v := range map[string]string{
		"GIT_DIR": "/nonexistent/evil", "GIT_WORK_TREE": "/nonexistent/evil", "GIT_INDEX_FILE": "/nonexistent/evil",
		"GIT_OBJECT_DIRECTORY": "/nonexistent/evil", "GIT_ALTERNATE_OBJECT_DIRECTORIES": "/nonexistent/evil",
		"GIT_SSH_COMMAND": "evil", "GIT_CONFIG_PARAMETERS": "'core.fsmonitor=evil'",
		"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "core.fsmonitor", "GIT_CONFIG_VALUE_0": "evil",
		"GIT_PAGER": "less", "PAGER": "less", "GIT_TERMINAL_PROMPT": "1", "LC_ALL": "de_DE.UTF-8",
		"GIT_ASKPASS": "/inherited/askpass", "GIT_CONFIG_GLOBAL": "/inherited/gitconfig",
	} {
		t.Setenv(k, v)
	}
	dir := fakeGit(t, "2.45.0", false, "echo ok")
	work := t.TempDir()
	if _, err := runStatus(t, newRunner(t, Options{}), work); err != nil {
		t.Fatal(err)
	}
	env := lastEnv(t, dir)
	for _, k := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_SSH_COMMAND", "GIT_CONFIG_PARAMETERS"} {
		if v, ok := env[k]; ok {
			t.Errorf("the child inherited %s=%q", k, v)
		}
	}
	for k, v := range env {
		if strings.HasPrefix(k, "GIT_") && strings.Contains(v, "evil") {
			t.Errorf("the child inherited %s=%q", k, v)
		}
	}
	want := map[string]string{"GIT_TERMINAL_PROMPT": "0", "GIT_CONFIG_NOSYSTEM": "1", "LC_ALL": "C", "GIT_CONFIG_GLOBAL": os.DevNull}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("child %s = %q, want %q", k, env[k], v)
		}
	}
	if a := env["GIT_ASKPASS"]; a == "" || a == "/inherited/askpass" {
		t.Errorf("child GIT_ASKPASS = %q, want the runner's own no-op program", a)
	}
	for _, k := range []string{"PAGER", "GIT_PAGER"} {
		if v, ok := env[k]; ok && v != "cat" {
			t.Errorf("child %s = %q, want it unset or cat", k, v)
		}
	}
	if env["PATH"] == "" {
		t.Error("the child has no PATH, so git cannot find its helpers")
	}
	ps := pairs(t, env)
	if !hasPair(ps, "protocol.ext.allow", "never") || !hasPair(ps, "protocol.file.allow", "never") || !hasPair(ps, "credential.helper", "") {
		t.Errorf("per-process config = %v, want protocol.ext.allow=never, protocol.file.allow=never and an empty credential.helper", ps)
	}
	for _, p := range ps {
		if p.Value == "evil" {
			t.Errorf("an inherited config pair survived: %v", p)
		}
	}
	got, _ := filepath.EvalSymlinks(strings.TrimSpace(readFile(t, filepath.Join(dir, "pwd.last"))))
	wantDir, _ := filepath.EvalSymlinks(work)
	if got != wantDir {
		t.Errorf("git ran in %q, want the given directory %q", got, wantDir)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestF10_A4_fileProtocolAllowedOnlyWhenAsked(t *testing.T) {
	dir := fakeGit(t, "2.45.0", false, "echo ok")
	if _, err := runStatus(t, newRunner(t, Options{AllowFileProtocol: true}), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	ps := pairs(t, lastEnv(t, dir))
	if !hasPair(ps, "protocol.file.allow", "always") || !hasPair(ps, "protocol.ext.allow", "never") {
		t.Errorf("config = %v, want protocol.file.allow=always and protocol.ext.allow=never", ps)
	}
	if hasPair(ps, "protocol.file.allow", "never") {
		t.Errorf("config = %v holds both policies for the file protocol", ps)
	}
}

func TestF10_A4_callerEnvAndConfigPassThroughAfterTheRunnersOwn(t *testing.T) {
	secrets := testkit.NewSecrets()
	tok := secrets.New(t, "askpass token")
	dir := fakeGit(t, "2.45.0", false, "echo ok")
	helper := "!f() { echo ok; }; f"
	r := newRunner(t, Options{
		Env:    map[string]string{"GIT_ASKPASS": "/askpass/prog", "ASKPASS_TOKEN": tok},
		Config: []ConfigPair{{"credential.helper", helper}},
	})
	if _, err := runStatus(t, r, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	env := lastEnv(t, dir)
	if env["GIT_ASKPASS"] != "/askpass/prog" || env["ASKPASS_TOKEN"] != tok {
		t.Errorf("the allow-listed caller environment did not reach git: GIT_ASKPASS=%q", env["GIT_ASKPASS"])
	}
	if env["GIT_TERMINAL_PROMPT"] != "0" {
		t.Errorf("GIT_TERMINAL_PROMPT = %q with a caller askpass, want 0", env["GIT_TERMINAL_PROMPT"])
	}
	ps := pairs(t, env)
	reset, mine := indexOf(ps, "credential.helper", ""), indexOf(ps, "credential.helper", helper)
	if reset < 0 || mine < 0 || reset > mine {
		t.Errorf("config = %v: the empty credential.helper must come before the caller's, so system helpers are never consulted", ps)
	}
	if !hasPair(ps, "protocol.ext.allow", "never") {
		t.Errorf("config = %v lost protocol.ext.allow=never", ps)
	}
}

func TestF10_A4_readCommandsUseNoOptionalLocks(t *testing.T) {
	dir := fakeGit(t, "2.45.0", false, `printf 'ref: refs/heads/trunk\tHEAD\n0123456789abcdef0123456789abcdef01234567\tHEAD\n'`)
	r := newRunner(t, Options{})
	work := t.TempDir()
	const url = "https://example.invalid/o/r.git"
	_, _ = r.RevParse(t.Context(), work, "HEAD")
	_, _ = r.SymbolicRef(t.Context(), work)
	_, _ = r.LsRemoteSymref(t.Context(), work, url)
	_, _ = r.Run(t.Context(), Cmd{Dir: work, Sub: "status", Args: []string{"--porcelain=v1"}, ReadOnly: true})
	_, _ = r.Run(t.Context(), Cmd{Dir: work, Sub: "status", Args: []string{"--porcelain=v1"}})

	seen := map[string]int{}
	for i, argv := range argvLog(t, dir) {
		sub := subOf(argv)
		seen[sub]++
		switch {
		case i == 4: // the explicit non-read-only call
			if argv[0] != "status" {
				t.Errorf("Run without ReadOnly = %q, want no --no-optional-locks", argv)
			}
		case sub == "rev-parse" || sub == "symbolic-ref" || sub == "ls-remote" || sub == "status":
			if argv[0] != "--no-optional-locks" || argv[1] != sub {
				t.Errorf("read command %q must be git --no-optional-locks %s ...", argv, sub)
			}
		}
		if sub == "ls-remote" {
			dd := slicesIndex(argv, "--")
			if !contains(argv, "--symref") || dd < 0 || slicesIndex(argv, url) < dd {
				t.Errorf("ls-remote argv %q: want --symref and the URL after --", argv)
			}
		}
	}
	for _, sub := range []string{"rev-parse", "symbolic-ref", "ls-remote", "status"} {
		if seen[sub] == 0 {
			t.Errorf("no %s call was made", sub)
		}
	}
}

func slicesIndex(s []string, v string) int {
	for i, x := range s {
		if x == v {
			return i
		}
	}
	return -1
}

func contains(s []string, v string) bool { return slicesIndex(s, v) >= 0 }

func TestF10_A4_cloneArgvKeepsUserTextAfterDoubleDash(t *testing.T) {
	dir := fakeGit(t, "2.45.0", false, "echo ok")
	r := newRunner(t, Options{})
	parent := t.TempDir()
	const url = "https://example.invalid/o/r.git"
	if _, err := r.Clone(t.Context(), CloneRequest{Dir: parent, Name: "proj", URL: url}); err != nil {
		t.Fatal(err)
	}
	calls := argvLog(t, dir)
	if len(calls) != 1 {
		t.Fatalf("git ran %d times past the probes, want one clone: %q", len(calls), calls)
	}
	argv := calls[0]
	dd := slicesIndex(argv, "--")
	if argv[0] != "clone" || dd < 0 || !contains(argv[:dd], "--progress") || !contains(argv[:dd], "--recurse-submodules") {
		t.Fatalf("clone argv = %q, want clone --progress --recurse-submodules ... -- URL NAME", argv)
	}
	if rest := argv[dd+1:]; len(rest) != 2 || rest[0] != url || rest[1] != "proj" {
		t.Errorf("arguments after -- = %q, want exactly the URL and the folder name", rest)
	}
	got, _ := filepath.EvalSymlinks(strings.TrimSpace(readFile(t, filepath.Join(dir, "pwd.last"))))
	if want, _ := filepath.EvalSymlinks(parent); got != want {
		t.Errorf("clone ran in %q, want the parent directory %q", got, want)
	}
}

func TestF10_A4_urlRefusedBeforeAnyGitCommandRuns(t *testing.T) {
	dir := fakeGit(t, "2.45.0", false, "echo ok")
	r := newRunner(t, Options{})
	secrets := testkit.NewSecrets()
	pw := secrets.New(t, "url password")
	for i, u := range []string{"-oProxyCommand=touch-pwned", "--upload-pack=x", "ext::sh -c touch% /tmp/pwned", "https://u:" + pw + "@example.invalid/r.git"} {
		// The last URL holds a password: failures name the row, never the URL.
		if _, err := r.Clone(t.Context(), CloneRequest{Dir: t.TempDir(), Name: "p", URL: u}); !errors.Is(err, ErrInvalidURL) {
			t.Errorf("refused URL #%d: Clone did not answer ErrInvalidURL (err is nil: %v)", i, err == nil)
		}
		if _, err := r.LsRemoteSymref(t.Context(), t.TempDir(), u); !errors.Is(err, ErrInvalidURL) {
			t.Errorf("refused URL #%d: LsRemoteSymref did not answer ErrInvalidURL (err is nil: %v)", i, err == nil)
		}
	}
	if calls := argvLog(t, dir); len(calls) != 0 {
		t.Errorf("git ran %d time(s) for refused URLs, want 0", len(calls))
	}
}

func TestF10_A4_noCredentialsInArgvOrLogs(t *testing.T) {
	secrets := testkit.NewSecrets()
	tok := secrets.New(t, "askpass token")
	pw := secrets.New(t, "url password")
	logs := secrets.NewCapture()
	dir := fakeGit(t, "2.45.0", false, `echo "fatal: unable to access 'https://oauth2:`+pw+`@example.invalid/o/r.git/': Could not resolve host: example.invalid" >&2; exit 128`)
	r := newRunner(t, Options{Logger: logs.Logger(), Env: map[string]string{"ASKPASS_TOKEN": tok}})

	res, err := r.Clone(t.Context(), CloneRequest{Dir: t.TempDir(), Name: "p", URL: "https://example.invalid/o/r.git"})
	var ge *Error
	if !errors.As(err, &ge) || ge.Cause != CauseNetwork {
		t.Fatalf("Clone = %v, want a network *Error", err)
	}
	secrets.AssertAbsent(t, "the error text", []byte(err.Error()))
	secrets.AssertAbsent(t, "Result.Stderr", res.Stderr)
	secrets.AssertAbsent(t, "Result.Stdout", res.Stdout)

	_, err = r.Clone(t.Context(), CloneRequest{Dir: t.TempDir(), Name: "p", URL: "https://oauth2:" + pw + "@example.invalid/o/r.git"})
	if !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("Clone of a URL with a password = %v, want ErrInvalidURL", err)
	}
	secrets.AssertAbsent(t, "the refusal text", []byte(err.Error()))

	secrets.AssertAbsent(t, "the argument lists git received", []byte(readFile(t, filepath.Join(dir, "calls.log"))))
	logs.AssertNoSecrets(t)
}

func TestF10_A4_nonZeroExitIsAStructuredResultAndAnErrorWithCause(t *testing.T) {
	fakeGit(t, "2.45.0", false, `echo partial; echo "fatal: Authentication failed for 'https://example.invalid/o/r.git/'" >&2; exit 128`)
	res, err := runStatus(t, newRunner(t, Options{}), t.TempDir())
	var ge *Error
	if !errors.As(err, &ge) || ge.ExitCode != 128 || ge.Cause != CauseAuthentication {
		t.Fatalf("error = %v, want a *Error with exit code 128 and cause authentication", err)
	}
	if want := "authentication: fatal: Authentication failed for 'https://example.invalid/o/r.git/'"; err.Error() != want {
		t.Errorf("error text = %q, want %q", err.Error(), want)
	}
	if res.ExitCode != 128 || !strings.Contains(string(res.Stdout), "partial") || !strings.Contains(string(res.Stderr), "Authentication failed") {
		t.Errorf("Result = exit %d stdout %q stderr %q", res.ExitCode, res.Stdout, res.Stderr)
	}
}

func TestF10_A4_diskFullStderrFixtureThroughClone(t *testing.T) {
	fakeGit(t, "2.45.0", false, `echo "fatal: write error: No space left on device" >&2; exit 128`)
	_, err := newRunner(t, Options{}).Clone(t.Context(), CloneRequest{Dir: t.TempDir(), Name: "p", URL: "https://example.invalid/o/r.git"})
	var ge *Error
	if !errors.As(err, &ge) || ge.Cause != CauseDiskFull {
		t.Fatalf("Clone = %v, want a *Error with cause disk_full", err)
	}
	if want := "disk_full: fatal: write error: No space left on device"; err.Error() != want {
		t.Errorf("error text = %q, want %q", err.Error(), want)
	}
}

func TestF10_A4_successReportsDuration(t *testing.T) {
	fakeGit(t, "2.45.0", false, "sleep 0.2; echo hi")
	res, err := runStatus(t, newRunner(t, Options{}), t.TempDir())
	if err != nil || res.ExitCode != 0 || strings.TrimSpace(string(res.Stdout)) != "hi" {
		t.Fatalf("Run = %+v, %v", res, err)
	}
	if res.Duration < 150*time.Millisecond || res.Duration > 10*time.Second {
		t.Errorf("Duration = %v, want about 200ms", res.Duration)
	}
	if res.StdoutTruncated || res.StderrTruncated {
		t.Error("a short output was flagged as truncated")
	}
}

func TestF10_A4_outputCapsFlagTruncationWithoutBlockingTheChild(t *testing.T) {
	fakeGit(t, "2.45.0", false, `head -c 3000000 /dev/zero | tr '\000' a; head -c 2000000 /dev/zero | tr '\000' b >&2`)
	res, err := runStatus(t, newRunner(t, Options{MaxStdout: 1000, MaxStderr: 500}), t.TempDir())
	if err != nil {
		t.Fatalf("Run = %v; truncated output is not an error", err)
	}
	if len(res.Stdout) != 1000 || !res.StdoutTruncated || len(res.Stderr) != 500 || !res.StderrTruncated {
		t.Errorf("stdout %d (truncated %v), stderr %d (truncated %v); want 1000 and 500 bytes, both flagged",
			len(res.Stdout), res.StdoutTruncated, len(res.Stderr), res.StderrTruncated)
	}
	res, err = runStatus(t, newRunner(t, Options{}), t.TempDir())
	if err != nil || len(res.Stdout) > DefaultMaxStdout || len(res.Stderr) > DefaultMaxStderr || !res.StdoutTruncated || !res.StderrTruncated {
		t.Errorf("with default caps: stdout %d, stderr %d, truncated %v/%v, err %v", len(res.Stdout), len(res.Stderr), res.StdoutTruncated, res.StderrTruncated, err)
	}
}

// killsGroup starts a command that leaves a grandchild running, ends it with stop, and
// checks that Run returns promptly and the grandchild is gone.
func killsGroup(t *testing.T, opts Options, wantErr error, stop func(cancel context.CancelFunc)) {
	t.Helper()
	dir := fakeGit(t, "2.45.0", false, `sleep 20 &
echo $! > "$d/child.pid"
sleep 20`)
	t.Cleanup(func() { // test-owned processes never outlive the test
		if b, err := os.ReadFile(filepath.Join(dir, "child.pid")); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	r := newRunner(t, opts)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stop(cancel)
	done := make(chan error, 1)
	start := time.Now()
	go func() { _, err := runStatus2(ctx, r, t.TempDir()); done <- err }()
	var err error
	select {
	case err = <-done:
	case <-time.After(12 * time.Second):
		t.Fatal("Run did not return: a grandchild that holds the pipes must be killed with its group")
	}
	if !errors.Is(err, wantErr) {
		t.Errorf("Run = %v, want %v", err, wantErr)
	}
	if time.Since(start) > 8*time.Second {
		t.Errorf("Run took %v after the cancel", time.Since(start))
	}
	b, rerr := os.ReadFile(filepath.Join(dir, "child.pid"))
	if rerr != nil {
		t.Fatalf("the child never started: %v", rerr)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	deadline := time.Now().Add(3 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("grandchild %d is still running after the command was cancelled", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func runStatus2(ctx context.Context, r *Runner, dir string) (Result, error) {
	return r.Run(ctx, Cmd{Dir: dir, Sub: "status"})
}

func TestF10_A4_timeoutKillsTheWholeProcessGroup(t *testing.T) {
	killsGroup(t, Options{Timeout: time.Second}, ErrTimeout, func(context.CancelFunc) {})
}

func TestF10_A4_cancelKillsTheWholeProcessGroup(t *testing.T) {
	killsGroup(t, Options{}, context.Canceled, func(cancel context.CancelFunc) {
		time.AfterFunc(time.Second, cancel)
	})
}

func TestF10_A4_versionParseAndLfsDetection_lfsInstalledOrNot(t *testing.T) {
	fakeGit(t, "2.45.0", true, "echo ok")
	if ok, err := newRunner(t, Options{}).HasLFS(t.Context()); err != nil || !ok {
		t.Errorf("HasLFS with git-lfs installed = %v, %v; want true", ok, err)
	}
	fakeGit(t, "2.45.0", false, "echo ok")
	if ok, err := newRunner(t, Options{}).HasLFS(t.Context()); err != nil || ok {
		t.Errorf("HasLFS without git-lfs = %v, %v; want false and no error", ok, err)
	}
}

// Because the runner never reads the user's global or system configuration, the LFS
// filters a normal `git lfs install` writes there are not seen: the runner has to supply
// them per process when git-lfs is installed, or "LFS is used if installed" is not true.
func TestF10_edge_lfsFiltersConfiguredPerProcessOnlyWhenInstalled(t *testing.T) {
	for _, installed := range []bool{true, false} {
		dir := fakeGit(t, "2.45.0", installed, "echo ok")
		if _, err := newRunner(t, Options{}).Clone(t.Context(), CloneRequest{Dir: t.TempDir(), Name: "p", URL: "https://example.invalid/o/r.git"}); err != nil {
			t.Fatal(err)
		}
		var lfs []ConfigPair
		for _, p := range pairs(t, lastEnv(t, dir)) {
			if strings.HasPrefix(p.Key, "filter.lfs.") {
				lfs = append(lfs, p)
			}
		}
		if installed {
			var process bool
			for _, p := range lfs {
				process = process || p.Key == "filter.lfs.process" && strings.Contains(p.Value, "git-lfs filter-process")
			}
			if !process {
				t.Errorf("git-lfs is installed but the clone config has no filter.lfs.process: %v", lfs)
			}
		} else if len(lfs) != 0 {
			t.Errorf("git-lfs is not installed but the clone config has %v", lfs)
		}
	}
}

func TestF10_A1_cloneProgressDeliveredToCallbackEvenWhenStderrIsCapped(t *testing.T) {
	fakeGit(t, "2.45.0", false, `printf "Cloning into 'proj'...\n" >&2
i=0
while [ $i -le 100 ]; do printf 'Receiving objects: %3d%% (%d/100), 1.00 MiB | 1.00 MiB/s\r' $i $i >&2; i=$((i+10)); done
printf 'Receiving objects: 100%% (100/100), done.\n' >&2
printf 'Resolving deltas: 100%% (5/5), done.\n' >&2`)
	var got []Progress
	res, err := newRunner(t, Options{MaxStderr: 200}).Clone(t.Context(), CloneRequest{
		Dir: t.TempDir(), Name: "proj", URL: "https://example.invalid/o/r.git",
		OnProgress: func(p Progress) { got = append(got, p) },
	})
	if err != nil || !res.StderrTruncated {
		t.Fatalf("Clone = %+v, %v; want success with the stderr cap hit", res, err)
	}
	if len(got) < 5 {
		t.Fatalf("OnProgress called %d times, want an event per update: %v", len(got), got)
	}
	last := -1
	var recvDone, deltas bool
	for _, p := range got {
		if p.Phase == "Receiving objects" {
			if p.Percent < last {
				t.Errorf("percent went backwards: %v", got)
			}
			last = p.Percent
			recvDone = recvDone || p.Percent == 100
		}
		deltas = deltas || p.Phase == "Resolving deltas" && p.Percent == 100
	}
	if !recvDone || !deltas {
		t.Errorf("progress events %v miss the final Receiving objects or Resolving deltas update", got)
	}
}
