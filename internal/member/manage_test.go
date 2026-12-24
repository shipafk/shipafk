package member

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/ctl"
	"github.com/shipafk/shipafk/internal/rpc"
)

func m29Project(r *rig, slug string) string {
	r.t.Helper()
	pid := r.ids.ULID()
	if _, err := r.db.Exec(`INSERT INTO projects (id, slug, name, path, default_branch, created_at) VALUES (?, ?, ?, ?, 'main', ?)`,
		pid, slug, slug, "/srv/"+slug, r.clk.Now().UnixMilli()); err != nil {
		r.t.Fatalf("insert project: %v", err)
	}
	return pid
}

func m29Update(r *rig, by string, role rpc.Role, d dev, params map[string]any) error {
	r.t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		r.t.Fatalf("params: %v", err)
	}
	_, err = r.svc.MemberUpdate(context.Background(), &rpc.Request{Principal: liveCaller{db: r.db, member: by, deviceID: d.id, role: role}, Params: raw})
	return err
}

func m29Transfer(svc *Service, who, confirm string) error {
	raw, err := json.Marshal(TransferParams{Member: who, Confirm: confirm})
	if err != nil {
		return err
	}
	_, err = svc.CtlOwnerTransfer(context.Background(), raw)
	return err
}

func m29Code(err error) string {
	if e, ok := errors.AsType[*rpc.Error](err); ok {
		return e.DataCode
	}
	if e, ok := errors.AsType[*ctl.Error](err); ok {
		return e.Code
	}
	return ""
}

func m29Role(r *rig, member string) string {
	r.t.Helper()
	var role string
	if err := r.db.QueryRow(`SELECT role FROM members WHERE id = ?`, member).Scan(&role); err != nil {
		r.t.Fatalf("read role: %v", err)
	}
	return role
}

func m29Entries(r *rig, action string) int {
	r.t.Helper()
	var n int
	if err := r.db.QueryRow(`SELECT count(*) FROM audit_log WHERE action = ?`, action).Scan(&n); err != nil {
		r.t.Fatalf("count audit entries: %v", err)
	}
	return n
}

func m29Projects(r *rig, member string) []string {
	r.t.Helper()
	got, err := r.svc.Projects(context.Background(), member)
	if err != nil {
		r.t.Fatalf("Projects: %v", err)
	}
	return got
}

func m29Remove(r *rig, by string, role rpc.Role, d dev, member string) error {
	r.t.Helper()
	raw, err := json.Marshal(map[string]string{"member_id": member})
	if err != nil {
		r.t.Fatalf("params: %v", err)
	}
	_, err = r.svc.MemberRemove(context.Background(), &rpc.Request{Principal: liveCaller{db: r.db, member: by, deviceID: d.id, role: role}, Params: raw})
	return err
}

func m29Exec(r *rig, query string, args ...any) {
	r.t.Helper()
	if _, err := r.db.Exec(query, args...); err != nil {
		r.t.Fatalf("%s: %v", query, err)
	}
}

func m29Count(r *rig, query string, args ...any) int {
	r.t.Helper()
	var n int
	if err := r.db.QueryRow(query, args...).Scan(&n); err != nil {
		r.t.Fatalf("%s: %v", query, err)
	}
	return n
}

func m29Git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid",
		"-c", "commit.gpgsign=false"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// m29Work is what one member has on the server before a removal.
type m29Work struct {
	member         string
	repo, worktree string
	folder         string
}

const m29Branch = "session/removed-1234"

// m29Seed gives the member a session on its own branch and worktree, a service, a shell and
// an action terminal, a vault value and a folder. r.svc gets a data folder.
func m29Seed(r *rig, member string) m29Work {
	r.t.Helper()
	data := r.t.TempDir()
	r.svc.dataDir = data
	w := m29Work{member: member, repo: r.t.TempDir(), worktree: filepath.Join(data, "worktrees", "one"),
		folder: filepath.Join(data, "members", member)}
	m29Git(r.t, w.repo, "init", "-q")
	m29Git(r.t, w.repo, "commit", "-q", "--allow-empty", "-m", "first")
	m29Git(r.t, w.repo, "worktree", "add", "-q", "-b", m29Branch, w.worktree)
	if err := os.MkdirAll(filepath.Join(w.folder, "conf"), 0o700); err != nil {
		r.t.Fatalf("member folder: %v", err)
	}
	now := r.clk.Now().UnixMilli()
	project := m29Project(r, "work")
	m29Exec(r, `INSERT INTO project_access (project_id, member_id) VALUES (?, ?)`, project, member)
	term := map[string]string{}
	for _, kind := range []string{"shell", "action", "service"} {
		term[kind] = r.ids.ULID()
		m29Exec(r, `INSERT INTO terminals (id, member_id, project_id, kind, title, cwd, cols, rows, state, created_at)
			VALUES (?, ?, ?, ?, 't', ?, 80, 24, 'running', ?)`, term[kind], member, project, kind, w.worktree, now)
	}
	m29Exec(r, `INSERT INTO sessions (id, project_id, member_id, agent, name, state, workdir, isolated, branch, created_at, updated_at)
		VALUES (?, ?, ?, 'agent', 'one', 'working', ?, 1, ?, ?, ?)`, r.ids.ULID(), project, member, w.worktree, m29Branch, now, now)
	m29Exec(r, `INSERT INTO services (id, project_id, action_id, workdir, state, terminal_id) VALUES (?, ?, 'dev', ?, 'running', ?)`,
		r.ids.ULID(), project, w.worktree, term["service"])
	m29Exec(r, `INSERT INTO secrets (id, scope, scope_id, key, nonce, ciphertext, created_at, updated_at)
		VALUES (?, 'member', ?, 'k', x'00', x'00', ?, ?)`, r.ids.ULID(), member, now, now)
	return w
}

// m29End is an OnRemoved function that ends everything m29Seed started, as the daemon's does.
func m29End(r *rig) func(context.Context, string) {
	return func(_ context.Context, member string) {
		m29Exec(r, `UPDATE sessions SET state = 'ended' WHERE member_id = ?`, member)
		m29Exec(r, `UPDATE services SET state = 'stopped' WHERE terminal_id IN (SELECT id FROM terminals WHERE member_id = ?)`, member)
		m29Exec(r, `UPDATE terminals SET state = 'exited' WHERE member_id = ?`, member)
	}
}

// m29Gone checks that nothing of a finished removal is left and that the work is still there.
func m29Gone(r *rig, w m29Work) {
	r.t.Helper()
	for what, query := range map[string]string{
		"active devices":    `SELECT count(*) FROM devices WHERE member_id = ? AND revoked_at IS NULL`,
		"live sessions":     `SELECT count(*) FROM sessions WHERE member_id = ? AND state NOT IN ('ended', 'failed')`,
		"running services":  `SELECT count(*) FROM services s JOIN terminals t ON t.id = s.terminal_id WHERE t.member_id = ? AND s.state = 'running'`,
		"running terminals": `SELECT count(*) FROM terminals WHERE member_id = ? AND state = 'running'`,
		"vault rows":        `SELECT count(*) FROM secrets WHERE scope = 'member' AND scope_id = ?`,
		"project access":    `SELECT count(*) FROM project_access WHERE member_id = ?`,
	} {
		if n := m29Count(r, query, w.member); n != 0 {
			r.t.Errorf("%d %s left", n, what)
		}
	}
	if n := m29Count(r, `SELECT count(*) FROM meta WHERE key = ?`, removalKey+w.member); n != 0 {
		r.t.Error("the removal is still pending")
	}
	if _, err := os.Stat(w.folder); !errors.Is(err, fs.ErrNotExist) {
		r.t.Errorf("the member folder is still there: %v", err)
	}
	if _, err := os.Stat(w.worktree); err != nil {
		r.t.Errorf("the worktree is gone: %v", err)
	}
	m29Git(r.t, w.repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+m29Branch)
}

func m29Pending(r *rig, member string) bool {
	r.t.Helper()
	return m29Count(r, `SELECT count(*) FROM meta WHERE key = ?`, removalKey+member) == 1
}

func TestF27_removalLeavesNothingBehindAndKeepsTheBranch(t *testing.T) {
	r := newRig(t)
	admin, target := r.member("admin", "Ada"), r.member("member", "Max")
	ad, td := r.device(admin, ""), r.device(target, "reg-1")
	w := m29Seed(r, target)
	var order []string
	r.svc.OnRemoved(func(_ context.Context, member string) { order = append(order, "first "+member) })
	r.svc.OnRemoved(m29End(r))
	r.svc.OnRemoved(func(context.Context, string) { order = append(order, "last") })
	sc := r.dial(td)
	r.online(1, "the member's device")
	got := drain(sc, wait)

	if err := m29Remove(r, admin, rpc.RoleAdmin, ad, target); err != nil {
		t.Fatalf("MemberRemove: %v", err)
	}
	seen := recv(t, got, "the member's connection to close")
	if seen.stillOpen {
		t.Error("the connection stayed open after the removal")
	}
	if !slices.ContainsFunc(seen.msgs, func(m msg) bool { return m.Method == "device.revoked" }) {
		t.Error("the device was not told that it was revoked")
	}
	r.online(0, "after the removal")
	m29Gone(r, w)
	if want := []string{"first " + target, "last"}; !slices.Equal(order, want) {
		t.Errorf("OnRemoved functions ran as %v, want %v", order, want)
	}
	if !slices.Equal(r.push.deleted(), []string{"reg-1"}) {
		t.Errorf("deleted push registrations %v, want reg-1", r.push.deleted())
	}
	if n := m29Entries(r, "member.remove"); n != 1 {
		t.Errorf("%d member.remove entries, want 1", n)
	}
	if err := m29Remove(r, admin, rpc.RoleAdmin, ad, target); m29Code(err) != "not_found" {
		t.Errorf("a second removal: %v, want not_found", err)
	}
}

func TestF27_4_refusedRemovalChangesNothing(t *testing.T) {
	r := newRig(t)
	owner, admin, target := r.member("owner", "Olive"), r.member("admin", "Ada"), r.member("member", "Max")
	od, ad, td := r.device(owner, ""), r.device(admin, ""), r.device(target, "")
	r.svc.OnRemoved(func(context.Context, string) { t.Error("a refused removal ran the OnRemoved functions") })
	for what, tc := range map[string]struct {
		by     string
		role   rpc.Role
		device dev
		who    string
		code   string
	}{
		"an admin removes the owner": {admin, rpc.RoleAdmin, ad, owner, "permission_denied"},
		"an admin removes themself":  {admin, rpc.RoleAdmin, ad, admin, "permission_denied"},
		"the owner removes themself": {owner, rpc.RoleOwner, od, owner, "permission_denied"},
		"a member removes another":   {target, rpc.RoleMember, td, admin, "permission_denied"},
		"an unknown member":          {admin, rpc.RoleAdmin, ad, r.ids.ULID(), "not_found"},
	} {
		if err := m29Remove(r, tc.by, tc.role, tc.device, tc.who); m29Code(err) != tc.code {
			t.Errorf("%s: %v, want %s", what, err, tc.code)
		}
	}
	// Without an audit recorder nothing is marked.
	r.svc = New(Config{DB: r.db, Clock: r.clk})
	if err := m29Remove(r, admin, rpc.RoleAdmin, ad, target); err == nil {
		t.Error("a removal without an audit entry succeeded")
	}
	if n := m29Count(r, `SELECT count(*) FROM members WHERE removed_at IS NOT NULL`); n != 0 {
		t.Errorf("%d members marked removed, want none", n)
	}
	if n := m29Count(r, `SELECT count(*) FROM devices WHERE revoked_at IS NOT NULL`); n != 0 {
		t.Errorf("%d devices revoked, want none", n)
	}
	if m29Pending(r, target) {
		t.Error("a removal is pending after refusals")
	}
}

func TestF27_crashAfterTheMarkIsFinishedAtTheNextStart(t *testing.T) {
	r := newRig(t)
	admin, target := r.member("admin", "Ada"), r.member("member", "Max")
	ad := r.device(admin, "")
	r.device(target, "reg-1")
	w := m29Seed(r, target)
	// The daemon dies right after the first step.
	if _, err := r.svc.markRemoved(context.Background(), liveCaller{db: r.db, member: admin, deviceID: ad.id, role: rpc.RoleAdmin}, target); err != nil {
		t.Fatalf("markRemoved: %v", err)
	}
	if !m29Pending(r, target) {
		t.Fatal("the removal is not recorded as pending")
	}

	r.svc = New(Config{DB: r.db, Clock: r.clk, DataDir: r.svc.dataDir,
		Push: func() (PushRegistrar, bool) { return r.push, true }})
	r.svc.OnRemoved(m29End(r))
	if err := r.svc.FinishRemovals(context.Background()); err != nil {
		t.Fatalf("FinishRemovals: %v", err)
	}
	m29Gone(r, w)
	if !slices.Equal(r.push.deleted(), []string{"reg-1"}) {
		t.Errorf("deleted push registrations %v, want reg-1", r.push.deleted())
	}
}

func TestF27_failedStepKeepsTheRemovalPending(t *testing.T) {
	r := newRig(t)
	admin, target := r.member("admin", "Ada"), r.member("member", "Max")
	ad := r.device(admin, "")
	w := m29Seed(r, target)
	runs := 0
	stuck := true
	r.svc.OnRemoved(func(ctx context.Context, member string) {
		runs++
		if !stuck {
			m29End(r)(ctx, member)
		}
	})
	if err := m29Remove(r, admin, rpc.RoleAdmin, ad, target); err != nil {
		t.Fatalf("a failure after the mark is not the caller's: %v", err)
	}
	if runs != 2 {
		t.Errorf("OnRemoved ran %d times with something left, want 2", runs)
	}
	if !m29Pending(r, target) {
		t.Fatal("the removal is not pending although a session still runs")
	}
	// The other steps went on.
	if n := m29Count(r, `SELECT count(*) FROM secrets WHERE scope_id = ?`, target); n != 0 {
		t.Errorf("%d vault rows left, want none", n)
	}
	if _, err := os.Stat(w.folder); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the member folder is still there: %v", err)
	}
	if err := r.svc.FinishRemovals(context.Background()); err == nil {
		t.Error("FinishRemovals succeeded although a session still runs")
	}

	stuck = false
	if err := r.svc.FinishRemovals(context.Background()); err != nil {
		t.Fatalf("FinishRemovals: %v", err)
	}
	m29Gone(r, w)
}

func TestF27_whatStartsDuringARemovalIsEndedByASecondRun(t *testing.T) {
	r := newRig(t)
	admin, target := r.member("admin", "Ada"), r.member("member", "Max")
	ad := r.device(admin, "")
	w := m29Seed(r, target)
	runs := 0
	r.svc.OnRemoved(func(ctx context.Context, member string) {
		runs++
		m29End(r)(ctx, member)
		if runs == 1 { // a request that was already in progress opens a shell
			m29Exec(r, `UPDATE terminals SET state = 'running' WHERE member_id = ? AND kind = 'shell'`, member)
		}
	})
	if err := m29Remove(r, admin, rpc.RoleAdmin, ad, target); err != nil {
		t.Fatalf("MemberRemove: %v", err)
	}
	if runs != 2 {
		t.Errorf("OnRemoved ran %d times, want 2", runs)
	}
	m29Gone(r, w)
}

func TestF27_removalNeverDeletesMoreThanTheMembersFolder(t *testing.T) {
	r := newRig(t)
	data := t.TempDir()
	other := filepath.Join(data, "members", r.ids.ULID())
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	r.svc.dataDir = data
	for _, id := range []string{"", ".", "..", "../..", "members"} {
		if err := r.svc.removeFolder(id); err == nil {
			t.Errorf("removeFolder(%q) succeeded", id)
		}
	}
	if err := r.svc.removeFolder(r.ids.ULID()); err != nil {
		t.Errorf("a folder that does not exist: %v", err)
	}
	r.svc.dataDir = ""
	if err := r.svc.removeFolder(r.ids.ULID()); err == nil {
		t.Error("removeFolder without a data folder succeeded")
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("another member's folder is gone: %v", err)
	}
}

func TestF27_4_adminMayNotChangeTheOwnerMakeOneOrRaiseThemselves(t *testing.T) {
	r := newRig(t)
	owner, admin, other := r.member("owner", "Olive"), r.member("admin", "Ada"), r.member("member", "Max")
	ad := r.device(admin, "")
	for what, params := range map[string]map[string]any{
		"demote the owner":          {"member_id": owner, "role": "viewer"},
		"give the owner projects":   {"member_id": owner, "project_ids": []string{}},
		"make another member owner": {"member_id": other, "role": "owner"},
		"raise themselves to owner": {"member_id": admin, "role": "owner"},
	} {
		if err := m29Update(r, admin, rpc.RoleAdmin, ad, params); m29Code(err) != "permission_denied" {
			t.Errorf("%s: %v, want permission_denied", what, err)
		}
	}
	for member, want := range map[string]string{owner: "owner", admin: "admin", other: "member"} {
		if got := m29Role(r, member); got != want {
			t.Errorf("role %q, want %q", got, want)
		}
	}
	if n := m29Entries(r, "member.update"); n != 0 {
		t.Errorf("%d member.update entries after refusals, want none", n)
	}
}

func TestF27_updateChangesRoleAndProjectsAndClosesConnections(t *testing.T) {
	r := newRig(t)
	admin, target := r.member("admin", "Ada"), r.member("member", "Max")
	ad, td := r.device(admin, ""), r.device(target, "")
	a, b := m29Project(r, "a"), m29Project(r, "b")
	sc := r.dial(td)
	r.online(1, "the member's device")
	got := drain(sc, wait)

	if err := m29Update(r, admin, rpc.RoleAdmin, ad, map[string]any{"member_id": target, "role": "viewer", "project_ids": []string{b, a, a}}); err != nil {
		t.Fatalf("MemberUpdate: %v", err)
	}
	if recv(t, got, "the member's connection to close").stillOpen {
		t.Error("the connection stayed open after the change")
	}
	want := []string{a, b}
	slices.Sort(want)
	if ids := m29Projects(r, target); !slices.Equal(ids, want) {
		t.Errorf("projects %v, want %v", ids, want)
	}
	if role := m29Role(r, target); role != "viewer" {
		t.Errorf("role %q, want viewer", role)
	}
	if n := m29Entries(r, "member.update"); n != 1 {
		t.Errorf("%d member.update entries, want 1", n)
	}

	if err := m29Update(r, admin, rpc.RoleAdmin, ad, map[string]any{"member_id": target, "role": "admin"}); err != nil {
		t.Fatalf("make admin: %v", err)
	}
	var rows int
	if err := r.db.QueryRow(`SELECT count(*) FROM project_access WHERE member_id = ?`, target).Scan(&rows); err != nil || rows != 0 {
		t.Errorf("%d project_access rows of an admin (%v), want none", rows, err)
	}
}

func TestF27_updateThatChangesNothingKeepsTheConnection(t *testing.T) {
	r := newRig(t)
	admin, target := r.member("admin", "Ada"), r.member("member", "Max")
	ad, td := r.device(admin, ""), r.device(target, "")
	sc := r.dial(td)
	r.online(1, "the member's device")
	if err := m29Update(r, admin, rpc.RoleAdmin, ad, map[string]any{"member_id": target, "role": "member"}); err != nil {
		t.Fatalf("MemberUpdate: %v", err)
	}
	if !recv(t, drain(sc, 200*time.Millisecond), "the drain").stillOpen {
		t.Error("an update without a change closed the connection")
	}
	if n := m29Entries(r, "member.update"); n != 0 {
		t.Errorf("%d member.update entries, want none", n)
	}
}

func TestF27_refusedUpdateStoresNothing(t *testing.T) {
	r := newRig(t)
	admin, target := r.member("admin", "Ada"), r.member("member", "Max")
	ad := r.device(admin, "")
	a := m29Project(r, "a")
	for what, tc := range map[string]struct {
		params map[string]any
		code   string
	}{
		"unknown project":    {map[string]any{"member_id": target, "role": "viewer", "project_ids": []string{r.ids.ULID()}}, "invalid_argument"},
		"admin with project": {map[string]any{"member_id": target, "role": "admin", "project_ids": []string{a}}, "invalid_argument"},
		"unknown member":     {map[string]any{"member_id": r.ids.ULID(), "role": "viewer"}, "not_found"},
	} {
		if err := m29Update(r, admin, rpc.RoleAdmin, ad, tc.params); m29Code(err) != tc.code {
			t.Errorf("%s: %v, want %s", what, err, tc.code)
		}
	}
	if role := m29Role(r, target); role != "member" {
		t.Errorf("role %q, want member", role)
	}

	// Without an audit recorder the change fails as a whole.
	r.svc = New(Config{DB: r.db, Clock: r.clk})
	if err := m29Update(r, admin, rpc.RoleAdmin, ad, map[string]any{"member_id": target, "role": "viewer"}); err == nil {
		t.Error("an update without an audit entry succeeded")
	}
	if role := m29Role(r, target); role != "member" {
		t.Errorf("role %q after a failed audit, want member", role)
	}
}

func TestF27_transferMovesOwnershipInOneStep(t *testing.T) {
	r := newRig(t)
	owner, next := r.member("owner", "Olive"), r.member("member", "Max")
	a := m29Project(r, "a")
	if _, err := r.db.Exec(`INSERT INTO project_access (project_id, member_id) VALUES (?, ?)`, a, next); err != nil {
		t.Fatalf("insert access: %v", err)
	}
	if err := m29Transfer(r.svc, "Max", "Max"); err != nil {
		t.Fatalf("transfer: %v", err)
	}
	if got := m29Role(r, owner); got != "admin" {
		t.Errorf("old owner is %q, want admin", got)
	}
	if got := m29Role(r, next); got != "owner" {
		t.Errorf("new owner is %q, want owner", got)
	}
	var rows int
	if err := r.db.QueryRow(`SELECT count(*) FROM project_access WHERE member_id = ?`, next).Scan(&rows); err != nil || rows != 0 {
		t.Errorf("%d project_access rows of the owner (%v), want none", rows, err)
	}
	if n := m29Entries(r, "owner.transfer"); n != 1 {
		t.Errorf("%d owner.transfer entries, want 1", n)
	}
}

func TestF27_refusedTransferKeepsTheOwner(t *testing.T) {
	r := newRig(t)
	owner, next := r.member("owner", "Olive"), r.member("member", "Max")
	twin := r.member("member", "Sam")
	r.member("viewer", "Sam")
	for what, tc := range map[string]struct{ who, confirm, code string }{
		"another name typed": {next, "Mex", "invalid_argument"},
		"the id typed again": {next, next, "invalid_argument"},
		"unknown member":     {"Nobody", "Nobody", "not_found"},
		"the owner":          {owner, "Olive", "failed_precondition"},
		"a name two share":   {"Sam", "Sam", "failed_precondition"},
	} {
		if err := m29Transfer(r.svc, tc.who, tc.confirm); m29Code(err) != tc.code {
			t.Errorf("%s: %v, want %s", what, err, tc.code)
		}
	}
	// Without an audit recorder neither role changes.
	if err := m29Transfer(New(Config{DB: r.db, Clock: r.clk}), next, "Max"); err == nil {
		t.Error("a transfer without an audit entry succeeded")
	}
	if m29Role(r, owner) != "owner" || m29Role(r, next) != "member" || m29Role(r, twin) != "member" {
		t.Error("a refused transfer changed a role")
	}
}

func TestF27_projectsOfAMember(t *testing.T) {
	r := newRig(t)
	admin, target := r.member("admin", "Ada"), r.member("viewer", "Vic")
	a, b, old := m29Project(r, "a"), m29Project(r, "b"), m29Project(r, "old")
	if _, err := r.db.Exec(`UPDATE projects SET archived_at = 1 WHERE id = ?`, old); err != nil {
		t.Fatalf("archive: %v", err)
	}
	for _, pid := range []string{a, old} {
		if _, err := r.db.Exec(`INSERT INTO project_access (project_id, member_id) VALUES (?, ?)`, pid, target); err != nil {
			t.Fatalf("insert access: %v", err)
		}
	}
	if got := m29Projects(r, target); !slices.Equal(got, []string{a}) {
		t.Errorf("viewer's projects %v, want only %s", got, a)
	}
	want := []string{a, b}
	slices.Sort(want)
	if got := m29Projects(r, admin); !slices.Equal(got, want) {
		t.Errorf("admin's projects %v, want %v", got, want)
	}
	if _, err := r.svc.Projects(context.Background(), r.ids.ULID()); m29Code(err) != "not_found" {
		t.Errorf("unknown member: %v, want not_found", err)
	}
}
