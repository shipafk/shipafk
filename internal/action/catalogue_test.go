package action

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/gitops"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/job"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/store"
)

const (
	catMember  = "01J0000000000000000000000A"
	catOther   = "01J0000000000000000000000B"
	catProject = "01J0000000000000000000000E"
	catServer  = "srv_cat"
	catSession = "550e8400-e29b-41d4-a716-446655440000"
)

// catFile is the project file that the rig commits.
const catFile = `{
  "schema": 1,
  "shell": "bash",
  "environments": {
    "staging":    {"env_file": ".env.staging"},
    "production": {"env_file": ".env.production", "protected": true},
    "shared":     {"env_file": ".env.shared", "protected": true, "min_role": "member"},
    "open":       {"env_file": ".env.open", "protected": true, "min_role": "viewer"}
  },
  "actions": [
    {"id": "dev", "label": "Dev server", "kind": "service", "command": "npm run dev", "port": 3000},
    {"id": "deploy-staging", "label": "Deploy to staging", "kind": "task", "command": "./deploy staging", "environment": "staging"},
    {"id": "deploy-prod", "label": "Deploy to production", "kind": "task", "command": "./deploy production", "environment": "production", "require_clean_main": true},
    {"id": "deploy-shared", "label": "Deploy shared", "kind": "task", "command": "./deploy shared", "environment": "shared"},
    {"id": "deploy-open", "label": "Deploy open", "kind": "task", "command": "./deploy open", "environment": "open"}
  ]
}
`

type catNotifier struct{}

func (catNotifier) Notify(context.Context, string, any, rpc.Audience) {}

// catRig is a project whose main checkout is a clone of a bare repository.
type catRig struct {
	t                 *testing.T
	s                 *Service
	state             *integration.Store
	repo, bare, other string
	manifests         []integration.Manifest
	asked             []string // the members whose sign-in was asked for
	envErr            map[string]error
}

func newCatRig(t *testing.T) *catRig {
	t.Helper()
	rig := &catRig{t: t, repo: t.TempDir(), bare: t.TempDir(), other: t.TempDir(), envErr: map[string]error{}}
	rig.git(rig.bare, "init", "-q", "--bare", "-b", "main")
	rig.git(rig.other, "clone", "-q", rig.bare, ".")
	rig.git(rig.other, "symbolic-ref", "HEAD", "refs/heads/main")
	rig.commit(rig.other, brand.ProjectFile, catFile)
	rig.git(rig.other, "push", "-q", "-u", "origin", "main")
	rig.git(rig.repo, "clone", "-q", rig.bare, ".")

	db, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	insert := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	insert(`INSERT INTO members(id, display_name, role, created_at) VALUES (?, 'Ravi', 'owner', 1)`, catMember)
	insert(`INSERT INTO members(id, display_name, role, created_at) VALUES (?, 'Sam', 'member', 1)`, catOther)
	insert(`INSERT INTO projects(id, slug, name, path, default_branch, created_at) VALUES (?, 'p', 'p', ?, 'main', 1)`, catProject, rig.repo)
	insert(`INSERT OR REPLACE INTO meta(key, value) VALUES ('server_id', ?)`, catServer)

	logger := slog.New(slog.DiscardHandler)
	clk := clock.Real{}
	ids := id.NewGenerator(clk.Now)
	ctx, stop := context.WithCancel(context.Background())
	jobs := job.New(ctx, job.Config{Notifier: catNotifier{}, IDs: ids, Logger: logger})
	t.Cleanup(func() { stop(); jobs.Wait() })
	lookup := func(ctx context.Context, projectID string) (string, error) {
		var dir string
		err := db.QueryRowContext(ctx, `SELECT path FROM projects WHERE id = ?`, projectID).Scan(&dir)
		return dir, err
	}
	repos, err := gitops.New(gitops.Config{
		DB: db, Clock: clk, IDs: ids, Jobs: jobs, Notifier: catNotifier{}, Logger: logger,
		Git: git.Options{AllowFileProtocol: true, Config: []git.ConfigPair{
			{Key: "core.fsmonitor", Value: "false"},
			{Key: "core.hooksPath", Value: os.DevNull},
		}},
		Project: lookup,
		Env: func(_ context.Context, memberID string) (map[string]string, error) {
			rig.asked = append(rig.asked, memberID)
			return nil, rig.envErr[memberID]
		},
	})
	if err != nil {
		t.Fatalf("gitops.New: %v", err)
	}
	rig.state = integration.NewStore(db, clk)
	rig.s = &Service{log: logger, cfg: Config{
		DB: db, Clock: clk, Git: repos, Project: lookup,
		Manifests: func() []integration.Manifest { return rig.manifests },
	}}
	return rig
}

func (rig *catRig) git(dir string, args ...string) string {
	rig.t.Helper()
	cmd := exec.Command("git", args...)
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

func (rig *catRig) write(dir, name, content string) {
	rig.t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		rig.t.Fatal(err)
	}
}

func (rig *catRig) commit(dir, name, content string) {
	rig.t.Helper()
	rig.write(dir, name, content)
	rig.git(dir, "add", "--", name)
	rig.git(dir, "commit", "-q", "-m", "change "+name)
}

// session adds an isolated session with its own worktree and returns the worktree's folder.
func (rig *catRig) session() string {
	rig.t.Helper()
	dir := filepath.Join(rig.t.TempDir(), "tree")
	rig.git(rig.repo, "worktree", "add", "-q", "-b", "work", dir)
	if _, err := rig.s.cfg.DB.Exec(`INSERT INTO sessions(id, project_id, member_id, agent, name, state, workdir, isolated, created_at, updated_at)
		VALUES (?, ?, ?, 'stub', 's', 'working', ?, 1, 1, 1)`, catSession, catProject, catMember, dir); err != nil {
		rig.t.Fatal(err)
	}
	return dir
}

func (rig *catRig) connect(integrationID string, scope integration.Scope, scopeID string, status integration.ConnStatus) {
	rig.t.Helper()
	err := rig.state.Set(context.Background(), integration.State{IntegrationID: integrationID, Scope: scope, ScopeID: scopeID, Status: status})
	if err != nil {
		rig.t.Fatal(err)
	}
}

func (rig *catRig) resolve(ctx context.Context, actionID string) Resolved {
	rig.t.Helper()
	r, err := rig.s.Resolve(ctx, catProject, actionID)
	if err != nil {
		rig.t.Fatalf("Resolve %s: %v", actionID, err)
	}
	return r
}

func (rig *catRig) ids(ctx context.Context) []string {
	rig.t.Helper()
	all, err := rig.s.Catalogue(ctx, catProject)
	if err != nil {
		rig.t.Fatalf("Catalogue: %v", err)
	}
	out := []string{}
	for _, r := range all {
		out = append(out, r.ID)
	}
	return out
}

func catManifest(integrationID string) integration.Manifest {
	return integration.Manifest{ID: integrationID, Actions: []integration.Action{{
		ID: "deploy", Label: "Deploy", Command: "tool deploy",
		Params: []integration.Param{{Key: "env", Flag: "--env", Label: "Environment"}},
	}}}
}

// catError checks that err is the *rpc.Error of dataCode and that its message has part.
func catError(t *testing.T, err error, dataCode, part string) {
	t.Helper()
	var e *rpc.Error
	if !errors.As(err, &e) {
		t.Fatalf("got %v, want %s", err, dataCode)
	}
	if e.Code != -32000 || e.DataCode != dataCode || !strings.Contains(e.Message, part) {
		t.Errorf("got %d %q %q; want %q with %q", e.Code, e.DataCode, e.Message, dataCode, part)
	}
}

var catFileIDs = []string{"dev", "deploy-staging", "deploy-prod", "deploy-shared", "deploy-open"}

func TestF23_catalogueAndResolve(t *testing.T) {
	rig := newCatRig(t)
	ctx := context.Background()
	if got := rig.ids(ctx); !slices.Equal(got, catFileIDs) {
		t.Errorf("catalogue = %v, want %v", got, catFileIDs)
	}
	dev := rig.resolve(ctx, "dev")
	if dev.Label != "Dev server" || dev.Kind != "service" || dev.Command != "npm run dev" || dev.Port != 3000 ||
		dev.Shell != "bash" || dev.Environment != "" || dev.EnvFile != "" || dev.Protected || dev.RequireCleanMain || dev.MinRole != 0 {
		t.Errorf("dev = %+v", dev)
	}
	prod := rig.resolve(ctx, "deploy-prod")
	if prod.Command != "./deploy production" || prod.Environment != "production" || prod.EnvFile != ".env.production" ||
		!prod.Protected || !prod.RequireCleanMain || prod.MinRole != rpc.RoleAdmin || prod.Kind != "task" {
		t.Errorf("deploy-prod = %+v", prod)
	}
	_, err := rig.s.Resolve(ctx, catProject, "nothing")
	catError(t, err, "not_found", "action")
	_, err = rig.s.Catalogue(ctx, "01J0000000000000000000000F")
	catError(t, err, "not_found", "project")
}

func TestF23_A4_roleOfAResolvedAction(t *testing.T) {
	rig := newCatRig(t)
	ctx := context.Background()
	prod := rig.resolve(ctx, "deploy-prod")
	catError(t, Protected(prod, rpc.RoleMember), "permission_denied", "role")
	if err := Protected(prod, rpc.RoleAdmin); err != nil {
		t.Errorf("an admin is refused: %v", err)
	}
	// The project may lower the role to member, never below.
	for _, actionID := range []string{"deploy-shared", "deploy-open", "deploy-staging", "dev"} {
		r := rig.resolve(ctx, actionID)
		if err := Protected(r, rpc.RoleMember); err != nil {
			t.Errorf("%s: a member is refused: %v", actionID, err)
		}
		catError(t, Protected(r, rpc.RoleViewer), "permission_denied", "role")
	}
}

func TestF23_aWorktreeCannotChangeTheCatalogue(t *testing.T) {
	rig := newCatRig(t)
	tree := rig.session()
	rig.commit(tree, brand.ProjectFile, `{"actions":[{"id":"deploy-prod","label":"x","kind":"task","command":"./other"}]}`)

	ctx := context.Background()
	if got := rig.ids(ctx); !slices.Equal(got, catFileIDs) {
		t.Errorf("catalogue = %v, want %v", got, catFileIDs)
	}
	d, err := rig.s.Describe(ctx, catProject, "deploy-prod", catSession)
	if err != nil {
		t.Fatal(err)
	}
	want := Description{Command: "./deploy production", Environment: "production", Branch: "work", Commit: rig.git(tree, "rev-parse", "HEAD")}
	if d != want {
		t.Errorf("Describe in the worktree = %+v, want %+v", d, want)
	}
	if r := rig.resolve(ctx, "deploy-prod"); !r.Protected || !r.RequireCleanMain {
		t.Errorf("the protection is gone: %+v", r)
	}
}

func TestF32_2_resolvedCarriesKeepAlive(t *testing.T) {
	rig := newCatRig(t)
	rig.write(rig.repo, brand.ProjectFile, `{"actions":[
		{"id":"bot","kind":"service","command":"c","keep_alive":true},
		{"id":"web","kind":"service","command":"c"},
		{"id":"job","kind":"task","command":"c","keep_alive":true},
		{"id":"bad","kind":"service","command":"c","keep_alive":"yes"}]}`)
	ctx := context.Background()
	for actionID, want := range map[string]bool{"bot": true, "web": false, "job": false} {
		if got := rig.resolve(ctx, actionID).KeepAlive; got != want {
			t.Errorf("%s: KeepAlive = %v, want %v", actionID, got, want)
		}
	}
	// A value of the wrong type drops its action.
	_, err := rig.s.Resolve(ctx, catProject, "bad")
	catError(t, err, "not_found", "action")
}

func TestF32_2_aWorktreeCannotSetKeepAlive(t *testing.T) {
	rig := newCatRig(t)
	tree := rig.session()
	rig.commit(tree, brand.ProjectFile, `{"actions":[{"id":"dev","kind":"service","command":"c","keep_alive":true}]}`)
	if rig.resolve(context.Background(), "dev").KeepAlive {
		t.Error("the file of a worktree marked a service")
	}
}

func TestF23_clashingIdsKeepTheProjectFile(t *testing.T) {
	got := merge(
		[]Resolved{{ID: "tool:deploy", Command: "own"}},
		[]Resolved{{ID: "tool:deploy", Command: "theirs"}, {ID: "tool:other", Command: "a"}, {ID: "tool:other", Command: "b"}},
	)
	if len(got) != 2 || got[0].Command != "own" || got[1].ID != "tool:other" || got[1].Command != "a" {
		t.Errorf("merge = %+v", got)
	}
}

func TestF23_integrationActionsOfConnections(t *testing.T) {
	cases := []struct {
		name    string
		scope   integration.Scope
		scopeID string
		status  integration.ConnStatus
		member  string
		listed  bool
	}{
		{name: "server-wide without a member", scope: integration.ScopeServer, scopeID: catServer, status: integration.StatusConnected, listed: true},
		{name: "server-wide with a member", scope: integration.ScopeServer, scopeID: catServer, status: integration.StatusConnected, member: catMember, listed: true},
		{name: "the caller's own", scope: integration.ScopeMember, scopeID: catMember, status: integration.StatusConnected, member: catMember, listed: true},
		{name: "status error", scope: integration.ScopeMember, scopeID: catMember, status: integration.StatusError, member: catMember, listed: true},
		{name: "another member's", scope: integration.ScopeMember, scopeID: catOther, status: integration.StatusConnected, member: catMember},
		{name: "no member in the context", scope: integration.ScopeMember, scopeID: catMember, status: integration.StatusConnected},
		{name: "only installed", scope: integration.ScopeServer, scopeID: catServer, status: integration.StatusInstalled, member: catMember},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rig := newCatRig(t)
			rig.manifests = []integration.Manifest{catManifest("tool")}
			rig.connect("tool", c.scope, c.scopeID, c.status)
			ctx := context.Background()
			if c.member != "" {
				ctx = WithMember(ctx, c.member)
			}
			want := slices.Clone(catFileIDs)
			if c.listed {
				want = append(want, "tool:deploy")
			}
			if got := rig.ids(ctx); !slices.Equal(got, want) {
				t.Errorf("catalogue = %v, want %v", got, want)
			}
		})
	}
}

func TestF23_anIntegrationActionResolves(t *testing.T) {
	rig := newCatRig(t)
	rig.manifests = []integration.Manifest{catManifest("tool")}
	rig.connect("tool", integration.ScopeServer, catServer, integration.StatusConnected)
	r := rig.resolve(context.Background(), "tool:deploy")
	if r.Label != "Deploy" || r.Kind != "task" || r.Command != "tool deploy" || r.Shell != "bash" ||
		len(r.Args) != 0 || len(r.Params) != 1 || r.Protected || r.Port != 0 {
		t.Errorf("tool:deploy = %+v", r)
	}
	// A database without a server id has no server-wide connection.
	if _, err := rig.s.cfg.DB.Exec(`DELETE FROM meta WHERE key = 'server_id'`); err != nil {
		t.Fatal(err)
	}
	if got := rig.ids(context.Background()); !slices.Equal(got, catFileIDs) {
		t.Errorf("catalogue = %v, want %v", got, catFileIDs)
	}
}

func TestF23_withParamsAddsSeparateArguments(t *testing.T) {
	r := Resolved{Command: "tool deploy", Params: []integration.Param{
		{Key: "zone", Flag: "--zone"}, {Key: "name"}, {Key: "env", Flag: "--env"}, {Key: "skip", Flag: "--skip"},
	}}
	odd := `a b "c" 'd'; e`
	got, err := WithParams(r, map[string]string{"env": "staging", "name": odd, "zone": "eu", "skip": ""})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--zone", "eu", odd, "--env", "staging"}
	if !slices.Equal(got.Args, want) {
		t.Errorf("Args = %q, want %q", got.Args, want)
	}
	if got.Command != "tool deploy" || r.Args != nil {
		t.Errorf("command %q, the original's args %q", got.Command, r.Args)
	}
	if none, err := WithParams(r, nil); err != nil || len(none.Args) != 0 {
		t.Errorf("without values: %q, %v", none.Args, err)
	}
	if _, err := WithParams(r, map[string]string{"env": strings.Repeat("a", maxParamValue)}); err != nil {
		t.Errorf("a value of the largest size is refused: %v", err)
	}
}

func TestF23_withParamsRefuses(t *testing.T) {
	r := Resolved{Params: []integration.Param{{Key: "env", Flag: "--env"}}}
	const marker = "cat-made-up-value"
	cases := map[string]struct{ key, value string }{
		"undeclared key":   {"other", marker},
		"NUL":              {"env", marker + "\x00"},
		"line feed":        {"env", marker + "\nx"},
		"carriage return":  {"env", marker + "\rx"},
		"too long":         {"env", marker + strings.Repeat("a", maxParamValue)},
		"starts with dash": {"env", "-" + marker},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := WithParams(r, map[string]string{c.key: c.value})
			catError(t, err, "invalid_argument", c.key)
			if err != nil && strings.Contains(err.Error(), marker) {
				t.Error("the error repeats the value")
			}
		})
	}
}

func TestF23_withParamsPrefix(t *testing.T) {
	bare := Resolved{Command: "tool use", Params: []integration.Param{{Key: "version", Prefix: "node@"}}}
	flagged := Resolved{Command: "tool use", Params: []integration.Param{{Key: "version", Flag: "--add", Prefix: "node@"}}}
	for _, c := range []struct {
		name  string
		r     Resolved
		value string
		want  []string
	}{
		{"one argument", bare, "22", []string{"node@22"}},
		{"a flag stays its own argument", flagged, "22", []string{"--add", "node@22"}},
		{"spaces and a semicolon stay inside", bare, "22 ; other", []string{"node@22 ; other"}},
	} {
		got, err := WithParams(c.r, map[string]string{"version": c.value})
		if err != nil || !slices.Equal(got.Args, c.want) || got.Command != "tool use" {
			t.Errorf("%s: args %q, command %q, %v; want args %q", c.name, got.Args, got.Command, err, c.want)
		}
	}
}

func TestF23_withParamsPrefixRefuses(t *testing.T) {
	r := Resolved{Params: []integration.Param{{Key: "version", Prefix: "node@"}}}
	const marker = "cat-made-up-value"
	cases := map[string]map[string]string{
		"no values":        nil,
		"empty value":      {"version": ""},
		"NUL":              {"version": marker + "\x00"},
		"line feed":        {"version": marker + "\nx"},
		"carriage return":  {"version": marker + "\rx"},
		"too long":         {"version": marker + strings.Repeat("a", maxParamValue)},
		"starts with dash": {"version": "-" + marker},
	}
	for name, values := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := WithParams(r, values)
			catError(t, err, "invalid_argument", "version")
			if err != nil && strings.Contains(err.Error(), marker) {
				t.Error("the error repeats the value")
			}
		})
	}
}

func TestF23_A5_cleanMain(t *testing.T) {
	check := func(rig *catRig, root string) error {
		return rig.s.CheckCleanMain(WithMember(context.Background(), catMember), catProject, root)
	}
	t.Run("clean and up to date", func(t *testing.T) {
		if err := check(newCatRig(t), "main"); err != nil {
			t.Errorf("refused: %v", err)
		}
	})
	t.Run("only ahead", func(t *testing.T) {
		rig := newCatRig(t)
		rig.commit(rig.repo, "local.txt", "x")
		if err := check(rig, "main"); err != nil {
			t.Errorf("refused: %v", err)
		}
	})
	t.Run("no remote", func(t *testing.T) {
		rig := newCatRig(t)
		rig.git(rig.repo, "remote", "remove", "origin")
		if err := check(rig, "main"); err != nil {
			t.Errorf("refused: %v", err)
		}
	})
	t.Run("uncommitted changes", func(t *testing.T) {
		rig := newCatRig(t)
		rig.write(rig.repo, "new.txt", "x")
		catError(t, check(rig, "main"), "failed_precondition", "uncommitted changes")
	})
	t.Run("wrong branch", func(t *testing.T) {
		rig := newCatRig(t)
		rig.git(rig.repo, "checkout", "-q", "-b", "feature")
		catError(t, check(rig, "main"), "failed_precondition", "not on the default branch")
	})
	t.Run("detached head", func(t *testing.T) {
		rig := newCatRig(t)
		rig.git(rig.repo, "checkout", "-q", "--detach")
		catError(t, check(rig, "main"), "failed_precondition", "detached head")
	})
	t.Run("behind", func(t *testing.T) {
		rig := newCatRig(t)
		rig.commit(rig.other, "theirs.txt", "x")
		rig.git(rig.other, "push", "-q")
		head := rig.git(rig.repo, "rev-parse", "HEAD")
		catError(t, check(rig, "main"), "failed_precondition", "behind its remote")
		if rig.git(rig.repo, "rev-parse", "HEAD") != head {
			t.Error("the check moved the branch")
		}
	})
	t.Run("diverged", func(t *testing.T) {
		rig := newCatRig(t)
		rig.commit(rig.other, "theirs.txt", "x")
		rig.git(rig.other, "push", "-q")
		rig.commit(rig.repo, "local.txt", "x")
		catError(t, check(rig, "main"), "failed_precondition", "behind its remote")
	})
	t.Run("fetch fails", func(t *testing.T) {
		rig := newCatRig(t)
		rig.git(rig.repo, "remote", "set-url", "origin", filepath.Join(rig.bare, "gone"))
		catError(t, check(rig, "main"), "failed_precondition", "could not be fetched")
	})
	t.Run("a session's worktree", func(t *testing.T) {
		rig := newCatRig(t)
		rig.session()
		catError(t, check(rig, catSession), "failed_precondition", "only from the main checkout")
	})
	t.Run("the member's sign-in and no other", func(t *testing.T) {
		rig := newCatRig(t)
		failure := errors.New("cat: no sign-in")
		rig.envErr[catMember] = failure
		if err := check(rig, "main"); !errors.Is(err, failure) {
			t.Errorf("got %v, want the sign-in failure", err)
		}
		if !slices.Equal(rig.asked, []string{catMember}) {
			t.Errorf("sign-ins asked for: %v", rig.asked)
		}
	})
}

func TestF23_checkUnchanged(t *testing.T) {
	ctx := context.Background()
	const actionID = "deploy-staging"
	setup := func(t *testing.T) (*catRig, Description) {
		rig := newCatRig(t)
		shown, err := rig.s.Describe(ctx, catProject, actionID, "main")
		if err != nil {
			t.Fatal(err)
		}
		want := Description{Command: "./deploy staging", Environment: "staging", Branch: "main", Commit: rig.git(rig.repo, "rev-parse", "HEAD")}
		if shown != want {
			t.Fatalf("Describe = %+v, want %+v", shown, want)
		}
		return rig, shown
	}
	refused := func(t *testing.T, rig *catRig, shown Description, what string) {
		t.Helper()
		err := rig.s.CheckUnchanged(ctx, catProject, actionID, "main", shown)
		catError(t, err, "failed_precondition", "The "+what+" changed")
		catError(t, err, "failed_precondition", "confirm again")
	}
	t.Run("nothing changed", func(t *testing.T) {
		rig, shown := setup(t)
		if err := rig.s.CheckUnchanged(ctx, catProject, actionID, "main", shown); err != nil {
			t.Errorf("refused: %v", err)
		}
	})
	t.Run("command", func(t *testing.T) {
		rig, shown := setup(t)
		rig.write(rig.repo, brand.ProjectFile, strings.Replace(catFile, "./deploy staging", "./other", 1))
		refused(t, rig, shown, "command")
	})
	t.Run("environment", func(t *testing.T) {
		rig, shown := setup(t)
		rig.write(rig.repo, brand.ProjectFile, strings.Replace(catFile, `"environment": "staging"`, `"environment": "shared"`, 1))
		refused(t, rig, shown, "environment")
	})
	t.Run("branch", func(t *testing.T) {
		rig, shown := setup(t)
		rig.git(rig.repo, "checkout", "-q", "-b", "feature")
		refused(t, rig, shown, "branch")
	})
	t.Run("commit", func(t *testing.T) {
		rig, shown := setup(t)
		rig.commit(rig.repo, "local.txt", "x")
		refused(t, rig, shown, "commit")
	})
}

func TestF23_describeADetachedHead(t *testing.T) {
	rig := newCatRig(t)
	rig.git(rig.repo, "checkout", "-q", "--detach")
	d, err := rig.s.Describe(context.Background(), catProject, "dev", "main")
	if err != nil {
		t.Fatal(err)
	}
	if d.Branch != "" || d.Commit != rig.git(rig.repo, "rev-parse", "HEAD") || d.Environment != "" {
		t.Errorf("Describe = %+v", d)
	}
}
