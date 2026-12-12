package relay

// F-03 AC4 and the S42 relay behaviour (SPEC 6.1, PROTOCOL.md section 10, RELAY-AUTH,
// RELAY-CONFIG, RELAY-MULTI): control and accept authentication, client pipes, 4404,
// healthz. Real loopback WebSockets; the relay forwards Noise bytes it cannot read.

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

func TestF03_A4_noDaemonClosesWith4404Within2s(t *testing.T) {
	e := newEnv(t)
	k := newKey(t)
	start := time.Now()
	app := e.app(t, k.id) // the fake clock never moves: the 4404 cannot be a timeout
	code := app.closed(t)
	if el := time.Since(start); el >= 2*time.Second {
		t.Fatalf("closed after %v, want under 2 s", el)
	}
	if code != codeOffline {
		t.Fatalf("close code %d, want 4404", code)
	}
	if n := len(app.msgs); n != 0 {
		t.Fatalf("got %d messages before 4404, want none (no control socket to announce to)", n)
	}
}

func TestF03_A4_waitingThenConnectedWhenDaemonPresent(t *testing.T) {
	e := newEnv(t)
	k := newKey(t)
	ctl := e.control(t, k)
	app := e.app(t, k.id)
	app.status(t, "waiting")
	conn := ctl.clientEvent(t)
	daemon := e.accept(t, k, conn)
	app.status(t, "connected")

	// Noise IK end to end through the relay: every message arrives byte-identical and the
	// relay holds no key that could read it.
	srvStatic, devStatic := x25519(t), x25519(t)
	devID := id.NewGenerator(time.Now).ULID()
	ini, err := noise.NewInitiator(noise.InitiatorConfig{
		Static: devStatic, ServerStatic: srvStatic.Public, ServerID: k.id, DeviceID: devID,
		App: noise.App{Platform: "ios", Version: "1.0.0", Protocol: noise.ProtocolVersion},
	})
	if err != nil {
		t.Fatalf("initiator: %v", err)
	}
	resp, err := noise.NewResponder(noise.ResponderConfig{
		Static: srvStatic, ServerID: k.id, Devices: oneDevice{devID}, Tokens: noTokens{}, Clock: e.clk,
	})
	if err != nil {
		t.Fatalf("responder: %v", err)
	}
	m1, err := ini.WriteMessage1()
	if err != nil {
		t.Fatalf("message 1: %v", err)
	}
	app.send(t, websocket.MessageBinary, m1)
	got := daemon.next(t)
	if got.typ != websocket.MessageBinary || !bytes.Equal(got.data, m1) {
		t.Fatal("daemon: Noise message 1 not forwarded untouched as one binary message")
	}
	m2, dsess, err := resp.Respond(t.Context(), got.data)
	if err != nil {
		t.Fatalf("respond: %v", err)
	}
	daemon.send(t, websocket.MessageBinary, m2)
	got = app.next(t)
	if got.typ != websocket.MessageBinary || !bytes.Equal(got.data, m2) {
		t.Fatal("app: Noise message 2 not forwarded untouched as one binary message")
	}
	asess, err := ini.ReadMessage2(got.data)
	if err != nil {
		t.Fatalf("read message 2: %v", err)
	}

	up := e.secrets.New(t, "app to daemon plaintext")
	ct, err := asess.Seal([]byte(up))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	app.send(t, websocket.MessageBinary, ct)
	got = daemon.next(t)
	if !bytes.Equal(got.data, ct) {
		t.Fatal("daemon: transport message changed in transit")
	}
	if pt, err := dsess.Open(got.data); err != nil || string(pt) != up {
		t.Fatal("daemon: transport message does not open to the app's plaintext")
	}
	down := e.secrets.New(t, "daemon to app plaintext")
	ct, err = dsess.Seal([]byte(down))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	daemon.send(t, websocket.MessageBinary, ct)
	got = app.next(t)
	if pt, err := asess.Open(got.data); err != nil || string(pt) != down {
		t.Fatal("app: transport message does not open to the daemon's plaintext")
	}
}

func TestF03_A4_waitingTimeoutClosesWith4404(t *testing.T) {
	e := newEnv(t)
	k := newKey(t)
	ctl := e.control(t, k)
	before := e.clk.Pending()
	app := e.app(t, k.id)
	app.status(t, "waiting")
	conn := ctl.clientEvent(t)
	deadline := time.Now().Add(wait)
	for e.clk.Pending() <= before {
		if time.Now().After(deadline) {
			t.Fatal("no waiting timer armed on the injected clock")
		}
		time.Sleep(5 * time.Millisecond)
	}
	for range 29 { // RELAY-CONFIG: 30 s waiting timeout
		e.clk.Advance(time.Second)
		time.Sleep(5 * time.Millisecond)
	}
	app.quiet(t, 100*time.Millisecond)
	for i := 0; i < 10 && !app.isDone(); i++ {
		e.clk.Advance(time.Second)
		time.Sleep(20 * time.Millisecond)
	}
	if code := app.closed(t); code != codeOffline {
		t.Fatalf("close code after the waiting timeout %d, want 4404", code)
	}
	if ctl.isDone() {
		t.Fatal("the control socket died with a timed-out client")
	}
	late := e.accept(t, k, conn)
	if code := late.closed(t); code != codeOffline {
		t.Fatalf("accept after the timeout closed with %d, want 4404", code)
	}
}

func TestF03_A4_daemonGoneClosesWith4404(t *testing.T) {
	e := newEnv(t)
	k := newKey(t)
	ctl := e.control(t, k)
	if err := ctl.ws.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Fatalf("closing control socket: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	app := e.app(t, k.id)
	if code := app.closed(t); code != codeOffline || time.Since(start) >= 2*time.Second {
		t.Fatalf("close code %d after %v, want 4404 under 2 s", code, time.Since(start))
	}
}

// TestF03_A4_controlAuthRejections: a failed round closes with 1008 and registers nothing.
func TestF03_A4_controlAuthRejections(t *testing.T) {
	cases := []struct {
		name  string
		reply func(k, other key, nonce []byte) []byte
	}{
		{"signature by another key", func(k, o key, n []byte) []byte {
			return authMsg(k.id, k.pub, ed25519.Sign(o.priv, relaySigned(n)))
		}},
		{"server id of another key", func(k, o key, n []byte) []byte {
			return authMsg(o.id, k.pub, ed25519.Sign(k.priv, relaySigned(n)))
		}},
		{"signature over the bare nonce", func(k, _ key, n []byte) []byte {
			return authMsg(k.id, k.pub, ed25519.Sign(k.priv, n))
		}},
		{"signature over another nonce", func(k, _ key, _ []byte) []byte {
			n := make([]byte, 32)
			_, _ = rand.Read(n)
			return authMsg(k.id, k.pub, ed25519.Sign(k.priv, relaySigned(n)))
		}},
		{"signature with a flipped bit", func(k, _ key, n []byte) []byte {
			s := ed25519.Sign(k.priv, relaySigned(n))
			s[10] ^= 1
			return authMsg(k.id, k.pub, s)
		}},
		{"pubkey of 31 bytes", func(k, _ key, n []byte) []byte {
			return authMsg(k.id, k.pub[:31], ed25519.Sign(k.priv, relaySigned(n)))
		}},
		{"signature of 63 bytes", func(k, _ key, n []byte) []byte {
			return authMsg(k.id, k.pub, ed25519.Sign(k.priv, relaySigned(n))[:63])
		}},
		{"not JSON", func(_, _ key, _ []byte) []byte { return []byte("{not json") }},
		{"empty object", func(_, _ key, _ []byte) []byte { return []byte("{}") }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			k, other := newKey(t), newKey(t)
			p := dialPeer(t, "control", e.ws+"/v1/server")
			p.send(t, websocket.MessageText, c.reply(k, other, p.challenge(t)))
			if code := p.closed(t); code != codePolicy {
				t.Fatalf("close code %d, want 1008", code)
			}
			for _, sid := range []string{k.id, other.id} {
				if code := e.app(t, sid).closed(t); code != codeOffline {
					t.Fatalf("app after a failed control round: close code %d, want 4404", code)
				}
			}
		})
	}
}

func TestF03_A4_controlReplayedAuthIsRejected(t *testing.T) {
	e := newEnv(t)
	k := newKey(t)
	first := dialPeer(t, "control", e.ws+"/v1/server")
	n1 := first.challenge(t)
	recorded := authMsg(k.id, k.pub, ed25519.Sign(k.priv, relaySigned(n1)))
	first.send(t, websocket.MessageText, recorded)
	first.sync(t)

	replay := dialPeer(t, "replay", e.ws+"/v1/server")
	if n2 := replay.challenge(t); bytes.Equal(n1, n2) {
		t.Fatal("the relay sent the same nonce twice")
	}
	replay.send(t, websocket.MessageText, recorded)
	if code := replay.closed(t); code != codePolicy {
		t.Fatalf("replayed auth: close code %d, want 1008", code)
	}
	if first.isDone() {
		t.Fatal("a rejected replay displaced the genuine control socket")
	}
	app := e.app(t, k.id)
	app.status(t, "waiting")
	first.clientEvent(t)
}

func TestF03_A4_cannotClaimAnotherServersID(t *testing.T) {
	e := newEnv(t)
	victim, attacker := newKey(t), newKey(t)
	ctl := e.control(t, victim)
	for _, reply := range []func(n []byte) []byte{
		func(n []byte) []byte {
			return authMsg(victim.id, attacker.pub, ed25519.Sign(attacker.priv, relaySigned(n)))
		},
		func(n []byte) []byte {
			return authMsg(victim.id, victim.pub, ed25519.Sign(attacker.priv, relaySigned(n)))
		},
	} {
		p := dialPeer(t, "attacker", e.ws+"/v1/server")
		p.send(t, websocket.MessageText, reply(p.challenge(t)))
		if code := p.closed(t); code != codePolicy {
			t.Fatalf("claiming another server id: close code %d, want 1008", code)
		}
	}
	if ctl.isDone() {
		t.Fatal("the victim's control socket was displaced")
	}
	app := e.app(t, victim.id)
	app.status(t, "waiting")
	ctl.clientEvent(t)
}

func TestF03_A4_challengeNonceIsFresh32Bytes(t *testing.T) {
	e := newEnv(t)
	seen := map[string]bool{}
	for _, path := range []string{"/v1/server", "/v1/server", "/v1/server/accept/" + forgedConn()} {
		n := dialPeer(t, "daemon", e.ws+path).challenge(t)
		if seen[string(n)] {
			t.Fatal("a nonce repeated across rounds")
		}
		seen[string(n)] = true
	}
	var v struct {
		Vectors []struct {
			ServerSignPublic string `json:"server_sign_public"`
			ServerID         string `json:"server_id"`
			Nonce            string `json:"nonce"`
			Signed           string `json:"signed"`
			Sig              string `json:"sig"`
		}
	}
	if err := json.Unmarshal(testkit.Vector(t, "relay.json"), &v); err != nil || len(v.Vectors) == 0 {
		t.Fatalf("relay.json: %v", err)
	}
	for _, vec := range v.Vectors {
		pub, _ := hex.DecodeString(vec.ServerSignPublic)
		nonce, _ := hex.DecodeString(vec.Nonce)
		sig, _ := hex.DecodeString(vec.Sig)
		if hex.EncodeToString(relaySigned(nonce)) != vec.Signed || !ed25519.Verify(pub, relaySigned(nonce), sig) {
			t.Fatal("relay.json: harness signed bytes disagree with the vector")
		}
	}
}

// TestF03_A4_acceptRejections: an accept socket joins a pipe only after its own round
// succeeds for the server the client waits for.
func TestF03_A4_acceptRejections(t *testing.T) {
	setup := func(t *testing.T) (*env, key, *peer, *peer, string) {
		e := newEnv(t)
		k := newKey(t)
		ctl := e.control(t, k)
		app := e.app(t, k.id)
		app.status(t, "waiting")
		return e, k, ctl, app, ctl.clientEvent(t)
	}
	t.Run("forged conn id", func(t *testing.T) {
		e, k, _, app, _ := setup(t)
		if code := e.accept(t, k, forgedConn()).closed(t); code != codeOffline {
			t.Fatalf("close code %d, want 4404", code)
		}
		app.quiet(t, 100*time.Millisecond)
	})
	t.Run("conn of another server", func(t *testing.T) {
		e, _, _, app, conn := setup(t)
		other := newKey(t)
		e.control(t, other)
		if code := e.accept(t, other, conn).closed(t); code != codeOffline {
			t.Fatalf("close code %d, want 4404", code)
		}
		app.quiet(t, 100*time.Millisecond)
	})
	t.Run("bytes instead of auth", func(t *testing.T) {
		e, _, _, app, conn := setup(t)
		p := e.dialAccept(t, conn)
		p.challenge(t)
		marker := e.secrets.New(t, "unauthenticated accept bytes")
		p.send(t, websocket.MessageBinary, []byte(marker))
		if code := p.closed(t); code != codePolicy {
			t.Fatalf("close code %d, want 1008", code)
		}
		if len(app.msgs) != 0 {
			t.Fatal("the app received something from an unauthenticated accept socket")
		}
	})
	t.Run("signature by another key", func(t *testing.T) {
		e, k, _, app, conn := setup(t)
		other := newKey(t)
		p := e.dialAccept(t, conn)
		p.send(t, websocket.MessageText, authMsg(k.id, k.pub, ed25519.Sign(other.priv, relaySigned(p.challenge(t)))))
		if code := p.closed(t); code != codePolicy {
			t.Fatalf("close code %d, want 1008", code)
		}
		if len(app.msgs) != 0 {
			t.Fatal("the app was told connected after a failed accept round")
		}
	})
	t.Run("accept twice", func(t *testing.T) {
		e, k, _, app, conn := setup(t)
		daemon := e.accept(t, k, conn)
		app.status(t, "connected")
		if code := e.accept(t, k, conn).closed(t); code != codeOffline {
			t.Fatalf("second accept: close code %d, want 4404", code)
		}
		app.send(t, websocket.MessageBinary, []byte("still joined"))
		if got := daemon.next(t); string(got.data) != "still joined" {
			t.Fatal("the first pipe broke after a second accept")
		}
	})
}

func TestF03_B_newestControlSocketReplacesOlder(t *testing.T) {
	e := newEnv(t)
	k := newKey(t)
	old := e.control(t, k)
	newer := e.control(t, k)
	old.closed(t)
	app := e.app(t, k.id)
	app.status(t, "waiting")
	newer.clientEvent(t)
}

func TestF03_B_pipesDieWithTheirControlSocket(t *testing.T) {
	e := newEnv(t)
	k := newKey(t)
	ctl := e.control(t, k)
	app, daemon := e.pipe(t, ctl, k)
	_ = ctl.ws.CloseNow()
	app.closed(t)
	daemon.closed(t)
}

func TestF03_B_textMessageAfterConnectedClosesPipe(t *testing.T) {
	e := newEnv(t)
	k := newKey(t)
	app, daemon := e.pipe(t, e.control(t, k), k)
	app.send(t, websocket.MessageText, []byte(`{"status":"connected"}`))
	app.closed(t)
	daemon.closed(t)
	if len(daemon.msgs) != 0 {
		t.Fatal("a text message crossed the relay")
	}
}

func TestF03_B_messageLimitIs65535Bytes(t *testing.T) {
	e := newEnv(t)
	k := newKey(t)
	app, daemon := e.pipe(t, e.control(t, k), k)
	big := make([]byte, 65535)
	_, _ = rand.Read(big)
	app.send(t, websocket.MessageBinary, big)
	if got := daemon.next(t); !bytes.Equal(got.data, big) {
		t.Fatal("a 65,535-byte message was not forwarded intact")
	}
	daemon.send(t, websocket.MessageBinary, big)
	if got := app.next(t); !bytes.Equal(got.data, big) {
		t.Fatal("a 65,535-byte message was not forwarded intact")
	}
	app.send(t, websocket.MessageBinary, make([]byte, 65536))
	app.closed(t)
	daemon.closed(t)
	if len(daemon.msgs) != 0 {
		t.Fatal("a 65,536-byte message crossed the relay")
	}
}

func TestF03_B_pendingClientsCappedAt16(t *testing.T) {
	e := newEnv(t)
	k := newKey(t)
	e.control(t, k)
	apps := make([]*peer, 17)
	for i := range apps {
		apps[i] = e.app(t, k.id)
	}
	time.Sleep(300 * time.Millisecond)
	waiting, closed := 0, 0
	for _, a := range apps {
		if a.isDone() {
			closed++
			continue
		}
		a.status(t, "waiting")
		waiting++
	}
	if waiting != 16 || closed != 1 {
		t.Fatalf("%d waiting and %d closed, want 16 and 1", waiting, closed)
	}
}

func TestF03_B_healthzSaysNothingAboutServers(t *testing.T) {
	e := newEnv(t)
	get := func() string {
		res, err := http.Get(e.http + "/healthz")
		if err != nil {
			t.Fatalf("healthz: %v", err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("healthz status %d, want 200", res.StatusCode)
		}
		return string(b)
	}
	before := get()
	k := newKey(t)
	e.control(t, k)
	after := get()
	if before != after || strings.Contains(after, "srv_") {
		t.Fatal("healthz changed with a connected server or names one")
	}
}

func TestF03_B_neverLogsPayloadBytes(t *testing.T) {
	e := newEnv(t)
	k := newKey(t)
	app, daemon := e.pipe(t, e.control(t, k), k)
	up := []byte(e.secrets.New(t, "payload up"))
	down := []byte(e.secrets.New(t, "payload down"))
	app.send(t, websocket.MessageBinary, up)
	daemon.next(t)
	daemon.send(t, websocket.MessageBinary, down)
	app.next(t)
	app.send(t, websocket.MessageText, up) // a closing text message is not logged either
	app.closed(t)
	daemon.closed(t)
	e.log.AssertNoSecrets(t)
}

func TestF03_B_noGoroutineLeakWhenEitherSideDrops(t *testing.T) {
	e := newEnv(t)
	k := newKey(t)
	ctl := e.control(t, k)
	base := runtime.NumGoroutine()
	for i := range 10 {
		app, daemon := e.pipe(t, ctl, k)
		gone, other := app, daemon
		if i%2 == 1 {
			gone, other = daemon, app
		}
		_ = gone.ws.CloseNow()
		<-gone.done
		other.closed(t)
	}
	deadline := time.Now().Add(3 * time.Second)
	for runtime.NumGoroutine() > base+2 {
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines after 10 dropped pipes, %d before", runtime.NumGoroutine(), base)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
