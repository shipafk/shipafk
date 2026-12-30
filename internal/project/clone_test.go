package project_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/project"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/testkit"
)

// gitServer is a real smart-HTTP git server on loopback TLS: git http-backend behind
// net/http/cgi, serving the bare repositories under root. A POST that fetches objects (not
// the ls-refs of ls-remote) can be refused with 401 or held until the client goes away, so
// a clone fails or hangs after ls-remote has succeeded and the clone has started.
type gitServer struct {
	srv       *httptest.Server
	root      string
	denyFetch atomic.Bool
	holdFetch atomic.Bool
	denied    atomic.Int64
	held      chan struct{}
	hits      atomic.Int64
}

func newGitServer(t *testing.T) *gitServer {
	t.Helper()
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git not found: %v", err)
	}
	s := &gitServer{root: t.TempDir(), held: make(chan struct{}, 16)}
	release := make(chan struct{})
	backend := &cgi.Handler{Path: gitPath, Args: []string{"http-backend"}, Env: []string{
		"GIT_PROJECT_ROOT=" + s.root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1", "HOME=" + s.root,
	}, Stderr: io.Discard}
	s.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		if r.Method == http.MethodPost {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, "body", http.StatusBadRequest)
				return
			}
			plain := raw
			if r.Header.Get("Content-Encoding") == "gzip" {
				if zr, err := gzip.NewReader(bytes.NewReader(raw)); err == nil {
					plain, _ = io.ReadAll(zr)
				}
			}
			r.Body, r.ContentLength, r.TransferEncoding = io.NopCloser(bytes.NewReader(raw)), int64(len(raw)), nil
			fetch := !bytes.Contains(plain, []byte("command=ls-refs"))
			if fetch && s.denyFetch.Load() {
				s.denied.Add(1)
				w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
				http.Error(w, "authentication required", http.StatusUnauthorized)
				return
			}
			if fetch && s.holdFetch.Load() {
				s.held <- struct{}{}
				select {
				case <-r.Context().Done():
				case <-release:
				}
				return
			}
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(func() { close(release); s.srv.Close() })
	return s
}

func (s *gitServer) url(name string) string { return s.srv.URL + "/" + name + ".git" }

func (s *gitServer) port() string {
	_, p, _ := net.SplitHostPort(strings.TrimPrefix(s.srv.URL, "https://"))
	return p
}

// bare creates <root>/<name>.git with one commit on branch (HEAD points to it), the files
// given and, when sub is not empty, the repository sub of this server as submodule "sub".
func (s *gitServer) bare(t *testing.T, name, branch string, files map[string][]byte, sub string) {
	t.Helper()
	work := t.TempDir()
	mustGit(t, work, "init", "-q", "-b", branch)
	for f, b := range files {
		if err := os.WriteFile(filepath.Join(work, f), b, 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	if sub != "" {
		mustWrite(t, filepath.Join(work, ".gitmodules"), "[submodule \"sub\"]\n\tpath = sub\n\turl = "+s.url(sub)+"\n", 0o644)
	}
	// Stage the files first: `git add -A` after the gitlink below would stage its removal,
	// because the work tree has no sub folder.
	mustGit(t, work, "add", "-A")
	if sub != "" {
		head := mustGit(t, filepath.Join(s.root, sub+".git"), "rev-parse", "HEAD")
		mustGit(t, work, "update-index", "--add", "--cacheinfo", "160000,"+head+",sub")
	}
	mustGit(t, work, "commit", "-q", "-m", "init")
	mustGit(t, s.root, "clone", "-q", "--bare", work, name+".git")
}

// notes is a fake rpc.Notifier that keeps every event as JSON.
type notes struct {
	mu  sync.Mutex
	got []note
}

type note struct {
	event  string
	raw    []byte
	params map[string]any
	to     rpc.Audience
}

func (n *notes) Notify(_ context.Context, event string, params any, to rpc.Audience) {
	raw, err := json.Marshal(params)
	if err != nil {
		panic(err)
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	n.mu.Lock()
	defer n.mu.Unlock()
	n.got = append(n.got, note{event, raw, m, to})
}

func (n *notes) all() []note {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.got)
}

func (n *notes) of(jobID string) []note {
	var out []note
	for _, x := range n.all() {
		if x.event == "job.progress" && x.params["job_id"] == jobID {
			out = append(out, x)
		}
	}
	return out
}

// final waits for the job's final (not running) event and returns all of its events.
func (n *notes) final(t *testing.T, jobID string) []note {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		ev := n.of(jobID)
		if k := len(ev); k > 0 && ev[k-1].params["state"] != "running" {
			return ev
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("job %s sent no final job.progress event", jobID)
	return nil
}

// cloneEnv is a projects service with the clone sources on, a job registry that lives until
// stop, a fake notifier and a git runner that trusts the test server's certificate.
type cloneEnv struct {
	*env
	srv     *gitServer
	n       *notes
	jobs    *job.Registry
	stop    context.CancelFunc
	secrets *testkit.Secrets
	logs    *testkit.Capture
	data    string
	state   *integration.Store
}

func newCloneEnv(t *testing.T, extra ...func(*gitServer) []git.ConfigPair) *cloneEnv {
	t.Helper()
	srv := newGitServer(t)
	secrets := testkit.NewSecrets()
	logs := secrets.NewCapture()
	t.Cleanup(func() { logs.AssertNoSecrets(t) })
	cfg := []git.ConfigPair{{Key: "http.sslVerify", Value: "false"}}
	for _, f := range extra {
		cfg = append(cfg, f(srv)...)
	}
	runner, err := git.New(git.Options{Logger: logs.Logger(), Config: cfg})
	if err != nil {
		t.Fatalf("git.New: %v", err)
	}
	e := newEnv(t, func(c *project.Config) { c.Git = runner; c.Logger = logs.Logger() })
	c := &cloneEnv{env: e, srv: srv, n: &notes{}, secrets: secrets, logs: logs, data: t.TempDir()}
	ctx, cancel := context.WithCancel(context.Background())
	c.stop = cancel
	c.jobs = job.New(ctx, job.Config{Notifier: c.n, IDs: e.ids, Interval: 20 * time.Millisecond, Logger: logs.Logger()})
	t.Cleanup(func() { cancel(); c.jobs.Wait() })
	c.state = integration.NewStore(e.db, e.clk)
	gh := githubManifest(t)
	err = e.svc.EnableClone(e.router, project.CloneConfig{
		Jobs: c.jobs, State: c.state, DataDir: c.data,
		Manifests: func() []integration.Manifest { return []integration.Manifest{gh} },
	})
	if err != nil {
		t.Fatalf("EnableClone: %v", err)
	}
	return c
}

func githubManifest(t *testing.T) integration.Manifest {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(testkit.RepoRoot(t), "integrations", "github", "integration.json"))
	if err != nil {
		t.Fatalf("read the github manifest: %v", err)
	}
	m, err := integration.Parse(b)
	if err != nil {
		t.Fatalf("parse the github manifest: %v", err)
	}
	return *m
}

type createResult struct {
	Project json.RawMessage `json:"project"`
	JobID   *string         `json:"job_id"`
}

// start creates a clone project that must be accepted and returns the project and job id.
func (c *cloneEnv) start(who string, params map[string]any) (proj, string) {
	c.t.Helper()
	var r createResult
	if err := json.Unmarshal(c.ok(who, "project.create", params), &r); err != nil {
		c.t.Fatalf("project.create result: %v", err)
	}
	p := checkShape(c.t, r.Project)
	if r.JobID == nil || !id.Valid(*r.JobID) {
		c.t.Fatalf("job_id %v: a clone must answer a job id", r.JobID)
	}
	return p, *r.JobID
}

// failure runs a clone that must fail and returns the error text: the RPC error message
// when project.create itself fails, else the error of the job's final event. It also returns
// everything the client saw (answer and events) for leak checks.
func (c *cloneEnv) failure(who string, params map[string]any) (string, []byte) {
	c.t.Helper()
	a := c.call(who, "project.create", params)
	seen, _ := json.Marshal(a)
	if a.Error != nil {
		return a.Error.Message, seen
	}
	var r createResult
	if err := json.Unmarshal(a.Result, &r); err != nil || r.JobID == nil {
		c.t.Fatalf("project.create answered %s without an error or a job id", a.Result)
	}
	ev := c.n.final(c.t, *r.JobID)
	for _, x := range ev {
		seen = append(seen, x.raw...)
	}
	last := ev[len(ev)-1].params
	if last["state"] != "failed" {
		c.t.Fatalf("the clone was expected to fail, final event %v", last)
	}
	msg, _ := last["error"].(string)
	return msg, seen
}

var causeRe = regexp.MustCompile(`^(authentication|network|disk_full|not_found|unknown): \S[^\n\r]*$`)

func checkCause(t *testing.T, msg, cause string) {
	t.Helper()
	if !causeRe.MatchString(msg) || !strings.HasPrefix(msg, cause+": ") {
		t.Fatalf("error %q: want '%s: <first stderr line of git>'", msg, cause)
	}
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return b
}

func TestF10_A1_urlCloneEmitsProgressAndDetectsNonMainDefaultBranch(t *testing.T) {
	c := newCloneEnv(t)
	c.srv.bare(t, "lib", "stable", map[string][]byte{"LIB.txt": []byte("lib\n")}, "")
	c.srv.bare(t, "widget", "trunk", map[string][]byte{
		"README.md": []byte("widget\n"), "blob1.bin": randomBytes(t, 3<<20), "blob2.bin": randomBytes(t, 3<<20),
	}, "lib")
	before, rows := entries(t, c.root), c.rowCount()

	p, jobID := c.start("admin", map[string]any{"source": "url", "url": c.srv.url("widget")})
	if p.DefaultBranch != "trunk" {
		t.Fatalf("default_branch %q at clone start, want trunk (from ls-remote --symref)", p.DefaultBranch)
	}
	if !regexp.MustCompile(`^widget(-\d+)?$`).MatchString(p.Slug) || p.Adopted {
		t.Fatalf("project %+v: want a slug from the repository name and adopted false", p)
	}
	if c.rowCount() != rows+1 {
		t.Fatal("the project row is not inserted at clone start")
	}
	if got := text(p.RemoteURL); got != c.srv.url("widget") {
		t.Errorf("remote_url = %q, want the address it was cloned from", got)
	}

	ev := c.n.final(t, jobID)
	running := 0
	for _, x := range ev {
		if x.params["state"] == "running" {
			running++
			if x.params["phase"] == "" {
				t.Fatalf("running event %s has an empty phase", x.raw)
			}
		}
		if !x.to.Includes(c.who["admin"]) || x.to.Includes(c.who["owner"]) || x.to.Includes(c.who["alice"]) {
			t.Fatalf("job.progress audience %+v: want the creating member's devices only", x.to)
		}
	}
	if last := ev[len(ev)-1].params; last["state"] != "succeeded" || last["error"] != nil {
		t.Fatalf("final event %v, want succeeded", last)
	}
	if running == 0 {
		t.Fatal("no running job.progress event: clone progress is not shown")
	}

	dir := filepath.Join(c.root, p.Slug)
	if got := mustGit(t, dir, "symbolic-ref", "--short", "HEAD"); got != "trunk" {
		t.Fatalf("checked out %q, want trunk", got)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "sub", "LIB.txt")); err != nil || string(b) != "lib\n" {
		t.Fatalf("submodule not cloned recursively: %v", err)
	}
	var one oneResultT
	if err := json.Unmarshal(c.ok("admin", "project.get", map[string]any{"project_id": p.ID}), &one); err != nil {
		t.Fatalf("project.get: %v", err)
	}
	got := checkShape(t, one.Project)
	if got.DefaultBranch != "trunk" || got.Slug != p.Slug {
		t.Fatalf("project after the clone %+v", got)
	}
	// GitHub's pull requests and runs find the repository by this address.
	if got.RemoteURL == nil || *got.RemoteURL != c.srv.url("widget") {
		t.Fatalf("remote_url %v after a clone, want the address it was cloned from", got.RemoteURL)
	}
	if after := entries(t, c.root); len(after) != len(before)+1 || !slices.Contains(after, p.Slug) {
		t.Fatalf("workspace entries %v -> %v: want exactly the new <root>/<slug>", before, after)
	}
}

type oneResultT struct {
	Project json.RawMessage `json:"project"`
}

// A clone into an occupied name takes the next suffix; a pre-existing folder and a symlink
// with the candidate names are never touched, and a failed clone removes only its own folder
// and its row. The server refuses the object fetch, so the failure comes after ls-remote and
// after the clone has created its folder.
func TestF10_A4_authFailureRemovesPartialFolderNamesCause(t *testing.T) {
	c := newCloneEnv(t)
	c.srv.bare(t, "widget", "trunk", map[string][]byte{"README.md": []byte("w\n")}, "")
	mustMkdir(t, filepath.Join(c.root, "widget"))
	mustWrite(t, filepath.Join(c.root, "widget", "keep.txt"), "mine\n", 0o644)
	mustWrite(t, filepath.Join(c.outside, "keep.txt"), "outside\n", 0o644)
	if err := os.Symlink(c.outside, filepath.Join(c.root, "widget-2")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	names, rows := entries(t, c.root), c.rowCount()
	keep, out := snapshot(t, filepath.Join(c.root, "widget")), snapshot(t, c.outside)
	c.srv.denyFetch.Store(true)

	msg, _ := c.failure("admin", map[string]any{"source": "url", "url": c.srv.url("widget")})
	checkCause(t, msg, "authentication")
	if c.srv.denied.Load() == 0 {
		t.Fatal("the clone never reached the object fetch, so no partial folder was made")
	}
	if after := entries(t, c.root); !slices.Equal(names, after) {
		t.Fatalf("workspace entries %v -> %v: the partial folder was not removed or another entry was", names, after)
	}
	sameSnapshot(t, "pre-existing folder with the repository name", keep, snapshot(t, filepath.Join(c.root, "widget")))
	sameSnapshot(t, "symlink target outside the workspace", out, snapshot(t, c.outside))
	if fi, err := os.Lstat(filepath.Join(c.root, "widget-2")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("the symlink in the workspace was removed or replaced")
	}
	if c.rowCount() != rows {
		t.Fatal("the project row of a failed clone was not removed")
	}
}

func TestF10_A4_networkFailure(t *testing.T) {
	c := newCloneEnv(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	closed := l.Addr().String()
	l.Close()
	before, rows := entries(t, c.root), c.rowCount()
	msg, _ := c.failure("admin", map[string]any{"source": "url", "url": "https://" + closed + "/widget.git"})
	checkCause(t, msg, "network")
	if after := entries(t, c.root); !slices.Equal(before, after) || c.rowCount() != rows {
		t.Fatalf("a failed clone left %v (was %v) or a row", after, before)
	}
}

func TestF10_A4_missingRepositoryIsNotFound(t *testing.T) {
	c := newCloneEnv(t)
	before, rows := entries(t, c.root), c.rowCount()
	msg, _ := c.failure("admin", map[string]any{"source": "url", "url": c.srv.url("nothing")})
	checkCause(t, msg, "not_found")
	if after := entries(t, c.root); !slices.Equal(before, after) || c.rowCount() != rows {
		t.Fatalf("a failed clone left %v (was %v) or a row", after, before)
	}
}

// Only https, ssh, git and scp-like URLs reach git; everything else is invalid_argument
// before anything runs: no folder, no row, no job, no request to the server, no command.
func TestF10_A4_urlInjectionIsRefused(t *testing.T) {
	c := newCloneEnv(t)
	c.srv.bare(t, "widget", "trunk", map[string][]byte{"README.md": []byte("w\n")}, "")
	mark := filepath.Join(t.TempDir(), "pwned")
	bare := filepath.Join(c.srv.root, "widget.git")
	host := "127.0.0.1:" + c.srv.port()
	cases := map[string]string{
		"file scheme":              "file://" + filepath.ToSlash(bare),
		"file scheme upper":        "FILE://" + filepath.ToSlash(bare),
		"absolute local path":      bare,
		"relative local path":      "widget.git",
		"dot path":                 "./widget.git",
		"ext transport":            "ext::sh -c touch% " + mark,
		"fd transport":             "fd::17",
		"plain http":               "http://" + host + "/widget.git",
		"leading dash":             "-uhttps://" + host + "/widget.git",
		"upload-pack option":       "--upload-pack=touch " + mark,
		"config option":            "-c core.sshCommand=touch " + mark,
		"embedded newline":         "https://" + host + "/widget.git\n--upload-pack=touch " + mark,
		"carriage return":          "https://" + host + "/widget.git\r",
		"NUL":                      "https://" + host + "/widget.git\x00x",
		"space":                    "https://" + host + "/wid get.git",
		"tab":                      "https://" + host + "/widget.git\t",
		"control character":        "https://" + host + "/widget\x1b.git",
		"ssh option host":          "ssh://-oProxyCommand=touch%20" + mark + "/x",
		"scp-like option host":     "git@-oProxyCommand=touch:x",
		"scp-like leading dash":    "-oProxyCommand=touch:x",
		"empty":                    "",
		"unknown scheme":           "gopher://" + host + "/widget.git",
		"remote helper transport":  "testgit::https://" + host + "/widget.git",
		"leading space then https": " https://" + host + "/widget.git",
	}
	before, rows := snapshot(t, c.base), c.rowCount()
	for name, u := range cases {
		hits := c.srv.hits.Load()
		e := c.fail("admin", "project.create", map[string]any{"source": "url", "url": u}, "invalid_argument")
		if e.Message == "" {
			t.Errorf("%s: invalid_argument without a reason", name)
		}
		if c.srv.hits.Load() != hits {
			t.Errorf("%s: the refused URL reached the server", name)
		}
	}
	sameSnapshot(t, "workspace after refused URLs", before, snapshot(t, c.base))
	if c.rowCount() != rows || len(c.n.all()) != 0 {
		t.Fatalf("a refused URL left a row or sent %d events", len(c.n.all()))
	}
	if _, err := os.Lstat(mark); err == nil {
		t.Fatal("a refused URL ran a command")
	}
}

// A token in the URL userinfo never shows in the answer, the job events, project.list or
// the logs (the capture's cleanup check), on success or failure.
func TestF10_A4_urlCredentialsNeverLeak(t *testing.T) {
	c := newCloneEnv(t)
	c.srv.bare(t, "widget", "trunk", map[string][]byte{"README.md": []byte("w\n")}, "")
	pass := c.secrets.New(t, "url password")
	shaped := c.secrets.Add(t, "token-shaped user", "ghp_"+strings.Repeat("A1b2C3d4E5", 3)+"F6g7H8")
	host := "127.0.0.1:" + c.srv.port()

	c.srv.denyFetch.Store(true)
	for _, u := range []string{
		"https://user:" + pass + "@" + host + "/widget.git",
		"https://" + shaped + "@" + host + "/widget.git",
	} {
		msg, seen := c.failure("admin", map[string]any{"source": "url", "url": u})
		checkCause(t, msg, "authentication")
		c.secrets.AssertAbsent(t, "failed clone answer and events", seen)
	}

	c.srv.denyFetch.Store(false)
	_, jobID := c.start("admin", map[string]any{"source": "url", "url": "https://user:" + pass + "@" + host + "/widget.git"})
	c.n.final(t, jobID)
	for _, x := range c.n.all() {
		c.secrets.AssertAbsent(t, "job.progress event", x.raw)
	}
	c.secrets.AssertAbsent(t, "project.list", c.ok("owner", "project.list", map[string]any{}))
}

// Stopping the daemon during a clone kills git and removes the clone's folder and row; the
// job goroutine has ended when Wait returns.
func TestF10_A4_daemonStopDuringCloneRemovesPartialFolder(t *testing.T) {
	c := newCloneEnv(t)
	c.srv.bare(t, "widget", "trunk", map[string][]byte{"README.md": []byte("w\n")}, "")
	before, rows := entries(t, c.root), c.rowCount()
	c.srv.holdFetch.Store(true)
	c.start("admin", map[string]any{"source": "url", "url": c.srv.url("widget")})
	select {
	case <-c.srv.held:
	case <-time.After(60 * time.Second):
		t.Fatal("the clone never reached the object fetch")
	}
	if mid := entries(t, c.root); len(mid) != len(before)+1 {
		t.Fatalf("workspace entries %v during the clone: want the clone's own new folder", mid)
	}
	c.stop()
	done := make(chan struct{})
	go func() { c.jobs.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the clone job did not end after the daemon stopped")
	}
	if after := entries(t, c.root); !slices.Equal(before, after) || c.rowCount() != rows {
		t.Fatalf("a canceled clone left %v (was %v) or its row", after, before)
	}
}

// githubConnect stores member's GitHub row as connected (S54 state, as a sign-in leaves it).
func (c *cloneEnv) githubConnect(who string) {
	c.t.Helper()
	err := c.state.Set(context.Background(), integration.State{
		IntegrationID: "github", Scope: integration.ScopeMember, ScopeID: c.who[who].member,
		Status: integration.StatusConnected, Identity: who, CheckedAt: c.clk.Now(),
	})
	if err != nil {
		c.t.Fatalf("integration state: %v", err)
	}
}

// Without a GitHub sign-in of the calling member both github paths answer
// integration_missing; another member's sign-in does not count.
func TestF10_A1_githubNotConnectedIsIntegrationMissing(t *testing.T) {
	c := newCloneEnv(t)
	rows := c.rowCount()
	c.fail("admin", "github.repos.list", map[string]any{}, "integration_missing")
	c.fail("admin", "project.create", map[string]any{"source": "github", "repo": "octo/widget"}, "integration_missing")
	c.githubConnect("alice")
	c.fail("admin", "github.repos.list", map[string]any{}, "integration_missing")
	c.fail("admin", "project.create", map[string]any{"source": "github", "repo": "octo/widget"}, "integration_missing")
	if err := c.state.Set(context.Background(), integration.State{
		IntegrationID: "github", Scope: integration.ScopeMember, ScopeID: c.who["admin"].member,
		Status: integration.StatusInstalled, CheckedAt: c.clk.Now(),
	}); err != nil {
		t.Fatalf("state: %v", err)
	}
	c.fail("admin", "github.repos.list", map[string]any{}, "integration_missing")
	if c.rowCount() != rows || len(c.n.all()) != 0 {
		t.Fatal("a refused github create left a row or sent events")
	}
}

// A github repo value is owner/name only; anything else is invalid_argument.
func TestF10_A4_githubRepoValueIsChecked(t *testing.T) {
	c := newCloneEnv(t)
	c.githubConnect("admin")
	for _, r := range []string{"", "widget", "-o/x", "octo/-x", "octo/widget/extra", "../x", "octo/wid get", "octo/widget\n", "octo/x\x00", "https://evil.invalid/x", "octo/..", "octo/."} {
		c.fail("admin", "project.create", map[string]any{"source": "github", "repo": r}, "invalid_argument")
	}
	if len(c.n.all()) != 0 {
		t.Fatal("a refused repo value started a job")
	}
}
