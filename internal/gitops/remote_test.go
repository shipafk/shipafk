package gitops_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/testkit"
)

// The tests that start a remote job through a method need Service.Runner.

// init makes a copy of the test binary that is named git a recorder: it notes its arguments
// beside itself and runs the real git. It works the same on every system.
func init() {
	if strings.TrimSuffix(strings.ToLower(filepath.Base(os.Args[0])), ".exe") == "git" {
		os.Exit(remoteRecordingGit(filepath.Dir(os.Args[0])))
	}
}

func remoteRecordingGit(dir string) int {
	realGit, err := os.ReadFile(filepath.Join(dir, "real"))
	if err != nil {
		return 125
	}
	line, err := json.Marshal(os.Args[1:])
	if err != nil {
		return 125
	}
	calls, err := os.OpenFile(filepath.Join(dir, "calls"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return 125
	}
	_, err = calls.Write(append(line, '\n'))
	if closeErr := calls.Close(); err != nil || closeErr != nil {
		return 125
	}
	cmd := exec.Command(string(realGit), os.Args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	var exit *exec.ExitError
	if err := cmd.Run(); errors.As(err, &exit) {
		return exit.ExitCode()
	} else if err != nil {
		return 125
	}
	return 0
}

type remoteEvent struct {
	JobID string  `json:"job_id"`
	State string  `json:"state"`
	Error *string `json:"error"`
	raw   string
}

type remoteNotifier struct{ events chan remoteEvent }

func (n remoteNotifier) Notify(_ context.Context, event string, params any, _ rpc.Audience) {
	if event != "job.progress" {
		return
	}
	b, err := json.Marshal(params)
	if err != nil {
		return
	}
	var e remoteEvent
	if json.Unmarshal(b, &e) != nil {
		return
	}
	e.raw = string(b)
	n.events <- e
}

type remoteLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *remoteLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *remoteLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// remoteRig is a project whose main checkout is a clone of a bare repository, and a second
// clone that stands for another person.
type remoteRig struct {
	t                 *testing.T
	svc               *gitops.Service
	router            *rpc.Router
	repo, bare, other string
	realGit           string
	events            chan remoteEvent
	seen              []string // every event and answer, as sent
	logs              *remoteLog
	envAsked          []string // the members whose sign-in was asked for
	envErr            error    // what asking for a sign-in fails with
}

func newRemoteRig(t *testing.T, on ...feature.Key) *remoteRig {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	rig := &remoteRig{
		t: t, repo: t.TempDir(), bare: t.TempDir(), other: t.TempDir(), realGit: realGit,
		events: make(chan remoteEvent, 1000), logs: &remoteLog{},
	}
	rig.git(rig.bare, "init", "-q", "--bare", "-b", "main")
	rig.git(rig.other, "clone", "-q", rig.bare, ".")
	rig.git(rig.other, "symbolic-ref", "HEAD", "refs/heads/main")
	rig.commit(rig.other, "a.txt", "seed")
	rig.git(rig.other, "push", "-q", "-u", "origin", "main")
	rig.git(rig.repo, "clone", "-q", rig.bare, ".")

	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`INSERT INTO members(id, display_name, role, git_name, git_email, created_at) VALUES (?, 'Ravi', 'owner', ?, ?, 1)`,
		changeMember, changeName, changeEmail); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO projects(id, slug, name, path, default_branch, created_at) VALUES (?, 'p', 'p', ?, 'main', 1)`,
		changeProject, rig.repo); err != nil {
		t.Fatal(err)
	}

	logger := slog.New(slog.NewTextHandler(rig.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	clk := clock.Real{}
	ids := id.NewGenerator(clk.Now)
	ctx, stop := context.WithCancel(context.Background())
	notifier := remoteNotifier{events: rig.events}
	jobs := job.New(ctx, job.Config{Notifier: notifier, IDs: ids, Logger: logger})
	t.Cleanup(func() { stop(); jobs.Wait() })

	rig.svc, err = gitops.New(gitops.Config{
		DB: db, Clock: clk, IDs: ids, Jobs: jobs, Notifier: notifier, Logger: logger,
		Git: git.Options{AllowFileProtocol: true, Logger: logger, Config: []git.ConfigPair{
			{Key: "core.fsmonitor", Value: "false"},
			{Key: "core.hooksPath", Value: os.DevNull},
		}},
		Project: resolveLookup(db),
		Env: func(_ context.Context, memberID string) (map[string]string, error) {
			rig.envAsked = append(rig.envAsked, memberID)
			return nil, rig.envErr
		},
	})
	if err != nil {
		t.Fatalf("gitops.New: %v", err)
	}
	rig.router = rpc.NewRouter(logger)
	rig.router.SetResolver("project_id", func(_ context.Context, projectID string) (rpc.Target, error) {
		return rpc.Target{ProjectID: projectID}, nil
	})
	names := []string{}
	for _, f := range on {
		names = append(names, string(f))
	}
	rig.svc.Register(rig.router, feature.New(names, nil))
	return rig
}

// git runs the real git as the test's own setup, apart from the runner under test.
func (rig *remoteRig) git(dir string, args ...string) string {
	rig.t.Helper()
	cmd := exec.Command(rig.realGit, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Seed", "GIT_AUTHOR_EMAIL=seed@example.com",
		"GIT_COMMITTER_NAME=Seed", "GIT_COMMITTER_EMAIL=seed@example.com")
	out, err := cmd.Output()
	if err != nil {
		rig.t.Fatalf("git %s: %v", args[0], err)
	}
	return strings.TrimSpace(string(out))
}

func (rig *remoteRig) write(dir, name, content string) {
	rig.t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		rig.t.Fatal(err)
	}
}

// commit writes the file name with the subject as its content and commits it in dir.
func (rig *remoteRig) commit(dir, name, subject string) {
	rig.t.Helper()
	rig.write(dir, name, subject+"\n")
	rig.git(dir, "add", "--", name)
	rig.git(dir, "commit", "-q", "-m", subject)
}

func (rig *remoteRig) head(dir, ref string) string {
	rig.t.Helper()
	return rig.git(dir, "rev-parse", ref)
}

// hook installs the pre-receive hook of the bare repository.
func (rig *remoteRig) hook(script string) {
	rig.t.Helper()
	dir := filepath.Join(rig.bare, "hooks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		rig.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pre-receive"), []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		rig.t.Fatal(err)
	}
}

type remoteAnswer struct {
	Result struct {
		JobID   string `json:"job_id"`
		Commits []struct {
			Subject string `json:"subject"`
		} `json:"commits"`
	} `json:"result"`
	Error *struct {
		Message string `json:"message"`
		Data    struct {
			Code string `json:"code"`
		} `json:"data"`
	} `json:"error"`
}

func (rig *remoteRig) call(method string, extra map[string]any) remoteAnswer {
	rig.t.Helper()
	params := map[string]any{"project_id": changeProject, "root": "main"}
	for k, v := range extra {
		params[k] = v
	}
	msg, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		rig.t.Fatal(err)
	}
	raw := rig.router.Serve(context.Background(), changeCaller{}, msg)
	rig.seen = append(rig.seen, string(raw))
	var a remoteAnswer
	if err := json.Unmarshal(raw, &a); err != nil {
		rig.t.Fatal(err)
	}
	return a
}

// start calls a remote method that must be accepted and returns the job id.
func (rig *remoteRig) start(method string) string {
	rig.t.Helper()
	a := rig.call(method, nil)
	if a.Error != nil {
		rig.t.Fatalf("%s refused with %s: %s", method, a.Error.Data.Code, a.Error.Message)
	}
	if a.Result.JobID == "" {
		rig.t.Fatalf("%s: no job id", method)
	}
	return a.Result.JobID
}

// wait returns the final event of a job.
func (rig *remoteRig) wait(jobID string) remoteEvent {
	rig.t.Helper()
	deadline := time.After(time.Minute)
	for {
		select {
		case e := <-rig.events:
			rig.seen = append(rig.seen, e.raw)
			if e.JobID == jobID && e.State != "running" {
				return e
			}
		case <-deadline:
			rig.t.Fatal("the job did not end")
		}
	}
}

func (rig *remoteRig) succeeds(method string) {
	rig.t.Helper()
	if e := rig.wait(rig.start(method)); e.State != "succeeded" {
		reason := ""
		if e.Error != nil {
			reason = *e.Error
		}
		rig.t.Fatalf("%s: %s: %s", method, e.State, reason)
	}
}

// fails returns the reason of a job that must fail.
func (rig *remoteRig) fails(method string) string {
	rig.t.Helper()
	e := rig.wait(rig.start(method))
	if e.State != "failed" || e.Error == nil {
		rig.t.Fatalf("%s: state %s, want failed with a reason", method, e.State)
	}
	return *e.Error
}

func (rig *remoteRig) refused(method, code string) {
	rig.t.Helper()
	a := rig.call(method, nil)
	if a.Error == nil {
		rig.t.Fatalf("%s accepted, want %s", method, code)
	}
	if a.Error.Data.Code != code {
		rig.t.Fatalf("%s: code %s (%s), want %s", method, a.Error.Data.Code, a.Error.Message, code)
	}
}

// recordGit puts a recording git first on PATH and returns what reads its calls.
func (rig *remoteRig) recordGit() (calls func() [][]string) {
	rig.t.Helper()
	dir := rig.t.TempDir()
	self, err := os.Executable()
	if err != nil {
		rig.t.Fatal(err)
	}
	name := "git"
	if runtime.GOOS == "windows" {
		name = "git.exe"
	}
	src, err := os.Open(self)
	if err != nil {
		rig.t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_WRONLY, 0o700)
	if err != nil {
		rig.t.Fatal(err)
	}
	_, err = io.Copy(dst, src)
	if closeErr := dst.Close(); err != nil || closeErr != nil {
		rig.t.Fatal(err, closeErr)
	}
	rig.write(dir, "real", rig.realGit)
	testkit.UsePath(rig.t, dir)
	return func() [][]string {
		rig.t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, "calls"))
		if err != nil {
			rig.t.Fatal(err)
		}
		var out [][]string
		for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			var args []string
			if err := json.Unmarshal([]byte(l), &args); err != nil {
				rig.t.Fatal(err)
			}
			out = append(out, args)
		}
		return out
	}
}

func TestF18_2_pullFastForwardsACleanCheckout(t *testing.T) {
	rig := newRemoteRig(t, feature.Git)
	rig.commit(rig.other, "b.txt", "second")
	rig.commit(rig.other, "c.txt", "third")
	rig.git(rig.other, "push", "-q")

	rig.succeeds("git.pull")

	if got, want := rig.head(rig.repo, "HEAD"), rig.head(rig.bare, "main"); got != want {
		t.Errorf("HEAD is %s, want %s", got, want)
	}
	a := rig.call("git.log", map[string]any{"limit": 10})
	if a.Error != nil {
		t.Fatalf("git.log: %s", a.Error.Message)
	}
	var subjects []string
	for _, c := range a.Result.Commits {
		subjects = append(subjects, c.Subject)
	}
	for _, want := range []string{"second", "third"} {
		if !slices.Contains(subjects, want) {
			t.Errorf("the log %q does not hold %q", subjects, want)
		}
	}
}

func TestF18_3_aDivergedBranchIsUnchangedAfterPull(t *testing.T) {
	rig := newRemoteRig(t, feature.Git)
	rig.commit(rig.other, "b.txt", "theirs one")
	rig.commit(rig.other, "c.txt", "theirs two")
	rig.git(rig.other, "push", "-q")
	rig.commit(rig.repo, "d.txt", "ours")
	before := rig.head(rig.repo, "HEAD")

	reason := rig.fails("git.pull")

	want := "Your branch and the remote have both moved on. Commits only on your branch: 1. Commits only on the remote: 2."
	if reason != want {
		t.Errorf("reason %q, want %q", reason, want)
	}
	if got := rig.head(rig.repo, "HEAD"); got != before {
		t.Errorf("HEAD moved from %s to %s", before, got)
	}
	if got := rig.git(rig.repo, "status", "--porcelain"); got != "" {
		t.Errorf("the checkout changed: %q", got)
	}
}

func TestF18_4_aRejectedPushShowsTheRemotesMessageAndNeverForces(t *testing.T) {
	rig := newRemoteRig(t, feature.Git)
	secret := "tok" + "en-in-a-hook-message"
	rig.hook("echo 'this branch is protected by the test'\n" +
		"echo 'rules: https://member:" + secret + "@example.com/rules' >&2\nexit 1\n")
	rig.commit(rig.repo, "b.txt", "ours")
	before := rig.head(rig.bare, "main")
	calls := rig.recordGit()

	reason := rig.fails("git.push")

	if !strings.Contains(reason, "this branch is protected by the test") {
		t.Error("the remote's message did not reach the member")
	}
	if !strings.Contains(reason, "https://example.com/rules") || strings.Contains(strings.Join(rig.seen, "\n"), secret) {
		t.Error("the remote's message was not cleaned of credentials")
	}
	if got := rig.head(rig.bare, "main"); got != before {
		t.Error("the remote branch moved")
	}
	pushes := 0
	for _, args := range calls() {
		if !slices.Contains(args, "push") {
			continue
		}
		pushes++
		for _, a := range args {
			if a == "-f" || strings.HasPrefix(a, "--force") || a == "--mirror" || strings.HasPrefix(a, "+") {
				t.Errorf("git push got the force option %q", a)
			}
		}
	}
	if pushes != 1 {
		t.Errorf("%d pushes were recorded, want 1", pushes)
	}
}

func TestF18_aTokenInTheRemoteURLAppearsInNoEventErrorOrLog(t *testing.T) {
	rig := newRemoteRig(t, feature.Git)
	t.Setenv("NO_PROXY", "127.0.0.1")
	t.Setenv("no_proxy", "127.0.0.1")
	secret := "tok" + "en-in-the-remote-url"
	// Nothing listens on port 1, so every method fails at the connection.
	rig.git(rig.repo, "remote", "set-url", "origin", "https://member:"+secret+"@127.0.0.1:1/repo.git")

	for _, method := range []string{"git.fetch", "git.pull", "git.push"} {
		reason := rig.fails(method)
		if !strings.Contains(reason, "could not be reached") {
			t.Errorf("%s did not fail as a network failure", method)
		}
	}
	err := rig.svc.FastForward(context.Background(), gitops.Root{ProjectID: changeProject, Dir: rig.repo, Main: true}, "main")
	if err == nil {
		t.Fatal("FastForward reached a remote that is not there")
	}

	for what, text := range map[string]string{
		"events and answers": strings.Join(rig.seen, "\n"),
		"the error":          err.Error(),
		"the log":            rig.logs.String(),
	} {
		if strings.Contains(text, secret) {
			t.Errorf("the token appears in %s", what)
		}
	}
}

func TestF18_aMissingRemoteRepositoryIsSaidInOneSentence(t *testing.T) {
	rig := newRemoteRig(t, feature.Git)
	rig.git(rig.repo, "remote", "set-url", "origin", filepath.Join(rig.bare, "gone"))
	if reason := rig.fails("git.fetch"); !strings.HasPrefix(reason, "The remote repository was not found") {
		t.Errorf("reason %q", reason)
	}
}

func TestF18_fetchMovesOnlyTheRemoteBranches(t *testing.T) {
	rig := newRemoteRig(t, feature.Git)
	rig.git(rig.other, "push", "-q", "origin", "main:short-lived")
	rig.succeeds("git.fetch")
	before := rig.head(rig.repo, "HEAD")

	rig.git(rig.other, "push", "-q", "origin", ":short-lived")
	rig.commit(rig.other, "b.txt", "second")
	rig.git(rig.other, "tag", "v1")
	rig.git(rig.other, "push", "-q", "origin", "main", "v1")
	rig.succeeds("git.fetch")

	if rig.head(rig.repo, "HEAD") != before {
		t.Error("fetch moved the local branch")
	}
	if rig.head(rig.repo, "refs/remotes/origin/main") != rig.head(rig.bare, "main") {
		t.Error("fetch did not move the remote branch")
	}
	if got := rig.git(rig.repo, "for-each-ref", "--format=%(refname)", "refs/remotes/origin/short-lived", "refs/tags"); got != "" {
		t.Errorf("a removed branch or a tag is there: %q", got)
	}
}

func TestF18_pushSetsTheUpstreamOfANewBranch(t *testing.T) {
	rig := newRemoteRig(t, feature.Git)
	rig.git(rig.repo, "switch", "-q", "-c", "topic")
	rig.commit(rig.repo, "b.txt", "ours")

	rig.succeeds("git.push")

	if rig.head(rig.bare, "refs/heads/topic") != rig.head(rig.repo, "HEAD") {
		t.Error("the branch did not arrive")
	}
	if got := rig.git(rig.repo, "rev-parse", "--symbolic-full-name", "@{upstream}"); got != "refs/remotes/origin/topic" {
		t.Errorf("upstream %q", got)
	}
}

func TestF18_pushBehindTheRemoteOverwritesNothing(t *testing.T) {
	rig := newRemoteRig(t, feature.Git)
	rig.commit(rig.other, "b.txt", "theirs")
	rig.git(rig.other, "push", "-q")
	rig.commit(rig.repo, "c.txt", "ours")
	before := rig.head(rig.bare, "main")

	if reason := rig.fails("git.push"); !strings.Contains(reason, "nothing was pushed") {
		t.Errorf("reason %q", reason)
	}
	if rig.head(rig.bare, "main") != before {
		t.Error("the remote branch moved")
	}
}

func TestF18_aSecondRemoteJobOfACheckoutIsAConflict(t *testing.T) {
	rig := newRemoteRig(t, feature.Git)
	release := filepath.Join(t.TempDir(), "release")
	// The hook ends by itself after about half a minute, so nothing waits for ever.
	rig.hook("i=0\nwhile [ ! -f '" + filepath.ToSlash(release) + "' ] && [ $i -lt 300 ]; do sleep 0.1; i=$((i+1)); done\n")
	rig.commit(rig.repo, "b.txt", "ours")

	first := rig.start("git.push")
	for _, method := range []string{"git.fetch", "git.pull", "git.push"} {
		rig.refused(method, "conflict")
	}
	rig.write(filepath.Dir(release), "release", "")
	if e := rig.wait(first); e.State != "succeeded" {
		t.Fatalf("the first job ended %s", e.State)
	}
	rig.succeeds("git.fetch")
}

func TestF18_pullRefusesBeforeItStartsAJob(t *testing.T) {
	for name, c := range map[string]struct {
		prepare func(*remoteRig)
		code    string
	}{
		"dirty":       {func(r *remoteRig) { r.write(r.repo, "new.txt", "x") }, "main_checkout_dirty"},
		"detached":    {func(r *remoteRig) { r.git(r.repo, "switch", "-q", "--detach") }, "failed_precondition"},
		"no upstream": {func(r *remoteRig) { r.git(r.repo, "switch", "-q", "-c", "topic") }, "failed_precondition"},
		"no remote":   {func(r *remoteRig) { r.git(r.repo, "remote", "remove", "origin") }, "failed_precondition"},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newRemoteRig(t, feature.Git)
			c.prepare(rig)
			before := rig.head(rig.repo, "HEAD")
			rig.refused("git.pull", c.code)
			if rig.head(rig.repo, "HEAD") != before {
				t.Error("HEAD moved")
			}
		})
	}
}

func TestF18_pullDoesNotOverwriteAnIgnoredFile(t *testing.T) {
	rig := newRemoteRig(t, feature.Git)
	rig.commit(rig.other, "local.env", "from the remote")
	rig.git(rig.other, "push", "-q")
	rig.write(filepath.Join(rig.repo, ".git", "info"), "exclude", "local.env\n")
	rig.write(rig.repo, "local.env", "mine\n")

	rig.fails("git.pull")

	b, err := os.ReadFile(filepath.Join(rig.repo, "local.env"))
	if err != nil || string(b) != "mine\n" {
		t.Error("the ignored file was overwritten")
	}
}

func TestF18_fastForwardMovesABranchOnlyForward(t *testing.T) {
	for _, checkedOut := range []bool{true, false} {
		rig := newRemoteRig(t, feature.Git)
		root := gitops.Root{ProjectID: changeProject, Dir: rig.repo, Main: true}
		if !checkedOut {
			rig.git(rig.repo, "switch", "-q", "-c", "topic")
		}
		rig.commit(rig.other, "b.txt", "second")
		rig.git(rig.other, "push", "-q")

		if err := rig.svc.FastForward(context.Background(), root, "main"); err != nil {
			t.Fatalf("checked out %v: %v", checkedOut, err)
		}
		if rig.head(rig.repo, "refs/heads/main") != rig.head(rig.bare, "main") {
			t.Errorf("checked out %v: main did not move", checkedOut)
		}
		if got := rig.git(rig.repo, "status", "--porcelain"); got != "" {
			t.Errorf("checked out %v: the checkout is not clean: %q", checkedOut, got)
		}

		// A branch that is only ahead stays, and one that has diverged says by how much.
		rig.git(rig.repo, "switch", "-q", "main")
		rig.commit(rig.repo, "c.txt", "ours")
		ours := rig.head(rig.repo, "HEAD")
		if err := rig.svc.FastForward(context.Background(), root, "main"); err != nil {
			t.Fatalf("ahead: %v", err)
		}
		rig.commit(rig.other, "d.txt", "theirs")
		rig.git(rig.other, "push", "-q")

		err := rig.svc.FastForward(context.Background(), root, "main")
		var diverged *gitops.DivergedError
		var refusal *rpc.Error
		if !errors.As(err, &diverged) || diverged.Ahead != 1 || diverged.Behind != 1 {
			t.Fatalf("diverged: %v", err)
		}
		if !errors.As(err, &refusal) || refusal.DataCode != "failed_precondition" {
			t.Errorf("diverged: no failed_precondition in %v", err)
		}
		if rig.head(rig.repo, "HEAD") != ours {
			t.Error("a diverged branch moved")
		}
	}
}

func TestF18_fastForwardLeavesADirtyCheckoutAlone(t *testing.T) {
	rig := newRemoteRig(t, feature.Git)
	rig.commit(rig.other, "b.txt", "second")
	rig.git(rig.other, "push", "-q")
	rig.write(rig.repo, "a.txt", "work in progress\n")
	before := rig.head(rig.repo, "HEAD")

	err := rig.svc.FastForward(context.Background(), gitops.Root{ProjectID: changeProject, Dir: rig.repo, Main: true}, "main")

	var refusal *rpc.Error
	if !errors.As(err, &refusal) || refusal.DataCode != "main_checkout_dirty" {
		t.Fatalf("got %v, want main_checkout_dirty", err)
	}
	if rig.head(rig.repo, "HEAD") != before {
		t.Error("HEAD moved")
	}
}

// behindRig is a rig whose remote has one commit more than the checkout knows of.
func behindRig(t *testing.T) (*remoteRig, gitops.Root) {
	t.Helper()
	rig := newRemoteRig(t, feature.Git)
	rig.commit(rig.other, "b.txt", "second")
	rig.git(rig.other, "push", "-q")
	return rig, gitops.Root{ProjectID: changeProject, Dir: rig.repo, Main: true}
}

// This one needs Service.Runner.
func TestF18_fastForwardWithAMemberUsesThatMembersSignIn(t *testing.T) {
	rig, root := behindRig(t)

	if err := rig.svc.FastForward(gitops.WithMember(context.Background(), changeMember), root, "main"); err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(rig.envAsked, []string{changeMember}) {
		t.Errorf("sign-ins asked for: %q, want only %q", rig.envAsked, changeMember)
	}
	if rig.head(rig.repo, "refs/heads/main") != rig.head(rig.bare, "main") {
		t.Error("main did not move")
	}
}

func TestF18_fastForwardWithoutAMemberAsksForNoSignIn(t *testing.T) {
	rig, root := behindRig(t)

	if err := rig.svc.FastForward(context.Background(), root, "main"); err != nil {
		t.Fatal(err)
	}

	if len(rig.envAsked) != 0 {
		t.Errorf("sign-ins asked for: %q, want none", rig.envAsked)
	}
	if rig.head(rig.repo, "refs/heads/main") != rig.head(rig.bare, "main") {
		t.Error("main did not move")
	}
}

// The case of the failing sign-in needs Service.Runner.
func TestF18_fastForwardMovesNothingWithoutTheMembersSignIn(t *testing.T) {
	for name, c := range map[string]struct {
		member string
		envErr error
	}{
		"the sign-in cannot be read": {changeMember, errors.New("no sign-in")},
		"empty member id":            {"", nil},
	} {
		t.Run(name, func(t *testing.T) {
			rig, root := behindRig(t)
			rig.envErr = c.envErr
			refs := func() string {
				return rig.git(rig.repo, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads", "refs/remotes")
			}
			before := refs()

			if err := rig.svc.FastForward(gitops.WithMember(context.Background(), c.member), root, "main"); err == nil {
				t.Fatal("FastForward went on without the member's sign-in")
			}

			if after := refs(); after != before {
				t.Errorf("refs changed from %q to %q", before, after)
			}
		})
	}
}

func TestF18_remoteMethodsAreUnavailableWithTheSwitchOff(t *testing.T) {
	rig := newRemoteRig(t)
	for _, method := range []string{"git.fetch", "git.pull", "git.push"} {
		rig.refused(method, "unavailable")
	}
}
