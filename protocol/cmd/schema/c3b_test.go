package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

// Tests for F-02 M0 slice C3b: the metadata of the RPC, event and event-kind
// schemas. Black box: protocol/schema/*.json is parsed with encoding/json, no
// validator internals. The tables below are copied from the approved design
// (sections 3 and 4), not derived from the schemas under test.

const c3bSchemaDir = "../../schema"

// c3bMethods lists every 6.2 method: name, x-min-role, x-proof, x-scope, and
// "r" when the handler resolves the scope from another id (design R12).
const c3bMethods = `
hello viewer never server
server.status admin never server
server.update.start admin never server
server.packages.get admin never server
server.packages.set owner never server
server.restart owner never server
pair.complete pairing never server
auth.challenge viewer never server
device.list viewer never server
device.revoke viewer never server
device.push.register viewer never server
device.invite viewer never server
member.list admin never server
member.invite admin never server
member.update admin never server
member.remove admin never server
member.profile.get viewer never server
member.profile.set member never server
notify.settings.get viewer never server
notify.settings.set viewer never server
audit.list admin never server
project.list viewer never server
project.create admin never server
project.get viewer never project
project.update admin never project
project.archive admin never project
project.restore admin never project
fs.list viewer never project
fs.read viewer never project
fs.write member never project
fs.write.begin member never project
fs.mkdir member never project
fs.rename member never project
fs.delete member never project
fs.search viewer never project
fs.upload.begin member never project
fs.download.begin viewer never project
terminal.list member never server
terminal.open member never project
terminal.attach viewer never server
terminal.resize member never server
terminal.close member never server
agent.auth.status member never server
agent.auth.login.start member never server
agent.commands member never project
agent.config.list member never server
agent.config.read member never server
agent.config.write member never server
agent.config.delete member never server
session.start member never project
session.list viewer never server
session.get viewer never session
session.events viewer never session
session.event.blob viewer never session
session.attach.begin member never session
session.prompt member never session
session.configure member never session
session.rewind member never session
session.fork member never session
session.review member never session
session.interrupt member never session
session.end member never session
session.resume member never session
session.rename member never session
session.worktree.remove member never session
approval.decide member never session r
git.status viewer never project
git.diff viewer never project
git.changes viewer never project
git.changes.diff viewer never project
git.stage member never project
git.unstage member never project
git.discard member never project
git.commit member never project
git.log viewer never project
git.branches viewer never project
git.branch.create member never project
git.checkout member never project
git.fetch member never project
git.pull member never project
git.push member never project
landing.enqueue member never session
landing.list viewer never project
landing.cancel member never session r
landing.retry member never session r
landing.resolution.approve member never session r
landing.continue member never session r
github.pr.list viewer never project
github.pr.get viewer never project
github.pr.create member never session
github.pr.review member never project
github.pr.files viewer never project
github.pr.threads viewer never project
github.pr.thread.reply member never project
github.pr.thread.resolve member never project
github.pr.merge member never project
github.pr.update_branch member never project
github.runs.list viewer never project
github.runs.get viewer never project
github.runs.rerun member never project
github.repos.list member never server
env.files member never project
env.get member never project
env.reveal member always project
env.set member always project
env.unset member always project
env.history member never project
env.restore member always project
action.list viewer never project
action.run member when_protected project
action.cancel member never project r
action.runs viewer never project
service.list viewer never project
service.start member when_protected project
service.stop member never project
service.restart member when_protected project
preview.ports viewer never project
preview.dial viewer never project
db.connections.list viewer never project
db.connections.create member never project
db.connections.update member never project r
db.connections.delete member never project r
db.connections.test member never project r
db.local.start member never project r
db.local.stop member never project r
db.local.status viewer never project r
db.schema viewer never project r
db.table.rows viewer never project r
db.query viewer never project r
db.query.cancel viewer never project r
db.unlock admin always project r
db.export member never project r
db.import member never project r
integration.list viewer never server
integration.install member never server
integration.connect.start member never server
integration.connect.submit member always server
integration.check member never server
integration.disconnect member never server
`

// c3bEvents are the 12 events of SPEC 6.3 (design 4.1).
var c3bEvents = []string{
	"session.updated", "session.event", "approval.requested", "approval.resolved",
	"landing.updated", "job.progress", "action.finished", "service.updated",
	"integration.updated", "member.updated", "device.revoked", "server.notice",
}

// c3bKinds are the 24 event kinds: those of SPEC 6.4 (design 4.2) and setup_warning, an
// addition to them.
var c3bKinds = []string{
	"session_started", "user_prompt", "assistant_delta", "assistant_message",
	"tool_started", "tool_finished", "tool_failed", "approval_requested",
	"approval_resolved", "needs_input", "turn_finished", "turn_failed",
	"subagent_started", "subagent_finished", "compacted", "cwd_changed",
	"parked", "resumed", "session_ended", "setup_warning",
	"prompt_confirmed", "settings_changed", "rewound", "forked",
}

type c3bRow struct {
	name, role, proof, scope string
	resolved                 bool
}

func c3bRows(t *testing.T) []c3bRow {
	t.Helper()
	var rows []c3bRow
	for _, line := range strings.Split(strings.TrimSpace(c3bMethods), "\n") {
		f := strings.Fields(line)
		if len(f) != 4 && !(len(f) == 5 && f[4] == "r") {
			t.Fatalf("bad row in the c3b table: %q", line)
		}
		rows = append(rows, c3bRow{f[0], f[1], f[2], f[3], len(f) == 5})
	}
	return rows
}

// c3bFile is the namespace file of a method: the name up to its first dot,
// except hello, which lives in server.json (PROTOCOL.md section 7).
func c3bFile(method string) string {
	if method == "hello" {
		return "server.json"
	}
	return strings.SplitN(method, ".", 2)[0] + ".json"
}

type c3bEntry struct {
	file string
	node any
}

type c3bTree struct {
	top     map[string]map[string]any // file name -> parsed document
	methods map[string]c3bEntry
	events  map[string]c3bEntry
	kinds   map[string]c3bEntry
}

// c3bLoad parses every protocol/schema/*.json. Names that occur twice are a
// failure of their own.
func c3bLoad(t *testing.T) *c3bTree {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(c3bSchemaDir, "*.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no schema files in %s (%v)", c3bSchemaDir, err)
	}
	tr := &c3bTree{
		top:     map[string]map[string]any{},
		methods: map[string]c3bEntry{},
		events:  map[string]c3bEntry{},
		kinds:   map[string]c3bEntry{},
	}
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		file := filepath.Base(p)
		tr.top[file] = doc
		for key, into := range map[string]map[string]c3bEntry{"methods": tr.methods, "events": tr.events, "kinds": tr.kinds} {
			sec, _ := doc[key].(map[string]any)
			for name, node := range sec {
				if prev, dup := into[name]; dup {
					t.Errorf("%s %q defined in both %s and %s", key, name, prev.file, file)
				}
				into[name] = c3bEntry{file, node}
			}
		}
	}
	return tr
}

// c3bReport fails the test once with every problem, long lists cut short.
func c3bReport(t *testing.T, problems []string) {
	t.Helper()
	if len(problems) == 0 {
		return
	}
	more := ""
	if len(problems) > 30 {
		more = fmt.Sprintf("\n... and %d more", len(problems)-30)
		problems = problems[:30]
	}
	t.Errorf("%d problems:\n%s%s", len(problems), strings.Join(problems, "\n"), more)
}

func c3bSet(m map[string]c3bEntry) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// c3bDiff compares two name sets and reports missing and unexpected names.
func c3bDiff(t *testing.T, what string, got, want []string) {
	t.Helper()
	var missing, extra []string
	for _, w := range want {
		if !slices.Contains(got, w) {
			missing = append(missing, w)
		}
	}
	for _, g := range got {
		if !slices.Contains(want, g) {
			extra = append(extra, g)
		}
	}
	if len(missing) > 0 || len(extra) > 0 {
		t.Errorf("%s: %d missing %v; %d unexpected %v", what, len(missing), missing, len(extra), extra)
	}
}

// ref resolves a "$ref" (#/pointer or file.json#/pointer) seen in file. It
// returns the file and the pointer of the target, and the target itself.
func (tr *c3bTree) ref(file, ref string) (string, string, any, bool) {
	target, ptr, _ := strings.Cut(ref, "#")
	if target == "" {
		target = file
	}
	doc, found := tr.top[target]
	if !found || doc == nil {
		return target, ptr, nil, false
	}
	var node any = doc
	for _, seg := range strings.Split(strings.TrimPrefix(ptr, "/"), "/") {
		if seg == "" {
			continue
		}
		seg = strings.ReplaceAll(strings.ReplaceAll(seg, "~1", "/"), "~0", "~")
		m, ok := node.(map[string]any)
		if !ok {
			return target, ptr, nil, false
		}
		if node, ok = m[seg]; !ok {
			return target, ptr, nil, false
		}
	}
	return target, ptr, node, true
}

// deref follows $ref links until the node is a real schema.
func (tr *c3bTree) deref(file string, node any) (string, any) {
	for i := 0; i < 32; i++ {
		m, ok := node.(map[string]any)
		if !ok {
			return file, node
		}
		r, ok := m["$ref"].(string)
		if !ok {
			return file, node
		}
		f, _, n, ok := tr.ref(file, r)
		if !ok {
			return file, nil
		}
		file, node = f, n
	}
	return file, nil
}

// proofHits walks a schema, following $ref, and returns the places where an
// object lists a `proof` property or requires it.
func (tr *c3bTree) proofHits(file string, node any, seen map[string]bool, at string, hits *[]string) {
	switch n := node.(type) {
	case map[string]any:
		if r, ok := n["$ref"].(string); ok {
			f, ptr, target, ok := tr.ref(file, r)
			key := f + "#" + ptr
			if ok && !seen[key] {
				seen[key] = true
				tr.proofHits(f, target, seen, at+"->"+key, hits)
			}
		}
		if props, ok := n["properties"].(map[string]any); ok {
			if _, has := props["proof"]; has {
				*hits = append(*hits, at+" has a proof property")
			}
		}
		if req, ok := n["required"].([]any); ok && slices.Contains(req, any("proof")) {
			*hits = append(*hits, at+" requires proof")
		}
		for k, v := range n {
			tr.proofHits(file, v, seen, at+"/"+k, hits)
		}
	case []any:
		for i, v := range n {
			tr.proofHits(file, v, seen, fmt.Sprintf("%s/%d", at, i), hits)
		}
	}
}

// required returns the top-level `required` of a params schema (after $ref).
// A oneOf union states its common members there too (design R5).
func (tr *c3bTree) required(file string, node any) []string {
	_, n := tr.deref(file, node)
	m, _ := n.(map[string]any)
	var out []string
	if req, ok := m["required"].([]any); ok {
		for _, r := range req {
			if s, ok := r.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

func c3bMethodField(e c3bEntry, key string) string {
	m, _ := e.node.(map[string]any)
	s, _ := m[key].(string)
	return s
}

// ---- tests ----

// The table itself: 139 methods in 22 namespaces, no name twice (127, the 11 of rewind,
// fork, review and slash commands, and project.restore; the 127 are 116 plus the
// S13 GitHub repository list, the two member profile methods,
// session.worktree.remove, landing.continue, github.pr.update_branch,
// integration.check, db.query.cancel, the two server.packages methods and
// server.restart; terminal.list is server scope since S13).
func TestF02_M0_c3b_table_is_the_designed_size(t *testing.T) {
	rows := c3bRows(t)
	seen := map[string]bool{}
	ns := map[string]bool{}
	for _, r := range rows {
		if seen[r.name] {
			t.Errorf("table lists %s twice", r.name)
		}
		seen[r.name] = true
		ns[c3bFile(r.name)] = true
	}
	if len(rows) != 139 || len(ns) != 22 || len(c3bEvents) != 12 || len(c3bKinds) != 24 {
		t.Errorf("table has %d methods, %d namespaces, %d events, %d kinds; want 139, 22, 12, 24",
			len(rows), len(ns), len(c3bEvents), len(c3bKinds))
	}
}

// The schema directory holds exactly the C3a files, the 22 namespace files,
// events.json and event-kinds.json.
func TestF02_M0_c3b_schema_files(t *testing.T) {
	want := []string{"common.json", "handshake.json", "channels.json", "events.json", "event-kinds.json"}
	for _, r := range c3bRows(t) {
		if f := c3bFile(r.name); !slices.Contains(want, f) {
			want = append(want, f)
		}
	}
	paths, err := filepath.Glob(filepath.Join(c3bSchemaDir, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range paths {
		got = append(got, filepath.Base(p))
	}
	c3bDiff(t, "schema files", got, want)
}

// Rule 1: the set of method names is the 127 rows.
func TestF02_M0_c3b_method_set(t *testing.T) {
	tr := c3bLoad(t)
	var want []string
	for _, r := range c3bRows(t) {
		want = append(want, r.name)
	}
	c3bDiff(t, "methods", c3bSet(tr.methods), want)
}

// Rule 2: x-min-role, x-proof and x-scope of every method equal its row.
func TestF02_M0_c3b_metadata_matches_the_table(t *testing.T) {
	tr := c3bLoad(t)
	var problems []string
	for _, r := range c3bRows(t) {
		e, ok := tr.methods[r.name]
		if !ok {
			problems = append(problems, r.name+": method missing")
			continue
		}
		for _, f := range []struct{ key, want string }{
			{"x-min-role", r.role}, {"x-proof", r.proof}, {"x-scope", r.scope},
		} {
			if got := c3bMethodField(e, f.key); got != f.want {
				problems = append(problems, fmt.Sprintf("%s: %s = %q, want %q", r.name, f.key, got, f.want))
			}
		}
	}
	c3bReport(t, problems)
}

// Rule 3a: `pairing` is the x-min-role of pair.complete and of nothing else.
func TestF02_M0_c3b_pairing_only_on_pair_complete(t *testing.T) {
	tr := c3bLoad(t)
	var got []string
	for name, e := range tr.methods {
		if c3bMethodField(e, "x-min-role") == "pairing" {
			got = append(got, name)
		}
	}
	sort.Strings(got)
	c3bDiff(t, "methods with x-min-role pairing", got, []string{"pair.complete"})
}

// Rule 3b: the always set and the when_protected set are exactly these.
func TestF02_M0_c3b_proof_sets(t *testing.T) {
	tr := c3bLoad(t)
	for proof, want := range map[string][]string{
		"always":         {"env.reveal", "env.set", "env.unset", "env.restore", "db.unlock", "integration.connect.submit"},
		"when_protected": {"action.run", "service.start", "service.restart"},
	} {
		var got []string
		for name, e := range tr.methods {
			if c3bMethodField(e, "x-proof") == proof {
				got = append(got, name)
			}
		}
		sort.Strings(got)
		c3bDiff(t, "methods with x-proof "+proof, got, want)
	}
}

// Rule 4 (R8): no params schema carries a `proof` member at any depth, $ref
// followed. The proof sits beside params on the request (PROTOCOL.md 6.3).
func TestF02_M0_c3b_no_proof_property_in_params(t *testing.T) {
	tr := c3bLoad(t)
	var problems []string
	for _, r := range c3bRows(t) {
		e, ok := tr.methods[r.name]
		if !ok {
			problems = append(problems, r.name+": method missing")
			continue
		}
		m, _ := e.node.(map[string]any)
		params, ok := m["params"]
		if !ok {
			problems = append(problems, r.name+": no params schema")
			continue
		}
		var hits []string
		tr.proofHits(e.file, params, map[string]bool{}, r.name+" params", &hits)
		problems = append(problems, hits...)
	}
	c3bReport(t, problems)
}

// Rule 5: scope project requires project_id in params, scope session requires
// session_id, except where the handler resolves the scope from another id
// (design R12, rows marked r).
func TestF02_M0_c3b_scope_requires_its_id(t *testing.T) {
	tr := c3bLoad(t)
	var problems []string
	checked := 0
	for _, r := range c3bRows(t) {
		id := map[string]string{"project": "project_id", "session": "session_id"}[r.scope]
		if id == "" || r.resolved {
			continue
		}
		checked++
		e, ok := tr.methods[r.name]
		if !ok {
			problems = append(problems, r.name+": method missing")
			continue
		}
		m, _ := e.node.(map[string]any)
		if !slices.Contains(tr.required(e.file, m["params"]), id) {
			problems = append(problems, fmt.Sprintf("%s: scope %s but params do not require %s", r.name, r.scope, id))
		}
	}
	if checked == 0 {
		t.Fatal("the table has no scoped methods")
	}
	c3bReport(t, problems)
}

// Rule 7: each method lives in the file of its namespace.
func TestF02_M0_c3b_methods_live_in_their_namespace_file(t *testing.T) {
	tr := c3bLoad(t)
	var problems []string
	for _, r := range c3bRows(t) {
		e, ok := tr.methods[r.name]
		if !ok {
			problems = append(problems, r.name+": method missing")
			continue
		}
		if want := c3bFile(r.name); e.file != want {
			problems = append(problems, fmt.Sprintf("%s is in %s, want %s", r.name, e.file, want))
		}
	}
	c3bReport(t, problems)
}

// Rule 6: the 12 events, in events.json only.
func TestF02_M0_c3b_event_set(t *testing.T) {
	tr := c3bLoad(t)
	c3bDiff(t, "events", c3bSet(tr.events), c3bEvents)
	for name, e := range tr.events {
		if e.file != "events.json" {
			t.Errorf("event %s is in %s, want events.json", name, e.file)
		}
	}
}

// Rule 6: the 20 kinds, in event-kinds.json only.
func TestF02_M0_c3b_kind_set(t *testing.T) {
	tr := c3bLoad(t)
	c3bDiff(t, "kinds", c3bSet(tr.kinds), c3bKinds)
	for name, e := range tr.kinds {
		if e.file != "event-kinds.json" {
			t.Errorf("kind %s is in %s, want event-kinds.json", name, e.file)
		}
	}
}

// The walkers behind rules 4 and 5 follow $ref, within and across files, and
// stop on cycles; without this a broken walker would let every method pass.
func TestF02_M0_c3b_helpers_follow_refs(t *testing.T) {
	var a, b map[string]any
	if err := json.Unmarshal([]byte(`{"$defs":{
		"p":{"type":"object","required":["project_id"],"properties":{"x":{"$ref":"b.json#/$defs/q"}}},
		"loop":{"type":"object","properties":{"again":{"$ref":"#/$defs/loop"}}}}}`), &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"$defs":{"q":{"type":"object","properties":{"proof":{"type":"object"}}}}}`), &b); err != nil {
		t.Fatal(err)
	}
	tr := &c3bTree{top: map[string]map[string]any{"a.json": a, "b.json": b}}
	ref := map[string]any{"$ref": "#/$defs/p"}
	if got := tr.required("a.json", ref); !slices.Equal(got, []string{"project_id"}) {
		t.Errorf("required through $ref = %v", got)
	}
	var hits []string
	tr.proofHits("a.json", ref, map[string]bool{}, "m", &hits)
	if len(hits) != 1 {
		t.Errorf("proof two $refs away: hits = %v, want 1", hits)
	}
	hits = nil
	tr.proofHits("a.json", map[string]any{"$ref": "#/$defs/loop"}, map[string]bool{}, "m", &hits)
	if len(hits) != 0 {
		t.Errorf("cycle without proof: hits = %v", hits)
	}
}
