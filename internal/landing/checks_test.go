package landing

import (
	"bytes"
	"context"
	"encoding/json"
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

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/redact"
	"github.com/shipafk/shipafk/internal/session"
	"github.com/shipafk/shipafk/internal/testkit"
)

type checkSessions struct {
	Sessions
	sess session.Session
}

func (c checkSessions) Get(context.Context, string) (session.Session, error) { return c.sess, nil }

type checkMemberEnv []string

func (e checkMemberEnv) MemberEnv(context.Context, string) (agent.Env, error) {
	return agent.Env(e), nil
}

// checkRig is a worker rig with a main checkout and the worktree of a session.
type checkRig struct {
	*workerRig
	main, tree string
}

func newCheckRig(t *testing.T) *checkRig {
	t.Helper()
	// No git setting of the person who runs the tests applies.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", home)

	r := &checkRig{workerRig: newWorkerRig(t), main: t.TempDir(), tree: filepath.Join(t.TempDir(), "tree")}
	r.git(r.main, "init", "-b", "main")
	r.write(r.main, "a.txt", "one\n")
	r.git(r.main, "add", "a.txt")
	r.git(r.main, "commit", "-m", "start")
	r.git(r.main, "worktree", "add", "-b", "side", r.tree)

	clk := clock.Real{}
	ids := id.NewGenerator(clk.Now)
	ctx, cancel := context.WithCancel(context.Background())
	jobs := job.New(ctx, job.Config{Notifier: r.notes, IDs: ids, Logger: slog.New(slog.DiscardHandler)})
	t.Cleanup(func() { cancel(); jobs.Wait() })
	repos, err := gitops.New(gitops.Config{
		DB: r.db, Clock: clk, IDs: ids, Jobs: jobs, Notifier: r.notes,
		Git: git.Options{Config: []git.ConfigPair{
			{Key: "core.fsmonitor", Value: "false"},
			{Key: "core.hooksPath", Value: os.DevNull},
		}},
		Project: func(context.Context, string) (string, error) { return r.main, nil },
		Env:     func(context.Context, string) (map[string]string, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	r.s.cfg.Git = repos
	r.s.cfg.Env = checkMemberEnv{"CHECK_MARK=yes"}
	r.s.cfg.Sessions = checkSessions{sess: session.Session{ID: "s1", ProjectID: "p1", MemberID: "m1", Workdir: r.tree}}
	r.s.cfg.DataDir = t.TempDir()
	r.s.steps.check = nil // the real one
	return r
}

func (r *checkRig) git(dir string, args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid",
		"-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.Output()
	if err != nil {
		r.t.Fatalf("git %s: %v", args[0], err)
	}
	return strings.TrimSpace(string(out))
}

func (r *checkRig) write(dir, name, content string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *checkRig) read(name string) string {
	r.t.Helper()
	b, err := os.ReadFile(filepath.Join(r.tree, name))
	if err != nil {
		r.t.Fatal(err)
	}
	return string(b)
}

func (r *checkRig) exists(name string) bool {
	r.t.Helper()
	_, err := os.Stat(filepath.Join(r.tree, name))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		r.t.Fatal(err)
	}
	return err == nil
}

// projectFile commits a project file on the session's branch. The shell is fixed, so the
// user's own shell does not decide what a command means.
func (r *checkRig) projectFile(shell, check string) {
	r.t.Helper()
	if shell == "" {
		shell = checkOnOS("cmd", "bash")
	}
	b, err := json.Marshal(map[string]any{"shell": shell, "check": check, "check_timeout_s": 60})
	if err != nil {
		r.t.Fatal(err)
	}
	r.write(r.tree, brand.ProjectFile, string(b))
	r.git(r.tree, "add", brand.ProjectFile)
	r.git(r.tree, "commit", "-m", "checks")
}

// checking makes an entry that is being checked and runs the step on it.
func (r *checkRig) checking(ctx context.Context) (step, error) {
	r.t.Helper()
	r.put("l1", "p1", StateChecking)
	return r.s.check(ctx, r.get("l1"))
}

func (r *checkRig) log(landingID string) string {
	r.t.Helper()
	b, err := os.ReadFile(filepath.Join(r.s.cfg.DataDir, "logs", "landing", landingID+".log"))
	if err != nil {
		r.t.Fatal(err)
	}
	return string(b)
}

func checkOnOS(windows, unix string) string {
	if runtime.GOOS == "windows" {
		return windows
	}
	return unix
}

func TestF19_3_FailingChecksLeaveTheDefaultBranch(t *testing.T) {
	r := newCheckRig(t)
	command := checkOnOS("type notes.txt& exit 3", "cat notes.txt; exit 3")
	r.projectFile("", command)
	r.write(r.tree, "notes.txt", "only-in-the-output\n")
	before := r.git(r.main, "rev-parse", "main")
	r.s.steps.finish = func(context.Context, Landing) (step, error) {
		r.git(r.main, "merge", "--ff-only", "side")
		return next, nil
	}
	r.start()
	a := r.insert("p1", r.session("p1"))
	r.waitState(a.ID, StateChecksFailed)

	got := r.get(a.ID)
	if got.Detail.ExitCode == nil || *got.Detail.ExitCode != 3 {
		t.Errorf("exit code %v, want 3", got.Detail.ExitCode)
	}
	if !strings.Contains(got.Detail.LogTail, "only-in-the-output") {
		t.Error("the tail does not have the output")
	}
	if now := r.git(r.main, "rev-parse", "main"); now != before {
		t.Error("the default branch moved")
	}
	prompt := r.s.FixPrompt(got)
	for _, want := range []string{command, "Exit code: 3", "only-in-the-output"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the prompt does not have %q", want)
		}
	}
	if !strings.Contains(r.log(a.ID), "only-in-the-output") {
		t.Error("the log does not have the output")
	}
	if u := r.undone(); len(u) != 1 || u[0] != a.ID {
		t.Errorf("aborted %v, want the entry once", u)
	}
}

func TestF19_3_AFailedUndoKeepsTheEntryInChecking(t *testing.T) {
	r := newCheckRig(t)
	undo := r.flakyAbort()
	r.projectFile("", "exit 3")
	r.start()
	r.put("l1", "p1", StateChecking)
	r.savedCommit("l1")

	res, err := r.s.check(context.Background(), r.get("l1"))
	if err != nil || res != stop {
		t.Fatalf("check = %v, %v; want stop", res, err)
	}
	got := r.wantKeptThenMoved(undo, "l1", StateChecking, StateChecksFailed)
	if got.Detail.ExitCode == nil || *got.Detail.ExitCode != 3 {
		t.Errorf("exit code %v, want 3", got.Detail.ExitCode)
	}
}

func TestF19_PassingChecksGoOn(t *testing.T) {
	r := newCheckRig(t)
	// Passes only with the member's environment and in the worktree.
	r.projectFile("", checkOnOS(
		`if "%CHECK_MARK%"=="yes" (echo x>ran) else (exit 1)`,
		`test "$CHECK_MARK" = yes && echo x > ran`))

	res, err := r.checking(context.Background())
	if err != nil || res != next {
		t.Fatalf("check = %v, %v; want next", res, err)
	}
	if got := r.get("l1"); got.State != StateChecking {
		t.Errorf("the entry is %s", got.State)
	}
	if !r.exists("ran") {
		t.Error("the command did not run in the worktree")
	}
	if len(r.undone()) != 0 {
		t.Error("the rebase of a passing entry was undone")
	}
}

func TestF19_AProjectWithoutChecksLandsWithTheLabel(t *testing.T) {
	r := newCheckRig(t)
	r.start()
	a := r.insert("p1", r.session("p1"))
	r.waitState(a.ID, StateLanded)
	if got := r.get(a.ID).Detail.Reason; got != "No checks configured" {
		t.Errorf("reason %q", got)
	}
}

func TestF19_ChecksThatChangeFilesFail(t *testing.T) {
	cases := []struct {
		name, command, reason string
		code                  int
	}{
		{"and pass", "echo changed>> a.txt", "The checks changed files.", 0},
		{"and fail", checkOnOS("echo changed>> a.txt& exit 2", "echo changed>> a.txt; exit 2"),
			"The checks failed with exit code 2.", 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newCheckRig(t)
			r.projectFile("", c.command)

			res, err := r.checking(context.Background())
			if err != nil || res != stop {
				t.Fatalf("check = %v, %v; want stop", res, err)
			}
			got := r.get("l1")
			if got.State != StateChecksFailed || got.Detail.Reason != c.reason {
				t.Errorf("%s with %q", got.State, got.Detail.Reason)
			}
			if got.Detail.ExitCode == nil || *got.Detail.ExitCode != c.code {
				t.Errorf("exit code %v, want %d", got.Detail.ExitCode, c.code)
			}
			if r.read("a.txt") != "one\n" {
				t.Error("the file was not restored")
			}
		})
	}
}

func TestF19_ADirtyWorktreeIsNotChecked(t *testing.T) {
	r := newCheckRig(t)
	r.projectFile("", "echo x> ran")
	r.write(r.tree, "a.txt", "work of the member\n")

	if _, err := r.checking(context.Background()); !errors.Is(err, errTreeNotClean) {
		t.Fatalf("check = %v, want errTreeNotClean", err)
	}
	if r.exists("ran") {
		t.Error("the command ran")
	}
	if r.read("a.txt") != "work of the member\n" {
		t.Error("the change was lost")
	}
}

func TestF19_AnUnknownShellCountsAsFailedChecks(t *testing.T) {
	r := newCheckRig(t)
	r.projectFile("nonsense", "echo x> ran")

	if _, err := r.checking(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := r.get("l1")
	if got.State != StateChecksFailed || got.Detail.Reason != noCheckShellText || got.Detail.ExitCode != nil {
		t.Errorf("%s with %q and %v", got.State, got.Detail.Reason, got.Detail.ExitCode)
	}
	if r.exists("ran") {
		t.Error("the command ran")
	}
}

// longCheck changes a tracked file, starts a child that ignores the signals that ask it to
// end and writes "late" after a few seconds, then writes "started" and waits.
func (r *checkRig) longCheck() {
	r.t.Helper()
	if runtime.GOOS == "windows" {
		r.write(r.tree, "child.cmd", "@ping -n 4 127.0.0.1 >nul\r\n@echo x>late\r\n")
		r.projectFile("", "echo changed>> a.txt& start /b cmd /c child.cmd & echo x>started& ping -n 60 127.0.0.1 >nul")
		return
	}
	r.projectFile("", "trap '' TERM INT HUP; echo changed >> a.txt; (sleep 3; echo x > late) & echo x > started; sleep 60")
}

// stopped checks that nothing of the long check is left.
func (r *checkRig) stopped() {
	r.t.Helper()
	time.Sleep(5 * time.Second)
	if r.exists("late") {
		r.t.Error("the child of the check was not stopped")
	}
	if r.read("a.txt") != "one\n" {
		r.t.Error("the file was not restored")
	}
}

func TestF19_ATimeoutStopsTheWholeCheck(t *testing.T) {
	r := newCheckRig(t)
	r.longCheck()
	fake := clock.NewFake(time.Now())
	r.s.cfg.Clock = fake
	r.put("l1", "p1", StateChecking)
	l := r.get("l1")

	done := make(chan error, 1)
	go func() {
		_, err := r.s.check(context.Background(), l)
		done <- err
	}()
	r.until("the check to start", func() bool { return fake.Pending() > 0 && r.exists("started") })
	fake.Advance(time.Minute)
	if err := workerReceive(t, done); err != nil {
		t.Fatal(err)
	}

	got := r.get("l1")
	const want = "The checks were stopped, because they ran for more than 60 seconds."
	if got.State != StateChecksFailed || got.Detail.Reason != want || got.Detail.ExitCode != nil {
		t.Errorf("%s with %q and %v", got.State, got.Detail.Reason, got.Detail.ExitCode)
	}
	r.stopped()
}

func TestF19_ACancelStopsTheWholeCheck(t *testing.T) {
	r := newCheckRig(t)
	r.longCheck()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.put("l1", "p1", StateChecking)
	l := r.get("l1")

	done := make(chan error, 1)
	go func() {
		_, err := r.s.check(ctx, l)
		done <- err
	}()
	r.until("the check to start", func() bool { return r.exists("started") })
	cancel()
	if err := workerReceive(t, done); !errors.Is(err, context.Canceled) {
		t.Errorf("check = %v, want context.Canceled", err)
	}
	if got := r.get("l1"); got.State != StateChecking {
		t.Errorf("the entry is %s", got.State)
	}
	r.stopped()
}

func TestF19_SecretsAreMaskedInTheDetail(t *testing.T) {
	r := newCheckRig(t)
	secrets := testkit.NewSecrets()
	value := secrets.New(t, "check output")
	r.s.cfg.Masker.SetSource("test", func(context.Context, string, string) []string { return []string{value} })
	r.projectFile("", checkOnOS("type out.txt& exit 1", "cat out.txt; exit 1"))
	// The second one lies across the start of the tail.
	r.write(r.tree, "out.txt", value+strings.Repeat("y", checkTail-len(value)/2)+"\n"+value+"\n")

	if _, err := r.checking(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := r.get("l1")
	secrets.AssertAbsent(t, "the detail", []byte(got.Detail.LogTail))
	secrets.AssertAbsent(t, "the prompt", []byte(r.s.FixPrompt(got)))
	if !strings.Contains(got.Detail.LogTail, "••••") {
		t.Error("the tail has no mask")
	}
	if strings.Contains(got.Detail.LogTail, value[len(value)-8:]) {
		t.Error("the tail has a part of the secret")
	}
	if n := utf8.RuneCountInString(got.Detail.LogTail); n > checkTail {
		t.Errorf("the tail has %d characters", n)
	}
	log := r.log("l1")
	secrets.AssertAbsent(t, "the check log", []byte(log))
	if !strings.Contains(log, "••••") {
		t.Error("the log has no mask")
	}
}

// maskedOutput is a check output with the mask of a real Masker that knows one secret.
func maskedOutput(t *testing.T, limit int) (out *checkOutput, log *bytes.Buffer, value string) {
	t.Helper()
	value = testkit.NewSecrets().New(t, "check output")
	s := &Service{}
	s.cfg.Masker = redact.New()
	s.cfg.Masker.SetSource("test", func(context.Context, string, string) []string { return []string{value} })
	log = &bytes.Buffer{}
	return newCheckOutput(log, limit, s.checkMask(context.Background(), "p1", "m1")), log, value
}

// writeOutput writes each part with a call of its own.
func writeOutput(t *testing.T, out *checkOutput, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if n, err := out.Write([]byte(p)); n != len(p) || err != nil {
			t.Fatalf("Write = %d, %v; want %d", n, err, len(p))
		}
	}
}

// The logs below are not printed when they are wrong: they may hold the secret.

func TestF19_ASecretSplitOverTwoWritesIsMaskedInTheLog(t *testing.T) {
	for name, end := range map[string]string{"line feed": "\n", "carriage return": "\r"} {
		t.Run(name, func(t *testing.T) {
			out, log, value := maskedOutput(t, maxCheckLog)
			writeOutput(t, out, "key="+value[:10])
			if log.Len() != 0 {
				t.Error("a line that has not ended was logged")
			}
			writeOutput(t, out, value[10:]+end+"next")
			if log.String() != "key=••••"+end {
				t.Error("the log does not hold just the masked line")
			}
			out.finish()
			if log.String() != "key=••••"+end+"next" {
				t.Error("the finished log is not the masked output")
			}
		})
	}
}

func TestF19_ASecretInTheLastLineIsMaskedInTheLog(t *testing.T) {
	out, log, value := maskedOutput(t, maxCheckLog)
	writeOutput(t, out, "first\nkey="+value)
	out.finish()
	if log.String() != "first\nkey=••••" {
		t.Error("the log is not the masked output")
	}
}

func TestF19_ASecretAcrossTheLogLimitLeavesNoPart(t *testing.T) {
	for name, end := range map[string]string{"ended line": "\nmore\n", "last line": ""} {
		t.Run(name, func(t *testing.T) {
			limit := len(logCutText) + 10
			out, log, value := maskedOutput(t, limit)
			writeOutput(t, out, "12345"+value+end)
			out.finish()
			if log.String() != "12345"+"••••"[:5]+logCutText {
				t.Error("the log is not the masked output cut at its limit")
			}
			if log.Len() != limit {
				t.Errorf("the log has %d bytes, want %d", log.Len(), limit)
			}
		})
	}
}

func TestF19_ATooLongLineIsLeftOutOfTheLog(t *testing.T) {
	long := strings.Repeat("x", maxCheckLine)
	for _, split := range []bool{false, true} {
		t.Run(map[bool]string{false: "one write", true: "many writes"}[split], func(t *testing.T) {
			out, log, value := maskedOutput(t, maxCheckLog)
			parts := []string{"before\n", long, value[:10], value[10:], "\nafter ", value, "\n"}
			if !split {
				parts = []string{strings.Join(parts, "")}
			}
			writeOutput(t, out, parts...)
			out.finish()
			if log.String() != "before\n"+logLongLineText+"after ••••\n" {
				t.Error("the log does not hold the note in place of the long line and the lines around it")
			}
		})
	}
}

func TestF19_OutputThatCannotBeMaskedIsNotLogged(t *testing.T) {
	r := newCheckRig(t)
	// A source that never answers in time.
	r.s.cfg.Masker.SetSource("test", func(ctx context.Context, _, _ string) []string {
		<-ctx.Done()
		return nil
	})
	r.projectFile("", checkOnOS("type out.txt& exit 1", "cat out.txt; exit 1"))
	r.write(r.tree, "out.txt", "raw-output-one\nraw-output-two")

	if _, err := r.checking(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := r.get("l1"); got.State != StateChecksFailed {
		t.Errorf("the entry is %s", got.State)
	}
	log := r.log("l1")
	if strings.Contains(log, "raw-output") {
		t.Error("the log has output that was not masked")
	}
	if !strings.Contains(log, logUnmaskedText) {
		t.Error("the log does not say that output is missing")
	}
}

func TestF19_TheCheckLogHasALimit(t *testing.T) {
	var log bytes.Buffer
	limit := len(logCutText) + 10
	out := newCheckOutput(&log, limit, func(p []byte) []byte { return p })
	for _, p := range []string{"123456", "789012", "345678"} {
		if n, err := out.Write([]byte(p)); n != len(p) || err != nil {
			t.Fatalf("Write = %d, %v", n, err)
		}
	}
	out.finish()
	if got := log.String(); got != "1234567890"+logCutText || len(got) != limit {
		t.Errorf("log %q", got)
	}
	if string(out.end) != "123456789012345678" {
		t.Errorf("end %q", out.end)
	}
}

func TestF19_OldCheckLogsAreDeleted(t *testing.T) {
	r := newCheckRig(t)
	dir := filepath.Join(r.s.cfg.DataDir, "logs", "landing")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, age := range map[string]time.Duration{"old.log": 31, "new.log": 29, "old.txt": 31} {
		r.write(dir, name, "x")
		at := time.Now().Add(-age * 24 * time.Hour)
		if err := os.Chtimes(filepath.Join(dir, name), at, at); err != nil {
			t.Fatal(err)
		}
	}
	r.s.purgeCheckLogs()
	for name, kept := range map[string]bool{"old.log": false, "new.log": true, "old.txt": true} {
		_, err := os.Stat(filepath.Join(dir, name))
		if (err == nil) != kept {
			t.Errorf("%s: kept is %v, want %v", name, err == nil, kept)
		}
	}
}
