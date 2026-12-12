package noise

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"

	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/frame"
)

// PROTOCOL 4.1 and 5: a WebSocket message is at most 65,535 bytes, so the largest
// plaintext (one frame) is 65,535 - 16 (tag) = 65,519 bytes.
const (
	maxMessage   = 65535
	maxPlaintext = maxMessage - 16
)

// pingFrame is a PING on channel 0 (PROTOCOL 4.1), the smallest valid frame.
var pingFrame = []byte{0x06, 0, 0, 0, 0}

type transportVector struct {
	Name      string `json:"name"`
	Handshake string `json:"handshake"`
	Messages  []struct {
		Sender     string `json:"sender"`
		Nonce      uint64 `json:"nonce"`
		Plaintext  string `json:"plaintext"`
		Ciphertext string `json:"ciphertext"`
	} `json:"messages"`
}

// acceptedPair runs one accepted handshake with fresh keys through the production
// initiator and responder and returns both sessions.
func acceptedPair(t *testing.T) (ini, resp *Session) {
	t.Helper()
	sv := newServer(t, 0)
	dev := newKeypair(t)
	sv.devices.add(dev.Public, Device{ID: fixtureDeviceID})
	in, err := NewInitiator(InitiatorConfig{Static: dev, ServerStatic: sv.static.Public, ServerID: sv.id,
		DeviceID: fixtureDeviceID, App: App{Platform: "macos", Version: "1.0.0", Protocol: 1}})
	if err != nil {
		t.Fatalf("NewInitiator: %v", err)
	}
	m1, err := in.WriteMessage1()
	if err != nil {
		t.Fatalf("WriteMessage1: %v", err)
	}
	m2, rs, err := sv.resp.Respond(context.Background(), m1)
	if err != nil {
		t.Fatalf("Respond: %v", err)
	}
	is, err := in.ReadMessage2(m2)
	if err != nil {
		t.Fatalf("ReadMessage2: %v", err)
	}
	return is, rs
}

func mustSeal(t *testing.T, s *Session, pt []byte) []byte {
	t.Helper()
	m, err := s.Seal(pt)
	if err != nil {
		t.Fatalf("Seal of a %d-byte frame: %v", len(pt), err)
	}
	if len(m) != len(pt)+16 {
		t.Fatalf("Seal: %d-byte message for a %d-byte frame, want frame plus the 16-byte tag", len(m), len(pt))
	}
	return m
}

func mustOpen(t *testing.T, s *Session, msg, want []byte) {
	t.Helper()
	got, err := s.Open(msg)
	if err != nil {
		t.Fatalf("Open of a %d-byte message: %v", len(msg), err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("Open returned %d bytes that differ from the sealed frame (%d bytes)", len(got), len(want))
	}
}

func wantOpenFails(t *testing.T, s *Session, msg []byte, what string) {
	t.Helper()
	if out, err := s.Open(msg); err == nil || out != nil {
		t.Fatalf("%s: Open returned %d bytes and err=%v, want no frame and an error", what, len(out), err)
	}
}

func wantSealFails(t *testing.T, s *Session, pt []byte, what string) {
	t.Helper()
	if m, err := s.Seal(pt); err == nil || m != nil {
		t.Fatalf("%s: Seal returned a %d-byte message and err=%v, want no message and an error", what, len(m), err)
	}
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return b
}

// F-02 AC1 (Go leg; Swift and Kotlin legs are AP slices): production code reproduces
// handshake.json (4 cases), transport.json (8 messages, implicit per-sender nonces),
// frames.json and certificate.json byte for byte. proof.json is replayed in S22.
func TestF02_A1_goLegReplaysAllVectorsByteIdentical(t *testing.T) {
	hs := handshakeVectors(t)
	if len(hs) != 4 {
		t.Fatalf("handshake.json has %d cases, want 4", len(hs))
	}

	t.Run("handshake", func(t *testing.T) {
		for name, v := range hs {
			run := runVector(t, v)
			if !bytes.Equal(run.msg1, unhex(t, v.Messages[0].Ciphertext)) {
				t.Errorf("%s: message 1 differs from handshake.json", name)
			}
			if !bytes.Equal(run.msg2, unhex(t, v.Messages[1].Ciphertext)) {
				t.Errorf("%s: message 2 differs from handshake.json", name)
			}
		}
	})

	t.Run("transport", func(t *testing.T) {
		var f struct {
			Vectors []transportVector `json:"vectors"`
		}
		if err := json.Unmarshal(testkit.Vector(t, "transport.json"), &f); err != nil {
			t.Fatalf("transport.json: %v", err)
		}
		if len(f.Vectors) != 1 || f.Vectors[0].Name != "accept" || f.Vectors[0].Handshake != "accept" || len(f.Vectors[0].Messages) != 8 {
			t.Fatal("transport.json: want one case accept, continuing handshake accept, with 8 messages")
		}
		run := runVector(t, hs["accept"])
		if run.initSess == nil || run.respSess == nil {
			t.Fatalf("handshake accept did not yield two sessions: responder err=%v, initiator err=%v", run.respErr, run.initErr)
		}
		next := map[string]uint64{}
		for i, m := range f.Vectors[0].Messages {
			var from, to *Session
			switch m.Sender {
			case "init":
				from, to = run.initSess, run.respSess
			case "resp":
				from, to = run.respSess, run.initSess
			default:
				t.Fatalf("message %d: sender %q", i, m.Sender)
			}
			if m.Nonce != next[m.Sender] {
				t.Fatalf("message %d: vector nonce %d is not the implicit per-sender order %d", i, m.Nonce, next[m.Sender])
			}
			next[m.Sender]++
			pt, ct := unhex(t, m.Plaintext), unhex(t, m.Ciphertext)
			fr, err := frame.Decode(pt)
			if err != nil {
				t.Fatalf("message %d: plaintext is not a frame: %v", i, err)
			}
			if enc, err := frame.Encode(fr); err != nil || !bytes.Equal(enc, pt) {
				t.Fatalf("message %d: frame does not re-encode byte for byte (err=%v)", i, err)
			}
			got, err := from.Seal(pt)
			if err != nil || !bytes.Equal(got, ct) {
				t.Fatalf("message %d (%s, nonce %d): Seal differs from transport.json (err=%v)", i, m.Sender, m.Nonce, err)
			}
			back, err := to.Open(ct)
			if err != nil || !bytes.Equal(back, pt) {
				t.Fatalf("message %d (%s, nonce %d): Open does not return the vector plaintext (err=%v)", i, m.Sender, m.Nonce, err)
			}
		}
		if next["init"] != 4 || next["resp"] != 4 {
			t.Fatalf("transport.json: %d init and %d resp messages, want 4 and 4", next["init"], next["resp"])
		}
	})

	t.Run("frames", func(t *testing.T) {
		var f struct {
			Vectors []struct {
				Name       string  `json:"name"`
				Type       *uint8  `json:"type"`
				Channel    *uint32 `json:"channel"`
				PayloadHex *string `json:"payload_hex"`
				BytesHex   string  `json:"bytes_hex"`
				Valid      bool    `json:"valid"`
				Action     *string `json:"action"`
			} `json:"vectors"`
		}
		if err := json.Unmarshal(testkit.Vector(t, "frames.json"), &f); err != nil {
			t.Fatalf("frames.json: %v", err)
		}
		var valid, invalid int
		for _, v := range f.Vectors {
			b := unhex(t, v.BytesHex)
			if v.Valid {
				valid++
				if v.Type == nil || v.Channel == nil || v.PayloadHex == nil {
					t.Fatalf("%s: malformed valid vector", v.Name)
				}
				want := frame.Frame{Type: frame.Type(*v.Type), Channel: *v.Channel, Payload: unhex(t, *v.PayloadHex)}
				got, err := frame.Decode(b)
				if err != nil || got.Type != want.Type || got.Channel != want.Channel || !bytes.Equal(got.Payload, want.Payload) {
					t.Errorf("%s: Decode differs from frames.json (err=%v)", v.Name, err)
				}
				if enc, err := frame.Encode(want); err != nil || !bytes.Equal(enc, b) {
					t.Errorf("%s: Encode differs from frames.json (err=%v)", v.Name, err)
				}
				continue
			}
			invalid++
			var fe *frame.FrameError
			if _, err := frame.Decode(b); !errors.As(err, &fe) || v.Action == nil || fe.Action.String() != *v.Action {
				t.Errorf("%s: Decode err=%v, want a frame error with action %v", v.Name, err, v.Action)
			}
		}
		if valid != 10 || invalid != 9 {
			t.Errorf("frames.json has %d valid and %d invalid cases, want 10 and 9", valid, invalid)
		}
	})

	t.Run("certificate", func(t *testing.T) {
		var f struct {
			Vectors []map[string]string `json:"vectors"`
		}
		if err := json.Unmarshal(testkit.Vector(t, "certificate.json"), &f); err != nil {
			t.Fatalf("certificate.json: %v", err)
		}
		if len(f.Vectors) != 1 || f.Vectors[0]["name"] != "device" {
			t.Fatal("certificate.json: want one case named device")
		}
		v := f.Vectors[0]
		// PROTOCOL 8: secrets are SHA-256 of "<case>/<key>"; the server Noise key plays no part.
		seed := sha256.Sum256([]byte("device/server_sign"))
		noiseKey := sha256.Sum256([]byte("device/server_noise"))
		srv, err := identity.FromKeys(seed[:], noiseKey[:])
		if err != nil {
			t.Fatalf("FromKeys: %v", err)
		}
		if !bytes.Equal(srv.SignPublic(), unhex(t, v["server_sign_public"])) {
			t.Fatal("server_sign_public differs from the production key")
		}
		cert, err := srv.IssueCertificate(identity.Device{ID: v["device_id"], NoisePublic: unhex(t, v["noise_public"]),
			SignPublic: unhex(t, v["sign_public"]), ProofPublic: unhex(t, v["proof_public"])})
		if err != nil {
			t.Fatalf("IssueCertificate: %v", err)
		}
		if !bytes.Equal(cert, unhex(t, v["certificate"])) {
			t.Error("issued certificate differs from certificate.json")
		}
		if len(cert) == 305 {
			signed := append([]byte("device-cert/1\x00"), cert[:241]...)
			if !bytes.Equal(signed, unhex(t, v["signed"])) {
				t.Error("signed bytes of the issued certificate differ from certificate.json")
			}
		}
		if _, err := identity.VerifyCertificate(srv.SignPublic(), unhex(t, v["certificate"])); err != nil {
			t.Errorf("certificate does not verify: %v", err)
		}
		if _, err := identity.VerifyCertificate(srv.SignPublic(), unhex(t, v["tampered"])); err == nil {
			t.Error("tampered certificate verifies")
		}
	})
}

// PROTOCOL 3.8: one transport message per frame, implicit nonce from 0 per direction.
func TestF02_B_transportRoundTripBothDirectionsImplicitNonces(t *testing.T) {
	ini, resp := acceptedPair(t)
	for i := range 3 {
		a := mustSeal(t, ini, pingFrame)
		b := mustSeal(t, ini, pingFrame)
		if bytes.Equal(a, b) {
			t.Fatalf("round %d: the same frame sealed twice gives the same message (nonce not advanced)", i)
		}
		mustOpen(t, resp, a, pingFrame)
		mustOpen(t, resp, b, pingFrame)
		mustOpen(t, ini, mustSeal(t, resp, pingFrame), pingFrame)
	}
}

// PROTOCOL 4.4 row 1 and 5 (AC5 precursor; the live-link row is S17a): a 65,535-byte
// message is accepted; a 65,536-byte message closes before decryption, even when it
// would authenticate, because flynn/noise does not enforce the total.
func TestF02_A5_transportMessageOver65535ClosesBeforeDecrypt(t *testing.T) {
	ini, resp := acceptedPair(t)
	big := randomBytes(t, maxPlaintext)
	m := mustSeal(t, ini, big)
	if len(m) != maxMessage {
		t.Fatalf("largest frame sealed to %d bytes, want %d", len(m), maxMessage)
	}
	mustOpen(t, resp, m, big)

	// A genuine, authenticating message one byte over the limit at the next nonce.
	over, err := ini.send.Encrypt(nil, nil, randomBytes(t, maxPlaintext+1))
	if err != nil || len(over) != maxMessage+1 {
		t.Fatalf("building a %d-byte message: %v", maxMessage+1, err)
	}
	wantOpenFails(t, resp, over, "65,536-byte message")
	if resp.recv != nil && resp.recv.Nonce() != 1 {
		t.Fatalf("receive nonce is %d after the oversize message, want 1: it was decrypted before the size check", resp.recv.Nonce())
	}
	wantSealFails(t, resp, pingFrame, "after an oversize message closed the connection")
}

// The sender enforces the same total before encrypting and never burns a nonce on it.
func TestF02_B_sealRefusesFrameOver65519BeforeEncrypt(t *testing.T) {
	ini, resp := acceptedPair(t)
	big := randomBytes(t, maxPlaintext)
	mustOpen(t, resp, mustSeal(t, ini, big), big)

	wantSealFails(t, ini, randomBytes(t, maxPlaintext+1), "65,520-byte frame")
	if ini.send != nil && ini.send.Nonce() != 1 {
		t.Fatalf("send nonce is %d after the refused frame, want 1: the frame was encrypted", ini.send.Nonce())
	}
	if m, err := ini.Seal(pingFrame); err == nil {
		mustOpen(t, resp, m, pingFrame) // no nonce skipped or reused
	}
}

// PROTOCOL 3.8 and 4.4 row 1: a decryption failure closes; the nonce is never retried.
func TestF02_A5_transportDecryptFailureCloses(t *testing.T) {
	ini, resp := acceptedPair(t)
	mustOpen(t, resp, mustSeal(t, ini, pingFrame), pingFrame)

	m1 := mustSeal(t, ini, pingFrame)
	bad := bytes.Clone(m1)
	bad[len(bad)-1] ^= 0x01
	wantOpenFails(t, resp, bad, "tampered tag")
	wantOpenFails(t, resp, m1, "genuine message after a decrypt failure")
	wantSealFails(t, resp, pingFrame, "after a decrypt failure closed the connection")
}

// Implicit nonces: a replayed or reordered message fails and closes.
func TestF02_B_transportReplayAndReorderClose(t *testing.T) {
	ini, resp := acceptedPair(t)
	m0 := mustSeal(t, ini, pingFrame)
	m1 := mustSeal(t, ini, pingFrame)
	mustOpen(t, resp, m0, pingFrame)
	wantOpenFails(t, resp, m0, "replayed message")
	wantOpenFails(t, resp, m1, "genuine next message after a replay")

	ini, resp = acceptedPair(t)
	m0 = mustSeal(t, ini, pingFrame)
	m1 = mustSeal(t, ini, pingFrame)
	wantOpenFails(t, resp, m1, "message 1 before message 0")
	wantOpenFails(t, resp, m0, "message 0 after a reorder closed the connection")
}

// Each direction has its own key: a side cannot open its own message.
func TestF02_B_transportDirectionMixUpFails(t *testing.T) {
	ini, resp := acceptedPair(t)
	m := mustSeal(t, ini, pingFrame)
	wantOpenFails(t, ini, m, "initiator opening its own message")
	mustOpen(t, resp, m, pingFrame)

	ini, resp = acceptedPair(t)
	m = mustSeal(t, resp, pingFrame)
	wantOpenFails(t, resp, m, "responder opening its own message")
	mustOpen(t, ini, m, pingFrame)
}

// No panic on short input: every message shorter than the tag, and a bare
// 16-byte forgery, fails and closes.
func TestF02_B_transportShortInputNoPanic(t *testing.T) {
	ini, resp := acceptedPair(t)
	mustOpen(t, resp, mustSeal(t, ini, pingFrame), pingFrame)
	for n := 0; n <= 16; n++ {
		ini, resp := acceptedPair(t)
		var in []byte
		if n > 0 {
			in = randomBytes(t, n)
		}
		wantOpenFails(t, resp, in, itoa(n)+"-byte message")
		wantOpenFails(t, resp, mustSeal(t, ini, pingFrame), "genuine message after a short one")
	}
}

// PROTOCOL 3.8: no rekey; the connection closes before a nonce reaches 2^64-1. A
// message at nonce 2^64-3 still works; nothing is ever sealed or opened at 2^64-1.
func TestF02_B_transportNonceNeverReaches2To64Minus1(t *testing.T) {
	const start = math.MaxUint64 - 2

	ini, resp := acceptedPair(t)
	ini.send.SetNonce(start)
	resp.recv.SetNonce(start)
	sent := 0
	for range 3 {
		m, err := ini.Seal(pingFrame)
		if err != nil {
			if m != nil {
				t.Fatal("Seal returned a message with its error")
			}
			break
		}
		sent++
		mustOpen(t, resp, m, pingFrame)
	}
	if sent < 1 {
		t.Fatal("Seal refused nonce 2^64-3")
	}
	if sent > 2 {
		t.Fatal("Seal encrypted with nonce 2^64-1")
	}
	wantSealFails(t, ini, pingFrame, "Seal after the nonce limit")
	wantOpenFails(t, ini, mustSeal(t, resp, pingFrame), "Open after the send nonce limit closed the connection")

	ini, resp = acceptedPair(t)
	c := testSuite.Cipher(ini.send.UnsafeKey())
	resp.recv.SetNonce(start)
	opened := 0
	for _, n := range []uint64{start, start + 1, start + 2} {
		if _, err := resp.Open(c.Encrypt(nil, n, nil, pingFrame)); err != nil {
			break
		}
		if n == math.MaxUint64 {
			t.Fatal("Open decrypted with nonce 2^64-1")
		}
		opened++
	}
	if opened < 1 {
		t.Fatal("Open refused nonce 2^64-3")
	}
	wantSealFails(t, resp, pingFrame, "Seal after the receive nonce limit closed the connection")
}

// One reader and one writer drive a session at the same time (full duplex); run with -race.
func TestF02_B_transportSealAndOpenSafeForOneWriterAndOneReader(t *testing.T) {
	ini, resp := acceptedPair(t)
	const n = 200
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	pipe := func(from, to *Session) {
		ch := make(chan []byte, n)
		wg.Add(2)
		go func() {
			defer wg.Done()
			defer close(ch)
			for range n {
				m, err := from.Seal(pingFrame)
				if err != nil {
					errs <- err
					return
				}
				ch <- m
			}
		}()
		go func() {
			defer wg.Done()
			for m := range ch {
				if pt, err := to.Open(m); err != nil || !bytes.Equal(pt, pingFrame) {
					errs <- errors.New("open failed or returned another frame")
					return
				}
			}
		}()
	}
	pipe(ini, resp)
	pipe(resp, ini)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

// Standing rule 6: transport errors carry no payload bytes, ciphertext or key material.
func TestF02_B_transportErrorsCarryNoPayloadOrKeys(t *testing.T) {
	ini, resp := acceptedPair(t)
	secret := append([]byte{0x02, 0, 0, 0, 0}, []byte(`{"token":"s3cr3t-payload-marker"}`)...)
	mustOpen(t, resp, mustSeal(t, ini, secret), secret)

	key := ini.send.UnsafeKey()
	m := mustSeal(t, ini, secret)
	bad := bytes.Clone(m)
	bad[0] ^= 0x01
	_, openErr := resp.Open(bad)
	_, sealErr := ini.Seal(append(bytes.Clone(secret), make([]byte, maxPlaintext)...))
	for what, err := range map[string]error{"Open": openErr, "Seal": sealErr} {
		if err == nil {
			t.Fatalf("%s: want an error", what)
		}
		s := err.Error()
		for _, leak := range []string{"s3cr3t", hex.EncodeToString(secret), hex.EncodeToString(bad[:16]), hex.EncodeToString(key[:])} {
			if strings.Contains(s, leak) {
				t.Fatalf("%s error carries payload, ciphertext or key bytes", what)
			}
		}
	}
}
