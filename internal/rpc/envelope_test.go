package rpc

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/testkit"
)

// PROTOCOL.md section 6.1 classification (step 1 of section 6.2), with
// hand-written expectations: every invalid rpc.request fixture, plus not
// JSON, batches, scalars, notifications and the id range.

type s15Want struct {
	discard bool   // a notification: no answer at all
	code    int    // error.code; 0 means the message passes step 1
	id      string // the raw id token of the answer
}

// s15InvalidFixtures maps each protocol/fixtures/invalid/rpc.request.payload.<name>.json
// to its answer. An id is echoed only when it is a valid id.
var s15InvalidFixtures = map[string]s15Want{
	"extra-member":           {code: -32600, id: "7"},
	"id-exponent":            {code: -32600, id: "null"},
	"id-fraction-integral":   {code: -32600, id: "null"},
	"id-fraction":            {code: -32600, id: "null"},
	"id-missing":             {discard: true},
	"id-negative":            {code: -32600, id: "null"},
	"id-null":                {code: -32600, id: "null"},
	"id-string":              {code: -32600, id: "null"},
	"id-too-large":           {code: -32600, id: "null"},
	"jsonrpc-1":              {code: -32600, id: "7"},
	"jsonrpc-missing":        {code: -32600, id: "7"},
	"method-missing":         {code: -32600, id: "7"},
	"method-number":          {code: -32600, id: "7"},
	"params-array":           {code: -32600, id: "7"},
	"params-missing":         {code: -32600, id: "7"},
	"params-null":            {code: -32600, id: "7"},
	"params-string":          {code: -32600, id: "7"},
	"proof-extra-member":     {code: -32600, id: "7"},
	"proof-missing-nonce":    {code: -32600, id: "7"},
	"proof-missing-sig":      {code: -32600, id: "7"},
	"proof-nonce-bad-char":   {code: -32600, id: "7"},
	"proof-nonce-no-padding": {code: -32600, id: "7"},
	"proof-not-object":       {code: -32600, id: "7"},
}

const s15Hello = `{"jsonrpc":"2.0","id":1,"method":"hello","params":{}}`

// s15Extra are hand-written messages beyond the fixtures.
var s15Extra = []struct {
	name string
	msg  string
	want s15Want
}{
	{"truncated", `{"jsonrpc":"2.0","id":1,"method":"hello","params":{}`, s15Want{code: -32700, id: "null"}},
	{"not json", `hello`, s15Want{code: -32700, id: "null"}},
	{"empty", ``, s15Want{code: -32700, id: "null"}},
	{"trailing garbage", s15Hello + ` x`, s15Want{code: -32700, id: "null"}},
	{"two objects", s15Hello + s15Hello, s15Want{code: -32700, id: "null"}},
	{"batch of one", `[` + s15Hello + `]`, s15Want{code: -32600, id: "null"}},
	{"batch of two", `[` + s15Hello + `,` + strings.Replace(s15Hello, `"id":1`, `"id":2`, 1) + `]`, s15Want{code: -32600, id: "null"}},
	{"empty batch", `[]`, s15Want{code: -32600, id: "null"}},
	{"number", `7`, s15Want{code: -32600, id: "null"}},
	{"string", `"x"`, s15Want{code: -32600, id: "null"}},
	{"null", `null`, s15Want{code: -32600, id: "null"}},
	{"true", `true`, s15Want{code: -32600, id: "null"}},
	{"empty object", `{}`, s15Want{code: -32600, id: "null"}},
	{"notification", `{"jsonrpc":"2.0","method":"hello","params":{}}`, s15Want{discard: true}},
	{"notification unknown method", `{"jsonrpc":"2.0","method":"no.such.method","params":{"a":1}}`, s15Want{discard: true}},
	{"notification with proof", `{"jsonrpc":"2.0","method":"env.reveal","params":{},"proof":{"nonce":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=","sig":"MEQCIBERERERERERERERERERERERERERERERERERERERERERAiAiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIg=="}}`, s15Want{discard: true}},
	{"notification without params", `{"jsonrpc":"2.0","method":"hello"}`, s15Want{code: -32600, id: "null"}},
	{"notification wrong jsonrpc", `{"jsonrpc":"1.0","method":"hello","params":{}}`, s15Want{code: -32600, id: "null"}},
	{"notification extra member", `{"jsonrpc":"2.0","method":"hello","params":{},"x":1}`, s15Want{code: -32600, id: "null"}},
	{"valid id, no params", `{"jsonrpc":"2.0","id":42,"method":"hello"}`, s15Want{code: -32600, id: "42"}},
	{"envelope before lookup", `{"jsonrpc":"2.0","id":3,"method":"no.such.method"}`, s15Want{code: -32600, id: "3"}},
	{"id zero", `{"jsonrpc":"2.0","id":0,"method":"hello","params":{}}`, s15Want{id: "0"}},
	{"id max", `{"jsonrpc":"2.0","id":9007199254740991,"method":"hello","params":{}}`, s15Want{id: "9007199254740991"}},
	{"id max plus one", `{"jsonrpc":"2.0","id":9007199254740992,"method":"hello","params":{}}`, s15Want{code: -32600, id: "null"}},
	{"id huge", `{"jsonrpc":"2.0","id":18446744073709551616,"method":"hello","params":{}}`, s15Want{code: -32600, id: "null"}},
	{"id minus one", `{"jsonrpc":"2.0","id":-1,"method":"hello","params":{}}`, s15Want{code: -32600, id: "null"}},
	{"id object", `{"jsonrpc":"2.0","id":{},"method":"hello","params":{}}`, s15Want{code: -32600, id: "null"}},
	{"params object", `{"jsonrpc":"2.0","id":5,"method":"hello","params":{}}`, s15Want{id: "5"}},
	{"params true", `{"jsonrpc":"2.0","id":5,"method":"hello","params":true}`, s15Want{code: -32600, id: "5"}},
}

func TestF02_B_envelopeClassificationTable(t *testing.T) {
	r := s15Router()
	counts := map[string]func() int64{}
	for _, m := range []string{"hello", "fs.read", "env.reveal"} {
		counts[m] = s15Count(r, m).Load
	}
	calls := func() (n int64) {
		for _, c := range counts {
			n += c()
		}
		return n
	}
	owner := s15Device(RoleOwner)

	check := func(t *testing.T, msg string, want s15Want) {
		t.Helper()
		before := calls()
		resp := s15Serve(t, r, owner, msg)
		switch {
		case want.discard:
			if resp != nil {
				t.Errorf("a notification was answered")
			}
		case want.code == 0:
			if resp == nil {
				t.Fatalf("no answer to a request")
			}
			if string(resp.ID) != want.id {
				t.Errorf("id = %s, want %s", resp.ID, want.id)
			}
			if resp.Error != nil && (resp.Error.Code == -32700 || resp.Error.Code == -32600) {
				t.Errorf("a valid envelope got error %d", resp.Error.Code)
			}
			return
		default:
			s15WantError(t, resp, want.code, "invalid_argument", "", want.id)
		}
		if n := calls() - before; n != 0 {
			t.Errorf("a handler ran %d times for a message that is not a valid request", n)
		}
	}

	// The table covers exactly the committed invalid rpc.request fixtures.
	dir := filepath.Join(testkit.RepoRoot(t), "protocol", "fixtures", "invalid")
	paths, err := filepath.Glob(filepath.Join(dir, "rpc.request.payload.*.json"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range paths {
		names = append(names, strings.TrimSuffix(strings.TrimPrefix(filepath.Base(p), "rpc.request.payload."), ".json"))
	}
	var want []string
	for name := range s15InvalidFixtures {
		want = append(want, name)
	}
	slices.Sort(names)
	slices.Sort(want)
	if len(want) != 23 || !slices.Equal(names, want) {
		t.Errorf("invalid rpc.request fixtures = %v, table has %v", names, want)
	}

	for name, w := range s15InvalidFixtures {
		t.Run("invalid/"+name, func(t *testing.T) {
			b, err := os.ReadFile(filepath.Join(dir, "rpc.request.payload."+name+".json"))
			if err != nil {
				t.Fatal(err)
			}
			check(t, strings.TrimSpace(string(b)), w)
		})
	}
	valid := map[string]string{
		"rpc.request.payload.json":              "7",
		"rpc.request.payload.empty-params.json": "1",
		"rpc.request.payload.id-max.json":       "9007199254740991",
		"rpc.request.payload.id-zero.json":      "0",
		"rpc.request.payload.proof.json":        "9",
	}
	for name, id := range valid {
		t.Run("valid/"+name, func(t *testing.T) {
			check(t, s15Fixture(t, name), s15Want{id: id})
		})
	}
	for _, c := range s15Extra {
		t.Run("extra/"+c.name, func(t *testing.T) {
			check(t, c.msg, c.want)
		})
	}
	// A batch is never partly processed, also on a pairing connection.
	before := calls()
	s15WantError(t, s15Serve(t, r, s15Pairing(), `[`+s15Hello+`]`), -32600, "invalid_argument", "", "null")
	if calls() != before {
		t.Errorf("a batch element was processed")
	}
}
