package rpc

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// Tests for F-27 AC1, gate-level half (M3 slice S07): PROTOCOL.md section 6.2
// steps 2 (method known, else -32601) and 3 (connection state and x-min-role)
// for every SPEC 6.2 method in every connection state. The full AC1 with
// handler outcomes and object rules is M6.

// f27MinRoles is SPEC 4.6 per method in x-min-role form. The rows are copied
// from the independent M0 oracle protocol/cmd/schema/c3b_test.go (the approved
// design table), never derived from the schemas or from the generated table.
const f27MinRoles = `
hello viewer
server.status admin
server.update.start admin
server.packages.get admin
server.packages.set owner
server.restart owner
pair.complete pairing
auth.challenge viewer
device.list viewer
device.revoke viewer
device.push.register viewer
device.invite viewer
member.list admin
member.invite admin
member.update admin
member.remove admin
member.profile.get viewer
member.profile.set member
notify.settings.get viewer
notify.settings.set viewer
audit.list admin
project.list viewer
project.create admin
project.get viewer
project.update admin
project.archive admin
project.restore admin
fs.list viewer
fs.read viewer
fs.write member
fs.write.begin member
fs.mkdir member
fs.rename member
fs.delete member
fs.search viewer
fs.upload.begin member
fs.download.begin viewer
terminal.list member
terminal.open member
terminal.attach viewer
terminal.resize member
terminal.close member
agent.auth.status member
agent.auth.login.start member
agent.config.list member
agent.config.read member
agent.config.write member
agent.config.delete member
session.start member
session.list viewer
session.get viewer
session.events viewer
session.event.blob viewer
session.attach.begin member
session.prompt member
session.interrupt member
session.end member
session.resume member
session.rename member
session.worktree.remove member
approval.decide member
git.status viewer
git.diff viewer
git.stage member
git.unstage member
git.discard member
git.commit member
git.log viewer
git.branches viewer
git.branch.create member
git.checkout member
git.fetch member
git.pull member
git.push member
landing.enqueue member
landing.list viewer
landing.cancel member
landing.retry member
landing.resolution.approve member
landing.continue member
github.pr.list viewer
github.pr.get viewer
github.pr.create member
github.pr.review member
github.pr.merge member
github.pr.update_branch member
github.runs.list viewer
github.runs.get viewer
github.runs.rerun member
github.repos.list member
env.files member
env.get member
env.reveal member
env.set member
env.unset member
env.history member
env.restore member
action.list viewer
action.run member
action.cancel member
action.runs viewer
service.list viewer
service.start member
service.stop member
service.restart member
preview.ports viewer
preview.dial viewer
db.connections.list viewer
db.connections.create member
db.connections.update member
db.connections.delete member
db.connections.test member
db.local.start member
db.local.stop member
db.local.status viewer
db.schema viewer
db.table.rows viewer
db.query viewer
db.query.cancel viewer
db.unlock admin
db.export member
db.import member
integration.list viewer
integration.install member
integration.connect.start member
integration.connect.submit member
integration.check member
integration.disconnect member
agent.commands member
session.configure member
session.rewind member
session.fork member
session.review member
git.changes viewer
git.changes.diff viewer
github.pr.files viewer
github.pr.threads viewer
github.pr.thread.reply member
github.pr.thread.resolve member
`

// f27Rank orders the SPEC 4.6 roles: viewer < member < admin < owner.
var f27Rank = map[string]int{"viewer": 1, "member": 2, "admin": 3, "owner": 4}

// f27State is one connection state: a pairing connection, or a device
// connection whose member has the role.
type f27State struct {
	name    string
	pairing bool
	role    Role
}

var f27States = []f27State{
	{"pairing", true, 0},
	{"viewer", false, RoleViewer},
	{"member", false, RoleMember},
	{"admin", false, RoleAdmin},
	{"owner", false, RoleOwner},
}

// f27Outcome is what a call gets: allowed, or error.code, data.code and
// data.required_role. requiredRole "*" means the value is not checked.
type f27Outcome struct {
	allowed      bool
	code         int
	dataCode     string
	requiredRole string
}

func (o f27Outcome) String() string {
	if o.allowed {
		return "allowed"
	}
	return fmt.Sprintf("%d %s required_role=%q", o.code, o.dataCode, o.requiredRole)
}

var (
	f27Allowed      = f27Outcome{allowed: true}
	f27Unlisted     = f27Outcome{code: -32601, dataCode: "permission_denied"}
	f27Unauthed     = f27Outcome{code: -32000, dataCode: "unauthenticated"}
	f27WrongConnPC  = f27Outcome{code: -32000, dataCode: "permission_denied", requiredRole: "*"}
	f27DeniedNoRole = f27Outcome{code: -32000, dataCode: "permission_denied", requiredRole: "*"}
)

func f27Table(t *testing.T) map[string]string {
	t.Helper()
	m := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(f27MinRoles), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 || (f[1] != "pairing" && f27Rank[f[1]] == 0) || m[f[0]] != "" {
			t.Fatalf("bad row in the 4.6 table: %q", line)
		}
		m[f[0]] = f[1]
	}
	return m
}

// f27Want is the 4.6 outcome of method (with x-min-role minRole) in st.
func f27Want(method, minRole string, st f27State) f27Outcome {
	switch {
	case st.pairing && method == "pair.complete":
		return f27Allowed
	case st.pairing:
		return f27Unauthed
	case minRole == "pairing":
		return f27WrongConnPC
	case f27Rank[st.name] >= f27Rank[minRole]:
		return f27Allowed
	default:
		return f27Outcome{code: -32000, dataCode: "permission_denied", requiredRole: minRole}
	}
}

// f27Got turns an Authorize result into an outcome; ok is false when a denial
// is not an *Error.
func f27Got(err error) (f27Outcome, bool) {
	if err == nil {
		return f27Allowed, true
	}
	var e *Error
	if !errors.As(err, &e) {
		return f27Outcome{dataCode: "not an *rpc.Error: " + err.Error()}, false
	}
	return f27Outcome{code: e.Code, dataCode: e.DataCode, requiredRole: e.RequiredRole}, true
}

func f27Match(got, want f27Outcome) bool {
	if want.requiredRole == "*" {
		got.requiredRole = "*"
	}
	return got == want
}

func f27Report(t *testing.T, problems []string) {
	t.Helper()
	if len(problems) == 0 {
		return
	}
	n := len(problems)
	if n > 25 {
		problems = append(problems[:25], fmt.Sprintf("... and %d more", n-25))
	}
	t.Errorf("%d mismatches:\n%s", n, strings.Join(problems, "\n"))
}

func TestF27_A1_gateLevelRoleMatrix(t *testing.T) {
	table := f27Table(t)
	if len(table) != 139 {
		t.Fatalf("the 4.6 table has %d methods, want 139", len(table))
	}
	want := slices.Sorted(func(yield func(string) bool) {
		for k := range table {
			if !yield(k) {
				return
			}
		}
	})
	got := slices.Clone(Names())
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("generated method names differ from the 4.6 table:\n got %d %v\nwant %d", len(got), got, len(want))
	}
	var problems []string
	for _, m := range want {
		for _, st := range f27States {
			w := f27Want(m, table[m], st)
			g, _ := f27Got(Authorize(m, st.pairing, st.role))
			if !f27Match(g, w) {
				problems = append(problems, fmt.Sprintf("%s as %s: got %v, want %v", m, st.name, g, w))
			}
		}
	}
	f27Report(t, problems)
}

func TestF27_A1_unlistedMethodDeniedInEveryState(t *testing.T) {
	unlisted := []string{
		"", " ", "hello ", " hello", "Hello", "HELLO", "pair.complete ", "Pair.complete",
		"pair", "pair.", "fs", "fs.", "fs.read.", ".fs.read", "fs..read", "fs.read\x00",
		"server.status.x", "session.updated", "approval.requested", "session_started",
		"rpc.request", "rpc.response", "handshake.init", "open", "relay.auth",
		"server.shutdown", "member.promote", "owner.transfer", "audit.clear",
	}
	var problems []string
	for _, m := range unlisted {
		for _, st := range f27States {
			g, _ := f27Got(Authorize(m, st.pairing, st.role))
			if !f27Match(g, f27Unlisted) {
				problems = append(problems, fmt.Sprintf("%q as %s: got %v, want %v", m, st.name, g, f27Unlisted))
			}
		}
	}
	f27Report(t, problems)
}

// The hosted methods: Viewers and Members are refused all three, and an Admin may
// read the packages but neither change them nor restart the server.
func TestF32_hostedMethodsRefuseLowerRoles(t *testing.T) {
	for _, c := range []struct {
		method  string
		refused []Role
		allowed []Role
		needs   string
	}{
		{"server.packages.get", []Role{RoleViewer, RoleMember}, []Role{RoleAdmin, RoleOwner}, "admin"},
		{"server.packages.set", []Role{RoleViewer, RoleMember, RoleAdmin}, []Role{RoleOwner}, "owner"},
		{"server.restart", []Role{RoleViewer, RoleMember, RoleAdmin}, []Role{RoleOwner}, "owner"},
	} {
		for _, role := range c.refused {
			want := f27Outcome{code: -32000, dataCode: "permission_denied", requiredRole: c.needs}
			if got, _ := f27Got(Authorize(c.method, false, role)); !f27Match(got, want) {
				t.Errorf("%s as %s: got %v, want %v", c.method, role.String(), got, want)
			}
		}
		for _, role := range c.allowed {
			if got, _ := f27Got(Authorize(c.method, false, role)); !f27Match(got, f27Allowed) {
				t.Errorf("%s as %s: got %v, want allowed", c.method, role.String(), got)
			}
		}
	}
}

// A device connection without a role is never allowed anything (fail closed).
func TestF27_A1_deviceConnectionWithoutRoleDenied(t *testing.T) {
	var problems []string
	for m := range f27Table(t) {
		g, _ := f27Got(Authorize(m, false, 0))
		if !f27Match(g, f27DeniedNoRole) {
			problems = append(problems, fmt.Sprintf("%s with no role: got %v, want %v", m, g, f27DeniedNoRole))
		}
	}
	f27Report(t, problems)
}

// A table row whose MinRole is the zero value denies every device caller,
// even the owner; an unknown method is -32601 whatever the row says.
func TestF27_A1_zeroMinRoleRowDenies(t *testing.T) {
	cases := []struct {
		name    string
		info    MethodInfo
		known   bool
		pairing bool
		role    Role
		want    f27Outcome
	}{
		{"zero MinRole, owner", MethodInfo{Name: "zero.row"}, true, false, RoleOwner, f27DeniedNoRole},
		{"zero MinRole, viewer", MethodInfo{Name: "zero.row"}, true, false, RoleViewer, f27DeniedNoRole},
		{"unknown, owner", MethodInfo{Name: "x.y", MinRole: RoleViewer}, false, false, RoleOwner, f27Unlisted},
		{"unknown, pairing", MethodInfo{Name: "pair.complete", Pairing: true}, false, true, 0, f27Unlisted},
	}
	for _, c := range cases {
		g, _ := f27Got(authorize(c.info, c.known, c.pairing, c.role))
		if !f27Match(g, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, g, c.want)
		}
	}
}
