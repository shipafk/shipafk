package rpc

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/protocol"
)

// Tests for the generated permission table (M3 slice S07, RPC-CHECK): the
// table equals an independent raw parse of protocol/schema/*.json done here
// with encoding/json only, and the committed file carries the generated header.

// f27IDKeys is the closed list of params members a scope can be read from.
var f27IDKeys = []string{"project_id", "session_id", "connection_id", "run_id", "approval_id", "landing_id", "terminal_id"}

type f27RawMethod struct {
	meta     map[string]string // every "x-" member
	required []string          // params.required
	props    map[string]bool   // params.properties names
}

type f27Raw struct {
	methods map[string]f27RawMethod
	events  []string
}

// f27Params resolves a params schema, following one in-file "#/$defs/<name>".
func f27Params(t *testing.T, file string, defs map[string]json.RawMessage, raw json.RawMessage) ([]string, map[string]bool) {
	t.Helper()
	var p struct {
		Ref        string                     `json:"$ref"`
		Required   []string                   `json:"required"`
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("%s: params: %v", file, err)
	}
	if p.Ref != "" {
		name, ok := strings.CutPrefix(p.Ref, "#/$defs/")
		if !ok || defs[name] == nil {
			t.Fatalf("%s: params $ref %q is outside this oracle", file, p.Ref)
		}
		return f27Params(t, file, defs, defs[name])
	}
	props := map[string]bool{}
	for k := range p.Properties {
		props[k] = true
	}
	return p.Required, props
}

func f27ParseSchemas(t *testing.T) f27Raw {
	t.Helper()
	paths, err := fs.Glob(protocol.Schemas, "schema/*.json")
	if err != nil || len(paths) == 0 {
		t.Fatalf("no embedded schema files (%v)", err)
	}
	out := f27Raw{methods: map[string]f27RawMethod{}}
	for _, path := range paths {
		b, err := fs.ReadFile(protocol.Schemas, path)
		if err != nil {
			t.Fatal(err)
		}
		var file struct {
			Defs    map[string]json.RawMessage            `json:"$defs"`
			Methods map[string]map[string]json.RawMessage `json:"methods"`
			Events  map[string]json.RawMessage            `json:"events"`
		}
		if err := json.Unmarshal(b, &file); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		for name, body := range file.Methods {
			if _, dup := out.methods[name]; dup {
				t.Fatalf("method %s defined twice", name)
			}
			m := f27RawMethod{meta: map[string]string{}}
			for k, v := range body {
				if !strings.HasPrefix(k, "x-") {
					continue
				}
				var s string
				if err := json.Unmarshal(v, &s); err != nil {
					t.Fatalf("%s %s %s is not a string", path, name, k)
				}
				m.meta[k] = s
			}
			m.required, m.props = f27Params(t, path, file.Defs, body["params"])
			out.methods[name] = m
		}
		for name := range file.Events {
			out.events = append(out.events, name)
		}
	}
	sort.Strings(out.events)
	return out
}

// f27WantScopeKey is the params member a project or session method's scope is
// read from: the scope's own id when the params require it, else the one
// closed-list id they require (the handler resolves the scope from it).
func f27WantScopeKey(t *testing.T, name string, m f27RawMethod) string {
	t.Helper()
	own := m.meta["x-scope"] + "_id"
	if slices.Contains(m.required, own) {
		return own
	}
	var ids []string
	for _, r := range m.required {
		if slices.Contains(f27IDKeys, r) {
			ids = append(ids, r)
		}
	}
	if len(ids) != 1 {
		t.Fatalf("oracle: %s (%s scope) requires ids %v, want exactly one", name, m.meta["x-scope"], ids)
	}
	return ids[0]
}

func TestF27_B_tableEqualsRawSchemaParse(t *testing.T) {
	raw := f27ParseSchemas(t)
	var names []string
	for n := range raw.methods {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) != 124 {
		t.Fatalf("raw parse found %d methods, want 124", len(names))
	}

	got := slices.Clone(Names())
	slices.Sort(got)
	if !slices.Equal(got, names) {
		t.Errorf("Names() differs from the schemas: got %d names, want %d", len(got), len(names))
	}
	if g := slices.Compact(slices.Clone(got)); len(g) != len(got) {
		t.Errorf("Names() holds duplicates")
	}
	gotEvents := slices.Clone(EventNames())
	slices.Sort(gotEvents)
	if !slices.Equal(gotEvents, raw.events) || len(raw.events) != 12 {
		t.Errorf("EventNames() = %v, want the %d schema events %v", gotEvents, len(raw.events), raw.events)
	}
	for _, e := range raw.events {
		if _, ok := Lookup(e); ok {
			t.Errorf("Lookup(%q) found an event name", e)
		}
	}

	for _, name := range names {
		m := raw.methods[name]
		keys := slices.Sorted(func(yield func(string) bool) {
			for k := range m.meta {
				if !yield(k) {
					return
				}
			}
		})
		if !slices.Equal(keys, []string{"x-min-role", "x-proof", "x-scope"}) {
			t.Errorf("%s: x- keys %v, want exactly x-min-role, x-proof, x-scope", name, keys)
			continue
		}
		info, ok := Lookup(name)
		if !ok {
			t.Errorf("Lookup(%q) not found", name)
			continue
		}
		role := m.meta["x-min-role"]
		if info.Name != name {
			t.Errorf("%s: Name %q", name, info.Name)
		}
		if info.Pairing != (role == "pairing") {
			t.Errorf("%s: Pairing %v, x-min-role %s", name, info.Pairing, role)
		}
		if role != "pairing" && info.MinRole.String() != role {
			t.Errorf("%s: MinRole %q, want %s", name, info.MinRole.String(), role)
		}
		if info.Proof.String() != m.meta["x-proof"] {
			t.Errorf("%s: Proof %q, want %s", name, info.Proof.String(), m.meta["x-proof"])
		}
		if info.Scope.String() != m.meta["x-scope"] {
			t.Errorf("%s: Scope %q, want %s", name, info.Scope.String(), m.meta["x-scope"])
		}
		if info.ScopeKey != "" && !slices.Contains(f27IDKeys, info.ScopeKey) {
			t.Errorf("%s: ScopeKey %q is outside the closed id list", name, info.ScopeKey)
		}
		if m.meta["x-scope"] != "server" {
			if want := f27WantScopeKey(t, name, m); info.ScopeKey != want {
				t.Errorf("%s: ScopeKey %q, want %s", name, info.ScopeKey, want)
			}
		}
		if info.HasRoot != m.props["root"] {
			t.Errorf("%s: HasRoot %v, params root present %v", name, info.HasRoot, m.props["root"])
		}
	}
	for _, bogus := range []string{"", "Hello", "fs", "session.updated", "rpc.request"} {
		if _, ok := Lookup(bogus); ok {
			t.Errorf("Lookup(%q) found a row", bogus)
		}
	}
}

func TestF27_B_committedFileHasGeneratedHeader(t *testing.T) {
	b, err := os.ReadFile("permissions_gen.go")
	if err != nil {
		t.Fatal(err)
	}
	first, _, _ := bytes.Cut(b, []byte("\n"))
	if string(first) != "// Code generated by rpcgen. DO NOT EDIT." {
		t.Errorf("first line %q, want the rpcgen generated-code header", first)
	}
}

// S13 (TERMINAL-LIST): terminal.list takes a nullable project_id, so it is
// server scope with no scope key; the handler filters by what the caller may
// see (null = every terminal). Its role stays member.
func TestF09_S13_terminalListIsServerScopeWithoutScopeKey(t *testing.T) {
	info, ok := Lookup("terminal.list")
	if !ok {
		t.Fatal("terminal.list is not in the table")
	}
	if info.MinRole != RoleMember || info.Proof != ProofNever || info.Scope != ScopeServer ||
		info.ScopeKey != "" || info.HasRoot {
		t.Errorf("terminal.list = %+v, want member, never, server, no scope key, no root", info)
	}
}

// S13 (GITHUB-PICKER): one member-role repository-list method through the
// member's gh; no project, so server scope. Viewers are told member.
func TestF10_S13_githubRepoListIsMemberNeverServer(t *testing.T) {
	info, ok := Lookup("github.repos.list")
	if !ok {
		t.Fatal("github.repos.list is not in the table")
	}
	if info.MinRole != RoleMember || info.Proof != ProofNever || info.Scope != ScopeServer ||
		info.ScopeKey != "" || info.HasRoot || info.Pairing {
		t.Errorf("github.repos.list = %+v, want member, never, server, no scope key, no root", info)
	}
	if err := Authorize("github.repos.list", false, RoleMember); err != nil {
		t.Errorf("member: %v", err)
	}
	err := Authorize("github.repos.list", false, RoleViewer)
	var e *Error
	if !errors.As(err, &e) || e.DataCode != "permission_denied" || e.RequiredRole != "member" {
		t.Errorf("viewer: got %v, want permission_denied with required_role member", err)
	}
}
