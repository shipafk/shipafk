package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/shipafk/shipafk/internal/action"
	"github.com/shipafk/shipafk/internal/audit"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/env"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	h9Project = "01J0000000000000000000000E"
	h9Session = "550e8400-e29b-41d4-a716-446655440000"
)

const h9File = `{
  "schema": 1,
  "environments": {"production": {"protected": true}},
  "actions": [
    {"id": "dev", "label": "Dev server", "kind": "service", "command": "serve", "port": 3000},
    {"id": "prod", "label": "Production", "kind": "service", "command": "serve prod", "environment": "production"},
    {"id": "build", "label": "Build", "kind": "task", "command": "make"}
  ]
}
`

type h9Caller struct{ role rpc.Role }

func (h9Caller) Pairing() bool                { return false }
func (c h9Caller) Role() rpc.Role             { return c.role }
func (h9Caller) Revoked() bool                { return false }
func (h9Caller) MemberID() string             { return testMember }
func (h9Caller) DeviceID() string             { return "device-1" }
func (h9Caller) HasProjectAccess(string) bool { return true }

type h9Checker struct{ calls int }

func (c *h9Checker) CheckProof(context.Context, *rpc.Request) error {
	c.calls++
	return nil
}

type h9Rig struct {
	*rig
	router  *rpc.Router
	checker *h9Checker
}

// newH9Rig is the rig of the supervisor with real ids, a project file, a real catalogue and
// a router in front of the handlers.
func newH9Rig(t *testing.T) *h9Rig {
	t.Helper()
	r := &h9Rig{rig: newRig(t), checker: &h9Checker{}}
	r.exec(`DELETE FROM sessions`)
	r.exec(`DELETE FROM projects`)
	r.exec(`INSERT INTO projects(id, slug, name, path, default_branch, created_at) VALUES (?, 'one', 'one', ?, 'main', 1)`,
		h9Project, r.main)
	r.exec(`INSERT INTO sessions(id, project_id, member_id, agent, name, state, workdir, isolated, created_at, updated_at)
		VALUES (?, ?, ?, 'agent', 'one', 'awaiting_input', ?, 1, 1, 1)`, h9Session, h9Project, testMember, r.worktree)
	r.writeFile(h9File)
	// A confirmation names the branch and the commit of the root.
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"commit", "-q", "-m", "first"}, {"branch", "-M", "main"}} {
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid",
			"-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = r.main
		if err := cmd.Run(); err != nil {
			t.Fatalf("git %s: %v", args[0], err)
		}
	}
	r.wire()
	return r
}

func (r *h9Rig) writeFile(content string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.main, brand.ProjectFile), []byte(content), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// wire gives the service of the rig the real action service and a router.
func (r *h9Rig) wire() {
	r.t.Helper()
	cfg := r.svc.sup.cfg
	actions, err := action.New(action.Config{
		DB: r.db, Clock: r.clk, IDs: r.ids, Features: cfg.Features, Terminals: r.terms, Env: &env.Service{}, Git: r.repos,
		Audit: audit.New(r.db, r.clk),
		Project: func(ctx context.Context, projectID string) (string, error) {
			var path string
			err := r.db.QueryRowContext(ctx, `SELECT path FROM projects WHERE id = ?`, projectID).Scan(&path)
			return path, err
		},
		Proofs: func() rpc.ProofChecker { return r.checker },
	})
	if err != nil {
		r.t.Fatalf("action.New: %v", err)
	}
	r.t.Cleanup(func() { _ = actions.Close() })
	r.svc.sup.cfg.Actions = actions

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

type h9Listed struct {
	ActionID   string  `json:"action_id"`
	Root       string  `json:"root"`
	State      string  `json:"state"`
	Port       *int    `json:"port"`
	TerminalID *string `json:"terminal_id"`
}

type h9Answer struct {
	Result struct {
		Service  h9Listed   `json:"service"`
		Services []h9Listed `json:"services"`
	} `json:"result"`
	Error *struct {
		Data struct {
			Code string `json:"code"`
		} `json:"data"`
	} `json:"error"`
}

func (a h9Answer) code() string {
	if a.Error == nil {
		return ""
	}
	return a.Error.Data.Code
}

func (r *h9Rig) call(role rpc.Role, method string, params map[string]any, proof bool) h9Answer {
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
	var a h9Answer
	if err := json.Unmarshal(r.router.Serve(context.Background(), h9Caller{role}, raw), &a); err != nil {
		r.t.Fatal(err)
	}
	return a
}

func h9Params(actionID, root string) map[string]any {
	return map[string]any{"project_id": h9Project, "action_id": actionID, "root": root}
}

// confirmed is h9Params of the protected service with the confirmation of what runs now.
func (r *h9Rig) confirmed(actionID string) map[string]any {
	r.t.Helper()
	d, err := r.svc.sup.cfg.Actions.Describe(context.Background(), h9Project, actionID, "main")
	if err != nil {
		r.t.Fatal(err)
	}
	p := h9Params(actionID, "main")
	p["confirm"] = map[string]any{"command": d.Command, "environment": d.Environment, "branch": d.Branch, "commit_sha": d.Commit}
	return p
}

func (r *h9Rig) entries() (n int) {
	r.t.Helper()
	if err := r.db.QueryRow(`SELECT count(*) FROM audit_log WHERE action = 'action.run'`).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

// unit is the supervised service of the action in dir.
func (r *h9Rig) unit(actionID, dir string) (watching bool, looks int, waiting bool, pid int) {
	table := r.svc.sup.table()
	table.mu.Lock()
	defer table.mu.Unlock()
	u := table.units[place{h9Project, actionID, dir}]
	if u == nil {
		return false, 0, false, 0
	}
	return u.watching, u.looks, u.waiting == stopGrace, u.pid
}

func TestF23_2_DevInAWorktreeIsListedWithItsPort(t *testing.T) {
	r := newH9Rig(t)
	if a := r.call(rpc.RoleMember, "service.start", h9Params("dev", h9Session), false); a.code() != "" ||
		a.Result.Service.State != "running" || a.Result.Service.Root != h9Session || a.Result.Service.TerminalID == nil {
		t.Fatalf("service.start: %q %+v", a.code(), a.Result.Service)
	}
	var pid int
	r.waitFor("the launch to be watched", func() bool {
		watching, _, _, p := r.unit("dev", r.worktree)
		pid = p
		return watching
	})
	r.ports.set(func() { r.ports.own[pid] = []int{3000} })
	r.clk.Advance(earlyLook)
	r.waitFor("the look", func() bool {
		_, looks, _, _ := r.unit("dev", r.worktree)
		return looks > 0
	})
	a := r.call(rpc.RoleViewer, "service.list", map[string]any{"project_id": h9Project}, false)
	if len(a.Result.Services) != 1 {
		t.Fatalf("service.list: %q %+v", a.code(), a.Result.Services)
	}
	if v := a.Result.Services[0]; v.ActionID != "dev" || v.Root != h9Session || v.State != "running" ||
		v.Port == nil || *v.Port != 3000 {
		t.Errorf("listed %+v", v)
	}
}

// SPEC 4.6: everyone may see services. Members start and stop them, protected ones need an
// admin.
func TestF23_TheRoleTableOfTheServiceMethods(t *testing.T) {
	for _, role := range []rpc.Role{rpc.RoleViewer, rpc.RoleMember, rpc.RoleAdmin, rpc.RoleOwner} {
		for _, actionID := range []string{"dev", "prod"} {
			t.Run(role.String()+" "+actionID, func(t *testing.T) {
				r := newH9Rig(t)
				protected := actionID == "prod"
				allowed := role >= rpc.RoleAdmin || (!protected && role == rpc.RoleMember)
				want := ""
				if !allowed {
					want = "permission_denied"
				}
				if got := r.call(role, "service.list", map[string]any{"project_id": h9Project}, false).code(); got != "" {
					t.Errorf("service.list: code %q", got)
				}
				// A crashed service: stopping it needs no process.
				r.exec(`INSERT INTO services(id, project_id, action_id, workdir, state, restarts) VALUES (?, ?, ?, ?, 'crashed', 5)`,
					"row-"+actionID, h9Project, actionID, r.main)
				if got := r.call(role, "service.stop", h9Params(actionID, "main"), false).code(); got != want {
					t.Errorf("service.stop: code %q, want %q", got, want)
				}
				params := h9Params(actionID, "main")
				if protected {
					params = r.confirmed(actionID)
				}
				if got := r.call(role, "service.start", params, protected).code(); got != want {
					t.Errorf("service.start: code %q, want %q", got, want)
				}
				// Restart where nothing runs, so that there is nothing to stop first. A
				// protected one is confirmed for the main checkout, so it is stopped there.
				if !protected {
					params["root"] = h9Session
				} else if allowed {
					r.exitAndStop(actionID)
				}
				if got := r.call(role, "service.restart", params, protected).code(); got != want {
					t.Errorf("service.restart: code %q, want %q", got, want)
				}
			})
		}
	}
}

// exitAndStop ends the process of the service in the main checkout and stops it during the
// wait before its restart.
func (r *h9Rig) exitAndStop(actionID string) {
	r.t.Helper()
	r.waitFor("the launch to be watched", func() bool {
		watching, _, _, _ := r.unit(actionID, r.main)
		return watching
	})
	r.spawner.Proc(r.spawner.Count() - 1).Exit(1)
	r.waitFor("the launch to be over", func() bool {
		watching, _, _, _ := r.unit(actionID, r.main)
		return !watching
	})
	if _, err := r.svc.Stop(context.Background(), h9Caller{rpc.RoleOwner}, h9Project, actionID, "main"); err != nil {
		r.t.Fatal(err)
	}
}

func TestF23_AProtectedServiceNeedsAProofAndIsAudited(t *testing.T) {
	r := newH9Rig(t)
	for _, method := range []string{"service.start", "service.restart"} {
		if got := r.call(rpc.RoleAdmin, method, r.confirmed("prod"), false).code(); got != "proof_required" {
			t.Errorf("%s without a proof: code %q", method, got)
		}
		if got := r.call(rpc.RoleMember, method, r.confirmed("prod"), true).code(); got != "permission_denied" {
			t.Errorf("%s by a member: code %q", method, got)
		}
		if got := r.call(rpc.RoleAdmin, method, h9Params("prod", "main"), true).code(); got != "invalid_argument" {
			t.Errorf("%s without a confirm: code %q", method, got)
		}
	}
	if r.spawner.Count() != 0 || r.entries() != 6 {
		t.Fatalf("%d processes and %d audit entries, want 0 and 6", r.spawner.Count(), r.entries())
	}
	if a := r.call(rpc.RoleAdmin, "service.start", r.confirmed("prod"), true); a.code() != "" {
		t.Fatalf("service.start: code %q", a.code())
	}
	var detail string
	if err := r.db.QueryRow(`SELECT detail FROM audit_log ORDER BY id DESC LIMIT 1`).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	var d map[string]string
	if err := json.Unmarshal([]byte(detail), &d); err != nil {
		t.Fatal(err)
	}
	if d["method"] != "service.start" || d["environment"] != "production" || d["commit"] == "" || d["refused"] != "" {
		t.Errorf("audit entry = %v", d)
	}

	// Stopping asks for no proof.
	calls := r.checker.calls
	proc := r.spawner.Proc(0)
	done := make(chan h9Answer, 1)
	go func() { done <- r.call(rpc.RoleAdmin, "service.stop", h9Params("prod", "main"), false) }()
	r.waitFor("the interrupt", func() bool {
		_, _, waiting, _ := r.unit("prod", r.main)
		return waiting && bytes.Contains(proc.Input(), []byte{3})
	})
	proc.Exit(0)
	if a := <-done; a.code() != "" || a.Result.Service.State != "stopped" {
		t.Errorf("service.stop: %q %+v", a.code(), a.Result.Service)
	}
	if r.checker.calls != calls {
		t.Error("service.stop checked a proof")
	}
}

func TestF23_ATaskIsNotStartedAsAService(t *testing.T) {
	r := newH9Rig(t)
	if got := r.call(rpc.RoleOwner, "service.start", h9Params("build", "main"), false).code(); got != "invalid_argument" {
		t.Errorf("code %q, want invalid_argument", got)
	}
	if r.spawner.Count() != 0 {
		t.Error("a process was started")
	}
}

func TestF23_AServiceWhoseActionIsGoneIsStoppedByAnAdminOnly(t *testing.T) {
	r := newH9Rig(t)
	r.exec(`INSERT INTO services(id, project_id, action_id, workdir, state) VALUES ('row-old', ?, 'old', ?, 'crashed')`,
		h9Project, r.main)
	if got := r.call(rpc.RoleMember, "service.stop", h9Params("old", "main"), false).code(); got != "permission_denied" {
		t.Errorf("member: code %q", got)
	}
	if a := r.call(rpc.RoleAdmin, "service.stop", h9Params("old", "main"), false); a.code() != "" || a.Result.Service.State != "stopped" {
		t.Errorf("admin: code %q %+v", a.code(), a.Result.Service)
	}
}

func TestF23_AServiceOfARemovedWorktreeIsNotListed(t *testing.T) {
	r := newH9Rig(t)
	for i, dir := range []string{r.main, r.worktree} {
		r.exec(`INSERT INTO services(id, project_id, action_id, workdir, state) VALUES (?, ?, 'dev', ?, 'stopped')`,
			[]string{"row-main", "row-tree"}[i], h9Project, dir)
	}
	r.exec(`UPDATE sessions SET workdir = '' WHERE id = ?`, h9Session)
	a := r.call(rpc.RoleViewer, "service.list", map[string]any{"project_id": h9Project}, false)
	var roots []string
	for _, v := range a.Result.Services {
		roots = append(roots, v.Root)
	}
	if !slices.Equal(roots, []string{"main"}) {
		t.Errorf("roots = %v, want main alone", roots)
	}
}

func TestF23_TheServiceMethodsAreUnavailableWithTheSwitchOff(t *testing.T) {
	r := newH9Rig(t)
	r.svc.sup.cfg.Features = feature.New(nil, nil)
	r.wire()
	for method, params := range map[string]map[string]any{
		"service.list":    {"project_id": h9Project},
		"service.start":   h9Params("dev", "main"),
		"service.stop":    h9Params("dev", "main"),
		"service.restart": h9Params("dev", "main"),
	} {
		if got := r.call(rpc.RoleOwner, method, params, false).code(); got != "unavailable" {
			t.Errorf("%s: code %q, want unavailable", method, got)
		}
	}
	if r.spawner.Count() != 0 {
		t.Error("a process was started with the switch off")
	}
	if err := r.svc.Resume(context.Background()); err != nil {
		t.Errorf("Resume with the switch off: %v", err)
	}
}
