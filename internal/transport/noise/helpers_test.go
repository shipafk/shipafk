package noise

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	flynn "github.com/flynn/noise"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/testkit"
)

// serverTimeMs is the section 8 server_time constant.
const serverTimeMs = 1765000000000

// fixtureDeviceID is the device id the handshake.init fixtures use.
const fixtureDeviceID = "01J9ZX3K8Q4V7M2N5B6C1D0E8F"

var testSuite = flynn.NewCipherSuite(flynn.DH25519, flynn.CipherChaChaPoly, flynn.HashSHA256)

type hsVector struct {
	Name             string `json:"name"`
	ProtocolName     string `json:"protocol_name"`
	ServerID         string `json:"server_id"`
	InitPrologue     string `json:"init_prologue"`
	InitStatic       string `json:"init_static"`
	InitEphemeral    string `json:"init_ephemeral"`
	InitRemoteStatic string `json:"init_remote_static"`
	RespPrologue     string `json:"resp_prologue"`
	RespStatic       string `json:"resp_static"`
	RespEphemeral    string `json:"resp_ephemeral"`
	Messages         []struct {
		Payload    string `json:"payload"`
		Ciphertext string `json:"ciphertext"`
	} `json:"messages"`
	HandshakeHash string `json:"handshake_hash"`
}

func handshakeVectors(t *testing.T) map[string]hsVector {
	t.Helper()
	var f struct {
		Vectors []hsVector `json:"vectors"`
	}
	if err := json.Unmarshal(testkit.Vector(t, "handshake.json"), &f); err != nil {
		t.Fatalf("handshake.json: %v", err)
	}
	m := map[string]hsVector{}
	for _, v := range f.Vectors {
		m[v.Name] = v
	}
	for _, n := range []string{"accept", "reject_revoked", "reject_unknown", "pairing"} {
		if _, ok := m[n]; !ok {
			t.Fatalf("handshake.json lacks case %q", n)
		}
	}
	return m
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("hex: %v", err)
	}
	return b
}

// keypairOf builds the X25519 key pair whose private key is priv.
func keypairOf(t *testing.T, priv []byte) Keypair {
	t.Helper()
	k, err := ecdh.X25519().NewPrivateKey(priv)
	if err != nil {
		t.Fatalf("x25519: %v", err)
	}
	return Keypair{Private: priv, Public: k.PublicKey().Bytes()}
}

func newKeypair(t *testing.T) Keypair {
	t.Helper()
	k, err := testSuite.GenerateKeypair(rand.Reader)
	if err != nil {
		t.Fatalf("keypair: %v", err)
	}
	return Keypair{Private: k.Private, Public: k.Public}
}

// fixture reads protocol/fixtures/<sub>/<name> without the trailing newline.
func fixture(t *testing.T, sub, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(testkit.RepoRoot(t), "protocol", "fixtures", sub, name))
	if err != nil {
		t.Fatalf("fixture: %v", err)
	}
	return bytes.TrimSpace(b)
}

// fakeDevices maps a Noise public key to a device row and counts lookups.
type fakeDevices struct {
	mu    sync.Mutex
	rows  map[string]Device
	calls int
}

func (f *fakeDevices) add(pub []byte, d Device) *fakeDevices {
	if f.rows == nil {
		f.rows = map[string]Device{}
	}
	f.rows[string(pub)] = d
	return f
}

func (f *fakeDevices) LookupNoiseKey(_ context.Context, pub []byte) (Device, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	d, ok := f.rows[string(pub)]
	return d, ok, nil
}

// fakeTokens answers Redeem with code for every token and records the tokens it saw.
type fakeTokens struct {
	mu   sync.Mutex
	code RejectCode
	seen []string
}

func (f *fakeTokens) Redeem(_ context.Context, token string) (RejectCode, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, token)
	return f.code, nil
}

func (f *fakeTokens) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.seen)
}

// server is a responder with its static key, server id and fakes.
type server struct {
	static  Keypair
	id      string
	devices *fakeDevices
	tokens  *fakeTokens
	resp    *Responder
}

const testServerID = "srv_eh7ddx5bksrgcytl7bkai36se4" // PROTOCOL 2.2 example

// newServer builds a responder at protocol version s (0: ProtocolVersion).
func newServer(t *testing.T, s int) *server {
	t.Helper()
	sv := &server{static: newKeypair(t), id: testServerID, devices: &fakeDevices{}, tokens: &fakeTokens{}}
	r, err := NewResponder(ResponderConfig{
		Static:        sv.static,
		ServerID:      sv.id,
		Devices:       sv.devices,
		Tokens:        sv.tokens,
		Clock:         clock.NewFake(time.UnixMilli(serverTimeMs)),
		serverVersion: s,
	})
	if err != nil {
		t.Fatalf("NewResponder: %v", err)
	}
	sv.resp = r
	return sv
}

// rawInit is a plain flynn/noise initiator that sends any payload bytes, so tests
// reach responder paths the production initiator never produces.
type rawInit struct {
	hs *flynn.HandshakeState
}

func newRawInit(t *testing.T, static Keypair, serverStatic []byte, serverID string) *rawInit {
	t.Helper()
	hs, err := flynn.NewHandshakeState(flynn.Config{
		CipherSuite:   testSuite,
		Pattern:       flynn.HandshakeIK,
		Initiator:     true,
		Prologue:      []byte(brand.ProloguePrefix + serverID),
		StaticKeypair: flynn.DHKey{Private: static.Private, Public: static.Public},
		PeerStatic:    serverStatic,
	})
	if err != nil {
		t.Fatalf("raw initiator: %v", err)
	}
	return &rawInit{hs: hs}
}

func (r *rawInit) msg1(t *testing.T, payload []byte) []byte {
	t.Helper()
	m, _, _, err := r.hs.WriteMessage(nil, payload)
	if err != nil {
		t.Fatalf("raw message 1: %v", err)
	}
	return m
}

// payload2 decrypts message 2 and returns its payload.
func (r *rawInit) payload2(t *testing.T, msg2 []byte) []byte {
	t.Helper()
	p, _, _, err := r.hs.ReadMessage(nil, msg2)
	if err != nil {
		t.Fatalf("raw message 2 does not decrypt: %v", err)
	}
	return p
}

// outcome is what Respond did with one message 1.
type outcome struct {
	msg2 []byte
	sess *Session
	err  error
}

func (o outcome) reject() *Reject {
	var r *Reject
	if errors.As(o.err, &r) {
		return r
	}
	return nil
}

// sendRaw sends payload as message 1 from a fresh device key.
func (sv *server) sendRaw(t *testing.T, static Keypair, payload []byte) (outcome, *rawInit) {
	t.Helper()
	ri := newRawInit(t, static, sv.static.Public, sv.id)
	m2, s, err := sv.resp.Respond(context.Background(), ri.msg1(t, payload))
	return outcome{m2, s, err}, ri
}

// wantClosed asserts the responder closed without message 2 and without a session.
func wantClosed(t *testing.T, o outcome) {
	t.Helper()
	if o.msg2 != nil || o.sess != nil || o.err == nil || o.reject() != nil {
		t.Fatalf("want close without message 2: msg2=%d bytes, session=%v, err=%v", len(o.msg2), o.sess != nil, o.err)
	}
}

// wantReject asserts a reject with code and no session, and that message 2's
// payload is exactly want.
func wantReject(t *testing.T, o outcome, ri *rawInit, code RejectCode, want []byte) {
	t.Helper()
	r := o.reject()
	if r == nil || r.Code != code || o.sess != nil || o.msg2 == nil {
		t.Fatalf("want reject %s with message 2 and no session: msg2=%d bytes, session=%v, err=%v", code, len(o.msg2), o.sess != nil, o.err)
	}
	if got := ri.payload2(t, o.msg2); !bytes.Equal(got, want) {
		t.Fatalf("reject payload:\n got %s\nwant %s", got, want)
	}
}

func deviceInit(id string, protocol int) []byte {
	return []byte(`{"v":1,"device_id":"` + id + `","pair_token":null,"app":{"platform":"ios","version":"1.0.0","protocol":` + itoa(protocol) + `}}`)
}

func pairingInit(token string, protocol int) []byte {
	return []byte(`{"v":1,"device_id":null,"pair_token":"` + token + `","app":{"platform":"ios","version":"1.0.0","protocol":` + itoa(protocol) + `}}`)
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

const testPairToken = "01J9ZX4M2T6W8Y1A3C5E7G9HJK.kvrtq2oc5dlh6wzp4ajmy7nsbf"
