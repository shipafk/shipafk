package github

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/session"
)

const (
	hProject = "01J0000000000000000000000C"
	hSession = "550e8400-e29b-41d4-a716-446655440000"
)

type hCaller struct {
	member string
	role   rpc.Role
	access bool
}

func (hCaller) Pairing() bool                  { return false }
func (c hCaller) Role() rpc.Role               { return c.role }
func (hCaller) Revoked() bool                  { return false }
func (c hCaller) MemberID() string             { return c.member }
func (hCaller) DeviceID() string               { return "d" }
func (c hCaller) HasProjectAccess(string) bool { return c.access }

var (
	hViewer   = hCaller{memberA, rpc.RoleViewer, true}
	hMember   = hCaller{memberA, rpc.RoleMember, true}
	hAdmin    = hCaller{memberA, rpc.RoleAdmin, false}
	hOwner    = hCaller{memberA, rpc.RoleOwner, false}
	hOutsider = hCaller{memberA, rpc.RoleMember, false}
	hStranger = hCaller{stranger, rpc.RoleMember, true}
)

// hRig serves the methods through the real router, with the stub gh.
type hRig struct {
	*ghRig
	router   *rpc.Router
	archived bool
}

// newHRig has one project and one session of the member owner.
func newHRig(t *testing.T, owner string, features ...string) *hRig {
	t.Helper()
	h := &hRig{ghRig: newGhRig(t, testRemote)}
	quiet := slog.New(slog.DiscardHandler)
	h.s.cfg.Features = feature.New(features, quiet)
	h.s.cfg.Sessions = landSessions{v: session.Session{ID: hSession, ProjectID: hProject, MemberID: owner}}
	h.s.cfg.Projects = func(context.Context, string) (Project, error) {
		return Project{ID: hProject, Dir: h.repo, DefaultBranch: "main", Landing: ModeName, Archived: h.archived}, nil
	}
	t.Cleanup(func() { _ = h.s.Close() })
	h.router = rpc.NewRouter(quiet)
	h.router.SetResolver("project_id", func(_ context.Context, id string) (rpc.Target, error) {
		return rpc.Target{ProjectID: id}, nil
	})
	h.router.SetResolver("session_id", func(_ context.Context, id string) (rpc.Target, error) {
		return rpc.Target{ProjectID: hProject, SessionID: id}, nil
	})
	h.s.Register(h.router)
	return h
}

// call returns the result, or the data code and the message of the refusal.
func (h *hRig) call(who hCaller, method string, params map[string]any) (result, code, message string) {
	h.t.Helper()
	msg, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		h.t.Fatal(err)
	}
	var a struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
			Data    struct {
				Code string `json:"code"`
			} `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal(h.router.Serve(context.Background(), who, msg), &a); err != nil {
		h.t.Fatal(err)
	}
	if a.Error != nil {
		return "", a.Error.Data.Code, a.Error.Message
	}
	return string(a.Result), "", ""
}

type hMethod struct {
	name   string
	writes bool
	params map[string]any
	reply  string // what the stub gh prints
}

func hMethods() []hMethod {
	project := func(more ...any) map[string]any {
		p := map[string]any{"project_id": hProject}
		for i := 0; i+1 < len(more); i += 2 {
			p[more[i].(string)] = more[i+1]
		}
		return p
	}
	const run = `{"databaseId":1,"name":"ci","status":"completed","conclusion":"success","jobs":[]}`
	return []hMethod{
		{"github.pr.list", false, project(), `[]`},
		{"github.pr.get", false, project("number", 42), pullPlain},
		{"github.pr.create", true, map[string]any{"session_id": hSession, "title": "a", "body": ""}, ""},
		{"github.pr.review", true, project("number", 42, "event", "approve", "body", nil), ""},
		{"github.pr.files", false, project("number", 42), `{"headRefOid":"aaa111"}`},
		{"github.pr.threads", false, project("number", 42), `{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[]}}}}}`},
		{"github.pr.thread.reply", true, project("number", 42, "thread_id", "T1", "body", "ok"), ""},
		{"github.pr.thread.resolve", true, project("number", 42, "thread_id", "T1", "resolved", true), ""},
		{"github.pr.merge", true, project("number", 42, "method", "squash"), ""},
		{"github.pr.update_branch", true, project("number", 42), ""},
		{"github.runs.list", false, project("branch", nil), `[]`},
		{"github.runs.get", false, project("run_id", 1), run},
		{"github.runs.rerun", true, project("run_id", 1), run},
	}
}

// SPEC 4.6: viewers read, members and above change, and nobody reaches a project without
// access to it. The project is archived, so that an allowed change stops before gh.
func TestF20_theRoleTable(t *testing.T) {
	h := newHRig(t, memberA, "github", "landing")
	h.archived = true
	methods := hMethods()
	if len(methods) != 13 {
		t.Fatalf("%d methods", len(methods))
	}
	for _, m := range methods {
		h.reply(stubReply{Stdout: m.reply})
		allowed := ""
		if m.writes {
			allowed = "failed_precondition"
		}
		viewer := allowed
		if m.writes {
			viewer = "permission_denied"
		}
		for _, c := range []struct {
			name string
			who  hCaller
			want string
		}{
			{"viewer", hViewer, viewer},
			{"member", hMember, allowed},
			{"admin", hAdmin, allowed},
			{"owner", hOwner, allowed},
			{"member without access", hOutsider, "permission_denied"},
		} {
			_, code, message := h.call(c.who, m.name, m.params)
			// The one reply of the stub is the pull request, not the list of files that is asked next.
			if m.name == "github.pr.files" && code == "unavailable" && message == errPullAnswer.Message {
				code = ""
			}
			if code != c.want {
				t.Errorf("%s as %s: code %q, want %q", m.name, c.name, code, c.want)
			}
		}
	}
}

func TestF20_anArchivedProjectIsReadButNotChanged(t *testing.T) {
	h := newHRig(t, memberA, "github", "landing")
	h.archived = true
	for _, m := range hMethods() {
		if !m.writes {
			continue
		}
		_, code, message := h.call(hMember, m.name, m.params)
		if code != "failed_precondition" || message != errArchived.Message {
			t.Errorf("%s: code %q, message %q", m.name, code, message)
		}
	}
	if len(h.calls()) != 0 {
		t.Error("gh was started")
	}
}

func TestF20_4_changingNeedsAConnectedAccount(t *testing.T) {
	h := newHRig(t, stranger, "github", "landing")
	for _, m := range hMethods() {
		if !m.writes {
			continue
		}
		if _, code, _ := h.call(hStranger, m.name, m.params); code != "integration_missing" {
			t.Errorf("%s: code %q", m.name, code)
		}
	}
	if len(h.calls()) != 0 {
		t.Error("gh was started")
	}
}

func TestF20_theSwitchesRefuse(t *testing.T) {
	off := newHRig(t, memberA, "landing")
	for _, m := range hMethods() {
		if _, code, _ := off.call(hMember, m.name, m.params); code != "unavailable" {
			t.Errorf("GitHub off, %s: code %q", m.name, code)
		}
	}
	if len(off.calls()) != 0 {
		t.Error("gh was started")
	}

	noQueue := newHRig(t, memberA, "github")
	for _, m := range hMethods() {
		if m.name != "github.pr.create" && m.name != "github.pr.update_branch" {
			continue
		}
		if _, code, _ := noQueue.call(hMember, m.name, m.params); code != "unavailable" {
			t.Errorf("landing off, %s: code %q", m.name, code)
		}
	}
	noQueue.reply(stubReply{Stdout: `[]`})
	if _, code, _ := noQueue.call(hMember, "github.runs.list", map[string]any{"project_id": hProject, "branch": nil}); code != "" {
		t.Errorf("landing off, github.runs.list: code %q", code)
	}
}

func TestF20_theResultsAsTheSchemaHasThem(t *testing.T) {
	h := newHRig(t, memberA, "github", "landing")
	methods := map[string]hMethod{}
	for _, m := range hMethods() {
		methods[m.name] = m
	}
	for _, c := range []struct{ method, want string }{
		{"github.pr.list", `{"pull_requests":[]}`},
		{"github.runs.list", `{"runs":[]}`},
		{"github.runs.get", `{"run":{"id":1,"name":"ci","status":"completed","conclusion":"success","log_tail":null}}`},
		{"github.pr.review", `{}`},
		{"github.runs.rerun", `{}`},
	} {
		m := methods[c.method]
		h.reply(stubReply{Stdout: m.reply})
		got, code, _ := h.call(hMember, m.name, m.params)
		if code != "" || got != c.want {
			t.Errorf("%s: code %q, result %s", c.method, code, got)
		}
	}
	// A comment needs a body.
	params := map[string]any{"project_id": hProject, "number": 42, "event": "comment", "body": nil}
	if _, code, _ := h.call(hMember, "github.pr.review", params); code != "invalid_argument" {
		t.Errorf("a comment without a body: code %q", code)
	}
}

func TestF20_2_aMergeHereLooksAtOnce(t *testing.T) {
	h := newHRig(t, memberA, "github", "landing")
	forced := func() bool {
		st := h.s.landState()
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.forced[hProject]
	}
	merge := map[string]any{"project_id": hProject, "number": 42, "method": "squash"}
	if _, code, _ := h.call(hMember, "github.pr.merge", merge); code != "conflict" {
		t.Errorf("a merge of a pull request that was not opened: code %q", code)
	}
	if forced() {
		t.Error("a refused merge asked for a look")
	}

	h.reply(stubReply{Stdout: pullPlain})
	if _, code, _ := h.call(hMember, "github.pr.get", map[string]any{"project_id": hProject, "number": 42}); code != "" {
		t.Fatalf("github.pr.get: code %q", code)
	}
	h.reply(stubReply{Stdout: `{"state":"MERGED","mergeCommit":{"oid":"abc123"}}`})
	got, code, _ := h.call(hMember, "github.pr.merge", merge)
	if code != "" || got != `{"merged":true,"sha":"abc123"}` {
		t.Errorf("code %q, result %s", code, got)
	}
	if !forced() {
		t.Error("the entry waits for the next look")
	}
}
