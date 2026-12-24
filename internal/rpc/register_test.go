package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/shipafk/shipafk/protocol"
)

// Tests for M3 slice S15b: Register, PROTOCOL.md section 6.2 steps 6 and 7
// order, the proof step, plus the two S15a follow-ups (oversize result and
// the place of the revoked-device check inside step 3).

func s15bPanics(f func()) (panicked bool) {
	defer func() { panicked = recover() != nil }()
	f()
	return false
}

func TestF27_B_registerPanicsForNameOutsideGeneratedTable(t *testing.T) {
	h := func(context.Context, *Request) (any, error) { return map[string]any{}, nil }
	for _, name := range []string{"", "no.such.method", "Hello", "hello ", "session.event", "rpc.request", "device.revoked"} {
		if !s15bPanics(func() { s15Router().Register(name, h) }) {
			t.Errorf("Register(%q) did not panic", name)
		}
	}
	if !s15bPanics(func() { s15Router().Register("hello", nil) }) {
		t.Errorf("Register(hello, nil) did not panic")
	}
	r := s15Router()
	for _, name := range Names() {
		if s15bPanics(func() { r.Register(name, h) }) {
			t.Errorf("Register(%q) panicked for a schema method", name)
		}
	}
	// A registered server-scope method is served.
	s15WantResult(t, s15Serve(t, r, s15bAs(RoleViewer), s15Req("1", "hello", `{}`)), "1")
}

func TestF27_B_lookupNamesEqualSchemaNames(t *testing.T) {
	sub, err := fs.Sub(protocol.Schemas, "schema")
	if err != nil {
		t.Fatalf("schemas: %v", err)
	}
	files, err := fs.Glob(sub, "*.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("schema files: %v (%d)", err, len(files))
	}
	want := map[string]bool{}
	for _, f := range files {
		b, err := fs.ReadFile(sub, f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		var doc struct {
			Methods map[string]json.RawMessage `json:"methods"`
		}
		if err := json.Unmarshal(b, &doc); err != nil {
			t.Fatalf("parse %s: %v", f, err)
		}
		for m := range doc.Methods {
			if want[m] {
				t.Errorf("method %s defined twice", m)
			}
			want[m] = true
		}
	}
	if len(want) != 122 {
		t.Errorf("schemas define %d methods, want 122", len(want))
	}
	if got, w := Names(), slices.Sorted(maps.Keys(want)); !slices.Equal(got, w) {
		t.Errorf("Names() has %d names, schemas %d; they differ", len(got), len(w))
	}
	for m := range want {
		if info, ok := Lookup(m); !ok || info.Name != m {
			t.Errorf("Lookup(%q) = %q, %v", m, info.Name, ok)
		}
	}
	for _, m := range []string{"", "session.event", "no.such.method", "HELLO"} {
		if _, ok := Lookup(m); ok {
			t.Errorf("Lookup(%q) found a row", m)
		}
	}
}

// s15bChecker is a ProofChecker that records the raw params it saw.
type s15bChecker struct {
	err    error
	calls  atomic.Int64
	mu     sync.Mutex
	params []byte
}

func (c *s15bChecker) CheckProof(_ context.Context, req *Request) error {
	c.calls.Add(1)
	c.mu.Lock()
	c.params = bytes.Clone(req.Params)
	c.mu.Unlock()
	return c.err
}

const s15bProof = `"proof":{"nonce":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=","sig":"MEQCIBERERERERERERERERERERERERERERERERERERERERERAiAiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIg=="}`

func s15bProofReq(id, method, params string) string {
	return `{"jsonrpc":"2.0","id":` + id + `,"method":"` + method + `","params":` + params + `,` + s15bProof + `}`
}

func s15bEnvSet(project string) string {
	return `{ "project_id" : "` + project + `",  "path":".env","key":"K","value":"v","apply_to_worktrees":false}`
}

func TestF02_B_proofStepFailsClosedWhenNoProofChecker(t *testing.T) {
	member := s15bAs(RoleMember, s15bProjectA)
	params := s15bEnvSet(s15bProjectA)

	// No ProofChecker: x-proof always fails with proof_required, with or without a proof.
	r := s15bRouter()
	guardRan := new(atomic.Int64)
	set := s15bCount(r, "env.set", func(context.Context, *Request) error { guardRan.Add(1); return nil })
	unlock := s15bCount(r, "db.unlock")
	r.SetResolver("connection_id", func(context.Context, string) (Target, error) { return Target{ProjectID: s15bProjectA}, nil })
	s15WantError(t, s15Serve(t, r, member, s15bProofReq("1", "env.set", params)), -32000, "proof_required", "", "1")
	s15WantError(t, s15Serve(t, r, member, s15Req("2", "env.set", params)), -32000, "proof_required", "", "2")
	s15WantError(t, s15Serve(t, r, s15bAs(RoleOwner), s15bProofReq("3", "db.unlock", s15Fixture(t, "db.unlock.params.json"))), -32000, "proof_required", "", "3")
	s15bWantCalls(t, set, 0)
	s15bWantCalls(t, unlock, 0)
	if n := guardRan.Load(); n != 0 {
		t.Errorf("a guard ran %d times before a failed proof step", n)
	}

	// A rejecting checker: proof_required, handler never runs; the checker saw the raw params bytes.
	bad := &s15bChecker{err: errors.New("signature does not verify")}
	r.SetProofChecker(bad)
	s15WantError(t, s15Serve(t, r, member, s15bProofReq("4", "env.set", params)), -32000, "proof_required", "", "4")
	s15bWantCalls(t, set, 0)
	if bad.calls.Load() != 1 {
		t.Errorf("checker ran %d times, want 1", bad.calls.Load())
	}
	bad.mu.Lock()
	if !bytes.Equal(bad.params, []byte(params)) {
		t.Errorf("checker saw %d params bytes, want the %d raw bytes as received", len(bad.params), len(params))
	}
	bad.mu.Unlock()

	// Step 5 runs before step 6: a denied project leaves the checker (and its nonce) untouched.
	good := &s15bChecker{}
	r.SetProofChecker(good)
	s15WantError(t, s15Serve(t, r, member, s15bProofReq("5", "env.set", s15bEnvSet(s15bProjectB))), -32000, "permission_denied", "", "5")
	s15WantError(t, s15Serve(t, r, s15bAs(RoleViewer, s15bProjectA), s15bProofReq("6", "env.set", params)), -32000, "permission_denied", "member", "6")
	if good.calls.Load() != 0 {
		t.Errorf("checker ran for a request that failed an earlier step")
	}
	// An accepting checker lets the handler run, after the guards.
	s15WantResult(t, s15Serve(t, r, member, s15bProofReq("7", "env.set", params)), "7")
	s15bWantCalls(t, set, 1)
	if n := guardRan.Load(); n != 1 {
		t.Errorf("guard ran %d times, want 1", n)
	}
}

func TestF02_B_proofIgnoredWhenNeverOrUnprotected(t *testing.T) {
	member := s15bAs(RoleMember, s15bProjectA)
	for _, pc := range []*s15bChecker{nil, {err: errors.New("signature does not verify")}} {
		r := s15bRouter()
		if pc != nil {
			r.SetProofChecker(pc)
		}
		get := s15bCount(r, "session.get")         // never
		run := s15bCount(r, "action.run")          // when_protected: the handler decides
		repos := s15bCount(r, "github.repos.list") // never, server scope
		getP := `{"session_id":"` + s15bSessionA + `"}`
		runP := `{"project_id":"` + s15bProjectA + `","action_id":"deploy-prod","root":"main"}`
		s15WantResult(t, s15Serve(t, r, member, s15bProofReq("1", "session.get", getP)), "1")
		s15WantResult(t, s15Serve(t, r, member, s15Req("2", "session.get", getP)), "2")
		s15WantResult(t, s15Serve(t, r, member, s15bProofReq("3", "action.run", runP)), "3")
		s15WantResult(t, s15Serve(t, r, member, s15Req("4", "action.run", runP)), "4")
		s15WantResult(t, s15Serve(t, r, member, s15bProofReq("5", "github.repos.list", `{}`)), "5")
		s15bWantCalls(t, get, 2)
		s15bWantCalls(t, run, 2)
		s15bWantCalls(t, repos, 1)
		if pc != nil && pc.calls.Load() != 0 {
			t.Errorf("router ran the proof step %d times for never or when_protected methods", pc.calls.Load())
		}
	}
}

// The oversize path of RPC-UNHANDLED: an answer over 65,514 bytes becomes
// -32000 internal and the log holds no payload bytes; one at the limit passes.
func TestF02_B_oversizeResultInternalLoggedWithoutPayload(t *testing.T) {
	var logs bytes.Buffer
	r := NewRouter(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	var size atomic.Int64
	r.Register("hello", func(context.Context, *Request) (any, error) {
		return map[string]any{"v": strings.Repeat("Q", int(size.Load()))}, nil
	})
	owner := s15bAs(RoleOwner)
	req := s15Req("1", "hello", `{}`)
	overhead := len(r.Serve(t.Context(), owner, []byte(req)))
	if overhead == 0 || overhead > 200 {
		t.Fatalf("empty answer is %d bytes", overhead)
	}

	size.Store(int64(maxMessage - overhead))
	if out := r.Serve(t.Context(), owner, []byte(req)); len(out) != maxMessage {
		t.Errorf("answer at the limit is %d bytes, want %d", len(out), maxMessage)
	} else {
		s15WantResult(t, s15Decode(t, out), "1")
	}
	logs.Reset()
	size.Add(1)
	s15WantError(t, s15Serve(t, r, owner, req), -32000, "internal", "", "1")
	size.Store(200000)
	s15WantError(t, s15Serve(t, r, owner, req), -32000, "internal", "", "1")
	if logs.Len() == 0 {
		t.Errorf("an oversize result was not logged")
	}
	if strings.Contains(logs.String(), "QQQQ") {
		t.Errorf("the log holds payload bytes")
	}
}

// PROTOCOL 6.2 step 3 is connection state and role. The revoked-device check
// stays after the role check (the S15a order): a revoked viewer calling a
// member method is told the role, a revoked caller with the role gets a plain
// permission_denied; no handler, guard or resolver runs either way.
func TestF02_B_revokedCheckAfterRoleCheckInsideStep3(t *testing.T) {
	r := s15bRouter()
	resolved := new(atomic.Int64)
	r.SetResolver("project_id", func(_ context.Context, id string) (Target, error) {
		resolved.Add(1)
		return Target{ProjectID: id}, nil
	})
	open := s15bCount(r, "terminal.open")
	hello := s15bCount(r, "hello")
	params := s15Fixture(t, "terminal.open.params.json")

	viewer := s15bAs(RoleViewer, s15bProjectA)
	viewer.revoked = true
	s15WantError(t, s15Serve(t, r, viewer, s15Req("1", "terminal.open", params)), -32000, "permission_denied", "member", "1")
	owner := s15bAs(RoleOwner)
	owner.revoked = true
	s15WantError(t, s15Serve(t, r, owner, s15Req("2", "terminal.open", params)), -32000, "permission_denied", "", "2")
	s15WantError(t, s15Serve(t, r, owner, s15Req("3", "hello", `{}`)), -32000, "permission_denied", "", "3")
	// A revoked device's bad params still get permission_denied (step 3 before step 4).
	s15WantError(t, s15Serve(t, r, owner, s15Req("4", "terminal.open", `{}`)), -32000, "permission_denied", "", "4")
	s15bWantCalls(t, open, 0)
	s15bWantCalls(t, hello, 0)
	if resolved.Load() != 0 {
		t.Errorf("step 5 ran for a revoked device")
	}
}
