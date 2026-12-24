package main

// Tests for slice C4 (F-02, M0): the vector generator protocol/cmd/vectors and
// the committed files in protocol/vectors/, against PROTOCOL.md sections 2.4,
// 3, 4, 6.3 and 8. oracle_test.go re-derives every value independently, so these
// tests do not depend on how the generator is written.
//
// CONTRACT the builder implements (package main, in main.go, noise.go and
// frame.go; delete stub.go). go.mod gains github.com/flynn/noise and
// golang.org/x/crypto (the tests themselves import golang.org/x/crypto/
// chacha20poly1305 and the core module's internal/brand package).
//
//	func Generate(dir string) error
//	    Writes exactly handshake.json, transport.json, frames.json, proof.json
//	    and certificate.json into dir (existing files are overwritten), byte for
//	    byte the same on every run. The prologue slug comes from the compiled
//	    brand package (brand.Slug).
//	func Verify(dir string) error
//	    Reads the five files in dir. Returns nil only if every field recomputes
//	    from the section 8 labels and constants (proof sig: verified, not
//	    reproduced), both Noise sides decrypt every handshake and transport
//	    message, and every negative frame case fails Decode with the listed
//	    action. A missing file, a parse error or any other difference is an error.
//	type Frame struct { Type byte; Channel uint32; Payload []byte }
//	type FrameError struct { Action string }   // "reset" or "close"; has Error() on *FrameError
//	func Encode(f Frame) ([]byte, error)       // layout of section 4.1; error only if len(Payload) > 65514
//	func Decode(b []byte) (Frame, error)       // the stateless rows of section 4.4; every failure is a *FrameError
//	main:  no flag: Generate("protocol/vectors"); --verify: Verify("protocol/vectors");
//	       paths relative to the working directory; exit 0 on success, 1 on failure.
//
// Test names: A4 = F-02 AC4 inputs (handshake rejects), A5 = F-02 AC5 inputs
// (negative frames), C4 = the rest of the C4 block in PLAN.md.

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const (
	deviceID   = "01J0000000000000000000000A"
	inviteID   = "01J0000000000000000000000B"
	terminalID = "01J0000000000000000000000C"
	blobID     = "b_01J0000000000000000000000D"
	projectID  = "01J0000000000000000000000E"

	appJSON    = `{"platform":"ios","version":"1.0.0","protocol":1}`
	initDevice = `{"v":1,"device_id":"` + deviceID + `","pair_token":null,"app":` + appJSON + `}`
	okDevice   = `{"v":1,"ok":true,"device_id":"` + deviceID + `","server_time":1765000000000,"protocol":1}`

	// Frame types (section 4.2).
	tOpen, tData, tWindow, tClose, tReset, tPing, tPong = 1, 2, 3, 4, 5, 6, 7
)

var vectorFiles = []string{"handshake.json", "transport.json", "frames.json", "proof.json", "certificate.json"}

// checkedVectorFiles adds control.json (PROTOCOL.md section 12) for the
// generator and Verify tests; vectorFiles stays the five frozen M0 files.
var checkedVectorFiles = slices.Concat(vectorFiles, []string{"control.json"})

// --- helpers ---

func gen(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := Generate(dir); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	return dir
}

func readFile(t *testing.T, dir, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("%v", err)
	}
	return b
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil || s != strings.ToLower(s) {
		t.Fatalf("%q is not lowercase hex", s)
	}
	return b
}

// loadVectors checks that the file is {"vectors":[...]} with every element
// carrying exactly the listed members (section 8), then decodes it strictly.
func loadVectors[T any](t *testing.T, dir, file string, keys ...string) []T {
	t.Helper()
	b := readFile(t, dir, file)
	var top map[string]json.RawMessage
	if err := json.Unmarshal(b, &top); err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	if len(top) != 1 || top["vectors"] == nil {
		t.Fatalf(`%s: top level must be exactly {"vectors":[...]}`, file)
	}
	var objs []map[string]json.RawMessage
	if err := json.Unmarshal(top["vectors"], &objs); err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	want := slices.Sorted(slices.Values(keys))
	for i, o := range objs {
		if got := slices.Sorted(maps.Keys(o)); !slices.Equal(got, want) {
			t.Fatalf("%s: vector %d has members %v, want %v", file, i, got, want)
		}
	}
	var typed []T
	dec := json.NewDecoder(bytes.NewReader(top["vectors"]))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&typed); err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	return typed
}

func eq(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s = %q, want %q", what, got, want)
	}
}

// verifyMutated writes mutated over dir/file, runs Verify, then restores orig.
func verifyMutated(t *testing.T, dir, file string, orig, mutated []byte) error {
	t.Helper()
	p := filepath.Join(dir, file)
	if err := os.WriteFile(p, mutated, 0o644); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.WriteFile(p, orig, 0o644); err != nil {
			t.Fatal(err)
		}
	}()
	return Verify(dir)
}

// --- handshake.json ---

type hsMsg struct {
	Payload    string `json:"payload"`
	Ciphertext string `json:"ciphertext"`
}

type hsVec struct {
	Name             string  `json:"name"`
	ProtocolName     string  `json:"protocol_name"`
	ServerSignPublic string  `json:"server_sign_public"`
	ServerID         string  `json:"server_id"`
	InitPrologue     string  `json:"init_prologue"`
	InitStatic       string  `json:"init_static"`
	InitEphemeral    string  `json:"init_ephemeral"`
	InitRemoteStatic string  `json:"init_remote_static"`
	RespPrologue     string  `json:"resp_prologue"`
	RespStatic       string  `json:"resp_static"`
	RespEphemeral    string  `json:"resp_ephemeral"`
	Messages         []hsMsg `json:"messages"`
	HandshakeHash    string  `json:"handshake_hash"`
}

var hsKeyList = []string{"name", "protocol_name", "server_sign_public", "server_id", "init_prologue",
	"init_static", "init_ephemeral", "init_remote_static", "resp_prologue", "resp_static",
	"resp_ephemeral", "messages", "handshake_hash"}

// The four cases of section 8, in file order, with the exact payload texts.
var hsCases = []struct{ name, p1, p2 string }{
	{"accept", initDevice, okDevice},
	{"reject_revoked", initDevice, `{"v":1,"ok":false,"code":"device_revoked"}`},
	{"reject_unknown", initDevice, `{"v":1,"ok":false,"code":"device_unknown"}`},
	{"pairing",
		`{"v":1,"device_id":null,"pair_token":"` + inviteID + `.` + base32lower(secret("pairing", "pair_secret")[:16]) +
			`","app":` + appJSON + `}`,
		`{"v":1,"ok":true,"device_id":null,"server_time":1765000000000,"protocol":1}`},
}

// F-02 AC4 inputs: accept, device_revoked, device_unknown (unpaired) and the
// pairing case, with the keys, ids, prologues and payload texts of section 8.
func TestF02_C4_A4_handshake_cases(t *testing.T) {
	vs := loadVectors[hsVec](t, gen(t), "handshake.json", hsKeyList...)
	if len(vs) != len(hsCases) {
		t.Fatalf("handshake.json has %d vectors, want %d", len(vs), len(hsCases))
	}
	for i, c := range hsCases {
		t.Run(c.name, func(t *testing.T) {
			v := vs[i]
			eq(t, "name", v.Name, c.name)
			eq(t, "protocol_name", v.ProtocolName, "Noise_IK_25519_ChaChaPoly_SHA256")
			eq(t, "init_static", v.InitStatic, hx(secret(c.name, "init_static")))
			eq(t, "init_ephemeral", v.InitEphemeral, hx(secret(c.name, "init_ephemeral")))
			eq(t, "resp_static", v.RespStatic, hx(secret(c.name, "resp_static")))
			eq(t, "resp_ephemeral", v.RespEphemeral, hx(secret(c.name, "resp_ephemeral")))
			eq(t, "init_remote_static", v.InitRemoteStatic, hx(x25519Public(secret(c.name, "resp_static"))))
			signPub := ed25519Public(secret(c.name, "server_sign"))
			eq(t, "server_sign_public", v.ServerSignPublic, hx(signPub))
			eq(t, "server_id", v.ServerID, serverID(signPub))
			pro := hx(prologue(serverID(signPub)))
			eq(t, "init_prologue", v.InitPrologue, pro)
			eq(t, "resp_prologue", v.RespPrologue, pro)
			if len(v.Messages) != 2 {
				t.Fatalf("messages: %d, want 2", len(v.Messages))
			}
			eq(t, "message 1 payload", v.Messages[0].Payload, hx([]byte(c.p1)))
			eq(t, "message 2 payload", v.Messages[1].Payload, hx([]byte(c.p2)))
		})
	}
}

// Both Noise sides decrypt both messages of every case with the vector's own
// keys and prologue and agree on payloads, hash and transport keys, so the
// ciphertext is byte-exact for Noise_IK_25519_ChaChaPoly_SHA256.
func TestF02_C4_handshake_noise_decrypts_on_both_sides(t *testing.T) {
	for _, v := range loadVectors[hsVec](t, gen(t), "handshake.json", hsKeyList...) {
		t.Run(v.Name, func(t *testing.T) {
			if len(v.Messages) != 2 {
				t.Fatalf("messages: %d, want 2", len(v.Messages))
			}
			k := hsKeys{is: unhex(t, v.InitStatic), ie: unhex(t, v.InitEphemeral), rs: unhex(t, v.RespStatic), re: unhex(t, v.RespEphemeral)}
			pro := unhex(t, v.InitPrologue)
			m1, m2 := unhex(t, v.Messages[0].Ciphertext), unhex(t, v.Messages[1].Ciphertext)
			if len(m1) < 32 || len(m2) < 32 {
				t.Fatal("ciphertext too short")
			}
			eq(t, "message 1 starts with the initiator ephemeral public key", hx(m1[:32]), hx(x25519Public(k.ie)))
			eq(t, "message 2 starts with the responder ephemeral public key", hx(m2[:32]), hx(x25519Public(k.re)))
			ini, resp := openHandshake(true, pro, k, m1, m2), openHandshake(false, pro, k, m1, m2)
			for side, r := range map[string]hsOpened{"initiator": ini, "responder": resp} {
				if r.err != nil {
					t.Fatalf("%s side cannot decrypt: %v", side, r.err)
				}
				eq(t, side+" message 1 payload", hx(r.p1), v.Messages[0].Payload)
				eq(t, side+" message 2 payload", hx(r.p2), v.Messages[1].Payload)
				eq(t, side+" handshake_hash", hx(r.hash), v.HandshakeHash)
			}
			eq(t, "initiator-to-responder key", hx(ini.c1), hx(resp.c1))
			eq(t, "responder-to-initiator key", hx(ini.c2), hx(resp.c2))
		})
	}
}

// --- transport.json ---

type txMsg struct {
	Sender     string `json:"sender"`
	Nonce      uint64 `json:"nonce"`
	Plaintext  string `json:"plaintext"`
	Ciphertext string `json:"ciphertext"`
}

type txVec struct {
	Name      string  `json:"name"`
	Handshake string  `json:"handshake"`
	Messages  []txMsg `json:"messages"`
}

// The eight messages of section 8 transport case `accept`.
var txCases = []struct {
	sender  string
	nonce   uint64
	typ     byte
	channel uint32
	payload string
}{
	{"init", 0, tOpen, 1, `{"kind":"terminal","ref":"` + terminalID + `"}`},
	{"init", 1, tData, 0, `{"jsonrpc":"2.0","id":1,"method":"terminal.resize","params":{"terminal_id":"` + terminalID + `","cols":80,"rows":24}}`},
	{"resp", 0, tData, 1, "\x24\x20"},
	{"resp", 1, tData, 0, `{"jsonrpc":"2.0","id":1,"result":{}}`},
	{"init", 2, tData, 1, "\x6c\x73\x0d"},
	{"resp", 2, tWindow, 1, "\x00\x00\x00\x03"},
	{"init", 3, tPing, 0, ""},
	{"resp", 3, tPong, 0, ""},
}

// Several messages each way: plaintexts are the frames of section 8, the nonce
// counts per sender from 0, and each message decrypts on the receiving side.
func TestF02_C4_transport_nonce_progression_and_decrypt(t *testing.T) {
	dir := gen(t)
	tv := loadVectors[txVec](t, dir, "transport.json", "name", "handshake", "messages")
	if len(tv) != 1 {
		t.Fatalf("transport.json has %d vectors, want 1", len(tv))
	}
	eq(t, "name", tv[0].Name, "accept")
	eq(t, "handshake", tv[0].Handshake, "accept")
	if len(tv[0].Messages) != len(txCases) {
		t.Fatalf("%d messages, want %d", len(tv[0].Messages), len(txCases))
	}
	hv := loadVectors[hsVec](t, dir, "handshake.json", hsKeyList...)
	i := slices.IndexFunc(hv, func(v hsVec) bool { return v.Name == "accept" })
	if i < 0 || len(hv[i].Messages) != 2 {
		t.Fatal("handshake.json has no usable case accept")
	}
	v := hv[i]
	k := hsKeys{is: unhex(t, v.InitStatic), ie: unhex(t, v.InitEphemeral), rs: unhex(t, v.RespStatic), re: unhex(t, v.RespEphemeral)}
	pro := unhex(t, v.InitPrologue)
	m1, m2 := unhex(t, v.Messages[0].Ciphertext), unhex(t, v.Messages[1].Ciphertext)
	ini, resp := openHandshake(true, pro, k, m1, m2), openHandshake(false, pro, k, m1, m2)
	if ini.err != nil || resp.err != nil {
		t.Fatalf("handshake accept does not decrypt: %v, %v", ini.err, resp.err)
	}
	next := map[string]uint64{}
	for n, c := range txCases {
		m := tv[0].Messages[n]
		eq(t, fmt.Sprintf("message %d sender", n+1), m.Sender, c.sender)
		if m.Nonce != c.nonce || m.Nonce != next[m.Sender] {
			t.Errorf("message %d nonce = %d, want %d (counted per sender from 0)", n+1, m.Nonce, c.nonce)
		}
		next[m.Sender]++
		eq(t, fmt.Sprintf("message %d plaintext", n+1), m.Plaintext, hx(frameBytes(c.typ, c.channel, []byte(c.payload))))
		// The receiver is the other side: it holds the same transport key.
		key, wrong := resp.c1, ini.c2
		if c.sender == "resp" {
			key, wrong = ini.c2, resp.c1
		}
		ct := unhex(t, m.Ciphertext)
		pt, err := aeadOpen(key, m.Nonce, nil, ct)
		if err != nil {
			t.Errorf("message %d does not decrypt on the receiving side: %v", n+1, err)
			continue
		}
		eq(t, fmt.Sprintf("message %d decrypted", n+1), hx(pt), m.Plaintext)
		if _, err := aeadOpen(wrong, m.Nonce, nil, ct); err == nil {
			t.Errorf("message %d decrypts with the other direction's key", n+1)
		}
		if _, err := aeadOpen(key, m.Nonce+1, nil, ct); err == nil {
			t.Errorf("message %d decrypts with the wrong nonce", n+1)
		}
	}
}

// --- frames.json and the reference codec ---

type frVec struct {
	Name       string  `json:"name"`
	Type       *int64  `json:"type"`
	Channel    *int64  `json:"channel"`
	PayloadHex *string `json:"payload_hex"`
	BytesHex   string  `json:"bytes_hex"`
	Valid      bool    `json:"valid"`
	Action     *string `json:"action"`
}

var frKeyList = []string{"name", "type", "channel", "payload_hex", "bytes_hex", "valid", "action"}

type frameCase struct {
	name    string
	typ     byte
	channel uint32
	payload []byte
}

// Valid cases of section 8, in file order.
var validFrames = []frameCase{
	{"open", tOpen, 1, []byte(`{"kind":"blob","ref":"` + blobID + `"}`)},
	{"data_control", tData, 0, []byte(`{"jsonrpc":"2.0","id":1,"result":{}}`)},
	{"data_empty", tData, 3, nil},
	{"data_max", tData, 2, counting(65514)},
	{"data_max_channel", tData, 4294967295, []byte{0}},
	{"window", tWindow, 1, []byte{0, 4, 0, 0}},
	{"close", tClose, 4294967295, nil},
	{"reset", tReset, 2, nil},
	{"ping", tPing, 0, nil},
	{"pong", tPong, 0, nil},
}

type invalidFrame struct {
	name   string
	bytes  []byte
	action string
}

// Invalid cases of section 8, in file order, after the valid ones.
var invalidFrames = []invalidFrame{
	{"short", must(hex.DecodeString("06000000")), "close"},
	{"type_unknown", must(hex.DecodeString("0800000001")), "reset"},
	{"type_unknown_control", must(hex.DecodeString("0800000000")), "close"},
	{"payload_over", append(must(hex.DecodeString("0200000001")), counting(65515)...), "reset"},
	{"window_short", must(hex.DecodeString("0300000001000000")), "reset"},
	{"window_control", must(hex.DecodeString("030000000000040000")), "close"},
	{"close_payload", must(hex.DecodeString("040000000100")), "reset"},
	{"ping_data_channel", must(hex.DecodeString("0600000001")), "reset"},
	{"open_control", must(hex.DecodeString("01000000007b7d")), "close"},
}

// More stateless rows of section 4.4, to pin the codec beyond the vector cases.
var moreInvalidFrames = []invalidFrame{
	{"empty", nil, "close"},
	{"one_byte", []byte{2}, "close"},
	{"type_zero", must(hex.DecodeString("0000000001")), "reset"},
	{"type_ff", must(hex.DecodeString("ff00000001")), "reset"},
	{"payload_over_control", append(must(hex.DecodeString("0200000000")), counting(65515)...), "close"},
	{"window_long", must(hex.DecodeString("03000000010000000001")), "reset"},
	{"window_empty", must(hex.DecodeString("0300000001")), "reset"},
	{"window_short_control", must(hex.DecodeString("0300000000000000")), "close"},
	{"reset_payload", must(hex.DecodeString("05000000050a")), "reset"},
	{"ping_payload", must(hex.DecodeString("06000000000a")), "close"},
	{"pong_data_channel", must(hex.DecodeString("0700000001")), "reset"},
	{"close_control", must(hex.DecodeString("0400000000")), "close"},
	{"reset_control", must(hex.DecodeString("0500000000")), "close"},
}

func TestF02_C4_frames_vectors(t *testing.T) {
	vs := loadVectors[frVec](t, gen(t), "frames.json", frKeyList...)
	if len(vs) != len(validFrames)+len(invalidFrames) {
		t.Fatalf("frames.json has %d vectors, want %d", len(vs), len(validFrames)+len(invalidFrames))
	}
	for i, c := range validFrames {
		t.Run(c.name, func(t *testing.T) {
			v := vs[i]
			eq(t, "name", v.Name, c.name)
			if v.Type == nil || *v.Type != int64(c.typ) {
				t.Errorf("type = %v, want %d", v.Type, c.typ)
			}
			if v.Channel == nil || *v.Channel != int64(c.channel) {
				t.Errorf("channel = %v, want %d", v.Channel, c.channel)
			}
			if v.PayloadHex == nil {
				t.Error("payload_hex is null, want a hex string (empty for an empty payload)")
			} else {
				eq(t, "payload_hex", *v.PayloadHex, hx(c.payload))
			}
			eq(t, "bytes_hex", v.BytesHex, hx(frameBytes(c.typ, c.channel, c.payload)))
			if !v.Valid || v.Action != nil {
				t.Errorf("valid = %v, action = %v, want true and null", v.Valid, v.Action)
			}
		})
	}
	for i, c := range invalidFrames {
		t.Run(c.name, func(t *testing.T) {
			v := vs[len(validFrames)+i]
			eq(t, "name", v.Name, c.name)
			if v.Type != nil || v.Channel != nil || v.PayloadHex != nil {
				t.Errorf("type, channel and payload_hex must be null, got %v %v %v", v.Type, v.Channel, v.PayloadHex)
			}
			eq(t, "bytes_hex", v.BytesHex, hx(c.bytes))
			if v.Valid {
				t.Error("valid = true, want false")
			}
			if v.Action == nil {
				t.Error("action is null, want reset or close")
			} else {
				eq(t, "action", *v.Action, c.action)
			}
		})
	}
}

// Encoding and decoding the valid cases, and the byte strings PROTOCOL.md
// section 4.2 prints as examples.
func TestF02_C4_frame_codec_valid(t *testing.T) {
	cases := slices.Concat(validFrames, []frameCase{
		{"spec_ping", tPing, 0, nil},
		{"spec_window", tWindow, 3, []byte{0, 1, 0, 0}},
		{"spec_close", tClose, 0xFFFFFFFF, nil},
	})
	spec := map[string]string{"spec_ping": "0600000000", "spec_window": "030000000300010000", "spec_close": "04ffffffff"}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			want := frameBytes(c.typ, c.channel, c.payload)
			if s, ok := spec[c.name]; ok {
				eq(t, "oracle against the section 4.2 example", hx(want), s)
			}
			got, err := Encode(Frame{Type: c.typ, Channel: c.channel, Payload: c.payload})
			if err != nil {
				t.Fatalf("Encode: %v", err)
			}
			eq(t, "Encode", hx(got), hx(want))
			f, err := Decode(want)
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if f.Type != c.typ || f.Channel != c.channel || !bytes.Equal(f.Payload, c.payload) {
				t.Errorf("Decode = {%d %d %d bytes}, want {%d %d %d bytes}", f.Type, f.Channel, len(f.Payload), c.typ, c.channel, len(c.payload))
			}
		})
	}
	if _, err := Encode(Frame{Type: tData, Channel: 1, Payload: make([]byte, 65515)}); err == nil {
		t.Error("Encode accepted a 65,515-byte payload")
	}
}

// F-02 AC5 inputs: each invalid case fails Decode with the section 4.4 action:
// reset on a data channel, close on channel 0 or a frame under 5 bytes.
func TestF02_C4_A5_negative_decode(t *testing.T) {
	for _, c := range slices.Concat(invalidFrames, moreInvalidFrames) {
		t.Run(c.name, func(t *testing.T) {
			_, err := Decode(c.bytes)
			var fe *FrameError
			if !errors.As(err, &fe) {
				t.Fatalf("Decode error = %v, want a *FrameError", err)
			}
			eq(t, "action", fe.Action, c.action)
		})
	}
}

// --- proof.json ---

type prVec struct {
	Name        string `json:"name"`
	Method      string `json:"method"`
	ParamsHex   string `json:"params_hex"`
	Nonce       string `json:"nonce"`
	ProofPublic string `json:"proof_public"`
	Signed      string `json:"signed"`
	Sig         string `json:"sig"`
}

const proofParams = `{"project_id":"` + projectID + `","path":".env","key":"DATABASE_URL"}`

func TestF02_C4_proof_vector(t *testing.T) {
	vs := loadVectors[prVec](t, gen(t), "proof.json", "name", "method", "params_hex", "nonce", "proof_public", "signed", "sig")
	if len(vs) != 1 {
		t.Fatalf("proof.json has %d vectors, want 1", len(vs))
	}
	v := vs[0]
	eq(t, "name", v.Name, "env_reveal")
	eq(t, "method", v.Method, "env.reveal")
	eq(t, "params_hex", v.ParamsHex, hx([]byte(proofParams)))
	nonce := secret("env_reveal", "nonce")
	eq(t, "nonce", v.Nonce, hx(nonce))
	pub := spki(p256Key(secret("env_reveal", "proof")))
	eq(t, "proof_public", v.ProofPublic, hx(pub))
	if len(pub) != 91 || !strings.HasPrefix(hx(pub), "3059301306072a8648ce3d020106082a8648ce3d03010703420004") {
		t.Errorf("oracle SPKI is %d bytes, want 91 with the uncompressed P-256 prefix", len(pub))
	}
	signed := proofSigned(nonce, []byte(proofParams), "env.reveal")
	eq(t, "signed", v.Signed, hx(signed))
	// The signature is verified, never compared with another signature.
	sig := unhex(t, v.Sig)
	if len(sig) == 0 || len(sig) > 72 {
		t.Fatalf("sig is %d bytes, want 1 to 72", len(sig))
	}
	pk, err := x509.ParsePKIXPublicKey(unhex(t, v.ProofPublic))
	if err != nil {
		t.Fatalf("proof_public: %v", err)
	}
	if !ecdsa.VerifyASN1(pk.(*ecdsa.PublicKey), sha(unhex(t, v.Signed)), sig) {
		t.Error("sig does not verify over signed with proof_public")
	}
}

// --- certificate.json ---

type ceVec struct {
	Name             string `json:"name"`
	ServerSignPublic string `json:"server_sign_public"`
	DeviceID         string `json:"device_id"`
	NoisePublic      string `json:"noise_public"`
	SignPublic       string `json:"sign_public"`
	ProofPublic      string `json:"proof_public"`
	Signed           string `json:"signed"`
	Certificate      string `json:"certificate"`
	Tampered         string `json:"tampered"`
}

func TestF02_C4_certificate_vector(t *testing.T) {
	vs := loadVectors[ceVec](t, gen(t), "certificate.json",
		"name", "server_sign_public", "device_id", "noise_public", "sign_public", "proof_public", "signed", "certificate", "tampered")
	if len(vs) != 1 {
		t.Fatalf("certificate.json has %d vectors, want 1", len(vs))
	}
	v := vs[0]
	eq(t, "name", v.Name, "device")
	seed := secret("device", "server_sign")
	eq(t, "server_sign_public", v.ServerSignPublic, hx(ed25519Public(seed)))
	eq(t, "device_id", v.DeviceID, deviceID)
	noisePub := x25519Public(secret("device", "noise"))
	signPub, proofPub := spki(p256Key(secret("device", "sign"))), spki(p256Key(secret("device", "proof")))
	eq(t, "noise_public", v.NoisePublic, hx(noisePub))
	eq(t, "sign_public", v.SignPublic, hx(signPub))
	eq(t, "proof_public", v.ProofPublic, hx(proofPub))
	body := certBody(deviceID, noisePub, signPub, proofPub)
	if !strings.HasPrefix(hx(certSigned(body)), "6465766963652d636572742f3100") {
		t.Fatal("oracle signed bytes do not start with device-cert/1 and 0x00")
	}
	eq(t, "signed", v.Signed, hx(certSigned(body)))
	cert := buildCert(seed, body)
	eq(t, "certificate", v.Certificate, hx(cert))
	tampered := slices.Clone(cert)
	tampered[27] ^= 1
	eq(t, "tampered", v.Tampered, hx(tampered))
	serverPub := unhex(t, v.ServerSignPublic)
	if err := verifyCert(unhex(t, v.Certificate), serverPub); err != nil {
		t.Errorf("certificate does not verify: %v", err)
	}
	if len(unhex(t, v.Certificate)) != 305 {
		t.Errorf("certificate is %d bytes, want 305", len(unhex(t, v.Certificate)))
	}
	if err := verifyCert(unhex(t, v.Tampered), serverPub); err == nil {
		t.Error("tampered certificate verifies")
	}
}

// --- generator and Verify behaviour ---

func TestF02_C4_oracle_server_id_example(t *testing.T) {
	// PROTOCOL.md section 2.2: the RFC 8032 test 1 public key.
	pub := unhex(t, "d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a")
	eq(t, "server_id", serverID(pub), "srv_eh7ddx5bksrgcytl7bkai36se4")
}

func TestF02_C4_generate_is_deterministic(t *testing.T) {
	a, b := gen(t), gen(t)
	entries, err := os.ReadDir(a)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	// S09 adds relay.json and pairing.json (allVectorFiles, s09_test.go).
	if !slices.Equal(slices.Sorted(slices.Values(names)), slices.Sorted(slices.Values(allVectorFiles))) {
		t.Fatalf("Generate wrote %v, want exactly %v", names, allVectorFiles)
	}
	for _, f := range checkedVectorFiles {
		x, y := readFile(t, a, f), readFile(t, b, f)
		if len(x) == 0 || !bytes.Equal(x, y) {
			t.Errorf("%s differs between two runs (or is empty)", f)
		}
	}
}

// The gate is `go run ./protocol/cmd/vectors && git diff --exit-code protocol/vectors`:
// the generator must reproduce the committed files byte for byte.
func TestF02_C4_committed_vectors_match_generator(t *testing.T) {
	committed := filepath.Join("..", "..", "vectors")
	dir := gen(t)
	for _, f := range checkedVectorFiles {
		want, err := os.ReadFile(filepath.Join(committed, f))
		if err != nil {
			t.Errorf("committed vector file missing: %v", err)
			continue
		}
		if !bytes.Equal(readFile(t, dir, f), want) {
			t.Errorf("protocol/vectors/%s differs from what the generator writes", f)
		}
	}
	if err := Verify(committed); err != nil {
		t.Errorf("Verify(protocol/vectors): %v", err)
	}
}

func TestF02_C4_verify_accepts_generated(t *testing.T) {
	if err := Verify(gen(t)); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

var hexString = regexp.MustCompile(`"[0-9a-f]{2,}"`)

func nextHex(c byte) byte {
	switch {
	case c == '9':
		return 'a'
	case c == 'f':
		return '0'
	}
	return c + 1
}

// Flipping one byte in a copy of any vector file makes Verify fail: bytes
// spread over the file, and every hex value (first and last digit) in it.
func TestF02_C4_verify_rejects_flipped_byte(t *testing.T) {
	for _, f := range checkedVectorFiles {
		t.Run(f, func(t *testing.T) {
			dir := gen(t)
			if err := Verify(dir); err != nil {
				t.Fatalf("Verify of the untouched copy: %v", err)
			}
			orig := readFile(t, dir, f)
			n := len(orig)
			for _, off := range []int{0, n / 5, 2 * n / 5, 3 * n / 5, 4 * n / 5, n - 1} {
				m := slices.Clone(orig)
				m[off] ^= 1
				if verifyMutated(t, dir, f, orig, m) == nil {
					t.Errorf("Verify accepted %s with byte %d flipped", f, off)
				}
			}
			locs := hexString.FindAllIndex(orig, -1)
			if len(locs) < 5 {
				t.Fatalf("%s has only %d hex values", f, len(locs))
			}
			for _, loc := range locs {
				for _, pos := range []int{loc[0] + 1, loc[1] - 2} {
					m := slices.Clone(orig)
					m[pos] = nextHex(m[pos])
					if verifyMutated(t, dir, f, orig, m) == nil {
						t.Errorf("Verify accepted %s with a hex digit changed at byte %d (%s)", f, pos, orig[loc[0]:min(loc[1], loc[0]+24)])
					}
				}
			}
		})
	}
}

func TestF02_C4_verify_rejects_missing_file(t *testing.T) {
	for _, f := range checkedVectorFiles {
		t.Run(f, func(t *testing.T) {
			dir := gen(t)
			if err := Verify(dir); err != nil {
				t.Fatalf("Verify of the untouched copy: %v", err)
			}
			if err := os.Remove(filepath.Join(dir, f)); err != nil {
				t.Fatal(err)
			}
			if Verify(dir) == nil {
				t.Errorf("Verify accepted a directory without %s", f)
			}
		})
	}
}

// F-02 AC5 input: Verify requires every negative case to fail decoding. A
// negative case whose bytes are replaced by a valid frame (PING) must fail
// Verify, and so must a wrong action.
func TestF02_C4_A5_verify_requires_negative_cases_to_fail(t *testing.T) {
	dir := gen(t)
	if err := Verify(dir); err != nil {
		t.Fatalf("Verify of the untouched copy: %v", err)
	}
	orig := readFile(t, dir, "frames.json")
	for _, c := range invalidFrames {
		lit := []byte(`"` + hx(c.bytes) + `"`)
		if bytes.Count(orig, lit) != 1 {
			t.Fatalf("%s: bytes_hex literal appears %d times in frames.json, want 1", c.name, bytes.Count(orig, lit))
		}
		m := bytes.Replace(orig, lit, []byte(`"0600000000"`), 1)
		if verifyMutated(t, dir, "frames.json", orig, m) == nil {
			t.Errorf("%s: Verify accepted a negative case that decodes fine", c.name)
		}
	}
	for _, r := range []struct{ pattern, repl string }{
		{`"action"\s*:\s*"reset"`, `"action":"close"`},
		{`"action"\s*:\s*"close"`, `"action":"reset"`},
		{`"action"\s*:\s*null`, `"action":"reset"`},
	} {
		loc := regexp.MustCompile(r.pattern).FindIndex(orig)
		if loc == nil {
			t.Fatalf("no match for %s in frames.json", r.pattern)
		}
		m := slices.Concat(orig[:loc[0]], []byte(r.repl), orig[loc[1]:])
		if verifyMutated(t, dir, "frames.json", orig, m) == nil {
			t.Errorf("Verify accepted a changed action (%s)", r.pattern)
		}
	}
}

// The gate commands: no flag rewrites protocol/vectors, --verify checks it and
// exits non-zero on a changed byte. Run in a temp working directory.
func TestF02_C4_cli_generate_and_verify(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "vectors")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	root := t.TempDir()
	vdir := filepath.Join(root, "protocol", "vectors")
	if err := os.MkdirAll(vdir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range checkedVectorFiles {
		if err := os.WriteFile(filepath.Join(vdir, f), []byte("stale"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) error {
		cmd := exec.Command(bin, args...)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Logf("%s %v: %v\n%s", bin, args, err, out)
		}
		return err
	}
	if err := run(); err != nil {
		t.Fatalf("no flag: %v", err)
	}
	want := gen(t)
	for _, f := range checkedVectorFiles {
		if !bytes.Equal(readFile(t, vdir, f), readFile(t, want, f)) {
			t.Errorf("no flag: %s was not rewritten to the generated bytes", f)
		}
	}
	if err := run("--verify"); err != nil {
		t.Fatalf("--verify on freshly generated files: %v", err)
	}
	p := filepath.Join(vdir, "proof.json")
	b := readFile(t, vdir, "proof.json")
	b[len(b)/2] ^= 1
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	var ee *exec.ExitError
	if err := run("--verify"); !errors.As(err, &ee) || ee.ExitCode() != 1 {
		t.Errorf("--verify on a changed file: %v, want exit status 1", err)
	}
}
