package action

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	s9Project = "01J0000000000000000000000E"
	s9Session = "550e8400-e29b-41d4-a716-446655440000"
)

const s9File = `{
  "schema": 1,
  "environments": {"production": {"protected": true}},
  "actions": [
    {"id": "test", "label": "Test", "kind": "task", "command": "make test"},
    {"id": "deploy-prod", "label": "Deploy to production", "kind": "task", "command": "make deploy", "environment": "production", "require_clean_main": true},
    {"id": "dev", "label": "Dev server", "kind": "service", "command": "make dev", "port": 3000}
  ]
}
`

// s9Checker accepts every proof unless refuse is set, and counts the calls.
type s9Checker struct {
	mu     sync.Mutex
	refuse bool
	calls  int
}

func (c *s9Checker) CheckProof(context.Context, *rpc.Request) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if c.refuse {
		return errors.New("refused")
	}
	return nil
}

type s9Rig struct {
	*s6Rig
	router  *rpc.Router
	checker *s9Checker

	mu     sync.Mutex
	grants []string // "<kind> <ref>"
}

func newS9Rig(t *testing.T) *s9Rig {
	t.Helper()
	r := &s9Rig{s6Rig: newS6Rig(t, nil), checker: &s9Checker{}}
	if err := os.WriteFile(filepath.Join(r.main, brand.ProjectFile), []byte(s9File), 0o600); err != nil {
		t.Fatal(err)
	}
	r.git("branch", "-M", "main")
	r.git("add", "-A")
	r.git("commit", "-q", "-m", "project file")
	// Params are checked against the schema, so the ids must have their real form.
	r.exec(`DELETE FROM sessions`)
	r.exec(`DELETE FROM projects`)
	r.exec(`INSERT INTO projects(id, slug, name, path, default_branch, created_at) VALUES (?,'demo','Demo',?,'main',1)`,
		s9Project, r.main)
	r.exec(`INSERT INTO sessions(id, project_id, member_id, agent, name, state, workdir, isolated, created_at, updated_at)
		VALUES (?,?,?,'stub','s','ended',?,1,1,1)`, s9Session, s9Project, s6Alice, r.worktree)

	r.svc.cfg.Proofs = func() rpc.ProofChecker { return r.checker }
	r.svc.cfg.Grant = func(_ context.Context, kind, ref string) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.grants = append(r.grants, kind+" "+ref)
		return nil
	}
	return r
}

func (r *s9Rig) git(args ...string) {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid",
		"-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = r.main
	if err := cmd.Run(); err != nil {
		r.t.Fatalf("git %s: %v", args[0], err)
	}
}

// serve builds the router on first use, so that a test can change the service before.
func (r *s9Rig) serve() *rpc.Router {
	if r.router == nil {
		r.router = rpc.NewRouter(slog.New(slog.DiscardHandler))
		r.router.SetResolver("project_id", func(_ context.Context, id string) (rpc.Target, error) {
			return rpc.Target{ProjectID: id}, nil
		})
		r.router.SetResolver("session_id", func(ctx context.Context, id string) (rpc.Target, error) {
			var project string
			err := r.db.QueryRowContext(ctx, `SELECT project_id FROM sessions WHERE id = ?`, id).Scan(&project)
			return rpc.Target{ProjectID: project, SessionID: id}, err
		})
		r.svc.Register(r.router)
	}
	return r.router
}

type s9Answer struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
		Data    struct {
			Code         string `json:"code"`
			RequiredRole string `json:"required_role"`
		} `json:"data"`
	} `json:"error"`
}

func (a s9Answer) code() string {
	if a.Error == nil {
		return ""
	}
	return a.Error.Data.Code
}

// call sends one request as by, with a proof member when proof is set.
func (r *s9Rig) call(by s6Caller, method string, params map[string]any, proof bool) s9Answer {
	r.t.Helper()
	msg := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params}
	if proof {
		msg["proof"] = map[string]string{
			"nonce": base64.StdEncoding.EncodeToString(make([]byte, 32)),
			"sig":   base64.StdEncoding.EncodeToString(make([]byte, 70)),
		}
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		r.t.Fatal(err)
	}
	var a s9Answer
	if err := json.Unmarshal(r.serve().Serve(context.Background(), by, raw), &a); err != nil {
		r.t.Fatal(err)
	}
	return a
}

func s9Run(actionID string) map[string]any {
	return map[string]any{"project_id": s9Project, "action_id": actionID, "root": "main"}
}

// shown is what action.list shows for a confirmation of the action.
func (r *s9Rig) shown(actionID string) map[string]any {
	r.t.Helper()
	a := r.call(s6Boss, "action.list", map[string]any{"project_id": s9Project, "root": "main"}, false)
	var res struct {
		Branch  *string `json:"branch"`
		Commit  *string `json:"commit_sha"`
		Actions []struct {
			ID          string  `json:"id"`
			Command     string  `json:"command"`
			Environment *string `json:"environment"`
		} `json:"actions"`
	}
	if err := json.Unmarshal(a.Result, &res); err != nil {
		r.t.Fatalf("action.list: %q %v", a.code(), err)
	}
	for _, x := range res.Actions {
		if x.ID == actionID {
			return map[string]any{"command": x.Command, "environment": x.Environment, "branch": res.Branch, "commit_sha": res.Commit}
		}
	}
	r.t.Fatalf("action.list has no %s", actionID)
	return nil
}

// audits returns the details of the action.run entries, oldest first.
func (r *s9Rig) audits() []map[string]string {
	r.t.Helper()
	rows, err := r.db.Query(`SELECT detail FROM audit_log WHERE action = 'action.run' ORDER BY id`)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	var out []map[string]string
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			r.t.Fatal(err)
		}
		var d map[string]string
		if err := json.Unmarshal([]byte(text), &d); err != nil {
			r.t.Fatal(err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		r.t.Fatal(err)
	}
	return out
}

func (r *s9Rig) runs() (n int) {
	r.t.Helper()
	if err := r.db.QueryRow(`SELECT count(*) FROM action_runs`).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

func TestF23_3_AProtectedRunStartsOnlyWithAProofAndRunsWhatWasShown(t *testing.T) {
	r := newS9Rig(t)
	shown := r.shown("deploy-prod")
	params := s9Run("deploy-prod")
	params["confirm"] = shown

	refused := func(name string, proof bool, p map[string]any, want string) {
		t.Helper()
		if got := r.call(s6Boss, "action.run", p, proof).code(); got != want {
			t.Errorf("%s: code %q, want %q", name, got, want)
		}
		if r.runs() != 0 || r.fake.Count() != 0 {
			t.Fatalf("%s: something was started", name)
		}
	}
	refused("no proof", false, params, "proof_required")
	r.checker.refuse = true
	refused("bad proof", true, params, "proof_required")
	r.checker.refuse = false
	refused("no confirm", true, s9Run("deploy-prod"), "invalid_argument")
	for key, value := range map[string]any{
		"command": "make other", "environment": "staging", "branch": "other", "commit_sha": strings.Repeat("0", 40),
	} {
		changed := s9Run("deploy-prod")
		c := map[string]any{"command": shown["command"], "environment": shown["environment"], "branch": shown["branch"], "commit_sha": shown["commit_sha"]}
		c[key] = value
		changed["confirm"] = c
		refused("changed "+key, true, changed, "failed_precondition")
	}
	before := len(r.audits())
	if before != 7 {
		t.Errorf("%d audit entries for 7 refusals", before)
	}

	a := r.call(s6Boss, "action.run", params, true)
	var res struct {
		RunID string `json:"run_id"`
	}
	if err := json.Unmarshal(a.Result, &res); err != nil {
		t.Fatalf("action.run: %q %v", a.code(), err)
	}
	commit := *shown["commit_sha"].(*string)
	var stored string
	if err := r.db.QueryRow(`SELECT commit_sha FROM action_runs WHERE id = ?`, res.RunID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != commit {
		t.Errorf("stored commit %q, shown %q", stored, commit)
	}
	if argv := r.fake.Spec(0).Argv; !strings.Contains(strings.Join(argv, " "), shown["command"].(string)) {
		t.Errorf("argv %q does not hold the shown command", argv)
	}
	entries := r.audits()
	if len(entries) != before+1 || entries[before]["commit"] != commit || entries[before]["environment"] != "production" ||
		entries[before]["refused"] != "" {
		t.Errorf("audit entries = %v", entries)
	}
	if want := []string{"log " + res.RunID}; !slices.Equal(r.grants, want) {
		t.Errorf("grants = %v, want %v", r.grants, want)
	}
}

func TestF23_4_AMemberOnAProtectedActionIsDeniedAndAudited(t *testing.T) {
	r := newS9Rig(t)
	params := s9Run("deploy-prod")
	params["confirm"] = r.shown("deploy-prod")
	a := r.call(s6Starter, "action.run", params, true)
	if a.code() != "permission_denied" || a.Error.Data.RequiredRole != "admin" {
		t.Fatalf("code %q", a.code())
	}
	if r.checker.calls != 0 || r.runs() != 0 || r.fake.Count() != 0 {
		t.Errorf("%d proof checks, %d runs", r.checker.calls, r.runs())
	}
	var member, device, target string
	if err := r.db.QueryRow(`SELECT member_id, device_id, target FROM audit_log WHERE action = 'action.run'`).
		Scan(&member, &device, &target); err != nil {
		t.Fatal(err)
	}
	d := r.audits()
	if member != s6Alice || device != "device-of-"+s6Alice || target != "deploy-prod" ||
		len(d) != 1 || d[0]["refused"] != "permission_denied" || d[0]["method"] != "action.run" {
		t.Errorf("audit entry = %s %s %s %v", member, device, target, d)
	}
}

func TestF23_AnUnprotectedActionNeedsNoProof(t *testing.T) {
	r := newS9Rig(t)
	if a := r.call(s6Starter, "action.run", s9Run("test"), false); a.code() != "" {
		t.Fatalf("code %q", a.code())
	}
	if r.checker.calls != 0 {
		t.Errorf("%d proof checks, want none", r.checker.calls)
	}
}

func TestF23_AServiceIsNotRunAsATask(t *testing.T) {
	r := newS9Rig(t)
	if got := r.call(s6Boss, "action.run", s9Run("dev"), false).code(); got != "invalid_argument" {
		t.Errorf("code %q, want invalid_argument", got)
	}
	if r.runs() != 0 {
		t.Error("a run was recorded")
	}
}

func TestF23_5_AProtectedRunNeedsACleanMainCheckout(t *testing.T) {
	r := newS9Rig(t)
	params := s9Run("deploy-prod")
	params["confirm"] = r.shown("deploy-prod")
	if err := os.WriteFile(filepath.Join(r.main, "new.txt"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := r.call(s6Boss, "action.run", params, true)
	if a.code() != "failed_precondition" || !strings.Contains(a.Error.Message, "uncommitted") {
		t.Fatalf("code %q", a.code())
	}
	if d := r.audits(); len(d) != 1 || d[0]["refused"] != "failed_precondition" {
		t.Errorf("audit entries = %v", d)
	}
}

func TestF23_ActionListNamesTheBranchAndCommitOnlyForARoot(t *testing.T) {
	r := newS9Rig(t)
	list := func(params map[string]any) map[string]json.RawMessage {
		t.Helper()
		a := r.call(s6Starter, "action.list", params, false)
		var res map[string]json.RawMessage
		if err := json.Unmarshal(a.Result, &res); err != nil {
			t.Fatalf("action.list: %q %v", a.code(), err)
		}
		return res
	}

	bare := list(map[string]any{"project_id": s9Project})
	if _, ok := bare["actions"]; !ok || len(bare) != 1 {
		t.Errorf("without a root the answer has %d members, want actions alone", len(bare))
	}

	withRoot := list(map[string]any{"project_id": s9Project, "root": "main"})
	if string(withRoot["branch"]) != `"main"` || len(withRoot["commit_sha"]) != 42 || len(withRoot) != 3 {
		t.Errorf("branch %s, commit %s", withRoot["branch"], withRoot["commit_sha"])
	}

	// A detached head has no branch, which is null and not left out.
	r.git("checkout", "-q", "--detach")
	detached := list(map[string]any{"project_id": s9Project, "root": "main"})
	if got, ok := detached["branch"]; !ok || string(got) != "null" {
		t.Errorf("detached head: branch %s, present %v; want null", got, ok)
	}
}

// The catalogue's rig has a real remote, which the clean main check fetches from.
func TestF23_5_AProtectedRunBehindTheRemoteIsRefused(t *testing.T) {
	rig := newCatRig(t)
	rig.commit(rig.other, "new.txt", "x\n")
	rig.git(rig.other, "push", "-q")
	rig.s.cfg.Audit = audit.New(rig.s.cfg.DB, clock.Real{})
	rig.s.cfg.Proofs = func() rpc.ProofChecker { return &s9Checker{} }
	req := &rpc.Request{
		ID: 1, Method: "action.run", Proof: json.RawMessage(`{}`), Principal: s6Caller{catMember, rpc.RoleOwner},
	}
	_, err := rig.s.Check(context.Background(), req, RunRequest{
		ProjectID: catProject, ActionID: "deploy-prod", Root: "main", Kind: "task",
	})
	var e *rpc.Error
	if !errors.As(err, &e) || e.DataCode != "failed_precondition" || !strings.Contains(e.Message, "behind") {
		t.Fatalf("error = %v, want failed_precondition that says behind", err)
	}
	var n int
	if err := rig.s.cfg.DB.QueryRow(`SELECT count(*) FROM audit_log WHERE action = 'action.run'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("%d audit entries, want 1", n)
	}
}

// SPEC 4.6: everyone may see actions and runs. Members run and cancel their own, protected
// ones need an admin. Viewers run nothing.
func TestF23_TheRoleTableOfTheActionMethods(t *testing.T) {
	roles := []rpc.Role{rpc.RoleViewer, rpc.RoleMember, rpc.RoleAdmin, rpc.RoleOwner}
	for _, role := range roles {
		t.Run(role.String(), func(t *testing.T) {
			r := newS9Rig(t)
			by := s6Caller{s6Alice, role}
			runner := role >= rpc.RoleMember
			check := func(name string, a s9Answer, allowed bool) {
				t.Helper()
				want := ""
				if !allowed {
					want = "permission_denied"
				}
				if a.code() != want {
					t.Errorf("%s: code %q, want %q", name, a.code(), want)
				}
			}
			check("action.list", r.call(by, "action.list", map[string]any{"project_id": s9Project, "root": "main"}, false), true)
			check("action.runs", r.call(by, "action.runs", map[string]any{"project_id": s9Project, "action_id": nil}, false), true)
			check("action.run", r.call(by, "action.run", s9Run("test"), false), runner)
			protected := s9Run("deploy-prod")
			protected["confirm"] = r.shown("deploy-prod")
			check("protected action.run", r.call(by, "action.run", protected, true), role >= rpc.RoleAdmin)

			// A run of another member: only admins may cancel it.
			other, _ := r.startOf(s6Other)
			check("action.cancel of another", r.call(by, "action.cancel", map[string]any{"run_id": other}, false), role >= rpc.RoleAdmin)
			own, _ := r.startOf(s6Starter)
			check("action.cancel of one's own", r.call(by, "action.cancel", map[string]any{"run_id": own}, false), runner)
		})
	}
}

// startOf starts a run of the unprotected task as by, without the handlers.
func (r *s9Rig) startOf(by s6Caller) (runID string, terminalID string) {
	r.t.Helper()
	a, err := r.svc.Resolve(context.Background(), s9Project, "test")
	if err != nil {
		r.t.Fatal(err)
	}
	run, err := r.svc.Start(context.Background(), by, a, s9Project, "main")
	if err != nil {
		r.t.Fatal(err)
	}
	return run.ID, run.TerminalID
}

func TestF23_RunsAreListedAndTheirLogsGrantedOnceEach(t *testing.T) {
	r := newS9Rig(t)
	first, _ := r.startOf(s6Starter)
	second, _ := r.startOf(s6Other)
	a := r.call(s6Caller{s6Alice, rpc.RoleViewer}, "action.runs", map[string]any{"project_id": s9Project, "action_id": "test"}, false)
	var res struct {
		Runs []map[string]any `json:"runs"`
	}
	if err := json.Unmarshal(a.Result, &res); err != nil {
		t.Fatalf("action.runs: %q %v", a.code(), err)
	}
	if len(res.Runs) != 2 {
		t.Fatalf("%d runs, want 2", len(res.Runs))
	}
	for _, run := range res.Runs {
		if run["root"] != "main" || run["state"] != "running" || run["environment"] != nil || run["exit_code"] != nil ||
			run["finished_at"] != nil || len(run) != 12 {
			t.Errorf("run = %v", run)
		}
	}
	got := slices.Clone(r.grants)
	slices.Sort(got)
	want := []string{"log " + first, "log " + second}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("grants = %v, want %v", got, want)
	}
}

func TestF23_TheActionMethodsAreUnavailableWithTheSwitchOff(t *testing.T) {
	r := newS9Rig(t)
	r.svc.cfg.Features = feature.New(nil, nil)
	runID := "01J0000000000000000000000R"
	r.exec(`INSERT INTO action_runs(id, project_id, action_id, member_id, workdir, state, started_at)
		VALUES (?,?,'test',?,?,'running',1)`, runID, s9Project, s6Alice, r.main)
	for method, params := range map[string]map[string]any{
		"action.list":   {"project_id": s9Project, "root": "main"},
		"action.run":    s9Run("test"),
		"action.runs":   {"project_id": s9Project, "action_id": nil},
		"action.cancel": {"run_id": runID},
	} {
		if got := r.call(s6Boss, method, params, false).code(); got != "unavailable" {
			t.Errorf("%s: code %q, want unavailable", method, got)
		}
	}
	if r.fake.Count() != 0 || len(r.grants) != 0 {
		t.Error("something happened with the switch off")
	}
}
