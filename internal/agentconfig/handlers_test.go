package agentconfig

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/agent"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/rpc"
)

const (
	m25s6AgentID = "stub-agent"
	m25s6Managed = "managed.json"
)

// m25s6Agent has the neutral layout of the global tests in the member's folder, the one of
// the project tests in a project, and an organisation's file when managed holds one.
type m25s6Agent struct {
	m25s3Agent
	managed string // a folder
}

func (m25s6Agent) ID() string { return m25s6AgentID }

func (a m25s6Agent) ConfigFiles(scope agent.Scope, dir string, env agent.Env) []agent.ConfigFile {
	if scope == agent.ScopeProject {
		return m25s4Agent{}.ConfigFiles(scope, dir, env)
	}
	files := []agent.ConfigFile{
		{Kind: string(KindInstructions), Root: dir, Path: "guide.md"},
		{Kind: string(KindSettings), Root: dir, Path: "prefs.json"},
	}
	if _, err := os.Stat(filepath.Join(a.managed, m25s6Managed)); err == nil {
		files = append(files, agent.ConfigFile{Kind: string(KindManaged), Root: a.managed, Path: m25s6Managed, ReadOnly: true})
	}
	return files
}

// m25s6Caller is a device of a member.
type m25s6Caller struct {
	member string
	role   rpc.Role
	access bool
}

func (m25s6Caller) Pairing() bool                  { return false }
func (c m25s6Caller) Role() rpc.Role               { return c.role }
func (m25s6Caller) Revoked() bool                  { return false }
func (c m25s6Caller) MemberID() string             { return c.member }
func (m25s6Caller) DeviceID() string               { return "device" }
func (c m25s6Caller) HasProjectAccess(string) bool { return c.access }

// m25s6Rig serves the four methods through the real router, over the project rig's checkout
// and landing queue. No queue worker runs.
type m25s6Rig struct {
	*m25s4Rig
	router *rpc.Router
	ids    *id.Generator
	env    m25s3Env
	agent  *m25s6Agent
}

func m25s6New(t *testing.T) *m25s6Rig {
	t.Helper()
	p := newM25s4Rig(t)
	h := &m25s6Rig{
		m25s4Rig: p, ids: id.NewGenerator(p.s.cfg.Clock.Now), env: m25s3Env{},
		agent: &m25s6Agent{m25s3Agent: m25s3Agent{owner: t.TempDir()}, managed: t.TempDir()},
	}
	// Both stores read the service's own Config, so this reaches them too.
	p.s.cfg.Env = h.env
	p.s.cfg.Agents = func(name string) (agent.AgentAdapter, bool) {
		if name != m25s6AgentID {
			return nil, false
		}
		return h.agent, true
	}
	h.router = rpc.NewRouter(slog.New(slog.DiscardHandler))
	p.s.Register(h.router)
	return h
}

// who adds a member. Everyone but the owner gets a folder of their own.
func (h *m25s6Rig) who(role rpc.Role, access bool) (m25s6Caller, string) {
	h.t.Helper()
	member := h.ids.ULID()
	h.exec(`INSERT INTO members(id, display_name, role, git_name, git_email, created_at)
		VALUES (?, 'Member', ?, 'Member', 'member@example.com', 1)`, member, role.String())
	folder := h.agent.owner
	if role != rpc.RoleOwner {
		folder = filepath.Join(h.data, "members", member, "conf")
		if err := os.MkdirAll(folder, 0o700); err != nil {
			h.t.Fatal(err)
		}
		h.env[member] = folder
	}
	return m25s6Caller{member, role, access}, folder
}

type m25s6Answer struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
		Data    struct {
			Code string `json:"code"`
		} `json:"data"`
	} `json:"error"`
}

// call returns the result, or the data code and the message of the refusal.
func (h *m25s6Rig) call(who m25s6Caller, method string, params map[string]any) (json.RawMessage, string, string) {
	h.t.Helper()
	msg, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		h.t.Fatal(err)
	}
	var a m25s6Answer
	if err := json.Unmarshal(h.router.Serve(context.Background(), who, msg), &a); err != nil {
		h.t.Fatal(err)
	}
	if a.Error != nil {
		return nil, a.Error.Data.Code, a.Error.Message
	}
	return a.Result, "", ""
}

// ok is a call that must succeed; its result is read into out.
func (h *m25s6Rig) ok(who m25s6Caller, method string, params map[string]any, out any) {
	h.t.Helper()
	raw, code, message := h.call(who, method, params)
	if code != "" {
		h.t.Fatalf("%s: %s: %s", method, code, message)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			h.t.Fatal(err)
		}
	}
}

func (h *m25s6Rig) refused(who m25s6Caller, method string, params map[string]any, want string) string {
	h.t.Helper()
	_, code, message := h.call(who, method, params)
	if code != want {
		h.t.Errorf("%s: code %q, want %q", method, code, want)
	}
	return message
}

// m25s6Params are the params of a call; extra holds pairs of a name and a value.
func m25s6Params(scope agent.Scope, extra ...string) map[string]any {
	p := map[string]any{"agent": m25s6AgentID, "scope": string(scope)}
	if scope == agent.ScopeProject {
		p["project_id"] = m25s4Project
	}
	for i := 0; i+1 < len(extra); i += 2 {
		p[extra[i]] = extra[i+1]
	}
	return p
}

func m25s6Skill(name string) string {
	return "---\nname: " + name + "\ndescription: A skill.\n---\nDo it.\n"
}

// The role table of SPEC 4.6: a member's own configuration is for every member and above,
// a project's for every member and above with access to it, and a viewer gets nothing.
func TestF21_B_theRoleTableOfTheFourMethods(t *testing.T) {
	h := m25s6New(t)
	callers := []struct {
		name            string
		role            rpc.Role
		access          bool
		global, project bool
	}{
		{"owner", rpc.RoleOwner, false, true, true},
		{"admin", rpc.RoleAdmin, false, true, true},
		{"member", rpc.RoleMember, true, true, true},
		{"member without the project", rpc.RoleMember, false, true, false},
		{"viewer", rpc.RoleViewer, true, false, false},
	}
	// One committed skill for each caller to delete, so that no change waits for another.
	for i := range callers {
		name := "old" + strconv.Itoa(i)
		h.commitOnMain(".agent/skills/"+name+"/SKILL.md", m25s6Skill(name))
	}
	for i, c := range callers {
		who, folder := h.who(c.role, c.access)
		if c.role != rpc.RoleViewer {
			m25s3Put(t, filepath.Join(folder, "rules", "old.md"), "old")
		}
		for _, scope := range []agent.Scope{agent.ScopeGlobal, agent.ScopeProject} {
			allowed, stale := c.global, "rule:old"
			fresh, content := "rule:new", "new"
			if scope == agent.ScopeProject {
				allowed, stale = c.project, "skill:old"+strconv.Itoa(i)
				fresh, content = "skill:new"+strconv.Itoa(i), m25s6Skill("new"+strconv.Itoa(i))
			}
			want := "permission_denied"
			if allowed {
				want = ""
			}
			for _, m := range []struct {
				method string
				params map[string]any
			}{
				{"agent.config.list", m25s6Params(scope)},
				{"agent.config.read", m25s6Params(scope, "id", "instructions")},
				{"agent.config.write", m25s6Params(scope, "id", fresh, "content", content)},
				{"agent.config.delete", m25s6Params(scope, "id", stale)},
			} {
				_, code, message := h.call(who, m.method, m.params)
				if code != want {
					t.Errorf("%s, %s scope, %s: code %q (%s), want %q", c.name, scope, m.method, code, message, want)
				}
			}
		}
	}
}

func TestF21_B_theGlobalScopeIsTheCallersOwn(t *testing.T) {
	h := m25s6New(t)
	owner, ownerDir := h.who(rpc.RoleOwner, false)
	admin, adminDir := h.who(rpc.RoleAdmin, false)
	h.ok(owner, "agent.config.write", m25s6Params(agent.ScopeGlobal, "id", "instructions", "content", "owner"), nil)
	var read readResult
	h.ok(admin, "agent.config.read", m25s6Params(agent.ScopeGlobal, "id", "instructions"), &read)
	if read.Content != "" || read.Etag != missingEtag {
		t.Error("an admin reads another member's file")
	}
	// No param names another member.
	h.refused(admin, "agent.config.read",
		m25s6Params(agent.ScopeGlobal, "id", "instructions", "member_id", owner.member), "invalid_argument")
	m25s3Holds(t, filepath.Join(ownerDir, "guide.md"), "owner")
	if _, err := os.Stat(filepath.Join(adminDir, "guide.md")); !os.IsNotExist(err) {
		t.Error("a read made a file")
	}
}

func TestF21_B_writeAnswersAndTakesTheEtag(t *testing.T) {
	h := m25s6New(t)
	who, _ := h.who(rpc.RoleMember, true)
	raw, code, _ := h.call(who, "agent.config.write", m25s6Params(agent.ScopeGlobal, "id", "instructions", "content", "one"))
	if code != "" || !strings.Contains(string(raw), `"landing_id":null`) {
		t.Fatalf("a global write: code %q, a null landing %t", code, strings.Contains(string(raw), `"landing_id":null`))
	}
	h.refused(who, "agent.config.write",
		m25s6Params(agent.ScopeGlobal, "id", "instructions", "content", "two", "if_match", missingEtag), "conflict")

	var read readResult
	h.ok(who, "agent.config.read", m25s6Params(agent.ScopeProject, "id", "instructions"), &read)
	h.refused(who, "agent.config.write",
		m25s6Params(agent.ScopeProject, "id", "instructions", "content", "next\n", "if_match", projectMissingEtag), "conflict")
	var written Written
	h.ok(who, "agent.config.write",
		m25s6Params(agent.ScopeProject, "id", "instructions", "content", "next\n", "if_match", read.Etag), &written)
	if written.LandingID == nil || written.Etag == read.Etag {
		t.Error("a project write has no landing or no new etag")
	}
}

func TestF21_4_brokenSettingsAreRefusedAndTheFileIsUnchanged(t *testing.T) {
	const broken = "{\n\t\"permissions\": {,}\n}"
	const where = "Line 2, column 18:"
	const whole = `{"model":"x"}`
	h := m25s6New(t)
	who, folder := h.who(rpc.RoleOwner, true)
	p := filepath.Join(folder, "prefs.json")
	m25s3Put(t, p, whole)
	h.commitOnMain(".agent/settings.json", whole)
	before := h.git("rev-parse", "main")

	for _, scope := range []agent.Scope{agent.ScopeGlobal, agent.ScopeProject} {
		message := h.refused(who, "agent.config.write",
			m25s6Params(scope, "id", "settings", "content", broken), "invalid_argument")
		if !strings.HasPrefix(message, where) {
			t.Errorf("%s: the refusal says %q, want %q first", scope, message, where)
		}
	}
	m25s3Holds(t, p, whole)
	if h.git("rev-parse", "main") != before {
		t.Error("the default branch moved")
	}
	h.wantLeft(0)
	h.clean()
	if len(h.audit.entries) != 0 {
		t.Errorf("%d audit entries for refused saves", len(h.audit.entries))
	}
}

func TestF21_B_onlyAChangeOfHooksIsAudited(t *testing.T) {
	const hooks = `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"true"}]}]}}`
	h := m25s6New(t)
	who, _ := h.who(rpc.RoleMember, true)
	write := func(file, content string, want int) {
		t.Helper()
		h.ok(who, "agent.config.write", m25s6Params(agent.ScopeGlobal, "id", file, "content", content), nil)
		if got := len(h.audit.entries); got != want {
			t.Fatalf("after writing %s: %d audit entries, want %d", file, got, want)
		}
	}
	write("instructions", "text", 0)
	write("rule:style", "text", 0)
	write("settings", `{"model":"x"}`, 0)
	write("settings", hooks, 1)
	write("settings", hooks, 1)
	write("settings", "{}", 2)
	for _, e := range h.audit.entries {
		if e.Action != "agent.config" || e.MemberID != who.member || e.DeviceID != "device" ||
			e.Target != "settings" || e.Detail["changed"] != "hooks" || len(e.Detail) != 1 {
			t.Errorf("entry = %s by %s on %s", e.Action, e.MemberID, e.Target)
		}
	}
	h.ok(who, "agent.config.write", m25s6Params(agent.ScopeProject, "id", "settings", "content", hooks), nil)
	if got := len(h.audit.entries); got != 3 {
		t.Errorf("a project's hooks: %d audit entries, want 3", got)
	}
}

func TestF21_B_managedFileIsReadOnly(t *testing.T) {
	const content = `{"model":"managed"}`
	h := m25s6New(t)
	who, _ := h.who(rpc.RoleMember, true)
	list := func() []File {
		t.Helper()
		var res listResult
		h.ok(who, "agent.config.list", m25s6Params(agent.ScopeGlobal), &res)
		return res.Files
	}
	isManaged := func(f File) bool { return f.ID == string(KindManaged) }

	if slices.ContainsFunc(list(), isManaged) {
		t.Error("a file that does not exist is listed")
	}
	h.refused(who, "agent.config.read", m25s6Params(agent.ScopeGlobal, "id", "managed"), "not_found")

	p := filepath.Join(h.agent.managed, m25s6Managed)
	m25s3Put(t, p, content)
	files := list()
	i := slices.IndexFunc(files, isManaged)
	if i < 0 || !files[i].Exists || files[i].Path != filepath.ToSlash(p) {
		t.Fatalf("the organisation's file is not listed as it should be: %+v", files)
	}
	var read readResult
	h.ok(who, "agent.config.read", m25s6Params(agent.ScopeGlobal, "id", "managed"), &read)
	if read.Content != content || read.Etag == "" {
		t.Error("the organisation's file cannot be read")
	}
	for method, params := range map[string]map[string]any{
		"agent.config.write":  m25s6Params(agent.ScopeGlobal, "id", "managed", "content", "{}"),
		"agent.config.delete": m25s6Params(agent.ScopeGlobal, "id", "managed"),
	} {
		if message := h.refused(who, method, params, "permission_denied"); !strings.Contains(message, "organisation") {
			t.Errorf("%s: the refusal gives no reason: %q", method, message)
		}
	}
	m25s3Holds(t, p, content)
	for method, params := range map[string]map[string]any{
		"agent.config.read":   m25s6Params(agent.ScopeProject, "id", "managed"),
		"agent.config.write":  m25s6Params(agent.ScopeProject, "id", "managed", "content", "{}"),
		"agent.config.delete": m25s6Params(agent.ScopeProject, "id", "managed"),
	} {
		h.refused(who, method, params, "invalid_argument")
	}
}

func TestF21_B_refusedIdsAndAgents(t *testing.T) {
	h := m25s6New(t)
	who, _ := h.who(rpc.RoleOwner, true)
	h.refused(who, "agent.config.read", m25s6Params(agent.ScopeGlobal, "id", "mcp"), "invalid_argument")
	h.refused(who, "agent.config.write", m25s6Params(agent.ScopeGlobal, "id", "mcp", "content", "{}"), "invalid_argument")
	h.refused(who, "agent.config.read", m25s6Params(agent.ScopeGlobal, "id", "rule:../x"), "invalid_argument")
	params := m25s6Params(agent.ScopeGlobal)
	params["agent"] = "another-agent"
	h.refused(who, "agent.config.list", params, "agent_missing")
}

func TestF21_B_aFileTooLargeForOneAnswerIsRefused(t *testing.T) {
	h := m25s6New(t)
	who, folder := h.who(rpc.RoleOwner, true)
	m25s3Put(t, filepath.Join(folder, "guide.md"), strings.Repeat("a", 70_000))
	h.refused(who, "agent.config.read", m25s6Params(agent.ScopeGlobal, "id", "instructions"), "invalid_argument")
}

func TestF21_B_withTheSwitchOffEveryMethodIsUnavailable(t *testing.T) {
	h := m25s6New(t)
	who, folder := h.who(rpc.RoleOwner, true)
	p := filepath.Join(folder, "rules", "style.md")
	m25s3Put(t, p, "keep")
	// Register reads the switches of the service, so a second router is needed.
	quiet := slog.New(slog.DiscardHandler)
	h.s.cfg.Features = feature.New([]string{string(feature.Landing), string(feature.Sessions)}, quiet)
	h.router = rpc.NewRouter(quiet)
	h.s.Register(h.router)
	for _, scope := range []agent.Scope{agent.ScopeGlobal, agent.ScopeProject} {
		for method, params := range map[string]map[string]any{
			"agent.config.list":   m25s6Params(scope),
			"agent.config.read":   m25s6Params(scope, "id", "instructions"),
			"agent.config.write":  m25s6Params(scope, "id", "instructions", "content", "new"),
			"agent.config.delete": m25s6Params(scope, "id", "rule:style"),
		} {
			h.refused(who, method, params, "unavailable")
		}
	}
	m25s3Holds(t, p, "keep")
	if _, err := os.Stat(filepath.Join(folder, "guide.md")); !os.IsNotExist(err) {
		t.Error("a file was written with the switch off")
	}
	h.wantLeft(0)
}
