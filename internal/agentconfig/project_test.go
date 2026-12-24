package agentconfig

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/landing"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
	dbstore "github.com/shipafk/shipafk/internal/store"
)

const (
	m25s4Member  = "01J00000000000000000000M25"
	m25s4Project = "01J00000000000000000000P25"
	m25s4Skill   = ".agent/skills/deploy/SKILL.md"
	m25s4Body    = "---\nname: deploy\ndescription: Deploys the app.\n---\nRun the deploy.\n"
)

// m25s4Agent has a layout of its own: only the adapter package knows the real one.
type m25s4Agent struct{ agent.AgentAdapter }

func (m25s4Agent) ID() string { return "stub-agent" }

func (m25s4Agent) ConfigFiles(_ agent.Scope, dir string, _ agent.Env) []agent.ConfigFile {
	return []agent.ConfigFile{
		{Kind: string(KindInstructions), Root: dir, Path: "AGENTS.md"},
		{Kind: string(KindSkill), Root: dir, Path: ".agent/skills/*/SKILL.md", Pattern: true},
		{Kind: string(KindSettings), Root: dir, Path: ".agent/settings.json"},
	}
}

type m25s4Env struct{}

func (m25s4Env) MemberEnv(context.Context, string) (agent.Env, error) { return nil, nil }

type m25s4Notifier struct{}

func (m25s4Notifier) Notify(context.Context, string, any, rpc.Audience) {}

type m25s4Audit struct {
	mu      sync.Mutex
	entries []audit.Entry
}

func (a *m25s4Audit) Record(_ context.Context, e audit.Entry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, e)
	return nil
}

// m25s4PR stands for the pull request mode: it keeps what it was asked to open.
type m25s4PR struct {
	mu     sync.Mutex
	opened []landing.Landing
}

func (m *m25s4PR) Land(_ context.Context, l landing.Landing) (string, landing.Detail, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.opened = append(m.opened, l)
	return landing.StatePROpen, landing.Detail{}, nil
}

// m25s4Rig is a real main checkout on main, the real landing queue and the real session
// service. The queue runs only after a test starts it.
type m25s4Rig struct {
	t          *testing.T
	s          *Service
	landings   *landing.Service
	sessions   *session.Service
	audit      *m25s4Audit
	repo, data string
}

func newM25s4Rig(t *testing.T) *m25s4Rig {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := &m25s4Rig{t: t, audit: &m25s4Audit{}, repo: filepath.Join(base, "repo"), data: filepath.Join(base, "data")}
	for _, dir := range []string{r.repo, r.data} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	r.git("init", "-q", "-b", "main")
	r.commitOnMain("AGENTS.md", "first\n")

	db, err := dbstore.Open(filepath.Join(base, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	clk := clock.Real{}
	ids := id.NewGenerator(clk.Now)
	ctx, cancel := context.WithCancel(context.Background())
	jobs := job.New(ctx, job.Config{Notifier: m25s4Notifier{}, IDs: ids})
	t.Cleanup(func() { cancel(); jobs.Wait() })
	repos, err := gitops.New(gitops.Config{
		DB: db, Clock: clk, IDs: ids, Jobs: jobs, Notifier: m25s4Notifier{}, Git: git.Options{},
		Project: func(context.Context, string) (string, error) { return r.repo, nil },
		Env:     func(context.Context, string) (map[string]string, error) { return nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	features := feature.New([]string{string(feature.AgentConfig), string(feature.Landing), string(feature.Sessions)}, nil)
	r.sessions, err = session.New(session.Config{DB: db, Notifier: m25s4Notifier{}, Features: features})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.sessions.Close() })
	r.landings, err = landing.New(landing.Config{DB: db, Notifier: m25s4Notifier{}, Features: features,
		Sessions: r.sessions, Git: repos, Env: m25s4Env{}, DataDir: r.data})
	if err != nil {
		t.Fatal(err)
	}
	// Closed before the database, because cleanups run last first.
	t.Cleanup(func() { _ = r.landings.Close() })
	r.s = New(Config{Env: m25s4Env{}, Landings: r.landings, Git: repos, DB: db, DataDir: r.data,
		Features: features, Audit: r.audit})

	r.exec(`INSERT INTO meta(key, value) VALUES ('server_id', 'srv') ON CONFLICT(key) DO NOTHING`)
	r.exec(`INSERT INTO members(id, display_name, role, git_name, git_email, created_at)
		VALUES (?, 'Ravi', 'member', 'Ravi', 'ravi@example.com', 1)`, m25s4Member)
	r.exec(`INSERT INTO projects(id, slug, name, path, default_branch, landing, created_at)
		VALUES (?, 'p', 'p', ?, 'main', 'queue', 1)`, m25s4Project, r.repo)
	return r
}

func (r *m25s4Rig) exec(query string, args ...any) {
	r.t.Helper()
	if _, err := r.s.cfg.DB.Exec(query, args...); err != nil {
		r.t.Fatal(err)
	}
}

func (r *m25s4Rig) value(query string, args ...any) string {
	r.t.Helper()
	var v string
	if err := r.s.cfg.DB.QueryRow(query, args...).Scan(&v); err != nil {
		r.t.Fatal(err)
	}
	return v
}

// raw runs git in the main checkout as the test's own setup and returns what it wrote.
func (r *m25s4Rig) raw(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = r.repo
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Seed", "GIT_AUTHOR_EMAIL=seed@example.com",
		"GIT_COMMITTER_NAME=Seed", "GIT_COMMITTER_EMAIL=seed@example.com")
	out, err := cmd.Output()
	if err != nil {
		r.t.Fatalf("git %s: %v", args[0], err)
	}
	return string(out)
}

func (r *m25s4Rig) git(args ...string) string {
	r.t.Helper()
	return strings.TrimSpace(r.raw(args...))
}

func (r *m25s4Rig) commitOnMain(name, content string) {
	r.t.Helper()
	full := filepath.Join(r.repo, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		r.t.Fatal(err)
	}
	r.git("add", "-A")
	r.git("commit", "-q", "-m", "seed")
}

func (r *m25s4Rig) clean() {
	r.t.Helper()
	if got := r.git("status", "--porcelain", "--untracked-files=all"); got != "" {
		r.t.Errorf("the main checkout is dirty: %q", got)
	}
}

func (r *m25s4Rig) target() Target {
	return Target{MemberID: m25s4Member, Agent: m25s4Agent{}, ProjectID: m25s4Project}
}

func (r *m25s4Rig) write(file, content string) Written {
	r.t.Helper()
	w, err := r.s.project.write(context.Background(), r.target(), r.id(file), content, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	if w.LandingID == nil {
		r.t.Fatal("the write has no landing")
	}
	return w
}

func (r *m25s4Rig) read(file string) (content, etag string) {
	r.t.Helper()
	content, etag, err := r.s.project.read(context.Background(), r.target(), r.id(file))
	if err != nil {
		r.t.Fatal(err)
	}
	return content, etag
}

func (r *m25s4Rig) id(file string) ID {
	r.t.Helper()
	v, err := ParseID(file)
	if err != nil {
		r.t.Fatal(err)
	}
	return v
}

func (r *m25s4Rig) start() {
	r.t.Helper()
	if err := r.landings.Start(); err != nil {
		r.t.Fatal(err)
	}
}

func (r *m25s4Rig) until(what string, ok func() bool) {
	r.t.Helper()
	for deadline := time.Now().Add(time.Minute); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			r.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (r *m25s4Rig) waitState(landingID, want string) {
	r.t.Helper()
	r.until("landing state "+want, func() bool {
		return r.value(`SELECT state FROM landings WHERE id = ?`, landingID) == want
	})
}

// left counts the configuration branches and worktree folders.
func (r *m25s4Rig) left() (branches, folders int) {
	r.t.Helper()
	branches = len(strings.Fields(r.git("for-each-ref", "--format=%(refname)", "refs/heads/config/")))
	entries, err := os.ReadDir(filepath.Join(r.data, "worktrees", m25s4Project))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		r.t.Fatal(err)
	}
	return branches, len(entries)
}

func (r *m25s4Rig) wantLeft(n int) {
	r.t.Helper()
	if b, f := r.left(); b != n || f != n {
		r.t.Errorf("%d configuration branches and %d folders, want %d of each", b, f, n)
	}
}

func (r *m25s4Rig) waitCleaned() {
	r.t.Helper()
	r.until("the cleanup", func() bool {
		b, f := r.left()
		return b == 0 && f == 0
	})
}

func m25s4Refused(t *testing.T, err error, code, part string) {
	t.Helper()
	var re *rpc.Error
	if !errors.As(err, &re) || re.DataCode != code || !strings.Contains(re.Message, part) {
		t.Errorf("error = %v, want %s containing %q", err, code, part)
	}
}

func TestF21_2_skillLandsOnTheDefaultBranch(t *testing.T) {
	r := newM25s4Rig(t)
	before := r.git("rev-parse", "main")

	w := r.write("skill:deploy", m25s4Body)
	if r.git("rev-parse", "main") != before {
		t.Error("the default branch moved before the queue ran")
	}
	r.clean()
	row := `SELECT s.name || '|' || s.state || '|' || s.isolated || '|' || s.end_reason || '|' || s.agent
		FROM sessions s JOIN landings l ON l.session_id = s.id WHERE l.id = ?`
	if got := r.value(row, *w.LandingID); got != "Configuration|ended|1|configuration|stub-agent" {
		t.Errorf("row = %s", got)
	}
	branch := r.git("for-each-ref", "--format=%(refname:short)", "refs/heads/config/")
	if !strings.HasPrefix(branch, "config/skill-deploy-") || len(branch) != len("config/skill-deploy-")+4 {
		t.Errorf("branch = %q", branch)
	}

	r.start()
	r.waitState(*w.LandingID, landing.StateLanded)
	if got := r.raw("show", "main:"+m25s4Skill); got != m25s4Body {
		t.Error("the skill on the default branch is not what was written")
	}
	want := "Ravi|ravi@example.com|Update skill deploy"
	if got := r.git("log", "--format=%an|%ae|%s", before+"..main"); got != want {
		t.Errorf("commits = %q, want %q", got, want)
	}
	r.clean()
	r.waitCleaned()

	content, etag := r.read("skill:deploy")
	if content != m25s4Body || etag != w.Etag || etag != r.git("rev-parse", "main:"+m25s4Skill) {
		t.Errorf("read etag %s, written %s", etag, w.Etag)
	}
	if got := r.value(`SELECT workdir FROM sessions`); got == "" {
		t.Error("the row lost its folder")
	}
}

func TestF21_2_deleteLandsToo(t *testing.T) {
	r := newM25s4Rig(t)
	r.commitOnMain(m25s4Skill, m25s4Body)
	before := r.git("rev-parse", "main")

	landingID, err := r.s.project.remove(context.Background(), r.target(), r.id("skill:deploy"))
	if err != nil || landingID == nil {
		t.Fatalf("remove = %v, %v", landingID, err)
	}
	r.clean()
	r.start()
	r.waitState(*landingID, landing.StateLanded)
	if got := r.git("ls-tree", "-r", "--name-only", "main"); got != "AGENTS.md" {
		t.Errorf("the default branch holds %q", got)
	}
	if got := r.git("log", "--format=%an|%s", before+"..main"); got != "Ravi|Update skill deploy" {
		t.Errorf("commits = %q", got)
	}
	r.clean()
	r.waitCleaned()

	_, err = r.s.project.remove(context.Background(), r.target(), r.id("skill:deploy"))
	m25s4Refused(t, err, "not_found", "")
	_, err = r.s.project.remove(context.Background(), r.target(), r.id("instructions"))
	m25s4Refused(t, err, "invalid_argument", "")
}

func TestF21_2_prProjectOpensAPullRequestOnly(t *testing.T) {
	r := newM25s4Rig(t)
	pr := &m25s4PR{}
	r.landings.RegisterMode("pr", pr)
	r.exec(`UPDATE projects SET landing = 'pr'`)
	before := r.git("rev-parse", "main")

	w := r.write("skill:deploy", m25s4Body)
	r.start()
	r.waitState(*w.LandingID, landing.StatePROpen)
	pr.mu.Lock()
	opened := len(pr.opened)
	pr.mu.Unlock()
	if opened != 1 {
		t.Errorf("%d pull requests opened", opened)
	}
	if r.git("rev-parse", "main") != before {
		t.Error("the default branch moved")
	}
	r.clean()

	_, err := r.s.project.write(context.Background(), r.target(), r.id("skill:deploy"), m25s4Body+"more\n", nil)
	m25s4Refused(t, err, "conflict", *w.LandingID)
	r.wantLeft(1)
}

func TestF21_2_secondEditDuringLandingIsAConflict(t *testing.T) {
	r := newM25s4Rig(t)
	ctx := context.Background()
	w := r.write("instructions", "second\n")
	r.clean()

	_, err := r.s.project.write(ctx, r.target(), r.id("instructions"), "third\n", nil)
	m25s4Refused(t, err, "conflict", *w.LandingID)
	for _, state := range []string{landing.StateChecksFailed, landing.StateNeedsAttention, landing.StatePROpen} {
		r.exec(`UPDATE landings SET state = ?, position = NULL WHERE id = ?`, state, *w.LandingID)
		_, err = r.s.project.write(ctx, r.target(), r.id("instructions"), "third\n", nil)
		m25s4Refused(t, err, "conflict", *w.LandingID)
	}
	r.wantLeft(1)

	// Another file is not held up.
	r.write("skill:deploy", m25s4Body)
	r.wantLeft(2)
	r.clean()
}

func TestF21_projectReadsTheDefaultBranchAndChecksTheEtag(t *testing.T) {
	r := newM25s4Rig(t)
	ctx := context.Background()
	if err := os.WriteFile(filepath.Join(r.repo, "AGENTS.md"), []byte("not committed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	content, etag := r.read("instructions")
	if content != "first\n" || etag != r.git("rev-parse", "main:AGENTS.md") {
		t.Errorf("read the working file, or etag %s", etag)
	}
	if content, etag := r.read("settings"); content != "" || etag != projectMissingEtag {
		t.Errorf("a missing file = %d bytes, etag %s", len(content), etag)
	}
	files, err := r.s.project.list(ctx, r.target())
	if err != nil {
		t.Fatal(err)
	}
	want := []File{{ID: "instructions", Path: "AGENTS.md", Exists: true}, {ID: "settings", Path: ".agent/settings.json"}}
	if len(files) != len(want) || files[0] != want[0] || files[1] != want[1] {
		t.Errorf("list = %+v", files)
	}

	stale := "0000000000000000000000000000000000000000"
	_, err = r.s.project.write(ctx, r.target(), r.id("instructions"), "second\n", &stale)
	m25s4Refused(t, err, "conflict", "")
	same, err := r.s.project.write(ctx, r.target(), r.id("instructions"), "first\n", &etag)
	if err != nil || same.LandingID != nil || same.Etag != etag {
		t.Errorf("unchanged content = %+v, %v", same, err)
	}
	r.wantLeft(0)
}

func TestF21_conflictingConfigurationLandingStartsNoAgent(t *testing.T) {
	r := newM25s4Rig(t)
	w := r.write("instructions", "from the member\n")
	r.commitOnMain("AGENTS.md", "from someone else\n")
	before := r.git("rev-parse", "main")

	r.start()
	r.waitState(*w.LandingID, landing.StateNeedsAttention)
	if got := r.value(`SELECT detail FROM landings WHERE id = ?`, *w.LandingID); !strings.Contains(got, "could not be resumed") {
		t.Error("the entry does not say that the session was not resumed")
	}
	// The session service has no terminals, so an agent could not have started either way:
	// the row shows that none was tried.
	if got := r.value(`SELECT state || '|' || last_seq || '|' || end_reason FROM sessions`); got != "ended|0|configuration" {
		t.Errorf("row = %s", got)
	}
	if r.git("rev-parse", "main") != before {
		t.Error("the default branch moved")
	}
	r.clean()

	// An entry that needs attention is not cleaned.
	r.read("instructions")
	r.wantLeft(1)
}

func TestF21_cancelledLandingIsCleanedAtTheNextCall(t *testing.T) {
	calls := map[string]func(r *m25s4Rig) error{
		"list": func(r *m25s4Rig) error {
			_, err := r.s.project.list(context.Background(), r.target())
			return err
		},
		"read": func(r *m25s4Rig) error {
			r.read("settings")
			return nil
		},
		"write": func(r *m25s4Rig) error {
			// Unchanged content makes no new worktree.
			_, err := r.s.project.write(context.Background(), r.target(), r.id("instructions"), "first\n", nil)
			return err
		},
		"remove": func(r *m25s4Rig) error {
			_, err := r.s.project.remove(context.Background(), r.target(), r.id("skill:none"))
			var re *rpc.Error
			if errors.As(err, &re) && re.DataCode == "not_found" {
				return nil
			}
			return err
		},
	}
	// "landed" stands for a crash or a failed removal after landing.
	for _, state := range []string{landing.StateCancelled, landing.StateLanded} {
		for name, call := range calls {
			t.Run(state+"/"+name, func(t *testing.T) {
				r := newM25s4Rig(t)
				w := r.write("instructions", "second\n")
				r.wantLeft(1)
				r.exec(`UPDATE landings SET state = ?, position = NULL WHERE id = ?`, state, *w.LandingID)
				if err := call(r); err != nil {
					t.Fatal(err)
				}
				r.wantLeft(0)
				if got := r.value(`SELECT workdir FROM sessions`); got == "" {
					t.Error("the row lost its folder")
				}
				r.clean()
			})
		}
	}
}

func TestF21_refusedLandingLeavesNothing(t *testing.T) {
	r := newM25s4Rig(t)
	r.exec(`UPDATE projects SET landing = 'pr'`) // no such mode is registered
	_, err := r.s.project.write(context.Background(), r.target(), r.id("instructions"), "second\n", nil)
	m25s4Refused(t, err, "unavailable", "")
	r.wantLeft(0)
	if got := r.value(`SELECT CAST(count(*) AS TEXT) FROM sessions`); got != "0" {
		t.Errorf("%s session rows are left", got)
	}
	r.clean()
}

func TestF21_changedHooksAreAudited(t *testing.T) {
	r := newM25s4Rig(t)
	r.write("settings", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"true"}]}]}}`)
	r.audit.mu.Lock()
	defer r.audit.mu.Unlock()
	if len(r.audit.entries) != 1 {
		t.Fatalf("%s audit entries, want 1", strconv.Itoa(len(r.audit.entries)))
	}
	e := r.audit.entries[0]
	if e.Action != "agent.config" || e.MemberID != m25s4Member || e.Target != "settings" || e.Detail["changed"] != "hooks" {
		t.Errorf("entry = %s by %s on %s", e.Action, e.MemberID, e.Target)
	}
}
