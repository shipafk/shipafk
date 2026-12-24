package session

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/git"
	"github.com/shipafk/shipafk/internal/jsonschema"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/worktree"
	"github.com/shipafk/shipafk/protocol"
)

const (
	rpcAdmin    = "01J0000000000000000000000A"
	rpcOwn      = "01J0000000000000000000000B" // the member whose sessions are acted on
	rpcPeer     = "01J0000000000000000000000C"
	rpcViewer   = "01J0000000000000000000000E"
	rpcOutsider = "01J0000000000000000000000F" // a member with access to no project
	rpcDevice   = "01J0000000000000000000000D" // the own member's device
	rpcApproval = "01J0000000000000000000000G"
)

type rpcPrincipal struct {
	member, device string
	role           rpc.Role
	projects       []string
}

func (p rpcPrincipal) Pairing() bool                   { return false }
func (p rpcPrincipal) Role() rpc.Role                  { return p.role }
func (p rpcPrincipal) Revoked() bool                   { return false }
func (p rpcPrincipal) MemberID() string                { return p.member }
func (p rpcPrincipal) DeviceID() string                { return p.device }
func (p rpcPrincipal) HasProjectAccess(id string) bool { return slices.Contains(p.projects, id) }

var rpcCallers = map[string]rpcPrincipal{
	"owner":    {member: storeMember, role: rpc.RoleOwner},
	"admin":    {member: rpcAdmin, role: rpc.RoleAdmin},
	"own":      {member: rpcOwn, device: rpcDevice, role: rpc.RoleMember, projects: []string{storeProject}},
	"other":    {member: rpcPeer, role: rpc.RoleMember, projects: []string{storeProject}},
	"viewer":   {member: rpcViewer, role: rpc.RoleViewer, projects: []string{storeProject}},
	"outsider": {member: rpcOutsider, role: rpc.RoleMember},
}

type rpcAnswer struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
		Data    struct {
			Code string `json:"code"`
		} `json:"data"`
	} `json:"error"`
}

func (a rpcAnswer) code() string {
	if a.Error == nil {
		return ""
	}
	return a.Error.Data.Code
}

// rpcHarness serves the session methods of a runHarness through the real router.
type rpcHarness struct {
	*runHarness
	router  *rpc.Router
	results *jsonschema.Set
	n       int
}

var registerStub = sync.OnceValue(func() error {
	if _, ok := agent.Lookup("stub-agent"); ok {
		return nil
	}
	return agent.Register(&runAdapter{})
})

func newRPCHarness(t *testing.T, check BaseCheck, mods ...func(*Config)) *rpcHarness {
	t.Helper()
	// session.start takes the server's agent from the registry.
	if err := registerStub(); err != nil {
		t.Fatal(err)
	}
	h := &rpcHarness{runHarness: newRunHarness(t, mods...)}
	h.reports = true
	for id, role := range map[string]string{rpcAdmin: "admin", rpcOwn: "member", rpcPeer: "member", rpcViewer: "viewer", rpcOutsider: "member"} {
		h.exec(`INSERT INTO members (id, display_name, role, created_at) VALUES (?, ?, ?, 1)`, id, "Member "+id[len(id)-1:], role)
	}
	for _, id := range []string{rpcOwn, rpcPeer, rpcViewer} {
		h.exec(`INSERT INTO project_access (project_id, member_id) VALUES (?, ?)`, storeProject, id)
	}
	h.exec(`INSERT INTO devices (id, member_id, name, platform, noise_pubkey, sign_pubkey, proof_pubkey, created_at)
		VALUES (?, ?, 'Own phone', 'ios', zeroblob(32), x'00', x'00', 1)`, rpcDevice, rpcOwn)

	sub, err := fs.Sub(protocol.Schemas, "schema")
	if err != nil {
		t.Fatal(err)
	}
	if h.results, err = jsonschema.Load(sub); err != nil {
		t.Fatal(err)
	}
	h.router = rpc.NewRouter(slog.New(slog.NewTextHandler(h.log, nil)))
	db := h.s.cfg.DB
	h.router.SetResolver("project_id", func(ctx context.Context, id string) (rpc.Target, error) {
		var one int
		err := db.QueryRowContext(ctx, `SELECT 1 FROM projects WHERE id = ?`, id).Scan(&one)
		return rpc.Target{ProjectID: id}, err
	})
	h.router.SetResolver("session_id", func(ctx context.Context, id string) (rpc.Target, error) {
		var p string
		err := db.QueryRowContext(ctx, `SELECT project_id FROM sessions WHERE id = ?`, id).Scan(&p)
		return rpc.Target{ProjectID: p, SessionID: id}, err
	})
	h.s.Register(h.router, check)
	return h
}

func (h *rpcHarness) exec(query string, args ...any) {
	h.t.Helper()
	if _, err := h.s.cfg.DB.Exec(query, args...); err != nil {
		h.t.Fatal(err)
	}
}

func (h *rpcHarness) count(query string) int {
	h.t.Helper()
	var n int
	if err := h.s.cfg.DB.QueryRow(query).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func (h *rpcHarness) call(who, method string, params map[string]any) rpcAnswer {
	h.t.Helper()
	var a rpcAnswer
	if err := json.Unmarshal(h.serve(who, method, params), &a); err != nil {
		h.t.Fatalf("%s: the answer is not JSON: %v", method, err)
	}
	return a
}

// serve returns the whole JSON-RPC answer, as it is sent.
func (h *rpcHarness) serve(who, method string, params map[string]any) []byte {
	h.t.Helper()
	p, ok := rpcCallers[who]
	if !ok {
		h.t.Fatalf("unknown caller %q", who)
	}
	raw, err := json.Marshal(params)
	if err != nil {
		h.t.Fatal(err)
	}
	h.n++
	msg := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`, h.n, method, raw)
	return h.router.Serve(context.Background(), p, []byte(msg))
}

// ok calls a method that must succeed and whose result must fit the schema.
func (h *rpcHarness) ok(who, method string, params map[string]any) json.RawMessage {
	h.t.Helper()
	a := h.call(who, method, params)
	if a.Error != nil {
		h.t.Fatalf("%s as %s: %s", method, who, a.code())
	}
	if err := h.results.Validate(method+".result", a.Result); err != nil {
		h.t.Errorf("%s: the result does not fit the schema: %v", method, err)
	}
	return a.Result
}

func (h *rpcHarness) refused(who, method string, params map[string]any, code string) {
	h.t.Helper()
	if got := h.call(who, method, params).code(); got != code {
		h.t.Errorf("%s as %s: code %q, want %q", method, who, got, code)
	}
}

// ownSession starts a session of the own member and waits until it waits for input.
func (h *rpcHarness) ownSession(projectID, name string) Session {
	h.t.Helper()
	req := runRequest(projectID, name, "")
	req.MemberID = rpcOwn
	v := h.start(req)
	return h.waitState(v.ID, StateAwaitingInput)
}

func startParams(projectID, name string) map[string]any {
	return map[string]any{
		"project_id": projectID, "name": name, "isolated": true,
		"base_branch": nil, "permission_mode": nil, "model": nil, "prompt": nil,
	}
}

func listParams(projectID any, states ...string) map[string]any {
	return map[string]any{"project_id": projectID, "states": append([]string{}, states...)}
}

func oneSession(id string) map[string]any { return map[string]any{"session_id": id} }

func promptParams(id, text string) map[string]any {
	return map[string]any{"session_id": id, "text": text, "attachments": []string{}}
}

func decodeInto[T any](t *testing.T, raw json.RawMessage) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func listed(t *testing.T, raw json.RawMessage) []string {
	t.Helper()
	ids := []string{}
	for _, v := range decodeInto[listResult](t, raw).Sessions {
		ids = append(ids, v.ID)
	}
	return ids
}

// SPEC 4.6: every method against every role.
func TestF13_roleTable(t *testing.T) {
	callers := []string{"owner", "admin", "own", "other", "viewer", "outsider"}
	const y, n = true, false
	table := []struct {
		method  string
		ended   bool // the session is ended before the call
		params  func(id string) map[string]any
		allowed [6]bool // in the order of callers
	}{
		{"session.start", false, func(string) map[string]any { return startParams(storeProject, "new") }, [6]bool{y, y, y, y, n, n}},
		{"session.list", false, func(string) map[string]any { return listParams(nil) }, [6]bool{y, y, y, y, y, y}},
		{"session.get", false, oneSession, [6]bool{y, y, y, y, y, n}},
		{"session.prompt", false, func(id string) map[string]any { return promptParams(id, "go on") }, [6]bool{n, n, y, n, n, n}},
		{"session.interrupt", false, oneSession, [6]bool{y, y, y, n, n, n}},
		{"session.end", false, oneSession, [6]bool{y, y, y, n, n, n}},
		{"session.resume", true, oneSession, [6]bool{n, n, y, n, n, n}},
		{"session.rename", false, func(id string) map[string]any {
			return map[string]any{"session_id": id, "name": "renamed"}
		}, [6]bool{n, n, y, n, n, n}},
		{"session.worktree.remove", true, func(id string) map[string]any {
			return map[string]any{"session_id": id, "confirm": true}
		}, [6]bool{y, y, y, n, n, n}},
	}
	for _, row := range table {
		for i, who := range callers {
			t.Run(row.method+"/"+who, func(t *testing.T) {
				h := newRPCHarness(t, nil)
				v := h.ownSession(storeProject, "mine")
				if row.ended {
					if _, err := h.s.End(context.Background(), v.ID); err != nil {
						t.Fatal(err)
					}
				}
				before := h.get(v.ID)
				if row.allowed[i] {
					h.ok(who, row.method, row.params(v.ID))
					return
				}
				h.refused(who, row.method, row.params(v.ID), "permission_denied")
				after := h.get(v.ID)
				if after.State != before.State || after.Name != before.Name || after.Workdir != before.Workdir ||
					h.trees.removed != 0 || h.fake.Count() != 1 || h.count(`SELECT count(*) FROM sessions`) != 1 {
					t.Error("a refused call changed something")
				}
			})
		}
	}
}

func TestF13_startAnswersStartingAndKeepsTheDevice(t *testing.T) {
	h := newRPCHarness(t, nil)
	h.reports = false
	params := startParams(storeProject, "limiter")
	params["prompt"] = "add a limiter"
	res := decodeInto[struct {
		Session sessionView `json:"session"`
	}](t, h.ok("own", "session.start", params))
	v := res.Session
	if v.State != StateStarting || v.MemberID != rpcOwn || v.Project != "p0" || v.Agent != "stub-agent" {
		t.Errorf("session = %s of %s in %s with %s", v.State, v.MemberID, v.Project, v.Agent)
	}
	h.waitState(v.ID, StateWorking)
	if _, device, ok := h.s.sentPrompt(v.ID, "add a limiter"); !ok || device != "Own phone" {
		t.Error("the first prompt does not carry the name of the device that sent it")
	}
}

func TestF13_startChecksTheBaseBranch(t *testing.T) {
	var asked []string
	h := newRPCHarness(t, func(_ context.Context, dir, base string) error {
		asked = append(asked, dir+"|"+base)
		if base != "main" {
			return &rpc.Error{Code: serverError, DataCode: "invalid_argument", Message: "no such branch"}
		}
		return nil
	})
	params := startParams(storeProject, "based")
	params["base_branch"] = "nope"
	h.refused("own", "session.start", params, "invalid_argument")
	if h.count(`SELECT count(*) FROM sessions`) != 0 || h.fake.Count() != 0 {
		t.Fatal("a refused start left a row or a process")
	}
	params["base_branch"] = "main"
	h.ok("own", "session.start", params)
	want := []string{h.dirs[storeProject] + "|nope", h.dirs[storeProject] + "|main"}
	if !slices.Equal(asked, want) {
		t.Errorf("asked %q", asked)
	}
}

func TestF12_4_startWithoutTheAgentIsAgentMissing(t *testing.T) {
	t.Run("not installed", func(t *testing.T) {
		h := newRPCHarness(t, nil)
		h.auth.ready = &rpc.Error{Code: serverError, DataCode: "agent_missing", Message: "no"}
		h.refused("own", "session.start", startParams(storeProject, "a"), "agent_missing")
		if h.count(`SELECT count(*) FROM sessions`) != 0 || h.fake.Count() != 0 {
			t.Error("a refused start left a row or a process")
		}
	})
	t.Run("unknown agent", func(t *testing.T) {
		h := newRPCHarness(t, nil, func(c *Config) {
			c.Agents = func(string) (agent.AgentAdapter, bool) { return nil, false }
		})
		h.refused("own", "session.start", startParams(storeProject, "a"), "agent_missing")
		if h.count(`SELECT count(*) FROM sessions`) != 0 {
			t.Error("a refused start left a row")
		}
	})
}

func TestF13_startErrors(t *testing.T) {
	t.Run("not signed in", func(t *testing.T) {
		h := newRPCHarness(t, nil)
		h.auth.ready = &rpc.Error{Code: serverError, DataCode: "agent_not_signed_in", Message: "no"}
		h.refused("own", "session.start", startParams(storeProject, "a"), "agent_not_signed_in")
	})
	t.Run("memory floor", func(t *testing.T) {
		h := newRPCHarness(t, nil)
		h.memory = 1
		h.refused("own", "session.start", startParams(storeProject, "a"), "resource_exhausted")
	})
	t.Run("second in place", func(t *testing.T) {
		h := newRPCHarness(t, nil)
		params := startParams(storeProject, "here")
		params["isolated"] = false
		h.ok("own", "session.start", params)
		h.refused("own", "session.start", params, "failed_precondition")
	})
	t.Run("archived project", func(t *testing.T) {
		h := newRPCHarness(t, nil)
		h.exec(`UPDATE projects SET archived_at = 1 WHERE id = ?`, storeProject)
		h.refused("own", "session.start", startParams(storeProject, "a"), "not_found")
	})
}

func TestF13_listIsNewestFirstAndOnlyWhatTheCallerSees(t *testing.T) {
	h := newRPCHarness(t, nil)
	first := h.ownSession(storeProject, "first")
	second := h.ownSession(storeProject, "second")
	elsewhere := h.start(runRequest(storeOther, "elsewhere", ""))
	h.waitState(elsewhere.ID, StateAwaitingInput)
	for i, id := range []string{second.ID, elsewhere.ID, first.ID} {
		h.exec(`UPDATE sessions SET updated_at = ? WHERE id = ?`, 1000+i, id)
	}

	all := []string{first.ID, elsewhere.ID, second.ID}
	if got := listed(t, h.ok("owner", "session.list", listParams(nil))); !slices.Equal(got, all) {
		t.Errorf("owner sees %v, want %v", got, all)
	}
	mine := []string{first.ID, second.ID}
	if got := listed(t, h.ok("viewer", "session.list", listParams(nil))); !slices.Equal(got, mine) {
		t.Errorf("viewer sees %v, want %v", got, mine)
	}
	if got := listed(t, h.ok("outsider", "session.list", listParams(nil))); len(got) != 0 {
		t.Errorf("a member without access sees %v", got)
	}
	h.refused("viewer", "session.list", listParams(storeOther), "permission_denied")
	if got := listed(t, h.ok("owner", "session.list", listParams(storeOther))); !slices.Equal(got, []string{elsewhere.ID}) {
		t.Errorf("one project: %v", got)
	}
	if got := listed(t, h.ok("owner", "session.list", listParams(nil, "ended", "failed"))); len(got) != 0 {
		t.Errorf("states filter: %v", got)
	}
}

type overlapTrees struct {
	*runTrees
	list []worktree.Overlap
}

func (o *overlapTrees) Overlaps(string) []worktree.Overlap { return o.list }

func TestF17_getAddsTheLandingTheApprovalAndTheOverlaps(t *testing.T) {
	trees := &overlapTrees{}
	h := newRPCHarness(t, nil, func(c *Config) {
		trees.runTrees = c.Worktrees.(*runTrees)
		c.Worktrees = trees
	})
	v := h.ownSession(storeProject, "looked at")
	type got struct {
		Session sessionView        `json:"session"`
		Landing *landingView       `json:"landing"`
		Overlap []worktree.Overlap `json:"overlap"`
	}
	raw := h.ok("viewer", "session.get", oneSession(v.ID))
	if res := decodeInto[got](t, raw); res.Landing != nil || len(res.Overlap) != 0 || res.Session.PendingApproval != nil {
		t.Error("a plain session has no landing, overlap or approval")
	}
	if strings.Contains(string(raw), v.Workdir) {
		t.Error("the server's folder is sent")
	}

	trees.list = []worktree.Overlap{{SessionID: "00000000-0000-4000-8000-000000000000", Files: []string{"src/limits.ts"}}}
	for i, id := range []string{"01J0000000000000000000000H", "01J0000000000000000000000J"} {
		h.exec(`INSERT INTO landings (id, project_id, session_id, mode, state, created_at, updated_at)
			VALUES (?, ?, ?, 'queue', 'queued', ?, ?)`, id, storeProject, v.ID, i+1, i+1)
	}
	h.exec(`INSERT INTO approvals (id, session_id, seq, tool_name, tool_input, state, created_at)
		VALUES (?, ?, 1, 'tool', '{}', 'pending', 1)`, rpcApproval, v.ID)
	res := decodeInto[got](t, h.ok("viewer", "session.get", oneSession(v.ID)))
	if res.Landing == nil || res.Landing.ID != "01J0000000000000000000000J" {
		t.Error("want the newest landing")
	}
	if len(res.Overlap) != 1 || !slices.Equal(res.Overlap[0].Files, []string{"src/limits.ts"}) {
		t.Errorf("overlap = %v", res.Overlap)
	}
	if res.Session.PendingApproval == nil || *res.Session.PendingApproval != rpcApproval {
		t.Error("the pending approval is missing")
	}
}

func (h *rpcHarness) updates(projectID string) int {
	n := 0
	for _, sent := range h.s.cfg.Notifier.(*storeNotifier).all() {
		if sent.event == "session.updated" && sent.to.Kind == rpc.AudienceProject && sent.to.ProjectID == projectID {
			n++
		}
	}
	return n
}

func TestF13_renameAddsASuffixAndTellsTheProject(t *testing.T) {
	h := newRPCHarness(t, nil)
	h.ownSession(storeProject, "taken")
	v := h.ownSession(storeProject, "free")
	before := h.updates(storeProject)
	h.ok("own", "session.rename", map[string]any{"session_id": v.ID, "name": "taken"})
	if got := h.get(v.ID).Name; got != "taken 2" {
		t.Errorf("name = %q", got)
	}
	if h.updates(storeProject) != before+1 {
		t.Error("want one session.updated")
	}
}

func TestF14_promptWithAnUnknownAttachmentIsNotFound(t *testing.T) {
	h := newRPCHarness(t, nil)
	v := h.ownSession(storeProject, "attach")
	params := promptParams(v.ID, "look")
	params["attachments"] = []string{"att_01J0000000000000000000000A"}
	h.refused("own", "session.prompt", params, "not_found")
	proc, _ := h.process(v.ID)
	if len(proc.Input()) != 0 {
		t.Error("a refused prompt was typed")
	}
}

func removeParams(id string, confirm bool) map[string]any {
	return map[string]any{"session_id": id, "confirm": confirm}
}

func TestF17_worktreeRemoveRefusals(t *testing.T) {
	ctx := context.Background()
	h := newRPCHarness(t, nil)
	live := h.ownSession(storeProject, "live")
	h.refused("own", "session.worktree.remove", removeParams(live.ID, true), "failed_precondition")

	req := runRequest(storeProject, "in place", "")
	req.MemberID, req.Isolated = rpcOwn, false
	here := h.start(req)
	h.waitState(here.ID, StateAwaitingInput)
	if _, err := h.s.End(ctx, here.ID); err != nil {
		t.Fatal(err)
	}
	h.refused("own", "session.worktree.remove", removeParams(here.ID, true), "failed_precondition")

	// A later session has the folder of an earlier one: the earlier one must not remove it.
	stale := h.ownSession(storeProject, "stale")
	if _, err := h.s.End(ctx, stale.ID); err != nil {
		t.Fatal(err)
	}
	later := h.ownSession(storeProject, "later")
	h.exec(`UPDATE sessions SET workdir = ? WHERE id = ?`, stale.Workdir, later.ID)
	h.refused("own", "session.worktree.remove", removeParams(stale.ID, true), "failed_precondition")
	if h.trees.removed != 0 {
		t.Error("a refused removal removed something")
	}
}

// ownGit runs the test's own git, apart from any user or system configuration.
func ownGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	pre := []string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}
	cmd := exec.Command("git", append(pre, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestF17_5_worktreeRemoveNeedsConfirmForUnlandedCommits(t *testing.T) {
	runner, err := git.New(git.Options{Config: []git.ConfigPair{{Key: "core.hooksPath", Value: os.DevNull}}})
	if err != nil {
		t.Fatal(err)
	}
	h := newRPCHarness(t, nil, func(c *Config) {
		trees, err := worktree.New(worktree.Config{DB: c.DB, Git: runner, DataDir: c.DataDir})
		if err != nil {
			t.Fatal(err)
		}
		c.Worktrees = trees
	})
	repo := h.dirs[storeProject]
	ownGit(t, repo, "init", "-b", "main")
	ownGit(t, repo, "commit", "--allow-empty", "-m", "first")
	v := h.ownSession(storeProject, "unlanded")
	ownGit(t, v.Workdir, "commit", "--allow-empty", "-m", "add the limiter")
	if _, err := h.s.End(context.Background(), v.ID); err != nil {
		t.Fatal(err)
	}

	a := h.call("own", "session.worktree.remove", removeParams(v.ID, false))
	if a.code() != "failed_precondition" || !strings.Contains(a.Error.Message, "add the limiter") {
		t.Fatalf("without confirm: code %q", a.code())
	}
	if _, err := os.Stat(v.Workdir); err != nil {
		t.Fatalf("a refused removal removed the folder: %v", err)
	}

	h.ok("own", "session.worktree.remove", removeParams(v.ID, true))
	if _, err := os.Stat(v.Workdir); !os.IsNotExist(err) {
		t.Errorf("the folder is still there: %v", err)
	}
	if left := ownGit(t, repo, "branch", "--list", v.Branch); left != "" {
		t.Error("the branch is still there")
	}
	h.refused("own", "session.resume", oneSession(v.ID), "failed_precondition")
	h.refused("own", "session.worktree.remove", removeParams(v.ID, true), "failed_precondition")
}

// seed stores an ended session row of the own member and returns its id. No process runs
// for it, so hundreds are cheap.
func (h *rpcHarness) seed(n int, projectID, state, name string, updatedAt int64) string {
	h.t.Helper()
	id := fmt.Sprintf("00000000-0000-4000-8000-%012x", n)
	h.exec(`INSERT INTO sessions (id, project_id, member_id, agent, name, state, workdir, isolated, created_at, updated_at)
		VALUES (?, ?, ?, 'stub-agent', ?, ?, '', 1, 1, ?)`, id, projectID, rpcOwn, name, state, updatedAt)
	return id
}

// inOrder returns the ids of the rows that match where, in the order of session.list.
func (h *rpcHarness) inOrder(where string) []string {
	h.t.Helper()
	rows, err := h.s.cfg.DB.Query(`SELECT id FROM sessions WHERE ` + where + ` ORDER BY updated_at DESC, id`)
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			h.t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		h.t.Fatal(err)
	}
	return ids
}

// page reads one page of session.list. The whole answer must fit one frame and its result
// the schema.
func (h *rpcHarness) page(who string, params map[string]any, cursor string) ([]string, string) {
	h.t.Helper()
	if cursor != "" {
		params["cursor"] = cursor
	}
	raw := h.serve(who, "session.list", params)
	if len(raw) > frameMax {
		h.t.Fatalf("the answer has %d bytes, more than a frame", len(raw))
	}
	a := decodeInto[rpcAnswer](h.t, raw)
	if a.Error != nil {
		h.t.Fatalf("session.list as %s: %s", who, a.code())
	}
	if err := h.results.Validate("session.list.result", a.Result); err != nil {
		h.t.Errorf("the result does not fit the schema: %v", err)
	}
	return listed(h.t, a.Result), decodeInto[listResult](h.t, a.Result).NextCursor
}

// pages follows next_cursor from cursor to the end.
func (h *rpcHarness) pages(who string, params map[string]any, cursor string) (ids []string, count int) {
	h.t.Helper()
	for {
		got, next := h.page(who, params, cursor)
		ids, count = append(ids, got...), count+1
		if next == "" {
			return ids, count
		}
		if next == cursor || count > 500 {
			h.t.Fatal("paging does not advance")
		}
		cursor = next
	}
}

func TestF13_listPagesGiveEverySessionOnceInOrder(t *testing.T) {
	h := newRPCHarness(t, nil)
	for i := range 250 {
		h.seed(i, storeProject, "ended", "session "+strconv.Itoa(i), int64(1000+i/7))
	}
	got, pages := h.pages("owner", listParams(nil), "")
	if want := h.inOrder("1"); !slices.Equal(got, want) {
		t.Errorf("%d sessions listed, want each of %d once and in order", len(got), len(want))
	}
	if pages < 2 {
		t.Errorf("%d pages", pages)
	}
}

func TestF13_aShortListHasNoNextCursor(t *testing.T) {
	h := newRPCHarness(t, nil)
	h.seed(1, storeProject, "ended", "one", 1)
	if raw := h.ok("owner", "session.list", listParams(nil)); strings.Contains(string(raw), "next_cursor") {
		t.Error("a list that fits has a next_cursor")
	}
}

// longName makes a session big enough that a few dozen fill a page.
var longName = strings.Repeat("n", 2000)

func TestF13_listPagesHoldWhenSessionsChange(t *testing.T) {
	h := newRPCHarness(t, nil)
	for i := range 90 {
		h.seed(i, storeProject, "ended", longName+strconv.Itoa(i), int64(1000+i/3))
	}
	want := h.inOrder("1")
	first, cursor := h.page("owner", listParams(nil), "")
	if cursor == "" || len(first) < 2 {
		t.Fatalf("first page: %d sessions", len(first))
	}
	// One listed session moves to the top, and the one the cursor names is gone.
	h.exec(`UPDATE sessions SET updated_at = 999999 WHERE id = ?`, first[0])
	h.exec(`DELETE FROM sessions WHERE id = ?`, first[len(first)-1])
	rest, _ := h.pages("owner", listParams(nil), cursor)
	if !slices.Equal(rest, want[len(first):]) {
		t.Errorf("%d sessions on the later pages, want the %d unchanged ones", len(rest), len(want)-len(first))
	}
}

func TestF13_listPagesKeepAccessAndFilters(t *testing.T) {
	h := newRPCHarness(t, nil)
	for i := range 120 {
		project, state := storeProject, "ended"
		if i%2 == 1 {
			project = storeOther
		}
		if i%3 == 0 {
			state = "failed"
		}
		h.seed(i, project, state, longName+strconv.Itoa(i), int64(1000+i))
	}
	_, ownerCursor := h.page("owner", listParams(nil), "")
	if ownerCursor == "" {
		t.Fatal("want more than one page")
	}
	at, err := parseCursor(ownerCursor)
	if err != nil {
		t.Fatal(err)
	}
	// The owner's cursor grants the viewer nothing.
	got, _ := h.pages("viewer", listParams(nil), ownerCursor)
	want := h.inOrder(fmt.Sprintf("project_id = '%s' AND updated_at < %d", storeProject, at.updatedAt))
	if !slices.Equal(got, want) {
		t.Errorf("viewer: %d sessions after the owner's cursor, want %d", len(got), len(want))
	}

	for _, c := range []struct {
		params map[string]any
		where  string
	}{
		{listParams(storeOther), "project_id = '" + storeOther + "'"},
		{listParams(nil, "failed"), "state = 'failed'"},
	} {
		got, pages := h.pages("owner", c.params, "")
		if pages < 2 || !slices.Equal(got, h.inOrder(c.where)) {
			t.Errorf("%s: %d sessions on %d pages", c.where, len(got), pages)
		}
	}
}

func TestF13_listRefusesABadCursor(t *testing.T) {
	h := newRPCHarness(t, nil)
	const id = "00000000-0000-4000-8000-000000000000"
	for _, cursor := range []string{"", "abc", "12", "12.", "." + id, "12.not-an-id", "-1." + id, "+1." + id, "1e3." + id, "12." + id + "x"} {
		params := listParams(nil)
		params["cursor"] = cursor
		a := h.call("owner", "session.list", params)
		if a.code() != "invalid_argument" || a.Error.Message != "The cursor is not valid; start again without it." {
			t.Errorf("cursor %q: code %q", cursor, a.code())
		}
	}
}

func TestF13_listSkipsASessionTooBigForAnyPage(t *testing.T) {
	huge := strings.Repeat("h", 70_000)
	for _, position := range []string{"first", "in the middle"} {
		t.Run(position, func(t *testing.T) {
			h := newRPCHarness(t, nil)
			for i := range 5 {
				h.seed(i, storeProject, "ended", "small "+strconv.Itoa(i), int64(1000+i))
			}
			updatedAt := int64(2000)
			if position != "first" {
				updatedAt = 1002
			}
			id := h.seed(99, storeProject, "ended", huge, updatedAt)
			got, _ := h.pages("owner", listParams(nil), "")
			if want := h.inOrder("id <> '" + id + "'"); !slices.Equal(got, want) {
				t.Errorf("%d sessions listed, want the %d others", len(got), len(want))
			}
			if log := h.log.String(); !strings.Contains(log, id) || strings.Contains(log, "hhhhhhhh") {
				t.Error("want a warning with the id of the skipped session and nothing of its content")
			}
		})
	}
}

func TestF17_getCutsOverlapFilesToFitAndSaysSo(t *testing.T) {
	trees := &overlapTrees{}
	h := newRPCHarness(t, nil, func(c *Config) {
		trees.runTrees = c.Worktrees.(*runTrees)
		c.Worktrees = trees
	})
	v := h.ownSession(storeProject, "overlapping")
	const big, small = "00000000-0000-4000-8000-00000000000a", "00000000-0000-4000-8000-00000000000b"
	long := make([]string, 4000)
	for i := range long {
		long[i] = fmt.Sprintf("src/%s/%05d.ts", strings.Repeat("d", 40), i)
	}

	trees.list = []worktree.Overlap{{SessionID: big, Files: []string{"a.go"}}, {SessionID: small, Files: []string{}}}
	if raw := h.ok("viewer", "session.get", oneSession(v.ID)); strings.Contains(string(raw), `"truncated"`) ||
		!strings.Contains(string(raw), `"files":[]`) {
		t.Error("a short answer is marked as cut, or an empty list is not []")
	}

	trees.list = []worktree.Overlap{{SessionID: big, Files: long}, {SessionID: small, Files: []string{"a.go"}}}
	raw := h.serve("viewer", "session.get", oneSession(v.ID))
	if len(raw) > frameMax {
		t.Fatalf("the answer has %d bytes, more than a frame", len(raw))
	}
	a := decodeInto[rpcAnswer](t, raw)
	if a.Error != nil {
		t.Fatalf("session.get: %s", a.code())
	}
	if err := h.results.Validate("session.get.result", a.Result); err != nil {
		t.Errorf("the result does not fit the schema: %v", err)
	}
	got := decodeInto[getResult](t, a.Result).Overlap
	if len(got) != 2 || got[0].SessionID != big || got[1].SessionID != small {
		t.Fatalf("%d overlaps, want both", len(got))
	}
	n := len(got[0].Files)
	if !got[0].Truncated || n == 0 || n >= len(long) || !slices.Equal(got[0].Files, long[:n]) {
		t.Errorf("the long list: %d files, truncated %v", n, got[0].Truncated)
	}
	if got[1].Truncated || !slices.Equal(got[1].Files, []string{"a.go"}) {
		t.Error("the short list was cut")
	}
}

func TestF21_configurationRowIsNotListedButCanBeRead(t *testing.T) {
	h := newRPCHarness(t, nil)
	ordinary := h.seed(1, storeProject, "ended", "ordinary", 1000)
	carrier := h.seed(2, storeProject, "ended", "Configuration", 2000)
	h.exec(`UPDATE sessions SET end_reason = ? WHERE id = ?`, EndReasonConfiguration, carrier)

	for name, params := range map[string]map[string]any{
		"every state":   listParams(nil),
		"ended":         listParams(nil, "ended"),
		"one project":   listParams(storeProject),
		"project ended": listParams(storeProject, "ended"),
	} {
		if got := listed(t, h.ok("own", "session.list", params)); !slices.Equal(got, []string{ordinary}) {
			t.Errorf("%s: listed %v, want only %s", name, got, ordinary)
		}
	}
	res := decodeInto[struct {
		Session sessionView `json:"session"`
	}](t, h.ok("own", "session.get", oneSession(carrier)))
	if res.Session.ID != carrier || res.Session.Name != "Configuration" {
		t.Errorf("session.get = %s %q", res.Session.ID, res.Session.Name)
	}
}

func TestF13_switchOffEveryMethodIsUnavailable(t *testing.T) {
	h := newRPCHarness(t, nil, func(c *Config) { c.Features = nil })
	const id = "00000000-0000-4000-8000-000000000000"
	h.exec(`INSERT INTO sessions (id, project_id, member_id, agent, name, state, workdir, isolated, created_at, updated_at)
		VALUES (?, ?, ?, 'stub-agent', 'old', 'ended', '', 1, 1, 1)`, id, storeProject, rpcOwn)
	for method, params := range map[string]map[string]any{
		"session.start":           startParams(storeProject, "off"),
		"session.list":            listParams(nil),
		"session.get":             oneSession(id),
		"session.prompt":          promptParams(id, "hi"),
		"session.interrupt":       oneSession(id),
		"session.end":             oneSession(id),
		"session.resume":          oneSession(id),
		"session.rename":          {"session_id": id, "name": "new"},
		"session.worktree.remove": removeParams(id, true),
	} {
		h.refused("own", method, params, "unavailable")
	}
	if h.fake.Count() != 0 || h.count(`SELECT count(*) FROM sessions`) != 1 || h.trees.removed != 0 {
		t.Error("something was started or changed")
	}
}

func TestF17_3_watcherSeesActiveWorktreesAndChangesAreSent(t *testing.T) {
	ctx := context.Background()
	h := newRPCHarness(t, nil)
	isolated := h.ownSession(storeProject, "isolated")
	req := runRequest(storeProject, "in place", "")
	req.Isolated = false
	here := h.start(req)
	h.waitState(here.ID, StateAwaitingInput)
	ended := h.ownSession(storeProject, "ended")
	if _, err := h.s.End(ctx, ended.ID); err != nil {
		t.Fatal(err)
	}

	list, err := h.s.Watched(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].ID != isolated.ID || list[0].Tree.Dir != isolated.Workdir || list[0].ProjectID != storeProject {
		t.Errorf("watched = %d sessions", len(list))
	}

	before := h.updates(storeProject)
	h.s.OverlapsChanged(isolated.ID, nil)
	if h.updates(storeProject) != before+1 {
		t.Error("want one session.updated to the project")
	}

	var touched []string
	h.s.TouchOnEdit(func(id string) { touched = append(touched, id) })
	for _, e := range []struct{ id, kind string }{
		{isolated.ID, "tool_started"}, {isolated.ID, "tool_finished"}, {isolated.ID, "tool_failed"}, {here.ID, "tool_finished"},
	} {
		if _, err := h.s.Append(ctx, e.id, agent.Event{Kind: e.kind, Payload: json.RawMessage(`{}`)}); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(touched, []string{isolated.ID, isolated.ID}) {
		t.Errorf("touched %d times", len(touched))
	}
}
