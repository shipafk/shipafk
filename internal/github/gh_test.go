package github

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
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
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/store"
)

// A copy of the test binary named gh is the stub. It is recognised by that name in init, so
// that the package needs no TestMain.
func init() {
	if strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") == "gh" {
		os.Exit(stubGh(filepath.Dir(os.Args[0]), os.Args[1:]))
	}
}

type stubReply struct {
	Stdout, Stderr string
	Exit           int
	Big            int  // bytes written to standard output
	Hang           bool // never answers
	Child          bool // starts a process of its own, which keeps writing to "beat"
}

type stubCall struct {
	Args  []string
	Env   map[string]string
	Dir   string
	Stdin string
}

func stubGh(dir string, args []string) int {
	if len(args) == 1 && args[0] == "__child" {
		for range 1500 { // ends by itself if nothing stops it
			if f, err := os.OpenFile(filepath.Join(dir, "beat"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
				_, _ = f.WriteString(".")
				_ = f.Close()
			}
			time.Sleep(20 * time.Millisecond)
		}
		return 0
	}
	call := stubCall{Args: args, Env: map[string]string{}}
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "GH_") || strings.HasPrefix(k, "GITHUB_") || k == "NO_COLOR" {
			call.Env[k] = v
		}
	}
	call.Dir, _ = os.Getwd()
	in, _ := io.ReadAll(os.Stdin)
	call.Stdin = string(in)
	line, _ := json.Marshal(call)
	f, err := os.OpenFile(filepath.Join(dir, "calls"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return 99
	}
	_, _ = f.Write(append(line, '\n'))
	_ = f.Close()

	if slices.Equal(args, []string{"api", "rate_limit"}) {
		if b, err := os.ReadFile(filepath.Join(dir, "rate.json")); err == nil {
			_, _ = os.Stdout.Write(b)
			return 0
		}
	}
	var reply stubReply
	if b, err := os.ReadFile(filepath.Join(dir, "reply.json")); err == nil {
		_ = json.Unmarshal(b, &reply)
	}
	if reply.Child {
		if err := exec.Command(os.Args[0], "__child").Start(); err != nil {
			return 99
		}
	}
	if reply.Hang {
		time.Sleep(30 * time.Second)
	}
	_, _ = io.WriteString(os.Stdout, reply.Stdout+strings.Repeat("x", reply.Big))
	_, _ = io.WriteString(os.Stderr, reply.Stderr)
	return reply.Exit
}

const (
	testProject = "prj"
	memberA     = "mem-a"
	memberB     = "mem-b"
	stranger    = "mem-none"
)

type ghRig struct {
	t         *testing.T
	s         *Service
	db        *sql.DB
	clk       *clock.Fake
	bin, repo string
}

func newGhRig(t *testing.T, remote string) *ghRig {
	t.Helper()
	base := t.TempDir()
	r := &ghRig{t: t, clk: clock.NewFake(time.Unix(1_800_000_000, 0)), bin: filepath.Join(base, "bin"), repo: filepath.Join(base, "repo")}
	for _, d := range []string{r.bin, r.repo} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	installStub(t, r.bin)
	t.Setenv("PATH", r.bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GORACE", "atexit_sleep_ms=0")

	db, err := store.Open(filepath.Join(base, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	r.db = db
	r.exec(`INSERT INTO projects(id, slug, name, path, default_branch, remote_url, created_at)
		VALUES (?, 'p', 'p', ?, 'main', ?, 1)`, testProject, r.repo, remote)

	r.s, err = New(Config{
		DB: db, Clock: r.clk, Notifier: struct{ rpc.Notifier }{},
		Projects: func(context.Context, string) (Project, error) { return Project{}, nil },
		Env: func(_ context.Context, memberID string) (map[string]string, error) {
			if memberID == stranger {
				return nil, nil
			}
			return map[string]string{"GH_CONFIG_DIR": filepath.Join(base, memberID, "gh")}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func installStub(t *testing.T, dir string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	name := "gh"
	if runtime.GOOS == "windows" {
		name = "gh.exe"
	}
	dst, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_WRONLY, 0o700)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(dst, src)
	if err := errors.Join(err, dst.Close()); err != nil {
		t.Fatal(err)
	}
}

func (r *ghRig) exec(query string, args ...any) {
	r.t.Helper()
	if _, err := r.db.Exec(query, args...); err != nil {
		r.t.Fatal(err)
	}
}

func (r *ghRig) reply(reply stubReply) {
	r.t.Helper()
	b, err := json.Marshal(reply)
	if err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.bin, "reply.json"), b, 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *ghRig) calls() []stubCall {
	r.t.Helper()
	b, err := os.ReadFile(filepath.Join(r.bin, "calls"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		r.t.Fatal(err)
	}
	var out []stubCall
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var c stubCall
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			r.t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}

func (r *ghRig) run(memberID string, args ...string) ([]byte, error) {
	return r.s.run(context.Background(), memberID, r.repo, args...)
}

func wantCode(t *testing.T, err error, code string) *rpc.Error {
	t.Helper()
	var e *rpc.Error
	if !errors.As(err, &e) {
		t.Fatalf("got %T, want an rpc error with code %s", err, code)
	}
	if e.DataCode != code {
		t.Fatalf("code = %s, want %s", e.DataCode, code)
	}
	return e
}

const testRemote = "https://github.com/octo/widget.git"

func TestF20_ghFailuresMapToCodes(t *testing.T) {
	long := strings.Repeat("é", 3000)
	for _, c := range []struct {
		name, stderr string
		exit         int
		code, has    string
	}{
		{"not signed in", "To get started with GitHub CLI, please run:  gh auth login", 4, "integration_missing", "GitHub screen"},
		{"bad credentials", "HTTP 401: Bad credentials (https://api.github.com/graphql)", 1, "integration_missing", "GitHub screen"},
		{"404", "HTTP 404: Not Found (https://api.github.com/repos/octo/widget)", 1, "not_found", ""},
		{"404 from api", "gh: Not Found (HTTP 404)", 1, "not_found", ""},
		{"unknown pull request", "GraphQL: Could not resolve to a PullRequest with the number of 9. (repository.pullRequest)", 1, "not_found", ""},
		{"403", "gh: Must have admin rights to Repository. (HTTP 403)", 1, "failed_precondition", "Must have admin rights to Repository."},
		{"422", "HTTP 422: Validation Failed (https://api.github.com/x)\nA pull request already exists", 1, "failed_precondition", "A pull request already exists"},
		{"protected branch", "GraphQL: At least 1 approving review is required. (mergePullRequest)", 1, "failed_precondition", "At least 1 approving review is required."},
		{"long words", "HTTP 422: " + long, 1, "failed_precondition", "é"},
		{"secondary rate limit", "HTTP 403: You have exceeded a secondary rate limit.", 1, "resource_exhausted", "few minutes"},
		{"network", "error connecting to api.github.com\ncheck your internet connection", 1, "unavailable", ""},
		{"dns", `Post "https://api.github.com/graphql": dial tcp: lookup api.github.com: no such host`, 1, "unavailable", ""},
		{"server error", "HTTP 502: Bad Gateway (https://api.github.com/graphql)", 1, "unavailable", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newGhRig(t, testRemote)
			r.reply(stubReply{Stderr: c.stderr, Exit: c.exit})
			_, err := r.run(memberA, "pr", "view", "9")
			e := wantCode(t, err, c.code)
			if !strings.Contains(e.Message, c.has) {
				t.Errorf("message %q does not contain %q", e.Message, c.has)
			}
			if n := len([]rune(e.Message)); n > ghMaxWords {
				t.Errorf("message has %d characters", n)
			}
		})
	}
}

// The words are what GitHub answered on 2026-12-30.
func TestF40_5_aRefusalSaysGitHubsReason(t *testing.T) {
	for name, c := range map[string]struct{ out, stderr, want string }{
		"reasons as words": {`{"message":"Unprocessable Entity","errors":["Line could not be resolved"],"status":"422"}`,
			"gh: Unprocessable Entity (HTTP 422)", "Line could not be resolved."},
		"reasons as objects": {`{"message":"Validation Failed","errors":[{"code":"custom","message":"No commits between main and x."},{"code":"custom","message":"No commits between main and x."}]}`,
			"gh: Validation Failed (HTTP 422)", "No commits between main and x."},
		"no reasons":    {`{"message":"Unprocessable Entity"}`, "gh: Unprocessable Entity (HTTP 422)", "Unprocessable Entity (HTTP 422)"},
		"not an answer": {`<html>`, "gh: Unprocessable Entity (HTTP 422)", "Unprocessable Entity (HTTP 422)"},
		"one's own":     {"", "failed to create review: GraphQL: Review Can not approve your own pull request (addPullRequestReview)", "Review Can not approve your own pull request"},
		"a token":       {`{"errors":["bad ghp_abcdefghijklmnopqrstuvwxyz0123456789"]}`, "gh: x (HTTP 422)", "bad [redacted]."},
	} {
		t.Run(name, func(t *testing.T) {
			r := newGhRig(t, testRemote)
			r.reply(stubReply{Stdout: c.out, Stderr: c.stderr, Exit: 1})
			_, err := r.run(memberA, "api", "repos/{owner}/{repo}/pulls/1/reviews")
			if e := wantCode(t, err, "failed_precondition"); e.Message != c.want {
				t.Errorf("message %q, want %q", e.Message, c.want)
			}
		})
	}
}

func TestF20_ghRateLimitNamesTheReset(t *testing.T) {
	r := newGhRig(t, testRemote)
	rate := `{"resources":{"core":{"remaining":0,"reset":1893456000},"search":{"remaining":5,"reset":1999999999}}}`
	if err := os.WriteFile(filepath.Join(r.bin, "rate.json"), []byte(rate), 0o600); err != nil {
		t.Fatal(err)
	}
	r.reply(stubReply{Stderr: "HTTP 403: API rate limit exceeded for user ID 1.", Exit: 1})
	_, err := r.run(memberA, "pr", "list")
	if e := wantCode(t, err, "resource_exhausted"); !strings.Contains(e.Message, "2030-01-01 00:00 UTC") {
		t.Errorf("message = %q", e.Message)
	}
}

func TestF20_ghMissing(t *testing.T) {
	r := newGhRig(t, testRemote)
	t.Setenv("PATH", t.TempDir())
	_, err := r.run(memberA, "pr", "list")
	wantCode(t, err, "integration_missing")
}

func TestF20_ghOutputIsLimited(t *testing.T) {
	r := newGhRig(t, testRemote)
	r.reply(stubReply{Big: ghMaxOut + 1})
	_, err := r.run(memberA, "run", "view", "1")
	wantCode(t, err, "resource_exhausted")
}

func TestF20_ghTimeLimit(t *testing.T) {
	r := newGhRig(t, testRemote)
	r.reply(stubReply{Hang: true})
	got := make(chan error, 1)
	go func() {
		_, err := r.run(memberA, "pr", "list")
		got <- err
	}()
	for deadline := time.Now().Add(10 * time.Second); r.clk.Pending() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no time limit was armed")
		}
	}
	r.clk.Advance(ghTimeout)
	select {
	case err := <-got:
		wantCode(t, err, "unavailable")
	case <-time.After(10 * time.Second):
		t.Fatal("gh was not stopped")
	}
}

func TestF20_ghCancelStopsTheProcessTree(t *testing.T) {
	r := newGhRig(t, testRemote)
	r.reply(stubReply{Hang: true, Child: true})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan error, 1)
	go func() {
		_, err := r.s.run(ctx, memberA, r.repo, "pr", "list")
		got <- err
	}()
	beat := filepath.Join(r.bin, "beat")
	size := func() int64 {
		st, err := os.Stat(beat)
		if err != nil {
			return 0
		}
		return st.Size()
	}
	for deadline := time.Now().Add(10 * time.Second); size() == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the stub's child did not start")
		}
	}
	cancel()
	select {
	case err := <-got:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return")
	}
	time.Sleep(100 * time.Millisecond)
	before := size()
	time.Sleep(300 * time.Millisecond)
	if size() != before {
		t.Error("the child of gh is still running")
	}
}

func TestF20_ghArgumentsAndEnvironment(t *testing.T) {
	r := newGhRig(t, testRemote)
	t.Setenv("GH_TOKEN", "of-the-daemon-user")
	t.Setenv("GITHUB_TOKEN", "of-the-daemon-user")
	r.reply(stubReply{Stdout: "ok"})
	args := []string{"pr", "create", "--title", `a "quoted" title; $(x) & %PATH% 'y'`, "--body", "-first\nsecond line", ""}
	out, err := r.run(memberA, args...)
	if err != nil || string(out) != "ok" {
		t.Fatalf("out = %q, err = %v", out, err)
	}
	c := r.calls()[0]
	if want := append(slices.Clone(args), "--repo", "octo/widget"); !slices.Equal(c.Args, want) {
		t.Errorf("args = %q, want %q", c.Args, want)
	}
	for _, k := range []string{"GH_PROMPT_DISABLED", "NO_COLOR", "GH_NO_UPDATE_NOTIFIER"} {
		if c.Env[k] != "1" {
			t.Errorf("%s is not set", k)
		}
	}
	for _, k := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
		if _, ok := c.Env[k]; ok {
			t.Errorf("%s of the daemon reached gh", k)
		}
	}
	got, err1 := os.Stat(c.Dir)
	want, err2 := os.Stat(r.repo)
	if err1 != nil || err2 != nil || !os.SameFile(got, want) {
		t.Errorf("gh ran in %q", c.Dir)
	}
}

func TestF20_ghStdinAndAPI(t *testing.T) {
	r := newGhRig(t, testRemote)
	body := "- a \"body\"\nwith lines"
	if _, err := r.s.runInput(context.Background(), memberA, r.repo, []byte(body), "pr", "review", "1", "--comment", "--body-file", "-"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.api(context.Background(), memberA, r.repo, "repos/{owner}/{repo}"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.run(memberA, "repo", "view", "--json", "name"); err != nil {
		t.Fatal(err)
	}
	calls := r.calls()
	if calls[0].Stdin != body {
		t.Errorf("stdin = %q", calls[0].Stdin)
	}
	if !slices.Equal(calls[1].Args, []string{"api", "repos/{owner}/{repo}"}) || calls[1].Env["GH_REPO"] != "octo/widget" {
		t.Errorf("api: args = %q, GH_REPO = %q", calls[1].Args, calls[1].Env["GH_REPO"])
	}
	if !slices.Equal(calls[2].Args, []string{"repo", "view", "octo/widget", "--json", "name"}) {
		t.Errorf("repo view: args = %q", calls[2].Args)
	}
}

func TestF20_ghRunsInASessionFolder(t *testing.T) {
	r := newGhRig(t, testRemote)
	work := t.TempDir()
	r.exec(`INSERT INTO members(id, display_name, role, created_at) VALUES (?, 'A', 'member', 1)`, memberA)
	r.exec(`INSERT INTO sessions(id, project_id, member_id, agent, name, state, workdir, isolated, created_at, updated_at)
		VALUES ('ses', ?, ?, 'a', 'n', 'ended', ?, 1, 1, 1)`, testProject, memberA, work)
	if _, err := r.s.run(context.Background(), memberA, work, "pr", "list"); err != nil {
		t.Fatal(err)
	}
	if got := r.calls()[0].Args; !slices.Equal(got, []string{"pr", "list", "--repo", "octo/widget"}) {
		t.Errorf("args = %q", got)
	}
}

func TestF20_A4_notConnectedDoesNotStartGh(t *testing.T) {
	r := newGhRig(t, testRemote)
	for _, err := range []error{
		r.s.Connected(context.Background(), stranger),
		func() error { _, err := r.run(stranger, "pr", "create"); return err }(),
		func() error { _, err := r.s.api(context.Background(), stranger, r.repo, "user"); return err }(),
	} {
		if e := wantCode(t, err, "integration_missing"); !strings.Contains(e.Message, "GitHub screen") {
			t.Errorf("message = %q", e.Message)
		}
	}
	if len(r.calls()) != 0 {
		t.Error("gh was started")
	}
	if err := r.s.Connected(context.Background(), memberA); err != nil {
		t.Errorf("a connected member: %v", err)
	}
}

func TestF20_ghRepositoryOfTheRemote(t *testing.T) {
	for _, remote := range []string{
		"https://github.com/octo/widget", testRemote, "https://GitHub.com/octo/widget/",
		"git@github.com:octo/widget.git", "github.com:octo/widget", "ssh://git@github.com/octo/widget.git",
		"ssh://git@ssh.github.com:443/octo/widget.git", "git://github.com/octo/widget.git",
	} {
		if got, err := repoSlug(remote); err != nil || got != "octo/widget" {
			t.Errorf("repoSlug(%q) = %q, %v", remote, got, err)
		}
	}
	for _, remote := range []string{
		"", "https://gitlab.com/octo/widget.git", "git@github.com.evil.invalid:octo/widget", "/srv/git/widget.git",
		`C:\git\widget`, "file://github.com/octo/widget", "https://github.com/octo", "https://github.com/octo/widget/extra",
		"https://github.com/octo/..",
	} {
		_, err := repoSlug(remote)
		if e := wantCode(t, err, "failed_precondition"); e.Message != "This project is not on GitHub." {
			t.Errorf("repoSlug(%q): message = %q", remote, e.Message)
		}
	}
	r := newGhRig(t, "https://gitlab.com/octo/widget.git")
	_, err := r.run(memberA, "pr", "list")
	wantCode(t, err, "failed_precondition")
	if len(r.calls()) != 0 {
		t.Error("gh was started")
	}
}

func TestF20_ghTokensAreNotInErrors(t *testing.T) {
	r := newGhRig(t, testRemote)
	for _, token := range []string{"ghp_" + strings.Repeat("a1B2", 9), "github_pat_" + strings.Repeat("c3_D", 12)} {
		for _, stderr := range []string{
			"HTTP 422: refused " + token,
			"unknown failure with " + token,
			// across the cut: no part of the token may remain
			"HTTP 403: " + strings.Repeat("a ", 490) + token,
		} {
			r.reply(stubReply{Stderr: stderr, Exit: 1})
			_, err := r.run(memberA, "pr", "merge", "1")
			if e := wantCode(t, err, "failed_precondition"); strings.Contains(e.Message, token[:12]) {
				t.Fatal("a token is in the error")
			}
		}
	}
}

func TestF20_ghMembersHaveTheirOwnConfiguration(t *testing.T) {
	r := newGhRig(t, testRemote)
	for _, m := range []string{memberA, memberB} {
		if _, err := r.run(m, "pr", "list"); err != nil {
			t.Fatal(err)
		}
	}
	calls := r.calls()
	if len(calls) != 2 {
		t.Fatalf("%d calls, want 2: a member never gets another's answer", len(calls))
	}
	a, b := calls[0].Env["GH_CONFIG_DIR"], calls[1].Env["GH_CONFIG_DIR"]
	if a == "" || b == "" || a == b {
		t.Errorf("configuration folders %q and %q", a, b)
	}
}

func TestF20_ghSameReadRunsOnce(t *testing.T) {
	r := newGhRig(t, testRemote)
	r.reply(stubReply{Stdout: "[]"})
	read := func() {
		t.Helper()
		if out, err := r.run(memberA, "pr", "list"); err != nil || string(out) != "[]" {
			t.Errorf("out = %q, err = %v", out, err)
		}
	}
	count := func(want int) {
		t.Helper()
		if got := len(r.calls()); got != want {
			t.Fatalf("gh ran %d times, want %d", got, want)
		}
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := r.run(memberA, "pr", "list"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	count(1)
	r.clk.Advance(shareFor - time.Millisecond)
	read()
	count(1)
	r.clk.Advance(time.Millisecond)
	read()
	count(2)
	if _, err := r.run(memberA, "pr", "merge", "1"); err != nil {
		t.Fatal(err)
	}
	read() // a change forgets what was read
	count(4)
}

func TestF20_ghFailedReadIsNotKept(t *testing.T) {
	r := newGhRig(t, testRemote)
	r.reply(stubReply{Stderr: "HTTP 502: Bad Gateway", Exit: 1})
	_, err := r.run(memberA, "pr", "list")
	wantCode(t, err, "unavailable")
	r.reply(stubReply{Stdout: "[]"})
	if _, err := r.run(memberA, "pr", "list"); err != nil {
		t.Fatal(err)
	}
}
