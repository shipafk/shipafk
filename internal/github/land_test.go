package github

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/landing"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
	"github.com/shipafk/shipafk/internal/store"
)

const landWait = 30 * time.Second

type landNotifier struct{}

func (landNotifier) Notify(context.Context, string, any, rpc.Audience) {}

// landSessions is the one session of the rig.
type landSessions struct {
	landing.Sessions // the calls that landing by pull request does not make

	v session.Session
}

func (s landSessions) Get(context.Context, string) (session.Session, error) { return s.v, nil }

type landRecord struct {
	member, dir, stdin string
	args               []string
}

// landFake stands in for gh and for GitHub.
type landFake struct {
	mu     sync.Mutex
	calls  []landRecord
	states map[int]string // by number of a pull request
	fork   bool
}

var landNumber = regexp.MustCompile(`pullRequest\(number:([0-9]+)\)`)

func (f *landFake) call(_ context.Context, member, dir string, stdin []byte, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, landRecord{member, dir, string(stdin), slices.Clone(args)})
	switch args[0] + " " + args[1] {
	case "repo view":
		return []byte(fmt.Sprintf(`{"isFork":%t}`, f.fork)), nil
	case "pr list":
		for n, state := range f.states {
			if state == "OPEN" {
				return []byte(fmt.Sprintf(`[{"number":%d,"isCrossRepository":false}]`, n)), nil
			}
		}
		return []byte(`[]`), nil
	case "pr create":
		n := 12 + len(f.states)
		f.states[n] = "OPEN"
		return []byte(fmt.Sprintf("https://github.com/octo/widget/pull/%d\n", n)), nil
	case "api graphql":
		found := map[string]any{}
		for _, m := range landNumber.FindAllStringSubmatch(args[len(args)-1], -1) {
			n, err := strconv.Atoi(m[1])
			if err != nil {
				return nil, err
			}
			found["p"+m[1]] = map[string]any{"number": n, "state": f.states[n]}
		}
		return json.Marshal(map[string]any{"data": map[string]any{"repository": found}})
	}
	return nil, errors.New("unexpected call")
}

func (f *landFake) set(number int, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.states[number] = state
}

// of returns the calls of one kind, such as "pr create".
func (f *landFake) of(kind string) []landRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []landRecord
	for _, c := range f.calls {
		if c.args[0]+" "+c.args[1] == kind {
			out = append(out, c)
		}
	}
	return out
}

type landRig struct {
	t                *testing.T
	s                *Service
	queue            *landing.Service
	db               *sql.DB
	clk              *clock.Fake
	gh               *landFake
	repo, wt, origin string
	connected        atomic.Bool
	devices          atomic.Int32
}

func newLandRig(t *testing.T) *landRig {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := &landRig{t: t, gh: &landFake{states: map[int]string{}}, clk: clock.NewFake(time.Unix(1_800_000_000, 0)),
		repo: filepath.Join(base, "repo"), wt: filepath.Join(base, "wt"), origin: filepath.Join(base, "origin.git")}
	r.connected.Store(true)

	if err := os.MkdirAll(r.repo, 0o700); err != nil {
		t.Fatal(err)
	}
	r.git(r.repo, "init", "-q", "-b", "main")
	r.commit(r.repo, "a.txt", "one\n", "Start")
	r.git(base, "init", "-q", "--bare", "-b", "main", r.origin)
	r.git(r.repo, "remote", "add", "origin", r.origin)
	r.git(r.repo, "push", "-q", "-u", "origin", "main")
	r.git(r.repo, "worktree", "add", "-q", "-b", "work", r.wt)
	r.commit(r.wt, "b.txt", "two\n", "Add a limit", "It stops at ten.")

	if r.db, err = store.Open(filepath.Join(base, "state.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.db.Close() })
	r.exec(`INSERT INTO members (id, display_name, role, git_name, git_email, created_at)
		VALUES ('m1', 'Member', 'owner', 'Member', 'member@example.com', 1)`)
	r.exec(`INSERT INTO projects (id, slug, name, path, default_branch, remote_url, landing, created_at)
		VALUES ('p1', 'p', 'p', ?, 'main', 'https://github.com/octo/widget.git', 'pr', 1)`, r.repo)
	r.exec(`INSERT INTO sessions (id, project_id, member_id, agent, name, state, workdir, isolated, branch, base_branch,
		created_at, updated_at) VALUES ('s1', 'p1', 'm1', 'stub-agent', 'Limits work', 'ended', ?, 1, 'work', 'main', 1, 1)`, r.wt)
	sessions := landSessions{v: session.Session{ID: "s1", ProjectID: "p1", MemberID: "m1", Name: "Limits work",
		Workdir: r.wt, Branch: "work", BaseBranch: "main", Isolated: true, State: session.StateEnded}}

	configDir := t.TempDir()
	env := func(context.Context, string) (map[string]string, error) {
		if !r.connected.Load() {
			return nil, nil
		}
		return map[string]string{"GH_CONFIG_DIR": configDir}, nil
	}
	ids := id.NewGenerator(r.clk.Now)
	ctx, cancel := context.WithCancel(context.Background())
	jobs := job.New(ctx, job.Config{Notifier: landNotifier{}, IDs: ids})
	t.Cleanup(func() { cancel(); jobs.Wait() })
	repos, err := gitops.New(gitops.Config{
		DB: r.db, Clock: r.clk, IDs: ids, Jobs: jobs, Notifier: landNotifier{}, Env: env,
		Git:     git.Options{AllowFileProtocol: true},
		Project: func(context.Context, string) (string, error) { return r.repo, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	r.queue, err = landing.New(landing.Config{DB: r.db, Clock: r.clk, IDs: ids, Notifier: landNotifier{},
		Sessions: sessions, Git: repos})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.queue.Close() })
	r.s, err = New(Config{
		DB: r.db, Git: repos, Landing: r.queue, Sessions: sessions, Env: env, Clock: r.clk, Notifier: landNotifier{},
		Projects: func(ctx context.Context, projectID string) (Project, error) {
			p := Project{ID: projectID}
			err := r.db.QueryRowContext(ctx, `SELECT path, COALESCE(remote_url, ''), default_branch, landing
				FROM projects WHERE id = ?`, projectID).Scan(&p.Dir, &p.RemoteURL, &p.DefaultBranch, &p.Landing)
			return p, err
		},
		Devices: func() int { return int(r.devices.Load()) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.s.Close() })
	r.s.landState().gh = r.gh.call
	r.queue.RegisterMode(ModeName, r.s.Mode())
	if err := r.queue.Start(); err != nil {
		t.Fatal(err)
	}
	return r
}

// git runs git as the test's own setup.
func (r *landRig) git(dir string, args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Member", "GIT_AUTHOR_EMAIL=member@example.com",
		"GIT_COMMITTER_NAME=Member", "GIT_COMMITTER_EMAIL=member@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *landRig) write(dir, name, content string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *landRig) commit(dir, name, content string, message ...string) {
	r.t.Helper()
	r.write(dir, name, content)
	r.git(dir, "add", name)
	args := []string{"commit", "-q"}
	for _, m := range message {
		args = append(args, "-m", m)
	}
	r.git(dir, args...)
}

func (r *landRig) rev(dir, ref string) string {
	r.t.Helper()
	return r.git(dir, "rev-parse", ref)
}

// pushed reports whether the remote has the session's branch.
func (r *landRig) pushed() bool {
	r.t.Helper()
	return r.git(r.origin, "for-each-ref", "refs/heads/work") != ""
}

func (r *landRig) exec(query string, args ...any) {
	r.t.Helper()
	if _, err := r.db.ExecContext(context.Background(), query, args...); err != nil {
		r.t.Fatal(err)
	}
}

func (r *landRig) entry(landingID string) (state string, number int, detail landing.Detail) {
	r.t.Helper()
	var raw string
	if err := r.db.QueryRowContext(context.Background(),
		`SELECT state, COALESCE(pr_number, 0), detail FROM landings WHERE id = ?`, landingID).
		Scan(&state, &number, &raw); err != nil {
		r.t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(raw), &detail); err != nil {
		r.t.Fatal(err)
	}
	return state, number, detail
}

func (r *landRig) until(what string, done func() bool) {
	r.t.Helper()
	for deadline := time.Now().Add(landWait); !done(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			r.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (r *landRig) waitState(landingID, want string) {
	r.t.Helper()
	r.until(landingID+" to be "+want, func() bool {
		state, _, _ := r.entry(landingID)
		return state == want
	})
}

// land enqueues the session and waits until its entry is in the state want.
func (r *landRig) land(want string) string {
	r.t.Helper()
	l, err := r.queue.Enqueue(context.Background(), "s1", "m1")
	if err != nil {
		r.t.Fatal(err)
	}
	r.waitState(l.ID, want)
	return l.ID
}

// idle waits until the watcher has done what was due and waits for its next tick.
func (r *landRig) idle() {
	r.t.Helper()
	r.until("the watcher", func() bool { return r.clk.Pending() > 0 })
}

func (r *landRig) watch() {
	r.t.Helper()
	if err := r.s.Start(); err != nil {
		r.t.Fatal(err)
	}
	r.idle()
}

// advance moves the clock on tick by tick.
func (r *landRig) advance(d time.Duration) {
	r.t.Helper()
	for passed := time.Duration(0); passed < d; passed += watchTick {
		r.clk.Advance(watchTick)
		r.idle()
	}
}

// merge does what a merge on GitHub's site does to the remote.
func (r *landRig) merge() {
	r.t.Helper()
	r.git(r.origin, "update-ref", "refs/heads/main", "refs/heads/work")
	r.gh.set(12, "MERGED")
}

func landCode(err error) string {
	var e *rpc.Error
	if errors.As(err, &e) {
		return e.DataCode
	}
	return ""
}

// landArg is the value that follows flag.
func landArg(args []string, flag string) string {
	if i := slices.Index(args, flag); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

func TestF20_1_LandOpensAPullRequestFromTheSessionBranch(t *testing.T) {
	r := newLandRig(t)
	id := r.land(landing.StatePROpen)

	if _, number, _ := r.entry(id); number != 12 {
		t.Errorf("the number is %d", number)
	}
	if r.rev(r.origin, "refs/heads/work") != r.rev(r.wt, "HEAD") {
		t.Error("the branch was not pushed")
	}
	created := r.gh.of("pr create")
	if len(created) != 1 {
		t.Fatalf("%d pull requests were created", len(created))
	}
	c := created[0]
	if c.member != "m1" || c.dir != r.repo || landArg(c.args, "--head") != "work" || landArg(c.args, "--base") != "main" {
		t.Errorf("member %q, arguments %q", c.member, c.args)
	}
	if landArg(c.args, "--title") != "Add a limit" || landArg(c.args, "--body-file") != "-" || c.stdin != "It stops at ten." {
		t.Error("the drafted text did not arrive")
	}
}

func TestF20_1_CreatePullUsesTheEditedText(t *testing.T) {
	r := newLandRig(t)
	const title, body = `-A "quoted" title`, "- one\n\n- two 'three'"
	l, err := r.s.CreatePull(context.Background(), "s1", "m1", title, body)
	if err != nil {
		t.Fatal(err)
	}
	r.waitState(l.ID, landing.StatePROpen)
	created := r.gh.of("pr create")
	if len(created) != 1 || landArg(created[0].args, "--title") != title || created[0].stdin != body {
		t.Error("the edited text did not arrive unchanged")
	}
}

func TestF20_CreatePullRefusals(t *testing.T) {
	r := newLandRig(t)
	ctx := context.Background()
	for name, c := range map[string]struct{ member, title, body, code string }{
		"no title":       {"m1", "  ", "", "invalid_argument"},
		"long title":     {"m1", strings.Repeat("é", 257), "", "invalid_argument"},
		"two lines":      {"m1", "a\nb", "", "invalid_argument"},
		"long body":      {"m1", "a", strings.Repeat("é", 8001), "invalid_argument"},
		"another member": {"m2", "a", "", "permission_denied"},
	} {
		if _, err := r.s.CreatePull(ctx, "s1", c.member, c.title, c.body); landCode(err) != c.code {
			t.Errorf("%s: %v", name, err)
		}
	}
	r.exec(`UPDATE projects SET landing = 'queue'`)
	if _, err := r.s.CreatePull(ctx, "s1", "m1", "a", ""); landCode(err) != "failed_precondition" {
		t.Errorf("a queue project: %v", err)
	}
	var entries int
	if err := r.db.QueryRowContext(ctx, `SELECT count(*) FROM landings`).Scan(&entries); err != nil {
		t.Fatal(err)
	}
	if entries != 0 || r.pushed() {
		t.Error("a refused call queued or pushed something")
	}
}

func TestF20_2_MergedOnGitHubLandsWithinAMinute(t *testing.T) {
	r := newLandRig(t)
	r.devices.Store(1)
	id := r.land(landing.StatePROpen)
	r.watch()
	if state, _, _ := r.entry(id); state != landing.StatePROpen {
		t.Fatalf("an open pull request left the entry in %q", state)
	}

	r.merge()
	r.advance(60 * time.Second)

	state, number, detail := r.entry(id)
	if state != landing.StateLanded || number != 12 || detail.Dirty || detail.Reason != "" {
		t.Errorf("state %q, number %d, detail %+v", state, number, detail)
	}
	if r.rev(r.repo, "main") != r.rev(r.wt, "HEAD") {
		t.Error("main was not moved forward")
	}
}

func TestF20_2_DirtyMainIsLeftAloneAndSaid(t *testing.T) {
	r := newLandRig(t)
	r.devices.Store(1)
	id := r.land(landing.StatePROpen)
	r.write(r.repo, "a.txt", "changed here\n")
	before := r.rev(r.repo, "main")
	r.merge()
	r.watch()

	state, _, detail := r.entry(id)
	if state != landing.StateLanded || !detail.Dirty || detail.Reason != reasonMainDirty {
		t.Errorf("state %q, detail %+v", state, detail)
	}
	if r.rev(r.repo, "main") != before {
		t.Error("main was moved")
	}
}

func TestF20_ClosedWithoutMergingIsCancelled(t *testing.T) {
	r := newLandRig(t)
	id := r.land(landing.StatePROpen)
	before := r.rev(r.repo, "main")
	r.gh.set(12, "CLOSED")
	r.watch()

	state, _, detail := r.entry(id)
	if state != landing.StateCancelled || detail.Reason != reasonClosed {
		t.Errorf("state %q, detail %+v", state, detail)
	}
	if r.rev(r.repo, "main") != before {
		t.Error("main was moved")
	}
}

func TestF20_WatchingSlowsDownWithoutADevice(t *testing.T) {
	r := newLandRig(t)
	r.land(landing.StatePROpen)
	r.watch()
	looks := func(want int, when string) {
		t.Helper()
		if got := len(r.gh.of("api graphql")); got != want {
			t.Errorf("%s: %d looks, want %d", when, got, want)
		}
	}
	looks(1, "at the start")
	r.advance(time.Minute)
	looks(1, "a minute without a device")
	r.advance(4 * time.Minute)
	looks(2, "five minutes without a device")
	r.devices.Store(1)
	r.advance(watchTick)
	looks(3, "a device connects")
	r.advance(30 * time.Second)
	looks(4, "30 seconds with a device")
}

func TestF20_4_NotConnectedPushesNothingAndExplains(t *testing.T) {
	r := newLandRig(t)
	r.connected.Store(false)

	_, err := r.s.CreatePull(context.Background(), "s1", "m1", "a", "")
	if landCode(err) != "integration_missing" {
		t.Errorf("CreatePull: %v", err)
	}

	id := r.land(landing.StateNeedsAttention)
	if _, number, detail := r.entry(id); number != 0 || !strings.Contains(detail.Reason, "GitHub is not connected") {
		t.Errorf("number %d, reason %q", number, detail.Reason)
	}
	if r.pushed() {
		t.Error("something was pushed")
	}
	if len(r.gh.calls) != 0 {
		t.Error("gh was started")
	}
}

func TestF20_FailedChecksPushNothing(t *testing.T) {
	for name, c := range map[string]struct {
		prepare func(*landRig)
		want    string
	}{
		"uncommitted changes": {func(r *landRig) { r.write(r.wt, "c.txt", "new\n") }, "uncommitted"},
		"nothing ahead":       {func(r *landRig) { r.git(r.wt, "reset", "-q", "--hard", "main") }, "no changes"},
		"a fork":              {func(r *landRig) { r.gh.fork = true }, "fork"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newLandRig(t)
			c.prepare(r)
			// Land itself is called, because Enqueue refuses some of these on its own.
			to, _, err := r.s.Mode().Land(context.Background(), landing.Landing{ID: "l1", ProjectID: "p1", SessionID: "s1"})
			var refused *rpc.Error
			if !errors.As(err, &refused) || refused.DataCode != "failed_precondition" || !strings.Contains(refused.Message, c.want) {
				t.Errorf("to %q: %v", to, err)
			}
			if r.pushed() || len(r.gh.of("pr create")) != 0 {
				t.Error("something was pushed or opened")
			}
		})
	}
}

func TestF20_RejectedPushNeedsAttention(t *testing.T) {
	r := newLandRig(t)
	// The remote gets a commit on the branch that the session does not have.
	r.commit(r.wt, "c.txt", "theirs\n", "Theirs")
	r.git(r.wt, "push", "-q", "origin", "work")
	r.git(r.wt, "reset", "-q", "--hard", "HEAD~1")
	r.commit(r.wt, "d.txt", "ours\n", "Ours")
	theirs := r.rev(r.origin, "refs/heads/work")

	id := r.land(landing.StateNeedsAttention)
	if _, number, detail := r.entry(id); number != 0 || !strings.Contains(detail.Reason, "rejected") {
		t.Errorf("number %d, reason %q", number, detail.Reason)
	}
	if r.rev(r.origin, "refs/heads/work") != theirs {
		t.Error("the remote branch was overwritten")
	}
	if len(r.gh.of("pr create")) != 0 {
		t.Error("a pull request was opened")
	}
}

func TestF20_SecondLandDoesNotOpenASecondPullRequest(t *testing.T) {
	r := newLandRig(t)
	first := r.land(landing.StatePROpen)

	if _, err := r.queue.Enqueue(context.Background(), "s1", "m1"); landCode(err) != "conflict" {
		t.Errorf("while the entry is open: %v", err)
	}
	// A cancelled entry leaves its pull request open on GitHub.
	r.exec(`UPDATE landings SET state = 'cancelled' WHERE id = ?`, first)
	r.commit(r.wt, "c.txt", "more\n", "More")
	second := r.land(landing.StatePROpen)

	if _, number, _ := r.entry(second); number != 12 {
		t.Errorf("the number is %d", number)
	}
	if got := len(r.gh.of("pr create")); got != 1 {
		t.Errorf("%d pull requests were created", got)
	}
	if r.rev(r.origin, "refs/heads/work") != r.rev(r.wt, "HEAD") {
		t.Error("the new commit was not pushed")
	}
}

func TestF20_DraftOfAPullRequest(t *testing.T) {
	one := draftPull("Session", []commitText{{"Subject", "Body"}})
	if one != (pullText{"Subject", "Body"}) {
		t.Errorf("one commit: %+v", one)
	}
	two := draftPull("Session\nname", []commitText{{"First", "x"}, {"Second", "y"}})
	if two != (pullText{"Session name", "- First\n- Second"}) {
		t.Errorf("two commits: %+v", two)
	}
	long := strings.Repeat("é", 9000)
	cut := draftPull("", []commitText{{long, long}})
	if utf8.RuneCountInString(cut.title) != 256 || utf8.RuneCountInString(cut.body) != 8000 {
		t.Errorf("%d and %d characters", utf8.RuneCountInString(cut.title), utf8.RuneCountInString(cut.body))
	}
}
