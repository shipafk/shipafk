package relay

// Test harness for the relay (F-03, S42): a Server under httptest on loopback with a fake
// clock and a captured logger, and WebSocket peers (daemon control and accept sockets, app
// client pipes) built from coder/websocket directly. Keys are throwaway, made at run time.

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

func TestMain(m *testing.M) {
	testkit.HelperMain(m, map[string]testkit.HelperFunc{
		"relay": func(args []string) int { return Main(args, os.Stdout, os.Stderr) },
	})
}

// wait bounds every real-time wait; F-03 AC4 allows 2 s for the 4404.
const wait = 2 * time.Second

const (
	codeOffline = websocket.StatusCode(4404)
	codePolicy  = websocket.StatusPolicyViolation // 1008, PROTOCOL.md 10.1
)

var connIDRe = regexp.MustCompile(`^c_[0-9A-HJKMNP-TV-Z]{26}$`)

type env struct {
	ws, http string
	clk      *clock.Fake
	log      *testkit.Capture
	secrets  *testkit.Secrets
}

func newEnv(t *testing.T) *env {
	t.Helper()
	sec := testkit.NewSecrets()
	capt := sec.NewCapture()
	clk := clock.NewFake(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	srv := httptest.NewServer(New(Config{Clock: clk, Logger: capt.Logger()}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { capt.AssertNoSecrets(t) })
	return &env{ws: "ws" + strings.TrimPrefix(srv.URL, "http"), http: srv.URL, clk: clk, log: capt, secrets: sec}
}

// key is a throwaway server signing key and the server_id it derives.
type key struct {
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey
	id   string
}

func newKey(t *testing.T) key {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519: %v", err)
	}
	return key{pub: pub, priv: priv, id: identity.ServerID(pub)}
}

// relaySigned is the PROTOCOL.md 10.1 signed bytes: "relay/1", 0x00, the nonce.
func relaySigned(nonce []byte) []byte { return append([]byte("relay/1\x00"), nonce...) }

func authMsg(serverID string, pub, sig []byte) []byte {
	b, _ := json.Marshal(map[string]string{
		"server_id": serverID,
		"pubkey":    base64.StdEncoding.EncodeToString(pub),
		"sig":       base64.StdEncoding.EncodeToString(sig),
	})
	return b
}

type msg struct {
	typ  websocket.MessageType
	data []byte
}

// peer is one WebSocket end held by the test; a goroutine reads it into msgs and records
// the close code when the socket ends.
type peer struct {
	name string
	ws   *websocket.Conn
	msgs chan msg
	done chan struct{}
	code websocket.StatusCode // valid once done is closed
}

func dialPeer(t *testing.T, name, url string) *peer {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), wait)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatalf("%s: dial: %v", name, err)
	}
	ws.SetReadLimit(1 << 20)
	p := &peer{name: name, ws: ws, msgs: make(chan msg, 256), done: make(chan struct{})}
	go p.read()
	t.Cleanup(func() { _ = ws.CloseNow(); <-p.done })
	return p
}

func (p *peer) read() {
	defer close(p.done)
	for {
		typ, data, err := p.ws.Read(context.Background())
		if err != nil {
			p.code = websocket.CloseStatus(err)
			return
		}
		p.msgs <- msg{typ, data}
	}
}

func (p *peer) isDone() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// next returns the next message, failing if the socket closes first or none comes in time.
func (p *peer) next(t *testing.T) msg {
	t.Helper()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case m := <-p.msgs:
		return m
	case <-p.done:
		select {
		case m := <-p.msgs:
			return m
		default:
		}
		t.Fatalf("%s: closed with %d before the next message", p.name, p.code)
	case <-timer.C:
		t.Fatalf("%s: no message within %v", p.name, wait)
	}
	return msg{}
}

// closed waits for the socket to end and returns its close code (-1 without a close frame).
func (p *peer) closed(t *testing.T) websocket.StatusCode {
	t.Helper()
	select {
	case <-p.done:
		return p.code
	case <-time.After(wait):
		t.Fatalf("%s: still open after %v", p.name, wait)
	}
	return 0
}

// quiet asserts that for d the socket stays open and receives nothing.
func (p *peer) quiet(t *testing.T, d time.Duration) {
	t.Helper()
	time.Sleep(d)
	if p.isDone() {
		t.Fatalf("%s: closed with %d, want still open", p.name, p.code)
	}
	if n := len(p.msgs); n != 0 {
		t.Fatalf("%s: received %d unexpected messages", p.name, n)
	}
}

func (p *peer) send(t *testing.T, typ websocket.MessageType, data []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), wait)
	defer cancel()
	if err := p.ws.Write(ctx, typ, data); err != nil {
		t.Fatalf("%s: write: %v", p.name, err)
	}
}

// text reads the next message, which must be one text message holding one JSON object.
func (p *peer) text(t *testing.T) map[string]any {
	t.Helper()
	m := p.next(t)
	if m.typ != websocket.MessageText {
		t.Fatalf("%s: got a binary message, want a text relay message", p.name)
	}
	var obj map[string]any
	if err := json.Unmarshal(m.data, &obj); err != nil {
		t.Fatalf("%s: relay message is not a JSON object: %v", p.name, err)
	}
	return obj
}

// challenge reads relay.challenge and returns its nonce after checking its shape.
func (p *peer) challenge(t *testing.T) []byte {
	t.Helper()
	c := p.text(t)
	s, ok := c["nonce"].(string)
	if !ok || len(c) != 1 {
		t.Fatalf("%s: challenge members %v, want only nonce", p.name, keys(c))
	}
	n, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(s) != 44 || len(n) != 32 {
		t.Fatalf("%s: nonce is not 32 bytes as padded Base64 (%d chars)", p.name, len(s))
	}
	return n
}

// auth answers the challenge correctly for k.
func (p *peer) auth(t *testing.T, k key) {
	t.Helper()
	n := p.challenge(t)
	p.send(t, websocket.MessageText, authMsg(k.id, k.pub, ed25519.Sign(k.priv, relaySigned(n))))
}

// sync is a barrier: a ping answered by the relay after it read the auth message.
func (p *peer) sync(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), wait)
	defer cancel()
	if err := p.ws.Ping(ctx); err != nil {
		t.Fatalf("%s: relay did not answer a ping after auth: %v", p.name, err)
	}
}

// clientEvent reads one relay.client event from a control socket and returns its conn id.
func (p *peer) clientEvent(t *testing.T) string {
	t.Helper()
	ev := p.text(t)
	for ev["event"] == "usage" { // relay.usage may come at any time (PROTOCOL.md 10.2)
		ev = p.text(t)
	}
	c, _ := ev["conn"].(string)
	if ev["event"] != "client" || len(ev) != 2 || !connIDRe.MatchString(c) {
		t.Fatalf("%s: got relay message with members %v, want {event:client, conn:c_<ULID>}", p.name, keys(ev))
	}
	return c
}

// status reads one relay.status and checks it is want; connected must not say throttled
// (no limits exist in this relay yet; RELAY-FAIRUSE).
func (p *peer) status(t *testing.T, want string) {
	t.Helper()
	st := p.text(t)
	if st["status"] != want {
		t.Fatalf("%s: status %v, want %q", p.name, st["status"], want)
	}
	for k, v := range st {
		switch {
		case k == "status":
		case want == "connected" && k == "throttled" && v == false:
		default:
			t.Fatalf("%s: unexpected status member %q", p.name, k)
		}
	}
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func (e *env) control(t *testing.T, k key) *peer {
	t.Helper()
	p := dialPeer(t, "control", e.ws+"/v1/server")
	p.auth(t, k)
	p.sync(t)
	return p
}

func (e *env) app(t *testing.T, serverID string) *peer {
	t.Helper()
	return dialPeer(t, "app", e.ws+"/v1/client/"+serverID)
}

func (e *env) dialAccept(t *testing.T, conn string) *peer {
	t.Helper()
	return dialPeer(t, "accept", e.ws+"/v1/server/accept/"+conn)
}

func (e *env) accept(t *testing.T, k key, conn string) *peer {
	t.Helper()
	p := e.dialAccept(t, conn)
	p.auth(t, k)
	return p
}

// pipe opens an app pipe to k's server through ctl and returns the app and daemon ends
// once the app saw waiting then connected.
func (e *env) pipe(t *testing.T, ctl *peer, k key) (app, daemon *peer) {
	t.Helper()
	app = e.app(t, k.id)
	app.status(t, "waiting")
	conn := ctl.clientEvent(t)
	daemon = e.accept(t, k, conn)
	app.status(t, "connected")
	return app, daemon
}

// forgedConn is a well-formed connection id the relay never issued.
func forgedConn() string { return "c_" + id.NewGenerator(time.Now).ULID() }

func x25519(t *testing.T) noise.Keypair {
	t.Helper()
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("x25519: %v", err)
	}
	return noise.Keypair{Private: k.Bytes(), Public: k.PublicKey().Bytes()}
}

type oneDevice struct{ id string }

func (d oneDevice) LookupNoiseKey(context.Context, []byte) (noise.Device, bool, error) {
	return noise.Device{ID: d.id}, true, nil
}

type noTokens struct{}

func (noTokens) Redeem(context.Context, string) (noise.RejectCode, error) {
	return noise.CodePairTokenInvalid, nil
}
