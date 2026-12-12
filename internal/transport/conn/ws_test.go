package conn_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	flynn "github.com/flynn/noise"
	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/frame"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

// wait bounds every real-time wait; fake time drives the handshake timeouts.
const wait = 10 * time.Second

const devID = "01J9ZX3K8Q4V7M2N5B6C1D0E8F"

var app = noise.App{Platform: "ios", Version: "1.0.0", Protocol: noise.ProtocolVersion}

type devices map[string]noise.Device

func (d devices) LookupNoiseKey(_ context.Context, pub []byte) (noise.Device, bool, error) {
	dev, ok := d[string(pub)]
	return dev, ok, nil
}

type noTokens struct{}

func (noTokens) Redeem(context.Context, string) (noise.RejectCode, error) {
	return noise.CodePairTokenInvalid, nil
}

func keypair(t *testing.T) noise.Keypair {
	t.Helper()
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("X25519 key: %v", err)
	}
	return noise.Keypair{Private: k.Bytes(), Public: k.PublicKey().Bytes()}
}

func serverID(t *testing.T) string {
	t.Helper()
	id, err := identity.Generate()
	if err != nil {
		t.Fatalf("identity: %v", err)
	}
	return id.ID()
}

// side is what the server handler saw on one connection.
type side struct {
	hs      chan error // Handshake result: nil on accept
	secure  chan *conn.Secure
	frames  chan []byte
	readErr chan error
}

type fixture struct {
	t        *testing.T
	ctx      context.Context
	clk      *clock.Fake
	sec      *testkit.Secrets
	log      *testkit.Capture
	serverID string
	server   noise.Keypair
	device   noise.Keypair
	resp     *conn.Responder
	url      string
	done     chan struct{}

	mu    sync.Mutex
	sides map[string]*side
}

// newFixture starts a loopback HTTP server whose handler accepts the socket, runs the
// conn responder handshake on the fake clock, then reads frames until an error.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{
		t:        t,
		clk:      clock.NewFake(time.Unix(1765000000, 0)),
		sec:      testkit.NewSecrets(),
		serverID: serverID(t),
		server:   keypair(t),
		device:   keypair(t),
		done:     make(chan struct{}),
		sides:    map[string]*side{},
	}
	f.log = f.sec.NewCapture()
	f.sec.Add(t, "server noise private key", string(f.server.Private))
	f.sec.Add(t, "device noise private key", string(f.device.Private))
	nr, err := noise.NewResponder(noise.ResponderConfig{
		Static:   f.server,
		ServerID: f.serverID,
		Devices:  devices{string(f.device.Public): {ID: devID}},
		Tokens:   noTokens{},
		Clock:    f.clk,
	})
	if err != nil {
		t.Fatalf("noise.NewResponder: %v", err)
	}
	f.resp, err = conn.NewResponder(conn.ResponderConfig{Noise: nr, Clock: f.clk, Logger: f.log.Logger()})
	if err != nil {
		t.Fatalf("conn.NewResponder: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	f.ctx = ctx
	t.Cleanup(cancel)
	t.Cleanup(func() { close(f.done) })
	f.url = "ws" + strings.TrimPrefix(srv.URL, "http") + "/?id="
	return f
}

func (f *fixture) side(id string) *side {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sides[id]
	if !ok {
		s = &side{hs: make(chan error, 1), secure: make(chan *conn.Secure, 1), frames: make(chan []byte, 4), readErr: make(chan error, 1)}
		f.sides[id] = s
	}
	return s
}

// serve never closes the socket itself before the test ends: every close the client
// sees comes from the code under test.
func (f *fixture) serve(w http.ResponseWriter, r *http.Request) {
	s := f.side(r.URL.Query().Get("id"))
	sock, err := conn.Accept(w, r)
	if err != nil {
		s.hs <- err
		return
	}
	sc, err := f.resp.Handshake(context.Background(), sock, conn.LinkDirect)
	s.hs <- err
	if err != nil {
		<-f.done
		_ = sock.Close()
		return
	}
	s.secure <- sc
	go func() { <-f.done; _ = sc.Close() }()
	for {
		p, err := sc.ReadFrame(context.Background())
		if err != nil {
			s.readErr <- err
			return
		}
		select {
		case s.frames <- p:
		case <-f.done:
			return
		}
	}
}

func recv[T any](t *testing.T, ch chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(wait):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

func (f *fixture) dialRaw(id string) *websocket.Conn {
	f.t.Helper()
	c, _, err := websocket.Dial(f.ctx, f.url+id, nil)
	if err != nil {
		f.t.Fatalf("dial %s: %v", id, err)
	}
	c.SetReadLimit(1 << 20)
	f.t.Cleanup(func() { _ = c.CloseNow() })
	return c
}

func (f *fixture) initiatorConfig(static noise.Keypair) noise.InitiatorConfig {
	return noise.InitiatorConfig{Static: static, ServerStatic: f.server.Public, ServerID: f.serverID, DeviceID: devID, App: app}
}

// handshakeRaw runs the app side by hand over a raw socket and returns its session.
func (f *fixture) handshakeRaw(c *websocket.Conn, id string) *noise.Session {
	f.t.Helper()
	ini, err := noise.NewInitiator(f.initiatorConfig(f.device))
	if err != nil {
		f.t.Fatalf("NewInitiator: %v", err)
	}
	m1, err := ini.WriteMessage1()
	if err != nil {
		f.t.Fatalf("WriteMessage1: %v", err)
	}
	write(f.t, c, websocket.MessageBinary, m1)
	ctx, cancel := context.WithTimeout(f.ctx, wait)
	defer cancel()
	typ, m2, err := c.Read(ctx)
	if err != nil || typ != websocket.MessageBinary {
		f.t.Fatalf("message 2: type %v, err %v", typ, err)
	}
	s, err := ini.ReadMessage2(m2)
	if err != nil {
		f.t.Fatalf("ReadMessage2: %v", err)
	}
	if err := recv(f.t, f.side(id).hs, "server handshake"); err != nil {
		f.t.Fatalf("server handshake: %v", err)
	}
	return s
}

// dialAndInitiate runs the conn client adapter and initiator against the fixture.
func (f *fixture) dialAndInitiate(id string) *conn.Secure {
	f.t.Helper()
	sock, err := conn.Dial(f.ctx, f.url+id, nil)
	if err != nil {
		f.t.Fatalf("conn.Dial: %v", err)
	}
	sc, err := conn.Initiate(f.ctx, sock, conn.LinkDirect, conn.InitiatorConfig{Noise: f.initiatorConfig(f.device), Clock: clock.Real{}, Logger: f.log.Logger()})
	if err != nil {
		f.t.Fatalf("conn.Initiate: %v", err)
	}
	f.t.Cleanup(func() { _ = sc.Close() })
	if err := recv(f.t, f.side(id).hs, "server handshake"); err != nil {
		f.t.Fatalf("server handshake: %v", err)
	}
	return sc
}

func write(t *testing.T, c *websocket.Conn, typ websocket.MessageType, p []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if err := c.Write(ctx, typ, p); err != nil {
		t.Fatalf("write: %v", err)
	}
}

// expectClosed fails unless the peer closes c before sending anything.
func expectClosed(t *testing.T, c *websocket.Conn, what string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	typ, msg, err := c.Read(ctx)
	if err == nil {
		t.Fatalf("%s: got a %v message of %d bytes, want the connection closed", what, typ, len(msg))
	}
	if ctx.Err() != nil {
		t.Fatalf("%s: connection still open after %v", what, wait)
	}
}

// expectLogged checks that a PROTOCOL 4.4 row was logged and nothing secret was.
func (f *fixture) expectLogged(before int, what string) {
	f.t.Helper()
	f.log.AssertNoSecrets(f.t)
	if len(f.log.Text()) <= before {
		f.t.Errorf("%s: nothing logged (PROTOCOL 4.4: every row is logged)", what)
	}
}

func waitPending(t *testing.T, clk *clock.Fake, n int) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for clk.Pending() < n {
		if time.Now().After(deadline) {
			t.Fatalf("%d timers armed on the injected clock, want %d", clk.Pending(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

func noResult(t *testing.T, ch chan error, what string) {
	t.Helper()
	select {
	case err := <-ch:
		t.Fatalf("%s ended early: %v", what, err)
	case <-time.After(100 * time.Millisecond):
	}
}

// markedPayload returns n bytes that start with a registered secret marker.
func (f *fixture) markedPayload(label string, n int) []byte {
	p := make([]byte, n)
	copy(p, f.sec.New(f.t, label))
	return p
}

func TestF02_A5_liveTextMessageClosesConnection(t *testing.T) {
	t.Run("handshake", func(t *testing.T) {
		f := newFixture(t)
		c := f.dialRaw("text")
		write(t, c, websocket.MessageText, f.markedPayload("text payload", 64))
		if err := recv(t, f.side("text").hs, "handshake result"); err == nil {
			t.Fatal("handshake accepted a text message as message 1")
		}
		expectClosed(t, c, "text message 1")
		f.log.AssertNoSecrets(t)
	})
	t.Run("transport", func(t *testing.T) {
		f := newFixture(t)
		c := f.dialRaw("text")
		f.handshakeRaw(c, "text")
		before := len(f.log.Text())
		write(t, c, websocket.MessageText, f.markedPayload("text payload", 64))
		if err := recv(t, f.side("text").readErr, "ReadFrame error"); err == nil {
			t.Fatal("ReadFrame accepted a text message")
		}
		expectClosed(t, c, "text message after the handshake")
		f.expectLogged(before, "text message")
	})
}

func TestF02_A5_liveOversize65536ByteMessageCloses(t *testing.T) {
	t.Run("handshake", func(t *testing.T) {
		f := newFixture(t)
		c := f.dialRaw("big")
		_ = c.Write(f.ctx, websocket.MessageBinary, f.markedPayload("oversize payload", 65536)) // the server may close mid-write
		if err := recv(t, f.side("big").hs, "handshake result"); err == nil {
			t.Fatal("handshake accepted a 65,536-byte message 1")
		}
		expectClosed(t, c, "65,536-byte message 1")
		f.log.AssertNoSecrets(t)
	})
	t.Run("transport", func(t *testing.T) {
		f := newFixture(t)
		c := f.dialRaw("big")
		f.handshakeRaw(c, "big")
		before := len(f.log.Text())
		_ = c.Write(f.ctx, websocket.MessageBinary, f.markedPayload("oversize payload", 65536))
		if err := recv(t, f.side("big").readErr, "ReadFrame error"); err == nil {
			t.Fatal("ReadFrame accepted a 65,536-byte message")
		}
		expectClosed(t, c, "65,536-byte message after the handshake")
		f.expectLogged(before, "oversize message")
	})
}

func TestF02_A5_liveDecryptFailureCloses(t *testing.T) {
	t.Run("message1", func(t *testing.T) {
		f := newFixture(t)
		c := f.dialRaw("garbage")
		write(t, c, websocket.MessageBinary, f.markedPayload("garbage message 1", 200))
		if err := recv(t, f.side("garbage").hs, "handshake result"); err == nil {
			t.Fatal("handshake accepted an undecryptable message 1")
		}
		expectClosed(t, c, "undecryptable message 1 (no message 2)")
		f.log.AssertNoSecrets(t)
	})
	t.Run("transport", func(t *testing.T) {
		f := newFixture(t)
		c := f.dialRaw("tamper")
		s := f.handshakeRaw(c, "tamper")
		pt, err := frame.Encode(frame.Frame{Type: frame.TypeData, Channel: 0, Payload: []byte(f.sec.New(t, "frame payload"))})
		if err != nil {
			t.Fatal(err)
		}
		msg, err := s.Seal(pt)
		if err != nil {
			t.Fatal(err)
		}
		msg[len(msg)-1] ^= 0x01
		before := len(f.log.Text())
		write(t, c, websocket.MessageBinary, msg)
		if err := recv(t, f.side("tamper").readErr, "ReadFrame error"); err == nil {
			t.Fatal("ReadFrame accepted a message that fails to decrypt")
		}
		expectClosed(t, c, "undecryptable transport message")
		f.expectLogged(before, "decryption failure")
	})
}

// A 65,535-byte message is within the limit: the socket's read limit is set explicitly
// (the WebSocket library's default is lower).
func TestF02_A5_liveMax65535ByteMessageAccepted(t *testing.T) {
	f := newFixture(t)
	c := f.dialRaw("max")
	s := f.handshakeRaw(c, "max")
	pt, err := frame.Encode(frame.Frame{Type: frame.TypeData, Channel: 0, Payload: bytes.Repeat([]byte{'x'}, frame.MaxPayload)})
	if err != nil {
		t.Fatal(err)
	}
	msg, err := s.Seal(pt)
	if err != nil {
		t.Fatal(err)
	}
	if len(msg) != 65535 {
		t.Fatalf("sealed message is %d bytes, want 65,535", len(msg))
	}
	write(t, c, websocket.MessageBinary, msg)
	select {
	case got := <-f.side("max").frames:
		if !bytes.Equal(got, pt) {
			t.Fatalf("ReadFrame returned %d bytes, want the %d-byte plaintext", len(got), len(pt))
		}
	case err := <-f.side("max").readErr:
		t.Fatalf("a 65,535-byte message closed the connection: %v", err)
	case <-time.After(wait):
		t.Fatal("timed out waiting for the 65,535-byte frame")
	}
}

// S12 advisory: a handshake.init that fails the schema closes without message 2 and the
// log never repeats the wrapped schema error (it can name members).
func TestF02_B_schemaFailureClosesWithoutMessage2AndLogsNoMembers(t *testing.T) {
	f := newFixture(t)
	hs, err := flynn.NewHandshakeState(flynn.Config{
		CipherSuite:   flynn.NewCipherSuite(flynn.DH25519, flynn.CipherChaChaPoly, flynn.HashSHA256),
		Pattern:       flynn.HandshakeIK,
		Initiator:     true,
		Prologue:      []byte(brand.ProloguePrefix + f.serverID),
		StaticKeypair: flynn.DHKey{Private: f.device.Private, Public: f.device.Public},
		PeerStatic:    f.server.Public,
	})
	if err != nil {
		t.Fatal(err)
	}
	member := f.sec.New(t, "unknown member name")
	payload := fmt.Sprintf(`{"v":1,"device_id":%q,"pair_token":null,"app":{"platform":"ios","version":"1.0.0","protocol":1},%q:1}`, devID, member)
	m1, _, _, err := hs.WriteMessage(nil, []byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	c := f.dialRaw("schema")
	write(t, c, websocket.MessageBinary, m1)
	if err := recv(t, f.side("schema").hs, "handshake result"); err == nil {
		t.Fatal("handshake accepted a handshake.init with an unknown member")
	}
	expectClosed(t, c, "schema failure (no message 2)")
	f.log.AssertNoSecrets(t)
}

func TestF02_B_handshakeStepTimeout45s(t *testing.T) {
	t.Run("responder", func(t *testing.T) {
		f := newFixture(t)
		c := f.dialRaw("idle")
		waitPending(t, f.clk, 1)
		f.clk.Advance(45*time.Second - time.Millisecond)
		noResult(t, f.side("idle").hs, "handshake before 45 s")
		f.clk.Advance(time.Millisecond)
		if err := recv(t, f.side("idle").hs, "handshake timeout"); err == nil {
			t.Fatal("handshake accepted without message 1")
		}
		expectClosed(t, c, "silent peer after 45 s")
	})
	t.Run("initiator", func(t *testing.T) {
		clk := clock.NewFake(time.Unix(1765000000, 0))
		got1 := make(chan []byte, 1)
		peerClosed := make(chan error, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer c.CloseNow()
			_, m, err := c.Read(r.Context())
			if err != nil {
				return
			}
			got1 <- m
			_, _, err = c.Read(r.Context()) // never answer message 1
			peerClosed <- err
		}))
		t.Cleanup(srv.Close)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		sock, err := conn.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
		if err != nil {
			t.Fatalf("conn.Dial: %v", err)
		}
		cfg := noise.InitiatorConfig{Static: keypair(t), ServerStatic: keypair(t).Public, ServerID: serverID(t), DeviceID: devID, App: app}
		res := make(chan error, 1)
		go func() {
			_, err := conn.Initiate(ctx, sock, conn.LinkRelay, conn.InitiatorConfig{Noise: cfg, Clock: clk})
			res <- err
		}()
		recv(t, got1, "message 1")
		waitPending(t, clk, 1)
		clk.Advance(45*time.Second - time.Millisecond)
		noResult(t, res, "initiator before 45 s")
		clk.Advance(time.Millisecond)
		if err := recv(t, res, "initiator timeout"); err == nil {
			t.Fatal("initiator accepted without message 2")
		}
		recv(t, peerClosed, "client close after 45 s")
	})
}

// CONFIG-KEYS: at most 64 connections are in the handshake at once; the next one is
// closed at once, and a slot comes back when a handshake ends either way.
func TestF02_B_preHandshakeConnectionCapPerCONFIGKEYS(t *testing.T) {
	f := newFixture(t)
	idle := make([]*websocket.Conn, 64)
	for i := range idle {
		idle[i] = f.dialRaw(fmt.Sprint("idle-", i))
		waitPending(t, f.clk, i+1)
	}
	over := f.dialRaw("over")
	if err := recv(t, f.side("over").hs, "65th handshake"); !errors.Is(err, conn.ErrTooManyHandshakes) {
		t.Fatalf("65th connection: err %v, want ErrTooManyHandshakes", err)
	}
	expectClosed(t, over, "65th connection")
	for i := range idle {
		select {
		case err := <-f.side(fmt.Sprint("idle-", i)).hs:
			t.Fatalf("idle connection %d ended: %v", i, err)
		default:
		}
	}

	// A peer that goes away frees its slot.
	_ = idle[0].CloseNow()
	if err := recv(t, f.side("idle-0").hs, "closed idle handshake"); err == nil || errors.Is(err, conn.ErrTooManyHandshakes) {
		t.Fatalf("closed idle connection: err %v, want a read failure", err)
	}
	f.dialAndInitiate("late")

	// An accepted handshake frees its slot too: one more is admitted, the next refused.
	f.dialRaw("idle-64")
	waitPending(t, f.clk, 64)
	f.dialRaw("over-2")
	if err := recv(t, f.side("over-2").hs, "refused handshake"); !errors.Is(err, conn.ErrTooManyHandshakes) {
		t.Fatalf("connection over the cap: err %v, want ErrTooManyHandshakes", err)
	}
	select {
	case err := <-f.side("idle-64").hs:
		t.Fatalf("connection admitted after an accepted handshake ended: %v", err)
	default:
	}
}

func TestF02_B_acceptedHandshakeCarriesFramesBothWays(t *testing.T) {
	f := newFixture(t)
	cl := f.dialAndInitiate("ok")
	sv := recv(t, f.side("ok").secure, "server transport")
	if sv.Link() != conn.LinkDirect || cl.Link() != conn.LinkDirect {
		t.Fatalf("links: server %v, client %v, want direct", sv.Link(), cl.Link())
	}
	if sv.Session() == nil || sv.Session().DeviceID != devID {
		t.Fatal("server session does not carry the device id")
	}
	if cl.Session() == nil || cl.Session().DeviceID != devID {
		t.Fatal("client session does not carry the device id")
	}
	up, _ := frame.Encode(frame.Frame{Type: frame.TypeData, Channel: 0, Payload: []byte(`{"jsonrpc":"2.0","id":1,"method":"hello","params":{}}`)})
	if err := cl.WriteFrame(f.ctx, up); err != nil {
		t.Fatalf("client WriteFrame: %v", err)
	}
	if got := recv(t, f.side("ok").frames, "frame at the server"); !bytes.Equal(got, up) {
		t.Fatal("server read a different frame")
	}
	down, _ := frame.Encode(frame.Frame{Type: frame.TypePing, Channel: 0})
	if err := sv.WriteFrame(f.ctx, down); err != nil { // while the server's ReadFrame waits
		t.Fatalf("server WriteFrame: %v", err)
	}
	ctx, cancel := context.WithTimeout(f.ctx, wait)
	defer cancel()
	got, err := cl.ReadFrame(ctx)
	if err != nil || !bytes.Equal(got, down) {
		t.Fatalf("client ReadFrame: %x, %v", got, err)
	}
	if err := cl.Close(); err != nil {
		t.Fatalf("client Close: %v", err)
	}
	if err := recv(t, f.side("ok").readErr, "server read after the client closed"); err == nil {
		t.Fatal("server ReadFrame returned no error after the peer closed")
	}
}

func TestF02_B_rejectSendsMessage2ThenCloses(t *testing.T) {
	t.Run("server", func(t *testing.T) {
		f := newFixture(t)
		c := f.dialRaw("stranger")
		ini, err := noise.NewInitiator(f.initiatorConfig(keypair(t)))
		if err != nil {
			t.Fatal(err)
		}
		m1, err := ini.WriteMessage1()
		if err != nil {
			t.Fatal(err)
		}
		write(t, c, websocket.MessageBinary, m1)
		ctx, cancel := context.WithTimeout(f.ctx, wait)
		defer cancel()
		typ, m2, err := c.Read(ctx)
		if err != nil || typ != websocket.MessageBinary {
			t.Fatalf("message 2: type %v, err %v", typ, err)
		}
		var rej *noise.Reject
		if _, err := ini.ReadMessage2(m2); !errors.As(err, &rej) || rej.Code != noise.CodeDeviceUnknown {
			t.Fatalf("message 2: %v, want reject device_unknown", err)
		}
		if err := recv(t, f.side("stranger").hs, "server handshake"); !errors.As(err, &rej) || rej.Code != noise.CodeDeviceUnknown {
			t.Fatalf("server Handshake: %v, want *noise.Reject device_unknown", err)
		}
		expectClosed(t, c, "after handshake.reject")
	})
	t.Run("initiator", func(t *testing.T) {
		f := newFixture(t)
		sock, err := conn.Dial(f.ctx, f.url+"stranger", nil)
		if err != nil {
			t.Fatalf("conn.Dial: %v", err)
		}
		_, err = conn.Initiate(f.ctx, sock, conn.LinkRelay, conn.InitiatorConfig{Noise: f.initiatorConfig(keypair(t)), Clock: clock.Real{}})
		var rej *noise.Reject
		if !errors.As(err, &rej) || rej.Code != noise.CodeDeviceUnknown {
			t.Fatalf("Initiate: %v, want *noise.Reject device_unknown", err)
		}
	})
}
