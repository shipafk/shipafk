package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/shipafk/shipafk/internal/jsonschema"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/protocol"
)

// Tests for the router of M3 slice S15a: PROTOCOL.md section 6.2 steps 1 to
// 4, the error mapping and the RPC-UNHANDLED answer, black-box through
// Router.Serve. Every answer is checked against the rpc.response schema.

// s15Principal is a mutable caller, so a test can change the role or revoke
// the device between two requests.
type s15Principal struct {
	mu      sync.Mutex
	pairing bool
	role    Role
	revoked bool
}

func (p *s15Principal) Pairing() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.pairing }
func (p *s15Principal) Role() Role    { p.mu.Lock(); defer p.mu.Unlock(); return p.role }
func (p *s15Principal) Revoked() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.revoked }

func (p *s15Principal) set(role Role, revoked bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.role, p.revoked = role, revoked
}

func s15Device(role Role) *s15Principal { return &s15Principal{role: role} }
func s15Pairing() *s15Principal         { return &s15Principal{pairing: true} }

type s15Err struct {
	Code    int            `json:"code"`
	Message string         `json:"message"`
	Data    map[string]any `json:"data"`
}

type s15Resp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *s15Err         `json:"error"`
}

var s15Schemas = sync.OnceValues(func() (*jsonschema.Set, error) {
	sub, err := fs.Sub(protocol.Schemas, "schema")
	if err != nil {
		return nil, err
	}
	return jsonschema.Load(sub)
})

func s15Router() *Router { return NewRouter(slog.New(slog.DiscardHandler)) }

// s15Decode checks that out is a valid rpc.response and decodes it; nil out
// (no answer) gives nil. Answer bytes are never printed.
func s15Decode(t *testing.T, out []byte) *s15Resp {
	t.Helper()
	if out == nil {
		return nil
	}
	set, err := s15Schemas()
	if err != nil {
		t.Fatalf("load schemas: %v", err)
	}
	if set.Validate("rpc.response.payload", out) != nil {
		t.Errorf("answer (%d bytes) is not a valid rpc.response", len(out))
	}
	var resp s15Resp
	if json.Unmarshal(out, &resp) != nil {
		t.Errorf("answer (%d bytes) is not JSON", len(out))
		return &s15Resp{}
	}
	if resp.JSONRPC != "2.0" {
		t.Errorf("answer jsonrpc = %q, want 2.0", resp.JSONRPC)
	}
	return &resp
}

func s15Serve(t *testing.T, r *Router, p Principal, msg string) *s15Resp {
	t.Helper()
	return s15Decode(t, r.Serve(t.Context(), p, []byte(msg)))
}

// s15WantError checks an error answer: error.code, data.code, the
// data.required_role ("" means absent) and the raw id token.
func s15WantError(t *testing.T, resp *s15Resp, code int, dataCode, requiredRole, id string) {
	t.Helper()
	switch {
	case resp == nil:
		t.Errorf("no answer, want error %d %s", code, dataCode)
		return
	case resp.Error == nil:
		t.Errorf("answer has no error, want error %d %s", code, dataCode)
		return
	}
	if resp.Result != nil {
		t.Errorf("error answer also carries a result")
	}
	if got := string(resp.ID); got != id {
		t.Errorf("id = %s, want %s", got, id)
	}
	if resp.Error.Code != code {
		t.Errorf("error.code = %d, want %d", resp.Error.Code, code)
	}
	if got, _ := resp.Error.Data["code"].(string); got != dataCode {
		t.Errorf("data.code = %q, want %q", got, dataCode)
	}
	rr, has := resp.Error.Data["required_role"]
	switch {
	case requiredRole == "" && has:
		t.Errorf("data.required_role = %v, want absent", rr)
	case requiredRole != "" && rr != requiredRole:
		t.Errorf("data.required_role = %v, want %q", rr, requiredRole)
	}
	if resp.Error.Message == "" {
		t.Errorf("error.message is empty")
	}
}

func s15WantResult(t *testing.T, resp *s15Resp, id string) {
	t.Helper()
	switch {
	case resp == nil:
		t.Errorf("no answer, want a result")
		return
	case resp.Error != nil:
		t.Errorf("error %d %v, want a result", resp.Error.Code, resp.Error.Data["code"])
		return
	}
	if got := string(resp.ID); got != id {
		t.Errorf("id = %s, want %s", got, id)
	}
	if !bytes.HasPrefix(bytes.TrimSpace(resp.Result), []byte("{")) {
		t.Errorf("result is not an object")
	}
}

// s15Count registers a handler on method that counts its calls and answers {"ok":true}.
func s15Count(r *Router, method string) *atomic.Int64 {
	n := new(atomic.Int64)
	r.handle(method, func(context.Context, *Request) (any, error) {
		n.Add(1)
		return map[string]any{"ok": true}, nil
	})
	return n
}

func s15Req(id, method, params string) string {
	return `{"jsonrpc":"2.0","id":` + id + `,"method":"` + method + `","params":` + params + `}`
}

func s15Fixture(t *testing.T, name string) string {
	t.Helper()
	return strings.TrimSpace(string(testkit.Fixture(t, name)))
}

const s15ProjectID = "01J9ZX3K8Q4V7M2N5B6C1D0E8F"

func TestF09_A5_viewerStubTerminalOpenPermissionDeniedBeforeParamsCheck(t *testing.T) {
	r := s15Router()
	calls := s15Count(r, "terminal.open")
	viewer := s15Device(RoleViewer)
	bad := []string{
		`{}`,
		`{"project_id":7,"root":"main","cols":"x","rows":-1}`,
		`{"unexpected":true}`,
	}
	for i, params := range bad {
		id := strconv.Itoa(i + 1)
		s15WantError(t, s15Serve(t, r, viewer, s15Req(id, "terminal.open", params)), -32000, "permission_denied", "member", id)
	}
	s15WantError(t, s15Serve(t, r, viewer, s15Req("10", "terminal.open", s15Fixture(t, "terminal.open.params.json"))),
		-32000, "permission_denied", "member", "10")
	if n := calls.Load(); n != 0 {
		t.Errorf("terminal.open handler ran %d times for a viewer", n)
	}
	// Control: the same params really fail step 4 for a member.
	s15WantError(t, s15Serve(t, r, s15Device(RoleMember), s15Req("11", "terminal.open", bad[0])), -32602, "invalid_argument", "", "11")
	if n := calls.Load(); n != 0 {
		t.Errorf("terminal.open handler ran %d times with bad params", n)
	}
}

func TestF02_B_unknownMethodMinus32601PermissionDeniedAlsoOnPairingConnection(t *testing.T) {
	r := s15Router()
	listed := s15Count(r, "fs.read")
	unlisted := new(atomic.Int64)
	func() {
		// Either Handle refuses an unlisted name or the router never serves it.
		defer func() { _ = recover() }()
		r.handle("no.such.method", func(context.Context, *Request) (any, error) {
			unlisted.Add(1)
			return map[string]any{}, nil
		})
	}()
	callers := map[string]*s15Principal{
		"owner":   s15Device(RoleOwner),
		"viewer":  s15Device(RoleViewer),
		"no role": s15Device(0),
		"pairing": s15Pairing(),
	}
	methods := []string{"no.such.method", "", "FS.READ", "fs.read.", " fs.read", "pair.complete.x", "session.updated", "rpc.request", "handshake.init"}
	id := 0
	for who, p := range callers {
		for _, m := range methods {
			for _, params := range []string{`{}`, `{"bad":[1]}`} {
				id++
				want := strconv.Itoa(id)
				t.Run(fmt.Sprintf("%s/%q/%s", who, m, params), func(t *testing.T) {
					s15WantError(t, s15Serve(t, r, p, s15Req(want, m, params)), -32601, "permission_denied", "", want)
				})
			}
		}
	}
	if n := listed.Load() + unlisted.Load(); n != 0 {
		t.Errorf("a handler ran %d times for an unknown method", n)
	}
}

func TestF02_B_paramsSchemaFailureMinus32602(t *testing.T) {
	r := s15Router()
	calls := s15Count(r, "fs.read")
	owner := s15Device(RoleOwner)
	bad := []string{
		`{}`,
		`{"project_id":"` + s15ProjectID + `","root":"main"}`,
		`{"project_id":7,"root":"main","path":"a"}`,
		`{"project_id":"` + s15ProjectID + `","root":"main","path":"a","extra":1}`,
		`{"project_id":"` + s15ProjectID + `","root":"elsewhere","path":"a"}`,
		`{"project_id":"not-a-ulid","root":"main","path":"a"}`,
	}
	for i, params := range bad {
		id := strconv.Itoa(i + 1)
		s15WantError(t, s15Serve(t, r, owner, s15Req(id, "fs.read", params)), -32602, "invalid_argument", "", id)
	}
	// A proof beside bad params does not change the step 4 answer.
	withProof := `{"jsonrpc":"2.0","id":20,"method":"fs.read","params":{},"proof":{"nonce":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=","sig":"MEQCIBERERERERERERERERERERERERERERERERERERERERERAiAiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIg=="}}`
	s15WantError(t, s15Serve(t, r, owner, withProof), -32602, "invalid_argument", "", "20")
	if n := calls.Load(); n != 0 {
		t.Fatalf("fs.read handler ran %d times with bad params", n)
	}
	s15WantResult(t, s15Serve(t, r, owner, s15Req("30", "fs.read", s15Fixture(t, "fs.read.params.json"))), "30")
	if n := calls.Load(); n != 1 {
		t.Errorf("fs.read handler ran %d times with valid params, want 1", n)
	}
	// Step 4 also applies on a pairing connection.
	pc := s15Count(r, "pair.complete")
	s15WantError(t, s15Serve(t, r, s15Pairing(), s15Req("40", "pair.complete", `{}`)), -32602, "invalid_argument", "", "40")
	if n := pc.Load(); n != 0 {
		t.Errorf("pair.complete handler ran %d times with bad params", n)
	}
}

func TestF02_B_unhandledListedMethodAnswerPerRPCUNHANDLED(t *testing.T) {
	r := s15Router() // no handler registered
	root := testkit.RepoRoot(t)
	tested := 0
	for i, name := range Names() {
		info, _ := Lookup(name)
		if info.Scope != ScopeServer || info.Proof != ProofNever {
			continue
		}
		fixture := name + ".params.json"
		if _, err := os.Stat(filepath.Join(root, "protocol", "fixtures", fixture)); err != nil {
			continue
		}
		p := s15Device(RoleOwner)
		if info.Pairing {
			p = s15Pairing()
		}
		id := strconv.Itoa(i)
		t.Run(name, func(t *testing.T) {
			s15WantError(t, s15Serve(t, r, p, s15Req(id, name, s15Fixture(t, fixture))), -32000, "unavailable", "", id)
		})
		tested++
	}
	if tested < 10 {
		t.Errorf("only %d server-scope methods with a params fixture were tested", tested)
	}
	// The role check comes first.
	s15WantError(t, s15Serve(t, r, s15Device(RoleViewer), s15Req("1000", "terminal.open", s15Fixture(t, "terminal.open.params.json"))),
		-32000, "permission_denied", "member", "1000")
	s15WantError(t, s15Serve(t, r, s15Device(RoleMember), s15Req("1001", "member.list", `{}`)),
		-32000, "permission_denied", "admin", "1001")
	s15WantError(t, s15Serve(t, r, s15Pairing(), s15Req("1002", "hello", `{}`)),
		-32000, "unauthenticated", "", "1002")
	s15WantError(t, s15Serve(t, r, s15Device(RoleOwner), s15Req("1003", "pair.complete", s15Fixture(t, "pair.complete.params.json"))),
		-32000, "permission_denied", "", "1003")
}

func TestF02_B_errorMessagesCarryNoSecrets(t *testing.T) {
	secrets := testkit.NewSecrets()
	sec := secrets.New(t, "env value")
	capture := secrets.NewCapture()
	r := NewRouter(capture.Logger())
	r.handle("hello", func(context.Context, *Request) (any, error) {
		return nil, fmt.Errorf("backend said %s", sec)
	})
	envSet := func(id, key, value string) string {
		return s15Req(id, "env.set", `{"project_id":"`+s15ProjectID+`","path":".env","key":`+key+`,"value":"`+value+`"}`)
	}
	owner := s15Device(RoleOwner)
	cases := []struct {
		name     string
		p        Principal
		msg      string
		code     int
		dataCode string
		id       string
	}{
		{"not JSON", owner, `{"jsonrpc":"2.0","id":1,"method":"env.set","params":{"value":"` + sec + `"`, -32700, "invalid_argument", "null"},
		{"extra member", owner, `{"jsonrpc":"2.0","id":2,"method":"hello","params":{},"extra":"` + sec + `"}`, -32600, "invalid_argument", "2"},
		{"bad proof sig", owner, `{"jsonrpc":"2.0","id":3,"method":"hello","params":{},"proof":{"nonce":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=","sig":"` + sec + `"}}`, -32600, "invalid_argument", "3"},
		{"method name", owner, s15Req("4", sec, `{}`), -32601, "permission_denied", "4"},
		{"unknown method params", owner, s15Req("5", "no.such.method", `{"value":"`+sec+`"}`), -32601, "permission_denied", "5"},
		{"params type", owner, envSet("6", "5", sec), -32602, "invalid_argument", "6"},
		{"params pattern", owner, s15Req("7", "env.set", `{"project_id":"`+sec+`","path":".env","key":"K","value":"v"}`), -32602, "invalid_argument", "7"},
		{"role", s15Device(RoleViewer), envSet("8", `"API_KEY"`, sec), -32000, "permission_denied", "8"},
		{"pairing", s15Pairing(), envSet("9", `"API_KEY"`, sec), -32000, "unauthenticated", "9"},
		{"handler error", owner, s15Req("10", "hello", `{}`), -32000, "internal", "10"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := r.Serve(t.Context(), c.p, []byte(c.msg))
			secrets.AssertAbsent(t, "answer", out)
			resp := s15Decode(t, out)
			if resp == nil || resp.Error == nil {
				t.Fatalf("no error answer")
			}
			if string(resp.ID) != c.id || resp.Error.Code != c.code || resp.Error.Data["code"] != c.dataCode {
				t.Errorf("answer id %s code %d %v, want id %s code %d %s", resp.ID, resp.Error.Code, resp.Error.Data["code"], c.id, c.code, c.dataCode)
			}
		})
	}
	// A listed method that reaches no handler still answers without the value.
	out := r.Serve(t.Context(), s15Device(RoleMember), []byte(envSet("11", `"API_KEY"`, sec)))
	secrets.AssertAbsent(t, "answer to an unhandled call", out)
	if resp := s15Decode(t, out); resp == nil || resp.Error == nil {
		t.Errorf("no error answer for an unhandled env.set")
	}
	capture.AssertNoSecrets(t)
}

func TestF02_B_handlerErrorMapping(t *testing.T) {
	r := s15Router()
	r.handle("hello", func(context.Context, *Request) (any, error) {
		return nil, &Error{Code: -32000, DataCode: "not_found", Message: "The target does not exist."}
	})
	r.handle("device.list", func(context.Context, *Request) (any, error) {
		return nil, errors.New("disk on fire")
	})
	r.handle("integration.list", func(context.Context, *Request) (any, error) {
		return map[string]any{"name": "x", "n": 1}, nil
	})
	owner := s15Device(RoleOwner)

	resp := s15Serve(t, r, owner, s15Req("1", "hello", `{}`))
	s15WantError(t, resp, -32000, "not_found", "", "1")
	if resp != nil && resp.Error != nil && resp.Error.Message != "The target does not exist." {
		t.Errorf("message = %q, want the handler's message", resp.Error.Message)
	}

	resp = s15Serve(t, r, owner, s15Req("2", "device.list", `{}`))
	s15WantError(t, resp, -32000, "internal", "", "2")
	if resp != nil && resp.Error != nil && strings.Contains(resp.Error.Message, "disk on fire") {
		t.Errorf("an unexpected handler error reached the message")
	}

	resp = s15Serve(t, r, owner, s15Req("3", "integration.list", `{}`))
	s15WantResult(t, resp, "3")
	if resp != nil && resp.Result != nil {
		var got map[string]any
		if json.Unmarshal(resp.Result, &got) != nil || got["name"] != "x" || got["n"] != float64(1) {
			t.Errorf("result = %s, want the handler's object", resp.Result)
		}
	}
}

func TestF02_B_principalReadPerRequestRoleChangeAndRevocation(t *testing.T) {
	r := s15Router()
	calls := s15Count(r, "terminal.open")
	params := s15Fixture(t, "terminal.open.params.json")
	p := s15Device(RoleMember)

	s15WantResult(t, s15Serve(t, r, p, s15Req("1", "terminal.open", params)), "1")
	p.set(RoleViewer, false)
	s15WantError(t, s15Serve(t, r, p, s15Req("2", "terminal.open", params)), -32000, "permission_denied", "member", "2")
	p.set(RoleMember, false)
	s15WantResult(t, s15Serve(t, r, p, s15Req("3", "terminal.open", params)), "3")
	if n := calls.Load(); n != 2 {
		t.Errorf("handler ran %d times, want 2", n)
	}

	p.set(RoleOwner, true)
	if resp := s15Serve(t, r, p, s15Req("4", "terminal.open", params)); resp != nil && resp.Error == nil {
		t.Errorf("a revoked device got a result")
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("handler ran for a revoked device")
	}
}

func TestF02_B_handlerGetsRawParamsAndProofBytes(t *testing.T) {
	r := s15Router()
	var got *Request
	r.handle("action.run", func(_ context.Context, req *Request) (any, error) {
		got = req
		return map[string]any{}, nil
	})
	p := s15Device(RoleMember)
	fixture := s15Fixture(t, "action.run.params.json")
	params := "{ \n\t" + fixture[1:len(fixture)-1] + " }"
	proof := `{ "sig" : "MEQCIBERERERERERERERERERERERERERERERERERERERERERAiAiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIg==", "nonce":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=" }`
	msg := `{"proof": ` + proof + `, "params" : ` + params + `, "method":"action.run","id":12,"jsonrpc":"2.0"}`

	s15WantResult(t, s15Serve(t, r, p, msg), "12")
	if got == nil {
		t.Fatalf("handler did not run")
	}
	if !bytes.Equal(got.Params, []byte(params)) {
		t.Errorf("Params = %q, want the bytes as received %q", got.Params, params)
	}
	if !bytes.Equal(got.Proof, []byte(proof)) {
		t.Errorf("Proof = %q, want the bytes as received %q", got.Proof, proof)
	}
	if got.ID != 12 || got.Method != "action.run" || got.Info.Name != "action.run" || got.Principal != Principal(p) {
		t.Errorf("request = id %d method %q info %q principal %v", got.ID, got.Method, got.Info.Name, got.Principal)
	}

	got = nil
	s15WantResult(t, s15Serve(t, r, p, s15Req("13", "action.run", fixture)), "13")
	if got == nil || got.Proof != nil {
		t.Errorf("a request without proof gave the handler a proof")
	}

	got = nil
	s15WantResult(t, s15Serve(t, r, p, `{"jsonrpc":"2.0","id":9007199254740991,"method":"action.run","params":`+fixture+`}`), "9007199254740991")
	if got == nil || got.ID != 9007199254740991 {
		t.Errorf("the largest id did not reach the handler unchanged")
	}
}

func TestF02_B_serveIsSafeForConcurrentUse(t *testing.T) {
	r := s15Router()
	calls := s15Count(r, "hello")
	p := s15Device(RoleViewer)
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Go(func() {
			id := strconv.Itoa(i)
			out := r.Serve(context.Background(), p, []byte(s15Req(id, "hello", `{}`)))
			var resp s15Resp
			if json.Unmarshal(out, &resp) != nil || string(resp.ID) != id || resp.Result == nil {
				t.Errorf("request %s: wrong or missing answer", id)
			}
		})
	}
	wg.Wait()
	if n := calls.Load(); n != 64 {
		t.Errorf("handler ran %d times, want 64", n)
	}
}
