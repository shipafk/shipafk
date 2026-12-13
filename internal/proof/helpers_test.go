package proof_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/proof"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/testkit"
)

// S22 (F-07 AC2, Go leg). The contract these tests rely on:
//
//   - proof.New(proof.Config{Keys, Clock, Rand, Logger}) returns a *proof.Service; Keys is
//     the device proof key source (*member.Service in the daemon), Rand the nonce source
//     (nil = crypto/rand), Clock the server clock;
//   - Service.Challenge is the auth.challenge handler, registered through router.Register;
//   - Service is the router's rpc.ProofChecker (router.SetProofChecker);
//   - proof.SignedBytes(nonce, rawParams, method) is the PROTOCOL 6.3 signed bytes.
//
// Every x-proof always method used here (integration.connect.submit, env.reveal) has a
// counting stub handler on a test router.

const (
	submit        = "integration.connect.submit"
	reveal        = "env.reveal"
	submitParams  = `{"id":"github","method":"token","values":{"token":"abc"},"scope":"server"}`
	allowedProj   = "01J0000000000000000000000A"
	deniedProj    = "01J0000000000000000000000D"
	revealAllowed = `{"project_id":"` + allowedProj + `","path":".env","key":"API_KEY"}`
	revealDenied  = `{"project_id":"` + deniedProj + `","path":".env","key":"API_KEY"}`
)

var start = time.UnixMilli(1_800_000_000_000)

// caller is a paired device connection; the router reads Role on every request.
type caller struct {
	member, device string
	role           atomic.Int32
}

func (c *caller) Pairing() bool                { return false }
func (c *caller) Role() rpc.Role               { return rpc.Role(c.role.Load()) }
func (c *caller) Revoked() bool                { return false }
func (c *caller) MemberID() string             { return c.member }
func (c *caller) DeviceID() string             { return c.device }
func (c *caller) HasProjectAccess(string) bool { return true }

// plain is a Principal that is not an rpc.Caller: it names no device.
type plain struct{}

func (plain) Pairing() bool  { return false }
func (plain) Role() rpc.Role { return rpc.RoleOwner }
func (plain) Revoked() bool  { return false }

// keys is a fake device key source: a removed entry is a revoked or removed device.
type keys struct {
	mu sync.Mutex
	m  map[string][]byte
}

func (k *keys) ProofPublicKey(_ context.Context, deviceID string) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if b, ok := k.m[deviceID]; ok {
		return slices.Clone(b), nil
	}
	return nil, errors.New("no active device")
}

func (k *keys) set(deviceID string, spki []byte) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.m[deviceID] = spki
}

func (k *keys) remove(deviceID string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.m, deviceID)
}

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) bytes() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.b.Bytes())
}

type rig struct {
	t       *testing.T
	router  *rpc.Router
	svc     *proof.Service
	clk     *clock.Fake
	keys    *keys
	logs    *lockedBuf
	secrets *testkit.Secrets
	ran     atomic.Int32
	ids     atomic.Int64
}

func newRig(t *testing.T, rnd io.Reader) *rig {
	return newRigKeys(t, rnd, nil)
}

// newRigKeys builds a router with auth.challenge, the proof checker and counting stub
// handlers. src nil uses the rig's fake key map.
func newRigKeys(t *testing.T, rnd io.Reader, src proof.Keys) *rig {
	t.Helper()
	r := &rig{t: t, clk: clock.NewFake(start), keys: &keys{m: map[string][]byte{}}, logs: &lockedBuf{}, secrets: testkit.NewSecrets()}
	if src == nil {
		src = r.keys
	}
	log := slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r.router = rpc.NewRouter(log)
	r.svc = proof.New(proof.Config{Keys: src, Clock: r.clk, Rand: rnd, Logger: log})
	r.router.Register("auth.challenge", r.svc.Challenge)
	r.router.SetProofChecker(r.svc)
	r.router.SetResolver("project_id", func(_ context.Context, id string) (rpc.Target, error) {
		if id == deniedProj {
			return rpc.Target{}, errors.New("no such project")
		}
		return rpc.Target{ProjectID: id}, nil
	})
	stub := func(_ context.Context, req *rpc.Request) (any, error) {
		r.ran.Add(1)
		if req.Method == submit {
			return map[string]string{"status": "connected"}, nil
		}
		return map[string]string{"value": "redacted"}, nil
	}
	r.router.Register(submit, stub)
	r.router.Register(reveal, stub)
	t.Cleanup(func() { r.secrets.AssertAbsent(t, "proof and router logs", r.logs.bytes()) })
	return r
}

type device struct {
	c   *caller
	key *ecdsa.PrivateKey
}

func newKey(t *testing.T) (*ecdsa.PrivateKey, []byte) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return k, spki
}

// newDevice is a paired device with a throwaway proof key known to the key source.
func (r *rig) newDevice(role rpc.Role) *device {
	r.t.Helper()
	n := r.ids.Add(1)
	d := &device{c: &caller{member: fmt.Sprintf("01JM%022d", n), device: fmt.Sprintf("01JD%022d", n)}}
	d.c.role.Store(int32(role))
	var spki []byte
	d.key, spki = newKey(r.t)
	r.secrets.Add(r.t, "proof spki", b64(spki))
	r.keys.set(d.c.device, spki)
	return d
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

type answer struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			Code string `json:"code"`
		} `json:"data"`
	} `json:"error"`
	raw []byte
}

func (a answer) code() string {
	if a.Error == nil {
		return ""
	}
	return a.Error.Data.Code
}

// serve sends one request on d's connection; params is put on the wire byte for byte.
// Safe from any goroutine.
func (r *rig) serve(c rpc.Principal, method, params string, proofMember []byte) answer {
	id := r.ids.Add(1)
	msg := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s`, id, method, params)
	if proofMember != nil {
		msg += `,"proof":` + string(proofMember)
	}
	msg += "}"
	out := r.router.Serve(context.Background(), c, []byte(msg))
	a := answer{raw: out}
	if err := json.Unmarshal(out, &a); err != nil {
		r.t.Errorf("%s: answer is not JSON: %v", method, err)
	}
	return a
}

// challenge calls auth.challenge on d's connection and returns the nonce bytes.
func (r *rig) challenge(d *device) []byte {
	r.t.Helper()
	a := r.serve(d.c, "auth.challenge", `{}`, nil)
	if a.Error != nil {
		r.t.Fatalf("auth.challenge: refused with %d %q, want a nonce", a.Error.Code, a.code())
	}
	var res struct {
		Nonce string `json:"nonce"`
	}
	if err := json.Unmarshal(a.Result, &res); err != nil {
		r.t.Fatalf("auth.challenge result: %v", err)
	}
	nonce, err := base64.StdEncoding.Strict().DecodeString(res.Nonce)
	if err != nil || len(nonce) != 32 {
		r.t.Fatalf("auth.challenge nonce is not strict Base64 of 32 bytes (decoded %d bytes, err %v)", len(nonce), err)
	}
	r.secrets.Add(r.t, "nonce", res.Nonce)
	return nonce
}

// signedBytes is the test's own PROTOCOL 6.3 construction, independent of the package.
func signedBytes(nonce []byte, params, method string) []byte {
	h := sha256.Sum256([]byte(params))
	b := append([]byte("proof/1\x00"), nonce...)
	b = append(b, h[:]...)
	return append(b, method...)
}

func signWith(t *testing.T, k *ecdsa.PrivateKey, nonce []byte, params, method string) []byte {
	t.Helper()
	digest := sha256.Sum256(signedBytes(nonce, params, method))
	sig, err := ecdsa.SignASN1(rand.Reader, k, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return sig
}

func proofJSON(nonceB64, sigB64 string) []byte {
	return fmt.Appendf(nil, `{"nonce":%q,"sig":%q}`, nonceB64, sigB64)
}

// proofFor is a valid proof of d over nonce, params and method.
func (r *rig) proofFor(d *device, nonce []byte, params, method string) []byte {
	r.t.Helper()
	return r.proofSig(nonce, signWith(r.t, d.key, nonce, params, method))
}

func (r *rig) proofSig(nonce, sig []byte) []byte {
	r.t.Helper()
	return proofJSON(b64(nonce), r.secrets.Add(r.t, "signature", b64(sig)))
}

// mustRun expects the handler to run exactly once more.
func (r *rig) mustRun(d *device, method, params string, proofMember []byte, what string) {
	r.t.Helper()
	before := r.ran.Load()
	a := r.serve(d.c, method, params, proofMember)
	if a.Error != nil {
		r.t.Fatalf("%s: refused with %d %q, want the handler to run", what, a.Error.Code, a.code())
	}
	if got := r.ran.Load(); got != before+1 {
		r.t.Fatalf("%s: handler ran %d times, want 1", what, got-before)
	}
}

// mustRefuse expects -32000 proof_required and the handler not to run.
func (r *rig) mustRefuse(c rpc.Principal, method, params string, proofMember []byte, what string) answer {
	r.t.Helper()
	before := r.ran.Load()
	a := r.serve(c, method, params, proofMember)
	if a.Error == nil || a.Error.Code != -32000 || a.code() != "proof_required" {
		got := "a result"
		if a.Error != nil {
			got = fmt.Sprintf("%d %q", a.Error.Code, a.code())
		}
		r.t.Fatalf("%s: got %s, want -32000 proof_required", what, got)
	}
	if got := r.ran.Load(); got != before {
		r.t.Fatalf("%s: handler ran %d times, want 0", what, got-before)
	}
	return a
}

// mustFailWith expects an earlier-step refusal with the given error code and data code.
func (r *rig) mustFailWith(d *device, method, params string, proofMember []byte, code int, dataCode, what string) {
	r.t.Helper()
	before := r.ran.Load()
	a := r.serve(d.c, method, params, proofMember)
	if a.Error == nil || a.Error.Code != code || a.code() != dataCode {
		r.t.Fatalf("%s: got %+v, want %d %q", what, a.Error, code, dataCode)
	}
	if r.ran.Load() != before {
		r.t.Fatalf("%s: the handler ran", what)
	}
}
