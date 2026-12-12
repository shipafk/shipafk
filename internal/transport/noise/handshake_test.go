package noise

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/testkit"
)

// vectorRun drives one handshake.json case through the production initiator and
// responder with the case's keys and ephemerals.
type vectorRun struct {
	msg1, msg2         []byte
	respSess, initSess *Session
	respErr, initErr   error
	devices            *fakeDevices
	tokens             *fakeTokens
}

func runVector(t *testing.T, v hsVector) vectorRun {
	t.Helper()
	if v.ProtocolName != "Noise_IK_25519_ChaChaPoly_SHA256" {
		t.Fatalf("%s: protocol_name %q", v.Name, v.ProtocolName)
	}
	prologue := []byte(brand.ProloguePrefix + v.ServerID)
	if !bytes.Equal(unhex(t, v.InitPrologue), prologue) || !bytes.Equal(unhex(t, v.RespPrologue), prologue) {
		t.Fatalf("%s: prologue is not brand.ProloguePrefix + server_id", v.Name)
	}
	var p1 struct {
		DeviceID  *string `json:"device_id"`
		PairToken *string `json:"pair_token"`
	}
	if err := json.Unmarshal(unhex(t, v.Messages[0].Payload), &p1); err != nil {
		t.Fatalf("%s: message 1 payload: %v", v.Name, err)
	}
	ic := InitiatorConfig{
		Static:       keypairOf(t, unhex(t, v.InitStatic)),
		ServerStatic: unhex(t, v.InitRemoteStatic),
		ServerID:     v.ServerID,
		App:          App{Platform: "ios", Version: "1.0.0", Protocol: 1},
		random:       bytes.NewReader(unhex(t, v.InitEphemeral)),
	}
	if p1.DeviceID != nil {
		ic.DeviceID = *p1.DeviceID
	}
	if p1.PairToken != nil {
		ic.PairToken = *p1.PairToken
	}
	run := vectorRun{devices: &fakeDevices{}, tokens: &fakeTokens{}}
	switch v.Name {
	case "accept":
		run.devices.add(ic.Static.Public, Device{ID: ic.DeviceID})
	case "reject_revoked":
		run.devices.add(ic.Static.Public, Device{ID: ic.DeviceID, Revoked: true})
	}
	ini, err := NewInitiator(ic)
	if err != nil {
		t.Fatalf("%s: NewInitiator: %v", v.Name, err)
	}
	if run.msg1, err = ini.WriteMessage1(); err != nil {
		t.Fatalf("%s: WriteMessage1: %v", v.Name, err)
	}
	resp, err := NewResponder(ResponderConfig{
		Static:   keypairOf(t, unhex(t, v.RespStatic)),
		ServerID: v.ServerID,
		Devices:  run.devices,
		Tokens:   run.tokens,
		Clock:    clock.NewFake(time.UnixMilli(serverTimeMs)),
		random:   bytes.NewReader(unhex(t, v.RespEphemeral)),
	})
	if err != nil {
		t.Fatalf("%s: NewResponder: %v", v.Name, err)
	}
	run.msg2, run.respSess, run.respErr = resp.Respond(context.Background(), unhex(t, v.Messages[0].Ciphertext))
	if run.msg2 != nil {
		run.initSess, run.initErr = ini.ReadMessage2(run.msg2)
	}
	return run
}

func TestF02_A1_handshakeVectorsByteExact(t *testing.T) {
	for name, v := range handshakeVectors(t) {
		t.Run(name, func(t *testing.T) {
			run := runVector(t, v)
			if want := unhex(t, v.Messages[0].Ciphertext); !bytes.Equal(run.msg1, want) {
				t.Fatalf("message 1 differs from the vector (%d bytes, want %d)", len(run.msg1), len(want))
			}
			if want := unhex(t, v.Messages[1].Ciphertext); !bytes.Equal(run.msg2, want) {
				t.Fatalf("message 2 differs from the vector (%d bytes, want %d); responder err=%v", len(run.msg2), len(want), run.respErr)
			}
			if !strings.HasPrefix(name, "reject_") {
				if run.respErr != nil || run.respSess == nil || run.initErr != nil || run.initSess == nil {
					t.Fatalf("accept: responder err=%v, initiator err=%v", run.respErr, run.initErr)
				}
				hh := unhex(t, v.HandshakeHash)
				if !bytes.Equal(run.respSess.HandshakeHash, hh) || !bytes.Equal(run.initSess.HandshakeHash, hh) {
					t.Fatal("handshake hash differs from the vector")
				}
				wantID := ""
				if name == "accept" {
					wantID = "01J0000000000000000000000A"
				}
				for side, s := range map[string]*Session{"responder": run.respSess, "initiator": run.initSess} {
					if s.DeviceID != wantID || s.Protocol != 1 {
						t.Fatalf("%s session: device %q protocol %d, want %q 1", side, s.DeviceID, s.Protocol, wantID)
					}
				}
				if run.initSess.ServerTime != serverTimeMs {
					t.Fatalf("initiator server_time %d, want %d", run.initSess.ServerTime, int64(serverTimeMs))
				}
				if !bytes.Equal(run.respSess.RemoteStatic, keypairOf(t, unhex(t, v.InitStatic)).Public) ||
					!bytes.Equal(run.initSess.RemoteStatic, unhex(t, v.InitRemoteStatic)) {
					t.Fatal("remote static keys differ from the vector")
				}
			}
			if name == "pairing" && run.tokens.count() != 1 {
				t.Fatalf("pairing: PairTokens.Redeem called %d times, want 1", run.tokens.count())
			}
		})
	}
}

func TestF02_A4_responderRejectBytesMatchVectors(t *testing.T) {
	vs := handshakeVectors(t)
	for name, code := range map[string]RejectCode{"reject_revoked": CodeDeviceRevoked, "reject_unknown": CodeDeviceUnknown} {
		t.Run(name, func(t *testing.T) {
			v := vs[name]
			run := runVector(t, v)
			if want := unhex(t, v.Messages[1].Ciphertext); !bytes.Equal(run.msg2, want) {
				t.Fatalf("reject message 2 differs from the vector (%d bytes, want %d)", len(run.msg2), len(want))
			}
			var rr *Reject
			if !errors.As(run.respErr, &rr) || rr.Code != code || run.respSess != nil {
				t.Fatalf("responder: want *Reject %s and no session, got err=%v session=%v", code, run.respErr, run.respSess != nil)
			}
			var ir *Reject
			if !errors.As(run.initErr, &ir) || ir.Code != code || run.initSess != nil {
				t.Fatalf("initiator: want *Reject %s and no session, got err=%v session=%v", code, run.initErr, run.initSess != nil)
			}
		})
	}
}

func TestF02_A4_25InvalidHandshakeInitFixturesCloseWithoutMessage2(t *testing.T) {
	dir := filepath.Join(testkit.RepoRoot(t), "protocol", "fixtures", "invalid")
	names, err := filepath.Glob(filepath.Join(dir, "handshake.init.payload.*.json"))
	if err != nil || len(names) != 25 {
		t.Fatalf("want the 25 frozen invalid handshake.init fixtures, found %d (%v)", len(names), err)
	}
	for _, path := range names {
		name := filepath.Base(path)
		t.Run(name, func(t *testing.T) {
			sv := newServer(t, 0)
			dev := newKeypair(t)
			// A schema-skipping responder would accept: the key is paired and every token redeems.
			sv.devices.add(dev.Public, Device{ID: fixtureDeviceID})
			o, ri := sv.sendRaw(t, dev, fixture(t, "invalid", name))
			if name == "handshake.init.payload.v-2.json" {
				// PROTOCOL 3.3 step 2 (v is not 1) precedes the schema check of step 3.
				wantReject(t, o, ri, CodeProtocolUnsupported, fixture(t, "", "handshake.reject.payload.protocol-unsupported-v1.json"))
			} else {
				wantClosed(t, o)
			}
			if n := sv.tokens.count(); n != 0 {
				t.Fatalf("PairTokens.Redeem called %d times before the schema check", n)
			}
		})
	}
}

func TestF02_A4_validHandshakeInitFixturesAccepted(t *testing.T) {
	for _, tc := range []struct {
		name, deviceID string
	}{
		{"handshake.init.payload.device.json", fixtureDeviceID},
		{"handshake.init.payload.android.json", fixtureDeviceID},
		{"handshake.init.payload.empty-version.json", fixtureDeviceID},
		{"handshake.init.payload.pairing.json", ""},
		{"handshake.init.payload.macos.json", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sv := newServer(t, 0)
			dev := newKeypair(t)
			sv.devices.add(dev.Public, Device{ID: fixtureDeviceID})
			o, ri := sv.sendRaw(t, dev, fixture(t, "", tc.name))
			if o.err != nil || o.sess == nil || o.msg2 == nil {
				t.Fatalf("want accept, got err=%v", o.err)
			}
			if o.sess.DeviceID != tc.deviceID || o.sess.Protocol != 1 || !bytes.Equal(o.sess.RemoteStatic, dev.Public) {
				t.Fatalf("session: device %q protocol %d", o.sess.DeviceID, o.sess.Protocol)
			}
			var want []byte
			if tc.deviceID == "" {
				want = fixture(t, "", "handshake.accept.payload.pairing.json")
			} else {
				want = []byte(`{"v":1,"ok":true,"device_id":"` + fixtureDeviceID + `","server_time":1765000000000,"protocol":1}`)
			}
			if got := ri.payload2(t, o.msg2); !bytes.Equal(got, want) {
				t.Fatalf("accept payload:\n got %s\nwant %s", got, want)
			}
		})
	}
}

func TestF02_A4_rejectOrderFirstFailureWins(t *testing.T) {
	unsupported11 := fixture(t, "", "handshake.reject.payload.protocol-unsupported-v1.json")
	unsupported23 := fixture(t, "", "handshake.reject.payload.protocol-unsupported.json")

	t.Run("undecryptable message 1 closes", func(t *testing.T) {
		sv := newServer(t, 0)
		garbage := make([]byte, 160)
		m2, s, err := sv.resp.Respond(context.Background(), garbage)
		wantClosed(t, outcome{m2, s, err})
		m2, s, err = sv.resp.Respond(context.Background(), nil)
		wantClosed(t, outcome{m2, s, err})
	})
	t.Run("wrong prologue closes", func(t *testing.T) {
		sv := newServer(t, 0)
		dev := newKeypair(t)
		sv.devices.add(dev.Public, Device{ID: fixtureDeviceID})
		ri := newRawInit(t, dev, sv.static.Public, "srv_aaaaaaaaaaaaaaaaaaaaaaaaaa")
		m2, s, err := sv.resp.Respond(context.Background(), ri.msg1(t, deviceInit(fixtureDeviceID, 1)))
		wantClosed(t, outcome{m2, s, err})
	})
	t.Run("message 1 for another server key closes", func(t *testing.T) {
		sv := newServer(t, 0)
		dev := newKeypair(t)
		sv.devices.add(dev.Public, Device{ID: fixtureDeviceID})
		ri := newRawInit(t, dev, newKeypair(t).Public, sv.id)
		m2, s, err := sv.resp.Respond(context.Background(), ri.msg1(t, deviceInit(fixtureDeviceID, 1)))
		wantClosed(t, outcome{m2, s, err})
	})
	for _, p := range []string{``, `not json`, `[1]`, `"x"`, `1`, `null`, `{"v":1`, `{"v":1}{}`} {
		t.Run("non-object payload "+p+" closes", func(t *testing.T) {
			sv := newServer(t, 0)
			o, _ := sv.sendRaw(t, newKeypair(t), []byte(p))
			wantClosed(t, o)
		})
	}
	t.Run("v!=1 beats schema failure", func(t *testing.T) {
		sv := newServer(t, 0)
		o, ri := sv.sendRaw(t, newKeypair(t), []byte(`{"v":2}`))
		wantReject(t, o, ri, CodeProtocolUnsupported, unsupported11)
	})
	t.Run("v!=1 beats version and token", func(t *testing.T) {
		sv := newServer(t, 3)
		sv.tokens.code = CodePairTokenInvalid
		o, ri := sv.sendRaw(t, newKeypair(t), []byte(`{"v":2,"device_id":null,"pair_token":"`+testPairToken+`","app":{"platform":"ios","version":"1.0.0","protocol":9}}`))
		wantReject(t, o, ri, CodeProtocolUnsupported, unsupported23)
		if sv.tokens.count() != 0 {
			t.Fatal("token redeemed on a v reject")
		}
	})
	t.Run("schema failure beats version", func(t *testing.T) {
		sv := newServer(t, 0)
		o, _ := sv.sendRaw(t, newKeypair(t), []byte(`{"v":1,"device_id":"`+fixtureDeviceID+`","pair_token":null,"app":{"platform":"ios","version":"1.0.0","protocol":9},"extra":1}`))
		wantClosed(t, o)
	})
	t.Run("version beats token with injected server version 3", func(t *testing.T) {
		sv := newServer(t, 3)
		sv.tokens.code = CodePairTokenInvalid
		o, ri := sv.sendRaw(t, newKeypair(t), pairingInit(testPairToken, 1))
		wantReject(t, o, ri, CodeProtocolUnsupported, unsupported23)
		if sv.tokens.count() != 0 {
			t.Fatal("token redeemed on a version reject")
		}
	})
	t.Run("version beats unknown device, app newer", func(t *testing.T) {
		sv := newServer(t, 0)
		o, ri := sv.sendRaw(t, newKeypair(t), deviceInit(fixtureDeviceID, 3))
		wantReject(t, o, ri, CodeProtocolUnsupported, unsupported11)
	})
	for _, code := range []RejectCode{CodePairTokenInvalid, CodePairTokenExpired} {
		t.Run("token "+string(code)+" beats unknown device", func(t *testing.T) {
			sv := newServer(t, 0)
			sv.tokens.code = code
			o, ri := sv.sendRaw(t, newKeypair(t), pairingInit(testPairToken, 1))
			wantReject(t, o, ri, code, fixture(t, "", "handshake.reject.payload."+strings.ReplaceAll(string(code), "_", "-")+".json"))
			if len(sv.tokens.seen) != 1 || sv.tokens.seen[0] != testPairToken {
				t.Fatalf("PairTokens.Redeem saw %d tokens, want the one sent", len(sv.tokens.seen))
			}
		})
	}
	t.Run("unknown key", func(t *testing.T) {
		sv := newServer(t, 0)
		o, ri := sv.sendRaw(t, newKeypair(t), deviceInit(fixtureDeviceID, 1))
		wantReject(t, o, ri, CodeDeviceUnknown, fixture(t, "", "handshake.reject.payload.device-unknown.json"))
	})
	t.Run("known key, other device_id", func(t *testing.T) {
		sv := newServer(t, 0)
		dev := newKeypair(t)
		sv.devices.add(dev.Public, Device{ID: "01J0000000000000000000000A"})
		o, ri := sv.sendRaw(t, dev, deviceInit(fixtureDeviceID, 1))
		wantReject(t, o, ri, CodeDeviceUnknown, fixture(t, "", "handshake.reject.payload.device-unknown.json"))
	})
	t.Run("id mismatch beats revoked", func(t *testing.T) {
		sv := newServer(t, 0)
		dev := newKeypair(t)
		sv.devices.add(dev.Public, Device{ID: "01J0000000000000000000000A", Revoked: true})
		o, ri := sv.sendRaw(t, dev, deviceInit(fixtureDeviceID, 1))
		wantReject(t, o, ri, CodeDeviceUnknown, fixture(t, "", "handshake.reject.payload.device-unknown.json"))
	})
	t.Run("revoked", func(t *testing.T) {
		sv := newServer(t, 0)
		dev := newKeypair(t)
		sv.devices.add(dev.Public, Device{ID: fixtureDeviceID, Revoked: true})
		o, ri := sv.sendRaw(t, dev, deviceInit(fixtureDeviceID, 1))
		wantReject(t, o, ri, CodeDeviceRevoked, fixture(t, "", "handshake.reject.payload.device-revoked.json"))
		if sv.tokens.count() != 0 {
			t.Fatal("PairTokens consulted on a device connection")
		}
	})
}

func TestF02_A4_rejectReturnsNoCipherStates(t *testing.T) {
	cases := map[string]func(sv *server, dev Keypair) []byte{
		"device_unknown": func(sv *server, dev Keypair) []byte { return deviceInit(fixtureDeviceID, 1) },
		"device_revoked": func(sv *server, dev Keypair) []byte {
			sv.devices.add(dev.Public, Device{ID: fixtureDeviceID, Revoked: true})
			return deviceInit(fixtureDeviceID, 1)
		},
		"pair_token_invalid": func(sv *server, dev Keypair) []byte {
			sv.tokens.code = CodePairTokenInvalid
			return pairingInit(testPairToken, 1)
		},
		"protocol_unsupported": func(sv *server, dev Keypair) []byte { return deviceInit(fixtureDeviceID, 3) },
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			sv := newServer(t, 0)
			dev := newKeypair(t)
			payload := setup(sv, dev)
			// Through the production initiator too: its ReadMessage2 must hand out nothing.
			ic := InitiatorConfig{Static: dev, ServerStatic: sv.static.Public, ServerID: sv.id,
				App: App{Platform: "ios", Version: "1.0.0", Protocol: 1}}
			var obj struct {
				DeviceID  *string `json:"device_id"`
				PairToken *string `json:"pair_token"`
				App       App     `json:"app"`
			}
			if err := json.Unmarshal(payload, &obj); err != nil {
				t.Fatal(err)
			}
			if obj.DeviceID != nil {
				ic.DeviceID = *obj.DeviceID
			}
			if obj.PairToken != nil {
				ic.PairToken = *obj.PairToken
			}
			ic.App.Protocol = obj.App.Protocol
			ini, err := NewInitiator(ic)
			if err != nil {
				t.Fatalf("NewInitiator: %v", err)
			}
			m1, err := ini.WriteMessage1()
			if err != nil {
				t.Fatalf("WriteMessage1: %v", err)
			}
			m2, s, err := sv.resp.Respond(context.Background(), m1)
			var rr *Reject
			if s != nil || m2 == nil || !errors.As(err, &rr) || string(rr.Code) != name {
				t.Fatalf("responder: want reject %s and no session, got session=%v err=%v", name, s != nil, err)
			}
			is, err := ini.ReadMessage2(m2)
			var ir *Reject
			if is != nil || !errors.As(err, &ir) || string(ir.Code) != name {
				t.Fatalf("initiator: want reject %s and no session, got session=%v err=%v", name, is != nil, err)
			}
			if name == "protocol_unsupported" && (ir.Min != 1 || ir.Max != 1) {
				t.Fatalf("initiator reject min %d max %d, want 1 1", ir.Min, ir.Max)
			}
		})
	}
}

func TestF02_E_versionNegotiationUsesMinOfAppAndServer(t *testing.T) {
	for _, tc := range []struct{ app, server, want int }{
		{1, 1, 1}, {2, 1, 1}, {1, 2, 1}, {2, 3, 2}, {3, 2, 2},
	} {
		sv := newServer(t, tc.server)
		dev := newKeypair(t)
		sv.devices.add(dev.Public, Device{ID: fixtureDeviceID})
		ini, err := NewInitiator(InitiatorConfig{Static: dev, ServerStatic: sv.static.Public, ServerID: sv.id,
			DeviceID: fixtureDeviceID, App: App{Platform: "android", Version: "2.0.0", Protocol: tc.app}})
		if err != nil {
			t.Fatalf("NewInitiator: %v", err)
		}
		m1, err := ini.WriteMessage1()
		if err != nil {
			t.Fatalf("WriteMessage1: %v", err)
		}
		m2, rs, err := sv.resp.Respond(context.Background(), m1)
		if err != nil || rs == nil {
			t.Fatalf("A=%d S=%d: want accept, got %v", tc.app, tc.server, err)
		}
		is, err := ini.ReadMessage2(m2)
		if err != nil || is == nil {
			t.Fatalf("A=%d S=%d: initiator: %v", tc.app, tc.server, err)
		}
		if rs.Protocol != tc.want || is.Protocol != tc.want {
			t.Fatalf("A=%d S=%d: negotiated %d/%d, want %d", tc.app, tc.server, rs.Protocol, is.Protocol, tc.want)
		}
	}
	for _, tc := range []struct{ app, server, min, max int }{
		{1, 3, 2, 3}, {3, 1, 1, 1}, {5, 2, 1, 2}, {1, 4, 3, 4},
	} {
		sv := newServer(t, tc.server)
		dev := newKeypair(t)
		sv.devices.add(dev.Public, Device{ID: fixtureDeviceID})
		o, ri := sv.sendRaw(t, dev, deviceInit(fixtureDeviceID, tc.app))
		want := `{"v":1,"ok":false,"code":"protocol_unsupported","min":` + itoa(tc.min) + `,"max":` + itoa(tc.max) + `}`
		wantReject(t, o, ri, CodeProtocolUnsupported, []byte(want))
		if r := o.reject(); r.Min != tc.min || r.Max != tc.max {
			t.Fatalf("A=%d S=%d: Reject min %d max %d", tc.app, tc.server, r.Min, r.Max)
		}
	}
}

func TestF02_B_acceptSplitsDirectionalCipherStates(t *testing.T) {
	sv := newServer(t, 0)
	dev := newKeypair(t)
	sv.devices.add(dev.Public, Device{ID: fixtureDeviceID})
	ini, err := NewInitiator(InitiatorConfig{Static: dev, ServerStatic: sv.static.Public, ServerID: sv.id,
		DeviceID: fixtureDeviceID, App: App{Platform: "macos", Version: "1.0.0", Protocol: 1}})
	if err != nil {
		t.Fatalf("NewInitiator: %v", err)
	}
	m1, err := ini.WriteMessage1()
	if err != nil {
		t.Fatalf("WriteMessage1: %v", err)
	}
	m2, rs, err := sv.resp.Respond(context.Background(), m1)
	if err != nil {
		t.Fatalf("Respond: %v", err)
	}
	is, err := ini.ReadMessage2(m2)
	if err != nil {
		t.Fatalf("ReadMessage2: %v", err)
	}
	if rs.send == nil || rs.recv == nil || is.send == nil || is.recv == nil {
		t.Fatal("accepted session lacks cipher states")
	}
	for dir, cs := range map[string][2]*Session{"initiator to responder": {is, rs}, "responder to initiator": {rs, is}} {
		ct, err := cs[0].send.Encrypt(nil, nil, []byte("frame"))
		if err != nil {
			t.Fatalf("%s: encrypt: %v", dir, err)
		}
		pt, err := cs[1].recv.Decrypt(nil, nil, ct)
		if err != nil || string(pt) != "frame" {
			t.Fatalf("%s: decrypt: %v", dir, err)
		}
	}
}

func TestF02_B_initiatorRequiresExactlyOneOfDeviceIDAndPairToken(t *testing.T) {
	sv := newKeypair(t)
	base := InitiatorConfig{Static: newKeypair(t), ServerStatic: sv.Public, ServerID: testServerID,
		App: App{Platform: "ios", Version: "1.0.0", Protocol: 1}}
	both, neither := base, base
	both.DeviceID, both.PairToken = fixtureDeviceID, testPairToken
	for name, cfg := range map[string]InitiatorConfig{"both": both, "neither": neither} {
		if _, err := NewInitiator(cfg); err == nil {
			t.Fatalf("%s: NewInitiator accepted a config that fails the handshake.init oneOf", name)
		}
	}
	ok := base
	ok.DeviceID = fixtureDeviceID
	if _, err := NewInitiator(ok); err != nil {
		t.Fatalf("device config refused: %v", err)
	}
}

func TestF02_B_ephemeralSeamNotExported(t *testing.T) {
	reader := reflect.TypeFor[io.Reader]()
	for _, typ := range []reflect.Type{reflect.TypeFor[InitiatorConfig](), reflect.TypeFor[ResponderConfig]()} {
		seams := 0
		for i := range typ.NumField() {
			f := typ.Field(i)
			if f.Type == reader || f.Type.Implements(reader) {
				seams++
				if f.IsExported() {
					t.Fatalf("%s.%s exposes an ephemeral source outside the package", typ.Name(), f.Name)
				}
			}
		}
		if seams != 1 {
			t.Fatalf("%s: want exactly one unexported test-only ephemeral source, found %d", typ.Name(), seams)
		}
	}
}

func TestF02_B_stepTimeoutIs45s(t *testing.T) {
	if StepTimeout != 45*time.Second {
		t.Fatalf("StepTimeout = %v, want 45s (PROTOCOL 3.3)", StepTimeout)
	}
}

func TestF02_B_errorsCarryNoSecrets(t *testing.T) {
	sec := testkit.NewSecrets()
	_, secret, _ := strings.Cut(testPairToken, ".")
	sec.Add(t, "pair secret", secret)
	sv := newServer(t, 0)
	dev := newKeypair(t)
	sec.Add(t, "device private key", string(dev.Private))
	sec.Add(t, "server private key", string(sv.static.Private))
	var texts []string
	for _, code := range []RejectCode{CodePairTokenInvalid, CodePairTokenExpired} {
		sv.tokens.code = code
		o, _ := sv.sendRaw(t, dev, pairingInit(testPairToken, 1))
		if o.err == nil {
			t.Fatalf("%s: want a reject", code)
		}
		texts = append(texts, o.err.Error())
	}
	o, _ := sv.sendRaw(t, dev, []byte(`{"v":1,"device_id":"`+fixtureDeviceID+`","pair_token":"`+testPairToken+`","app":{"platform":"ios","version":"1.0.0","protocol":1}}`))
	if o.err == nil {
		t.Fatal("both-set payload: want close")
	}
	texts = append(texts, o.err.Error())
	for _, s := range texts {
		if leaks := sec.Leaks([]byte(s)); len(leaks) != 0 {
			t.Fatalf("error text leaks %v", leaks)
		}
	}
}

// S31: the responder's Session records what pair.complete and the device bookkeeping need
// and the wire does not carry separately: the invite id (the non-secret part of the pair
// token that was just redeemed) on a pairing connection, and the app the peer announced.
func TestF06_B_sessionRecordsPairInviteIDAndAppInfo(t *testing.T) {
	t.Run("pairing", func(t *testing.T) {
		sv := newServer(t, 0)
		o, _ := sv.sendRaw(t, newKeypair(t), pairingInit(testPairToken, 1))
		if o.err != nil || o.sess == nil {
			t.Fatalf("pairing handshake: err=%v session=%v", o.err, o.sess != nil)
		}
		if want := testPairToken[:strings.IndexByte(testPairToken, '.')]; o.sess.PairInviteID != want {
			t.Errorf("PairInviteID = %q, want %q (the part of the token before the dot)", o.sess.PairInviteID, want)
		}
		if o.sess.App.Platform != "ios" || o.sess.App.Version != "1.0.0" {
			t.Errorf("App = %+v, want platform ios and version 1.0.0", o.sess.App)
		}
	})
	t.Run("device", func(t *testing.T) {
		sv := newServer(t, 0)
		key := newKeypair(t)
		const dev = "01J9ZX3K8Q4V7M2N5B6C1D0E8F"
		sv.devices.add(key.Public, Device{ID: dev})
		o, _ := sv.sendRaw(t, key, deviceInit(dev, 1))
		if o.err != nil || o.sess == nil {
			t.Fatalf("device handshake: err=%v session=%v", o.err, o.sess != nil)
		}
		if o.sess.PairInviteID != "" {
			t.Errorf("PairInviteID = %q on a device connection, want empty", o.sess.PairInviteID)
		}
		if o.sess.App.Platform != "ios" || o.sess.App.Version != "1.0.0" {
			t.Errorf("App = %+v, want platform ios and version 1.0.0", o.sess.App)
		}
	})
}
