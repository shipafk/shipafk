package noise

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"encoding/hex"
	"encoding/json"
	"errors"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/testkit"
)

// fuzzHang is how long one input may take before it counts as an endless loop.
const fuzzHang = 30 * time.Second

// fuzzBounded runs fn and fails t when it allocated more than 64 MiB plus 1 KiB per input byte.
func fuzzBounded(t *testing.T, inputLen int, fn func()) {
	t.Helper()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	if got, limit := after.TotalAlloc-before.TotalAlloc, uint64(64<<20)+1024*uint64(inputLen); got > limit {
		t.Errorf("an input of %d bytes allocated %d bytes, limit %d", inputLen, got, limit)
	}
}

func fuzzHex(tb testing.TB, s string) []byte {
	tb.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		tb.Fatalf("hex: %v", err)
	}
	return b
}

// fuzzTokens accepts exactly one pairing token and remembers that it did.
type fuzzTokens struct {
	want     string
	redeemed bool
}

func (f *fuzzTokens) Redeem(_ context.Context, token string) (RejectCode, error) {
	if token != f.want {
		return CodePairTokenInvalid, nil
	}
	f.redeemed = true
	return "", nil
}

// fuzzSide is one handshake.json case with both sides' keys.
type fuzzSide struct {
	cfg                   InitiatorConfig
	eph, respEph          []byte
	respStatic            Keypair
	msg1, msg2            []byte
	payload1, payload2    []byte
	deviceID, pairToken   string
	initStatic, serverPub []byte
}

func fuzzKeys(tb testing.TB, priv []byte) Keypair {
	tb.Helper()
	k, err := ecdh.X25519().NewPrivateKey(priv)
	if err != nil {
		tb.Fatalf("x25519: %v", err)
	}
	return Keypair{Private: priv, Public: k.PublicKey().Bytes()}
}

func fuzzSides(tb testing.TB) map[string]fuzzSide {
	tb.Helper()
	var file struct {
		Vectors []hsVector `json:"vectors"`
	}
	if err := json.Unmarshal(testkit.Vector(tb, "handshake.json"), &file); err != nil {
		tb.Fatalf("handshake.json: %v", err)
	}
	sides := map[string]fuzzSide{}
	for _, v := range file.Vectors {
		s := fuzzSide{
			eph:        fuzzHex(tb, v.InitEphemeral),
			respEph:    fuzzHex(tb, v.RespEphemeral),
			respStatic: fuzzKeys(tb, fuzzHex(tb, v.RespStatic)),
			msg1:       fuzzHex(tb, v.Messages[0].Ciphertext),
			msg2:       fuzzHex(tb, v.Messages[1].Ciphertext),
			payload1:   fuzzHex(tb, v.Messages[0].Payload),
			payload2:   fuzzHex(tb, v.Messages[1].Payload),
			serverPub:  fuzzHex(tb, v.InitRemoteStatic),
		}
		var p struct {
			DeviceID  *string `json:"device_id"`
			PairToken *string `json:"pair_token"`
		}
		if err := json.Unmarshal(s.payload1, &p); err != nil {
			tb.Fatalf("%s: message 1 payload: %v", v.Name, err)
		}
		if p.DeviceID != nil {
			s.deviceID = *p.DeviceID
		}
		if p.PairToken != nil {
			s.pairToken = *p.PairToken
		}
		static := fuzzKeys(tb, fuzzHex(tb, v.InitStatic))
		s.initStatic = static.Public
		s.cfg = InitiatorConfig{
			Static:       static,
			ServerStatic: s.serverPub,
			ServerID:     v.ServerID,
			DeviceID:     s.deviceID,
			PairToken:    s.pairToken,
			App:          App{Platform: "ios", Version: "1.0.0", Protocol: 1},
		}
		sides[v.Name] = s
	}
	for _, n := range []string{"accept", "pairing"} {
		if _, ok := sides[n]; !ok {
			tb.Fatalf("handshake.json lacks case %q", n)
		}
	}
	return sides
}

// fuzzChanged is b with single bits flipped, cut short and extended.
func fuzzChanged(b []byte) [][]byte {
	var out [][]byte
	// Byte 31 bit 7 is the bit X25519 ignores in an ephemeral key.
	for _, at := range []struct {
		i    int
		mask byte
	}{{0, 1}, {31, 0x80}, {len(b) / 2, 1}, {len(b) - 1, 1}} {
		if at.i >= 0 && at.i < len(b) {
			c := slices.Clone(b)
			c[at.i] ^= at.mask
			out = append(out, c)
		}
	}
	if len(b) > 0 {
		out = append(out, slices.Clone(b[:len(b)-1]))
	}
	return append(out, append(slices.Clone(b), 0))
}

// FuzzHandshake gives every input to the responder as message 1, to the initiator as
// message 2, and to the responder as an authentic handshake.init payload. A message that
// differs from the vector's never succeeds, and a payload succeeds only for the paired
// device or the live pairing token.
func FuzzHandshake(f *testing.F) {
	sides := fuzzSides(f)
	for _, s := range sides {
		for _, m := range [][]byte{s.msg1, s.msg2} {
			f.Add(m)
			for _, c := range fuzzChanged(m) {
				f.Add(c)
			}
		}
		f.Add(s.payload1)
		f.Add(s.payload2)
	}
	f.Add([]byte{})
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"v":2}`))
	f.Add(make([]byte, 65536))

	accept, pairing := sides["accept"], sides["pairing"]
	knownMsg1 := func(b []byte) bool {
		for _, s := range sides {
			if bytes.Equal(b, s.msg1) {
				return true
			}
		}
		return false
	}
	knownMsg2 := func(b []byte) bool {
		for _, s := range sides {
			if bytes.Equal(b, s.msg2) {
				return true
			}
		}
		return false
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		defer time.AfterFunc(fuzzHang, func() { panic("fuzz: the handshake did not return") }).Stop()

		responder := func(s fuzzSide) (*Responder, *fuzzTokens) {
			tokens := &fuzzTokens{want: pairing.pairToken}
			r, err := NewResponder(ResponderConfig{
				Static:   s.respStatic,
				ServerID: s.cfg.ServerID,
				Devices:  (&fakeDevices{}).add(accept.initStatic, Device{ID: accept.deviceID}),
				Tokens:   tokens,
				Clock:    clock.NewFake(time.UnixMilli(serverTimeMs)),
				random:   bytes.NewReader(s.respEph),
			})
			if err != nil {
				t.Fatalf("NewResponder: %v", err)
			}
			return r, tokens
		}

		for _, s := range []fuzzSide{accept, pairing} {
			// As message 1.
			r, _ := responder(s)
			var msg2 []byte
			var sess *Session
			var err error
			fuzzBounded(t, len(data), func() { msg2, sess, err = r.Respond(context.Background(), data) })
			if sess != nil && !bytes.Equal(data, accept.msg1) && !bytes.Equal(data, pairing.msg1) {
				t.Fatalf("a changed message 1 of %d bytes was accepted", len(data))
			}
			if msg2 != nil && !knownMsg1(data) {
				t.Fatalf("a changed message 1 of %d bytes got a message 2", len(data))
			}
			if bytes.Equal(data, s.msg1) && (sess == nil || err != nil) {
				t.Fatalf("the vector message 1 was refused: %v", err)
			}

			// As message 2.
			cfg := s.cfg
			cfg.random = bytes.NewReader(s.eph)
			ini, err := NewInitiator(cfg)
			if err != nil {
				t.Fatalf("NewInitiator: %v", err)
			}
			if _, err := ini.WriteMessage1(); err != nil {
				t.Fatalf("WriteMessage1: %v", err)
			}
			var got *Session
			fuzzBounded(t, len(data), func() { got, err = ini.ReadMessage2(data) })
			if (got != nil) != bytes.Equal(data, s.msg2) {
				t.Fatalf("message 2 of %d bytes: session=%v, want one only for the vector's (err %v)", len(data), got != nil, err)
			}
			var rej *Reject
			if errors.As(err, &rej) && !knownMsg2(data) {
				t.Fatalf("a changed message 2 of %d bytes was read as a reject", len(data))
			}
		}

		// As the handshake.init payload of a peer that holds the paired device's key.
		// 96 bytes is what message 1 adds to its payload: e, encrypted s and two tags.
		if len(data) > 65535-96 {
			return
		}
		r, tokens := responder(accept)
		msg1 := newRawInit(t, accept.cfg.Static, accept.serverPub, accept.cfg.ServerID).msg1(t, data)
		var msg2 []byte
		var sess *Session
		var err error
		fuzzBounded(t, len(data), func() { msg2, sess, err = r.Respond(context.Background(), msg1) })
		if sess == nil {
			var rej *Reject
			if err == nil || (msg2 != nil) != errors.As(err, &rej) {
				t.Fatalf("no session: message 2 is %d bytes, err %v", len(msg2), err)
			}
			return
		}
		if err != nil || msg2 == nil || sess.Protocol != ProtocolVersion {
			t.Fatalf("session: protocol %d, message 2 %d bytes, err %v", sess.Protocol, len(msg2), err)
		}
		device := sess.DeviceID == accept.deviceID && sess.PairInviteID == "" && !tokens.redeemed
		paired := sess.DeviceID == "" && tokens.redeemed
		if !device && !paired {
			t.Fatal("a payload opened a session for neither the paired device nor the pairing token")
		}
	})
}
