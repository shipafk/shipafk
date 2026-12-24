package rpc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/testkit"
)

// fuzzCaller is a caller with no access to any project. The handlers note on it which
// methods reached them.
type fuzzCaller struct {
	pairing, revoked bool
	role             Role
	ran              []string
}

func (c *fuzzCaller) Pairing() bool                { return c.pairing }
func (c *fuzzCaller) Role() Role                   { return c.role }
func (c *fuzzCaller) Revoked() bool                { return c.revoked }
func (c *fuzzCaller) MemberID() string             { return "01J0000000000000000000000M" }
func (c *fuzzCaller) DeviceID() string             { return "01J0000000000000000000000D" }
func (c *fuzzCaller) HasProjectAccess(string) bool { return false }

// fuzzCallers is one caller of every standing.
func fuzzCallers() map[string]*fuzzCaller {
	return map[string]*fuzzCaller{
		"owner":   {role: RoleOwner},
		"admin":   {role: RoleAdmin},
		"member":  {role: RoleMember},
		"viewer":  {role: RoleViewer},
		"no role": {},
		"revoked": {role: RoleOwner, revoked: true},
		"pairing": {pairing: true},
	}
}

// fuzzAllowed is PROTOCOL 6.2 steps 3, 5 and 6 for a fuzzCaller, written apart from the
// router: it has no project access and can give no proof.
func fuzzAllowed(c *fuzzCaller, info MethodInfo) bool {
	switch {
	case c.revoked:
		return false
	case c.pairing:
		return info.Pairing
	case info.Pairing, c.role < RoleViewer, c.role < info.MinRole:
		return false
	case info.Scope != ScopeServer && c.role < RoleAdmin:
		return false
	}
	return info.Proof != ProofAlways
}

type fuzzRefuseProof struct{}

func (fuzzRefuseProof) CheckProof(context.Context, *Request) error { return errors.New("refused") }

// fuzzRouter serves every method of the schema through Register, with targets that always
// resolve and no proof that ever verifies.
func fuzzRouter() *Router {
	r := s15Router()
	r.SetProofChecker(fuzzRefuseProof{})
	for _, name := range Names() {
		if info, _ := Lookup(name); info.ScopeKey != "" {
			r.SetResolver(info.ScopeKey, func(context.Context, string) (Target, error) {
				return Target{ProjectID: "01J0000000000000000000000P", SessionID: "01J0000000000000000000000S"}, nil
			})
		}
		r.Register(name, func(_ context.Context, req *Request) (any, error) {
			c := req.Principal.(*fuzzCaller)
			c.ran = append(c.ran, req.Method)
			return map[string]any{}, nil
		})
	}
	return r
}

func fuzzRequest(method string, params []byte) []byte {
	return fmt.Appendf(nil, `{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params)
}

// FuzzEnvelope serves any message, and any params under any method name of the schema, to
// a caller of every standing. No handler runs for a caller without the right to it, and
// every answer is a valid rpc.response.
func FuzzEnvelope(f *testing.F) {
	names := Names()
	dir := filepath.Join(testkit.RepoRoot(f), "protocol", "fixtures")
	for i, name := range names {
		paths, err := filepath.Glob(filepath.Join(dir, name+".params*.json"))
		if err != nil {
			f.Fatal(err)
		}
		if len(paths) == 0 {
			f.Add(fuzzRequest(name, []byte(`{}`)), uint16(i), []byte(`{}`))
		}
		for _, path := range paths {
			b, err := os.ReadFile(path)
			if err != nil {
				f.Fatal(err)
			}
			b = bytes.TrimSpace(b)
			f.Add(fuzzRequest(name, b), uint16(i), b)
		}
	}
	for _, msg := range []string{
		``, `{`, `[]`, `7`, `null`, `{}`,
		`{"jsonrpc":"2.0","method":"hello","params":{}}`,
		`{"jsonrpc":"2.0","id":-1,"method":"hello","params":{}}`,
		`{"jsonrpc":"2.0","id":1,"method":"hello","method":"env.reveal","params":{}}`,
		`{"jsonrpc":"2.0","id":1,"method":"env.reveal","params":{},"proof":{"nonce":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=","sig":"MEQ="}}`,
	} {
		f.Add([]byte(msg), uint16(0), []byte(msg))
	}

	r := fuzzRouter()
	f.Fuzz(func(t *testing.T, msg []byte, method uint16, params []byte) {
		defer time.AfterFunc(30*time.Second, func() { panic("fuzz: Serve did not return") }).Stop()

		built := fuzzRequest(names[int(method)%len(names)], params)
		for _, m := range [][]byte{msg, built} {
			for who, c := range fuzzCallers() {
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				out := r.Serve(context.Background(), c, m)
				runtime.ReadMemStats(&after)
				if got, limit := after.TotalAlloc-before.TotalAlloc, uint64(64<<20)+1024*uint64(len(m)); got > limit {
					t.Errorf("a message of %d bytes allocated %d bytes, limit %d", len(m), got, limit)
				}

				if len(out) > maxMessage {
					t.Errorf("%s: an answer of %d bytes does not fit one frame", who, len(out))
				}
				resp := s15Decode(t, out)
				if len(c.ran) > 1 {
					t.Errorf("%s: one message ran %d handlers", who, len(c.ran))
				}
				if resp != nil && resp.Result != nil && len(c.ran) == 0 {
					t.Errorf("%s: a result without a handler", who)
				}
				for _, name := range c.ran {
					if info, ok := Lookup(name); !ok || !fuzzAllowed(c, info) {
						t.Errorf("%s reached the handler of %s without the right to it", who, name)
					}
				}
			}
		}
	})
}

// The property above would hold for a router that never runs anything, so: the setup does
// reach handlers.
func TestFuzzEnvelopeSetupReachesHandlers(t *testing.T) {
	r := fuzzRouter()
	for who, c := range fuzzCallers() {
		method, params := "hello", `{}`
		if c.pairing {
			method, params = "pair.complete", string(bytes.TrimSpace(testkit.Fixture(t, "pair.complete.params.json")))
		}
		r.Serve(t.Context(), c, fuzzRequest(method, []byte(params)))
		want := 1
		if c.revoked || (!c.pairing && c.role == 0) {
			want = 0
		}
		if len(c.ran) != want {
			t.Errorf("%s: %s ran %d handlers, want %d", who, method, len(c.ran), want)
		}
	}
}
