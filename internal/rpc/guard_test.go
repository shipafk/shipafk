package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
)

// Tests for M3 slice S15b: PROTOCOL.md section 6.2 step 5 (scope resolvers),
// the guards of SPEC 4.6 object rules and the EVENT-AUDIENCE types, black-box
// through Router.Serve where the protocol defines the behaviour.

const (
	s15bProjectA = s15ProjectID
	s15bProjectB = "01J0000000000000000000000E"
	s15bSessionA = "550e8400-e29b-41d4-a716-446655440000" // belongs to project A
	s15bSessionB = "6ba7b810-9dad-41d1-80b4-00c04fd430c8" // belongs to project B
	s15bDeviceMe = "01J0000000000000000000000F"
	s15bDeviceMy = "01J0000000000000000000000G" // a second device of the caller
	s15bDeviceX  = "01J0000000000000000000000H" // a device of another member
)

// s15bCaller is a Caller with a fixed role, identity and project_access rows.
type s15bCaller struct {
	role     Role
	pairing  bool
	revoked  bool
	member   string
	device   string
	projects map[string]bool
}

func (c *s15bCaller) Pairing() bool                   { return c.pairing }
func (c *s15bCaller) Role() Role                      { return c.role }
func (c *s15bCaller) Revoked() bool                   { return c.revoked }
func (c *s15bCaller) MemberID() string                { return c.member }
func (c *s15bCaller) DeviceID() string                { return c.device }
func (c *s15bCaller) HasProjectAccess(id string) bool { return c.projects[id] }

var _ Caller = (*s15bCaller)(nil)

// s15bAs is the member "m-self" on device s15bDeviceMe with access rows for projects.
func s15bAs(role Role, projects ...string) *s15bCaller {
	c := &s15bCaller{role: role, member: "m-self", device: s15bDeviceMe, projects: map[string]bool{}}
	for _, p := range projects {
		c.projects[p] = true
	}
	return c
}

// s15bRouter has resolvers for project_id (itself) and session_id (A and B).
func s15bRouter() *Router {
	r := s15Router()
	r.SetResolver("project_id", func(_ context.Context, id string) (Target, error) {
		return Target{ProjectID: id}, nil
	})
	r.SetResolver("session_id", s15bSessions)
	return r
}

func s15bSessions(_ context.Context, id string) (Target, error) {
	switch id {
	case s15bSessionA:
		return Target{ProjectID: s15bProjectA, SessionID: id}, nil
	case s15bSessionB:
		return Target{ProjectID: s15bProjectB, SessionID: id}, nil
	}
	return Target{}, errors.New("no such session")
}

// s15bCount registers method through Register with guards; it counts calls.
func s15bCount(r *Router, method string, guards ...Guard) *atomic.Int64 {
	n := new(atomic.Int64)
	r.Register(method, func(context.Context, *Request) (any, error) {
		n.Add(1)
		return map[string]any{"ok": true}, nil
	}, guards...)
	return n
}

func s15bWantCalls(t *testing.T, n *atomic.Int64, want int64) {
	t.Helper()
	if got := n.Load(); got != want {
		t.Errorf("handler ran %d times, want %d", got, want)
	}
}

func s15bFsList(project, root string) string {
	return `{"project_id":"` + project + `","root":"` + root + `","path":""}`
}

func TestF11_A4_rootInProjectGuardDeniesSessionRootOfOtherProject(t *testing.T) {
	r := s15bRouter()
	list := s15bCount(r, "fs.list")
	run := s15bCount(r, "action.run")
	both := s15bAs(RoleMember, s15bProjectA, s15bProjectB)

	// A session root of project B named under project A: denied, no required_role.
	for i, p := range []*s15bCaller{both, s15bAs(RoleOwner), s15bAs(RoleViewer, s15bProjectA, s15bProjectB)} {
		id := string(rune('1' + i))
		s15WantError(t, s15Serve(t, r, p, s15Req(id, "fs.list", s15bFsList(s15bProjectA, s15bSessionB))), -32000, "permission_denied", "", id)
	}
	s15WantError(t, s15Serve(t, r, both, s15Req("10", "action.run",
		`{"project_id":"`+s15bProjectA+`","action_id":"deploy-prod","root":"`+s15bSessionB+`"}`)), -32000, "permission_denied", "", "10")
	// An unknown session id as root: denied.
	s15WantError(t, s15Serve(t, r, both, s15Req("11", "fs.list", s15bFsList(s15bProjectA, "123e4567-e89b-42d3-a456-426614174000"))), -32000, "permission_denied", "", "11")
	s15bWantCalls(t, list, 0)
	s15bWantCalls(t, run, 0)

	// Own project's session root and main pass.
	s15WantResult(t, s15Serve(t, r, both, s15Req("20", "fs.list", s15bFsList(s15bProjectA, s15bSessionA))), "20")
	s15WantResult(t, s15Serve(t, r, both, s15Req("21", "fs.list", s15bFsList(s15bProjectB, s15bSessionB))), "21")
	s15WantResult(t, s15Serve(t, r, both, s15Req("22", "fs.list", s15bFsList(s15bProjectA, "main"))), "22")
	s15WantResult(t, s15Serve(t, r, both, s15Req("23", "action.run",
		`{"project_id":"`+s15bProjectA+`","action_id":"deploy-prod","root":"`+s15bSessionA+`"}`)), "23")
	s15bWantCalls(t, list, 3)
	s15bWantCalls(t, run, 1)

	// Without a session_id resolver a session root fails closed; main still passes.
	r2 := s15Router()
	r2.SetResolver("project_id", func(_ context.Context, id string) (Target, error) { return Target{ProjectID: id}, nil })
	list2 := s15bCount(r2, "fs.list")
	s15WantError(t, s15Serve(t, r2, both, s15Req("30", "fs.list", s15bFsList(s15bProjectA, s15bSessionA))), -32000, "permission_denied", "", "30")
	s15WantResult(t, s15Serve(t, r2, both, s15Req("31", "fs.list", s15bFsList(s15bProjectA, "main"))), "31")
	s15bWantCalls(t, list2, 1)
}

// The schema makes root optional on action.list, the only method with a root that may leave
// it out. Project access is checked all the same, and a named root as everywhere.
func TestF23_A4_actionListAloneMayLeaveOutItsRoot(t *testing.T) {
	r := s15bRouter()
	list := s15bCount(r, "action.list")
	bare := func(project string) string { return `{"project_id":"` + project + `"}` }
	rooted := func(root string) string { return `{"project_id":"` + s15bProjectA + `","root":` + root + `}` }

	var calls int64
	for _, role := range []Role{RoleViewer, RoleMember} {
		p := s15bAs(role, s15bProjectA)
		s15WantResult(t, s15Serve(t, r, p, s15Req("1", "action.list", bare(s15bProjectA))), "1")
		s15WantError(t, s15Serve(t, r, p, s15Req("2", "action.list", bare(s15bProjectB))), -32000, "permission_denied", "", "2")
		s15WantResult(t, s15Serve(t, r, p, s15Req("3", "action.list", rooted(`"main"`))), "3")
		s15WantResult(t, s15Serve(t, r, p, s15Req("4", "action.list", rooted(`"`+s15bSessionA+`"`))), "4")
		calls += 3
		s15bWantCalls(t, list, calls)
	}

	// A session of another project and an unknown one are refused, also to a caller with
	// access to both projects.
	both := s15bAs(RoleMember, s15bProjectA, s15bProjectB)
	for _, root := range []string{s15bSessionB, "123e4567-e89b-42d3-a456-426614174000"} {
		s15WantError(t, s15Serve(t, r, both, s15Req("5", "action.list", rooted(`"`+root+`"`))), -32000, "permission_denied", "", "5")
	}
	// Neither null nor the empty string is a root: the schema check refuses both first.
	for _, root := range []string{`null`, `""`} {
		s15WantError(t, s15Serve(t, r, both, s15Req("6", "action.list", rooted(root))), -32602, "invalid_argument", "", "6")
	}
	s15bWantCalls(t, list, calls)

	// Every other method with a root still needs it. The schema refuses such params before
	// step 5, so step 5 is asked directly.
	info := MethodInfo{Name: "fs.list", Scope: ScopeProject, ScopeKey: "project_id", HasRoot: true}
	req := &Request{Params: json.RawMessage(bare(s15bProjectA)), Principal: both}
	if err := r.access(t.Context(), info, req); err == nil {
		t.Error("fs.list without a root: step 5 allowed, want a denial")
	}
}

func TestF27_B_projectAccessOwnerAdminAllMemberViewerGranted(t *testing.T) {
	cases := []struct {
		name string
		p    Principal
		ok   bool
	}{
		{"owner without rows", s15bAs(RoleOwner), true},
		{"admin without rows", s15bAs(RoleAdmin), true},
		{"member granted", s15bAs(RoleMember, s15bProjectA), true},
		{"viewer granted", s15bAs(RoleViewer, s15bProjectA), true},
		{"member other project", s15bAs(RoleMember, s15bProjectB), false},
		{"viewer other project", s15bAs(RoleViewer, s15bProjectB), false},
		{"member no rows", s15bAs(RoleMember), false},
		{"no role", s15bAs(0, s15bProjectA), false},
		{"member not a Caller", s15Device(RoleMember), false},
		{"viewer not a Caller", s15Device(RoleViewer), false},
	}
	for _, c := range cases {
		err := ProjectAccess(c.p, s15bProjectA)
		if c.ok {
			if err != nil {
				t.Errorf("%s: ProjectAccess = %v, want nil", c.name, err)
			}
			continue
		}
		var e *Error
		if !errors.As(err, &e) || e.Code != -32000 || e.DataCode != "permission_denied" || e.RequiredRole != "" {
			t.Errorf("%s: ProjectAccess = %#v, want permission_denied without required_role", c.name, err)
		}
	}

	// Step 5 through the router: project scope (fs.read) and session scope (session.get).
	r := s15bRouter()
	read := s15bCount(r, "fs.read")
	get := s15bCount(r, "session.get")
	readA := `{"project_id":"` + s15bProjectA + `","root":"main","path":"a.txt"}`
	getA := `{"session_id":"` + s15bSessionA + `"}`
	for _, p := range []Principal{s15bAs(RoleOwner), s15bAs(RoleAdmin), s15bAs(RoleMember, s15bProjectA), s15bAs(RoleViewer, s15bProjectA)} {
		s15WantResult(t, s15Serve(t, r, p, s15Req("1", "fs.read", readA)), "1")
		s15WantResult(t, s15Serve(t, r, p, s15Req("2", "session.get", getA)), "2")
	}
	s15bWantCalls(t, read, 4)
	s15bWantCalls(t, get, 4)
	for _, p := range []Principal{s15bAs(RoleMember, s15bProjectB), s15bAs(RoleViewer, s15bProjectB), s15Device(RoleMember)} {
		s15WantError(t, s15Serve(t, r, p, s15Req("3", "fs.read", readA)), -32000, "permission_denied", "", "3")
		s15WantError(t, s15Serve(t, r, p, s15Req("4", "session.get", getA)), -32000, "permission_denied", "", "4")
	}
	// An unknown session (resolver error) is denied for every role.
	s15WantError(t, s15Serve(t, r, s15bAs(RoleOwner), s15Req("5", "session.get", `{"session_id":"123e4567-e89b-42d3-a456-426614174000"}`)),
		-32000, "permission_denied", "", "5")
	s15bWantCalls(t, read, 4)
	s15bWantCalls(t, get, 4)
}

func TestF27_B_missingResolverOrUnknownScopeKeyDenies(t *testing.T) {
	r := s15Router() // no resolver at all
	get := s15bCount(r, "session.get")
	query := s15bCount(r, "db.query")
	decide := s15bCount(r, "approval.decide")
	for _, p := range []Principal{s15bAs(RoleOwner), s15bAs(RoleMember, s15bProjectA)} {
		s15WantError(t, s15Serve(t, r, p, s15Req("1", "session.get", `{"session_id":"`+s15bSessionA+`"}`)), -32000, "permission_denied", "", "1")
		s15WantError(t, s15Serve(t, r, p, s15Req("2", "db.query", s15Fixture(t, "db.query.params.json"))), -32000, "permission_denied", "", "2")
		s15WantError(t, s15Serve(t, r, p, s15Req("3", "approval.decide", s15Fixture(t, "approval.decide.params.allow.json"))), -32000, "permission_denied", "", "3")
	}
	s15bWantCalls(t, get, 0)
	s15bWantCalls(t, query, 0)
	s15bWantCalls(t, decide, 0)

	// Step 5 directly: server scope checks nothing; an unknown or missing key denies.
	r = s15bRouter()
	ctx := t.Context()
	if _, err := r.resolveScope(ctx, MethodInfo{Name: "x", Scope: ScopeServer}, json.RawMessage(`{}`)); err != nil {
		t.Errorf("server scope: %v, want nil", err)
	}
	tgt, err := r.resolveScope(ctx, MethodInfo{Name: "x", Scope: ScopeSession, ScopeKey: "session_id"}, json.RawMessage(`{"session_id":"`+s15bSessionB+`"}`))
	if err != nil || tgt.ProjectID != s15bProjectB || tgt.SessionID != s15bSessionB {
		t.Errorf("session scope: %+v, %v; want project B and the session", tgt, err)
	}
	deny := []struct {
		name   string
		info   MethodInfo
		params string
	}{
		{"unknown key", MethodInfo{Name: "x", Scope: ScopeProject, ScopeKey: "widget_id"}, `{"widget_id":"` + s15bProjectA + `"}`},
		{"empty key", MethodInfo{Name: "x", Scope: ScopeProject}, `{"project_id":"` + s15bProjectA + `"}`},
		{"unset scope", MethodInfo{Name: "x", ScopeKey: "project_id"}, `{"project_id":"` + s15bProjectA + `"}`},
		{"member absent", MethodInfo{Name: "x", Scope: ScopeProject, ScopeKey: "project_id"}, `{}`},
		{"member null", MethodInfo{Name: "x", Scope: ScopeProject, ScopeKey: "project_id"}, `{"project_id":null}`},
		{"member not a string", MethodInfo{Name: "x", Scope: ScopeSession, ScopeKey: "session_id"}, `{"session_id":7}`},
		{"resolver error", MethodInfo{Name: "x", Scope: ScopeSession, ScopeKey: "session_id"}, `{"session_id":"123e4567-e89b-42d3-a456-426614174000"}`},
	}
	for _, d := range deny {
		if _, err := r.resolveScope(ctx, d.info, json.RawMessage(d.params)); err == nil {
			t.Errorf("%s: step 5 allowed, want a denial", d.name)
		}
	}
}

func TestF27_B_ownDeviceAndListFilterGuards(t *testing.T) {
	owners := map[string]string{s15bDeviceMe: "m-self", s15bDeviceMy: "m-self", s15bDeviceX: "m-other"}
	memberOf := func(_ context.Context, id string) (string, error) {
		if m, ok := owners[id]; ok {
			return m, nil
		}
		return "", errors.New("no such device")
	}
	r := s15bRouter()
	revoke := s15bCount(r, "device.revoke", OwnDevice(memberOf))
	dev := func(id string) string { return `{"device_id":"` + id + `"}` }

	for _, role := range []Role{RoleViewer, RoleMember, RoleAdmin, RoleOwner} {
		p := s15bAs(role)
		s15WantResult(t, s15Serve(t, r, p, s15Req("1", "device.revoke", dev(s15bDeviceMe))), "1") // self-revoke
		s15WantResult(t, s15Serve(t, r, p, s15Req("2", "device.revoke", dev(s15bDeviceMy))), "2")
		s15WantError(t, s15Serve(t, r, p, s15Req("3", "device.revoke", dev(s15bDeviceX))), -32000, "permission_denied", "", "3")
	}
	s15WantError(t, s15Serve(t, r, s15bAs(RoleOwner), s15Req("4", "device.revoke", dev("01J0000000000000000000000J"))), -32000, "permission_denied", "", "4")
	s15WantError(t, s15Serve(t, r, s15Device(RoleOwner), s15Req("5", "device.revoke", dev(s15bDeviceMe))), -32000, "permission_denied", "", "5")
	s15bWantCalls(t, revoke, 8)

	// terminal.list is server scope (TERMINAL-LIST): a named project must be accessible; null lists what the caller may see.
	tl := s15bCount(r, "terminal.list", ListFilter)
	proj := func(id string) string { return `{"project_id":"` + id + `"}` }
	member := s15bAs(RoleMember, s15bProjectA)
	s15WantResult(t, s15Serve(t, r, member, s15Req("10", "terminal.list", proj(s15bProjectA))), "10")
	s15WantResult(t, s15Serve(t, r, member, s15Req("11", "terminal.list", `{"project_id":null}`)), "11")
	s15WantError(t, s15Serve(t, r, member, s15Req("12", "terminal.list", proj(s15bProjectB))), -32000, "permission_denied", "", "12")
	s15WantError(t, s15Serve(t, r, s15Device(RoleMember), s15Req("13", "terminal.list", proj(s15bProjectA))), -32000, "permission_denied", "", "13")
	s15WantResult(t, s15Serve(t, r, s15bAs(RoleAdmin), s15Req("14", "terminal.list", proj(s15bProjectB))), "14")
	s15bWantCalls(t, tl, 3)

	sl := s15bCount(r, "session.list", ListFilter)
	s15WantResult(t, s15Serve(t, r, member, s15Req("20", "session.list", s15Fixture(t, "session.list.params.json"))), "20")
	s15WantError(t, s15Serve(t, r, member, s15Req("21", "session.list", `{"project_id":"`+s15bProjectB+`","states":[]}`)), -32000, "permission_denied", "", "21")
	s15bWantCalls(t, sl, 1)

	// A guard never runs for a caller the role check already denied.
	s15WantError(t, s15Serve(t, r, s15bAs(RoleViewer, s15bProjectA), s15Req("30", "terminal.list", proj(s15bProjectA))), -32000, "permission_denied", "member", "30")
	s15bWantCalls(t, tl, 3)
}

func TestF02_B_notifierAudienceKindsPerEventAudience(t *testing.T) {
	var _ Notifier = s15bNotifier{}
	kinds := []AudienceKind{AudienceProject, AudienceAdmins, AudienceMember, AudienceMemberAndAdmins, AudienceDeviceAndAdmins}
	seen := map[AudienceKind]bool{}
	for _, k := range kinds {
		if k == 0 || seen[k] {
			t.Errorf("audience kind %d is zero or repeated", k)
		}
		seen[k] = true
	}

	owner, admin := s15bAs(RoleOwner), s15bAs(RoleAdmin)
	owner.member, admin.member = "m-owner", "m-admin"
	memberA := s15bAs(RoleMember, s15bProjectA) // m-self, device Me
	memberA2 := s15bAs(RoleMember, s15bProjectA)
	memberA2.device = s15bDeviceMy // m-self, second device
	viewerA := s15bAs(RoleViewer, s15bProjectA)
	viewerA.member, viewerA.device = "m-viewer", s15bDeviceX
	memberB := s15bAs(RoleMember, s15bProjectB)
	memberB.member, memberB.device = "m-other", "01J0000000000000000000000K"
	pairing := &s15bCaller{pairing: true, projects: map[string]bool{}}

	type row struct {
		a    Audience
		want map[*s15bCaller]bool
	}
	rows := []row{
		{Audience{Kind: AudienceProject, ProjectID: s15bProjectA}, map[*s15bCaller]bool{owner: true, admin: true, memberA: true, memberA2: true, viewerA: true}},
		{Audience{Kind: AudienceAdmins}, map[*s15bCaller]bool{owner: true, admin: true}},
		{Audience{Kind: AudienceMember, MemberID: "m-self"}, map[*s15bCaller]bool{memberA: true, memberA2: true}},
		{Audience{Kind: AudienceMemberAndAdmins, MemberID: "m-self"}, map[*s15bCaller]bool{owner: true, admin: true, memberA: true, memberA2: true}},
		{Audience{Kind: AudienceDeviceAndAdmins, DeviceID: s15bDeviceMy}, map[*s15bCaller]bool{owner: true, admin: true, memberA2: true}},
		{Audience{}, map[*s15bCaller]bool{}},
	}
	all := map[string]*s15bCaller{"owner": owner, "admin": admin, "memberA": memberA, "memberA2": memberA2, "viewerA": viewerA, "memberB": memberB, "pairing": pairing}
	for _, rw := range rows {
		for name, c := range all {
			if got := rw.a.Includes(c); got != rw.want[c] {
				t.Errorf("audience kind %d: Includes(%s) = %v, want %v", rw.a.Kind, name, got, rw.want[c])
			}
		}
	}
}

type s15bNotifier struct{}

func (s15bNotifier) Notify(context.Context, string, any, Audience) {}
