package project_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/project"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/store"
	"github.com/shipafk/shipafk/internal/testkit"
)

var t0 = time.UnixMilli(1765000000000).UTC()

var slugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// principal is a paired device of a seeded member; project access comes from the
// project_access table, as the real connection principal does.
type principal struct {
	role   rpc.Role
	member string
	db     *sql.DB
}

func (p *principal) Pairing() bool    { return false }
func (p *principal) Role() rpc.Role   { return p.role }
func (p *principal) Revoked() bool    { return false }
func (p *principal) MemberID() string { return p.member }
func (p *principal) DeviceID() string { return "dev-" + p.member }
func (p *principal) HasProjectAccess(projectID string) bool {
	var one int
	return p.db.QueryRow(`SELECT 1 FROM project_access WHERE project_id = ? AND member_id = ?`, projectID, p.member).Scan(&one) == nil
}

// env is one projects service on a fresh database behind the real router. base holds
// ws (the workspace root), home and outside.
type env struct {
	t       *testing.T
	db      *sql.DB
	router  *rpc.Router
	svc     *project.Service
	clk     *clock.Fake
	ids     *id.Generator
	base    string
	root    string
	home    string
	outside string
	who     map[string]*principal
	n       int
	limit   atomic.Int64 // active projects that the plan allows; 0: not known
}

// members: owner, admin, alice (member), vera (viewer), carol (member without access rows).
var members = []struct {
	name, dbRole string
	role         rpc.Role
}{
	{"owner", "owner", rpc.RoleOwner}, {"admin", "admin", rpc.RoleAdmin},
	{"alice", "member", rpc.RoleMember}, {"vera", "viewer", rpc.RoleViewer}, {"carol", "member", rpc.RoleMember},
}

func newEnv(t *testing.T, mods ...func(*project.Config)) *env {
	t.Helper()
	base := t.TempDir()
	e := &env{
		t: t, base: base, root: filepath.Join(base, "ws"), home: filepath.Join(base, "home"),
		outside: filepath.Join(base, "outside"), clk: clock.NewFake(t0), who: map[string]*principal{},
	}
	for _, d := range []string{e.root, e.home, e.outside} {
		mustMkdir(t, d)
	}
	e.ids = id.NewGenerator(e.clk.Now)
	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	e.db = db
	for _, m := range members {
		mid := e.ids.ULID()
		e.exec(`INSERT INTO members(id, display_name, role, created_at) VALUES (?,?,?,?)`, mid, m.name, m.dbRole, t0.UnixMilli())
		e.who[m.name] = &principal{role: m.role, member: mid, db: db}
	}
	secrets := testkit.NewSecrets()
	logs := secrets.NewCapture()
	t.Cleanup(func() { logs.AssertNoSecrets(t) })
	runner, err := git.New(git.Options{Logger: logs.Logger()})
	if err != nil {
		t.Fatalf("git.New: %v", err)
	}
	cfg := project.Config{
		DB: db, Git: runner, Clock: e.clk, IDs: e.ids, Logger: logs.Logger(),
		WorkspaceRoot: e.root, Hosted: false, Home: e.home,
		Limit: func() (int, bool) { n := int(e.limit.Load()); return n, n > 0 },
	}
	for _, f := range mods {
		f(&cfg)
	}
	svc, err := project.New(cfg)
	if err != nil {
		t.Fatalf("project.New: %v", err)
	}
	e.svc = svc
	e.router = rpc.NewRouter(logs.Logger())
	svc.Register(e.router)
	return e
}

func (e *env) exec(q string, args ...any) {
	e.t.Helper()
	if _, err := e.db.Exec(q, args...); err != nil {
		e.t.Fatalf("exec %q: %v", q, err)
	}
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    struct {
		Code string `json:"code"`
	} `json:"data"`
}

type answer struct {
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

// call sends one request through the real router as member who.
func (e *env) call(who, method string, params any) answer {
	e.t.Helper()
	p, ok := e.who[who]
	if !ok {
		e.t.Fatalf("unknown member %q", who)
	}
	raw, err := json.Marshal(params)
	if err != nil {
		e.t.Fatalf("marshal params: %v", err)
	}
	e.n++
	msg := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`, e.n, method, raw)
	out := e.router.Serve(context.Background(), p, []byte(msg))
	var a answer
	if err := json.Unmarshal(out, &a); err != nil {
		e.t.Fatalf("%s answer is not JSON: %v", method, err)
	}
	return a
}

func (e *env) ok(who, method string, params any) json.RawMessage {
	e.t.Helper()
	a := e.call(who, method, params)
	if a.Error != nil {
		e.t.Fatalf("%s as %s: error %s %q", method, who, a.Error.Data.Code, a.Error.Message)
	}
	return a.Result
}

func (e *env) fail(who, method string, params any, wantCode string) *rpcError {
	e.t.Helper()
	a := e.call(who, method, params)
	if a.Error == nil {
		e.t.Fatalf("%s as %s: succeeded with %s, want %s", method, who, a.Result, wantCode)
	}
	if a.Error.Data.Code != wantCode {
		e.t.Fatalf("%s as %s: error %s %q, want %s", method, who, a.Error.Data.Code, a.Error.Message, wantCode)
	}
	return a.Error
}

// proj is the schema's project object.
type proj struct {
	ID             string  `json:"id"`
	Slug           string  `json:"slug"`
	Name           string  `json:"name"`
	DefaultBranch  string  `json:"default_branch"`
	Landing        string  `json:"landing"`
	SessionsActive int     `json:"sessions_active"`
	Adopted        bool    `json:"adopted"`
	RemoteURL      *string `json:"remote_url"`
	CreatedAt      int64   `json:"created_at"`
	ArchivedAt     *int64  `json:"archived_at"`
}

var projectKeys = []string{"adopted", "archived_at", "created_at", "default_branch", "id", "landing", "name", "remote_url", "sessions_active", "slug"}

// checkShape fails unless raw has exactly the schema's project members (the server path is
// never sent).
func checkShape(t *testing.T, raw json.RawMessage) proj {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("project is not an object: %v", err)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, projectKeys) {
		t.Fatalf("project members = %v, want %v", keys, projectKeys)
	}
	var p proj
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("decode project: %v", err)
	}
	return p
}

// sameProject compares two projects by value (the pointer members included).
func sameProject(a, b proj) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func (e *env) projectOf(raw json.RawMessage) proj {
	e.t.Helper()
	var r struct {
		Project json.RawMessage `json:"project"`
	}
	if err := json.Unmarshal(raw, &r); err != nil || r.Project == nil {
		e.t.Fatalf("result %s has no project", raw)
	}
	return checkShape(e.t, r.Project)
}

func (e *env) createEmpty(who, name string) proj {
	e.t.Helper()
	raw := e.ok(who, "project.create", map[string]any{"source": "empty", "name": name})
	var r struct {
		JobID json.RawMessage `json:"job_id"`
	}
	_ = json.Unmarshal(raw, &r)
	if string(r.JobID) != "null" {
		e.t.Fatalf("empty create job_id = %s, want null", r.JobID)
	}
	return e.projectOf(raw)
}

func (e *env) adopt(who, path string) proj {
	e.t.Helper()
	raw := e.ok(who, "project.create", map[string]any{"source": "adopt", "path": path})
	var r struct {
		JobID json.RawMessage `json:"job_id"`
	}
	_ = json.Unmarshal(raw, &r)
	if string(r.JobID) != "null" {
		e.t.Fatalf("adopt job_id = %s, want null", r.JobID)
	}
	return e.projectOf(raw)
}

func (e *env) list(who string) map[string]proj {
	e.t.Helper()
	raw := e.ok(who, "project.list", map[string]any{})
	var r struct {
		Projects []json.RawMessage `json:"projects"`
	}
	if err := json.Unmarshal(raw, &r); err != nil || r.Projects == nil {
		e.t.Fatalf("project.list result %s has no projects array", raw)
	}
	out := map[string]proj{}
	for _, p := range r.Projects {
		pp := checkShape(e.t, p)
		out[pp.ID] = pp
	}
	return out
}

func (e *env) archive(who, projectID string) proj {
	e.t.Helper()
	return e.projectOf(e.ok(who, "project.archive", map[string]any{"project_id": projectID}))
}

// insertProject adds a project row with a folder under the workspace root and access rows
// for the named members.
func (e *env) insertProject(slug string, access ...string) string {
	e.t.Helper()
	pid := e.ids.ULID()
	dir := filepath.Join(e.root, slug)
	mustMkdir(e.t, dir)
	e.exec(`INSERT INTO projects(id, slug, name, path, default_branch, created_at) VALUES (?,?,?,?,?,?)`,
		pid, slug, slug, dir, "main", t0.UnixMilli())
	for _, who := range access {
		e.exec(`INSERT INTO project_access(project_id, member_id) VALUES (?,?)`, pid, e.who[who].member)
	}
	return pid
}

func (e *env) rowCount() int {
	e.t.Helper()
	var n int
	if err := e.db.QueryRow(`SELECT count(*) FROM projects`).Scan(&n); err != nil {
		e.t.Fatalf("count projects: %v", err)
	}
	return n
}

func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
}

func mustWrite(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	mustMkdir(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("write: %v", err)
	}
}

// gitT runs the test's own git (never the runner under test) with no global or system config.
func gitT(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	pre := []string{"-c", "user.name=tester", "-c", "user.email=tester@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}
	cmd := exec.Command("git", append(pre, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitT(t, dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return out
}

// makeRepo creates a repository on branch trunk with one commit, then leaves uncommitted
// work (a modified tracked file, a staged new file, an untracked file) and a tracked file
// whose stat data no longer matches the index, so any index refresh would rewrite .git/index.
func makeRepo(t *testing.T, dir string) string {
	t.Helper()
	mustMkdir(t, dir)
	mustGit(t, dir, "init", "-q", "-b", "trunk")
	mustWrite(t, filepath.Join(dir, "a.txt"), "one\n", 0o644)
	mustWrite(t, filepath.Join(dir, "sub", "b.txt"), "two\n", 0o644)
	mustGit(t, dir, "add", "-A")
	mustGit(t, dir, "commit", "-q", "-m", "first")
	mustWrite(t, filepath.Join(dir, "a.txt"), "one changed\n", 0o644)
	mustWrite(t, filepath.Join(dir, "staged.txt"), "staged\n", 0o644)
	mustGit(t, dir, "add", "staged.txt")
	mustWrite(t, filepath.Join(dir, "untracked.txt"), "untracked\n", 0o644)
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "sub", "b.txt"), old, old); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	return dir
}

// snapshot describes every entry under dir, dir itself included: type, mode, size,
// modification time, symlink target and content hash. Any created, deleted, rewritten or
// touched entry changes it.
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		fi, err := os.Lstat(path)
		if err != nil {
			return err
		}
		desc := fmt.Sprintf("%v %d %d", fi.Mode(), fi.Size(), fi.ModTime().UnixNano())
		switch {
		case fi.Mode()&fs.ModeSymlink != 0:
			target, _ := os.Readlink(path)
			desc += " -> " + target
		case fi.Mode().IsRegular():
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(b)
			desc += " " + hex.EncodeToString(sum[:])
		}
		out[rel] = desc
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	return out
}

func sameSnapshot(t *testing.T, what string, before, after map[string]string) {
	t.Helper()
	var diffs []string
	for k, v := range before {
		if w, ok := after[k]; !ok {
			diffs = append(diffs, "deleted "+k)
		} else if w != v {
			diffs = append(diffs, "changed "+k)
		}
	}
	for k := range after {
		if _, ok := before[k]; !ok {
			diffs = append(diffs, "created "+k)
		}
	}
	slices.Sort(diffs)
	if len(diffs) > 0 {
		t.Fatalf("%s changed: %v", what, diffs)
	}
}

func canon(t *testing.T, p string) string {
	t.Helper()
	c, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	return c
}

func entries(t *testing.T, dir string) []string {
	t.Helper()
	des, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	var names []string
	for _, d := range des {
		names = append(names, d.Name())
	}
	return names
}

var reservedWindows = map[string]bool{"con": true, "prn": true, "aux": true, "nul": true}

func init() {
	for i := 1; i <= 9; i++ {
		reservedWindows[fmt.Sprintf("com%d", i)] = true
		reservedWindows[fmt.Sprintf("lpt%d", i)] = true
	}
}

// checkSafeSlug fails unless slug follows the slug rules and names no reserved Windows device.
func checkSafeSlug(t *testing.T, slug string) {
	t.Helper()
	if !slugRe.MatchString(slug) {
		t.Fatalf("slug %q does not match %s", slug, slugRe)
	}
	if reservedWindows[slug] {
		t.Fatalf("slug %q is a reserved Windows name", slug)
	}
}
