package relayclient_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/internal/transport/relayclient"
)

// S45 (F-03 AC1, daemon side): the relay client of the daemon against the real loopback
// relay of S42/S43, and against a scripted relay for what the real one never does. The
// end-to-end hello through relay and wired daemon is in internal/daemon/wire_relay_test.go.

type authMsg struct {
	ServerID string `json:"server_id"`
	Pubkey   string `json:"pubkey"`
	Sig      string `json:"sig"`
}

// decodeAuth decodes a relay.auth reply strictly: exactly the three members.
func decodeAuth(t *testing.T, reply []byte) authMsg {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(reply))
	dec.DisallowUnknownFields()
	var a authMsg
	if err := dec.Decode(&a); err != nil || dec.More() {
		t.Fatalf("relay.auth reply is not exactly {server_id, pubkey, sig}: %v", err)
	}
	return a
}

func challenge(nonce string) []byte {
	b, _ := json.Marshal(map[string]string{"nonce": nonce})
	return b
}

// The production signer reproduces protocol/vectors/relay.json byte for byte (Ed25519 is
// deterministic); the vector's keys come from protocol/cmd/vectors label().
func TestF03_A1_authReplyReproducesRelayVector(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "protocol", "vectors", "relay.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Vectors []map[string]string `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, m := range file.Vectors {
		if m["name"] != "relay_auth" {
			continue
		}
		found = true
		if want := "72656c61792f3100" + m["nonce"]; m["signed"] != want {
			t.Fatalf("vector signed bytes are not relay/1 0x00 nonce")
		}
		seed := sha256.Sum256([]byte("relay_auth/server_sign"))
		noisePriv := sha256.Sum256([]byte("relay_auth/noise"))
		srv, err := identity.FromKeys(seed[:], noisePriv[:])
		if err != nil {
			t.Fatal(err)
		}
		if got := hex.EncodeToString(srv.SignPublic()); got != m["server_sign_public"] {
			t.Fatalf("label seed gives public key %s, vector has %s", got, m["server_sign_public"])
		}
		nonce, _ := hex.DecodeString(m["nonce"])
		reply, err := relayclient.AuthReply(srv, challenge(b64(nonce)))
		if err != nil {
			t.Fatalf("AuthReply for the vector nonce: %v", err)
		}
		a := decodeAuth(t, reply)
		if a.ServerID != m["server_id"] {
			t.Errorf("server_id = %q, want %q", a.ServerID, m["server_id"])
		}
		if pub, _ := base64.StdEncoding.DecodeString(a.Pubkey); hex.EncodeToString(pub) != m["server_sign_public"] {
			t.Errorf("pubkey = %x, want %s", pub, m["server_sign_public"])
		}
		if sig, _ := base64.StdEncoding.DecodeString(a.Sig); hex.EncodeToString(sig) != m["sig"] {
			t.Errorf("sig = %x, want the vector's %s", sig, m["sig"])
		}
	}
	if !found {
		t.Fatal("relay.json has no relay_auth case")
	}
}

// Signing oracle (RELAY-AUTH): only "relay/1" 0x00 and exactly 32 nonce bytes are ever
// signed; any other nonce is refused before signing and the error never quotes it.
func TestF03_A1_authReplySignsOnlyDomainPrefixed32ByteNonce(t *testing.T) {
	srv := newIdentity(t)
	nonce := make([]byte, 32)
	_, _ = rand.Read(nonce)
	reply, err := relayclient.AuthReply(srv, challenge(b64(nonce)))
	if err != nil {
		t.Fatalf("AuthReply for a 32-byte nonce: %v", err)
	}
	a := decodeAuth(t, reply)
	sig, _ := base64.StdEncoding.DecodeString(a.Sig)
	pub, _ := base64.StdEncoding.DecodeString(a.Pubkey)
	if a.ServerID != srv.ID() || !bytes.Equal(pub, srv.SignPublic()) {
		t.Fatal("reply does not name this server's id and signing key")
	}
	if !ed25519.Verify(pub, append([]byte("relay/1\x00"), nonce...), sig) {
		t.Fatal("sig does not verify over relay/1 0x00 nonce")
	}
	if ed25519.Verify(pub, nonce, sig) {
		t.Fatal("sig verifies over the bare nonce: the domain prefix is missing")
	}

	blob := func(n int) string { b := make([]byte, n); _, _ = rand.Read(b); return b64(b) }
	certLike := b64(append([]byte("device-cert/1\x00"), make([]byte, 32)...))
	for name, ch := range map[string][]byte{
		"empty nonce":                challenge(""),
		"31 bytes":                   challenge(blob(31)),
		"33 bytes":                   challenge(blob(33)),
		"40 bytes (a prefixed blob)": challenge(b64(append([]byte("relay/1\x00"), nonce...))),
		"64 bytes":                   challenge(blob(64)),
		"certificate-like":           challenge(certLike),
		"unpadded Base64":            challenge(strings.TrimRight(b64(nonce), "=")),
		"not Base64":                 challenge("!!!!" + strings.Repeat("A", 40)),
		"no nonce member":            []byte(`{}`),
		"not JSON":                   []byte(`nonce`),
	} {
		reply, err := relayclient.AuthReply(srv, ch)
		if err == nil || reply != nil {
			t.Errorf("%s: AuthReply signed (reply %d bytes, err %v), want a refusal", name, len(reply), err)
			continue
		}
		var m map[string]string
		if json.Unmarshal(ch, &m) == nil && m["nonce"] != "" && strings.Contains(err.Error(), m["nonce"]) {
			t.Errorf("%s: the error quotes the nonce", name)
		}
	}
}

// A relay.auth that is tampered, unsigned, signed for another nonce or for another server
// never gets a control socket: the relay closes 1008 and an app sees "Server offline".
func TestF03_A1_wrongOrMissingSignatureNeverGetsControlSocket(t *testing.T) {
	r, logs := startRig(t)
	srv, other := newIdentity(t), newIdentity(t)

	round := func(forge func(ch []byte, valid authMsg) any) error {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		ws, _, err := websocket.Dial(ctx, r.url+"/v1/server", nil)
		if err != nil {
			t.Fatalf("dial control: %v", err)
		}
		defer ws.CloseNow()
		_, ch, err := ws.Read(ctx)
		if err != nil {
			t.Fatalf("read challenge: %v", err)
		}
		reply, err := relayclient.AuthReply(srv, ch)
		if err != nil {
			t.Fatalf("AuthReply: %v", err)
		}
		msg, _ := json.Marshal(forge(ch, decodeAuth(t, reply)))
		if err := ws.Write(ctx, websocket.MessageText, msg); err != nil {
			t.Fatalf("write auth: %v", err)
		}
		_, _, err = ws.Read(ctx)
		return err
	}
	appOffline := func(name string) {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		sock, _, err := client.RelayDialer{}.Dial(ctx, r.url+"/v1/client/"+srv.ID())
		if err == nil {
			_ = sock.Close()
		}
		if !errors.Is(err, client.ErrServerOffline) {
			t.Errorf("%s: app relay dial err = %v, want ErrServerOffline", name, err)
		}
	}

	for name, forge := range map[string]func([]byte, authMsg) any{
		"tampered sig": func(_ []byte, a authMsg) any {
			s, _ := base64.StdEncoding.DecodeString(a.Sig)
			s[0] ^= 1
			a.Sig = b64(s)
			return a
		},
		"missing sig": func(_ []byte, a authMsg) any {
			return map[string]string{"server_id": a.ServerID, "pubkey": a.Pubkey}
		},
		"sig for another nonce": func(_ []byte, a authMsg) any {
			n := make([]byte, 32)
			_, _ = rand.Read(n)
			replay, err := relayclient.AuthReply(srv, challenge(b64(n)))
			if err != nil {
				t.Fatal(err)
			}
			return decodeAuth(t, replay)
		},
		"another server's key": func(ch []byte, a authMsg) any {
			o, err := relayclient.AuthReply(other, ch)
			if err != nil {
				t.Fatal(err)
			}
			b := decodeAuth(t, o)
			b.ServerID = a.ServerID
			return b
		},
	} {
		err := round(forge)
		if code := websocket.CloseStatus(err); code != websocket.StatusPolicyViolation {
			t.Errorf("%s: relay answered close %d (%v), want 1008", name, code, err)
		}
		appOffline(name)
	}
	if n := logs.get(logControlUp); n != 0 {
		t.Fatalf("%d control sockets came up from forged rounds, want 0", n)
	}
	// The untouched reply does get one, so the forgeries failed for their forgery alone.
	done := make(chan error, 1)
	go func() { done <- round(func(_ []byte, a authMsg) any { return a }) }()
	waitFor(t, "the valid round's control socket", func() bool { return logs.get(logControlUp) == 1 })
	r.ln.killAll()
	<-done
}

// Two daemons for two servers on one relay: each gets only the pipes for its server_id.
func TestF03_A1_twoDaemonsDoNotSeeEachOthersPipes(t *testing.T) {
	r, logs := startRig(t)
	a, b := newIdentity(t), newIdentity(t)
	var recA, recB pipeRec
	runClient(t, relayclient.Config{URL: r.url, Identity: a, Serve: recA.serve, Clock: clock.Real{}, Jitter: seeded(), Logger: discard()})
	runClient(t, relayclient.Config{URL: r.url, Identity: b, Serve: recB.serve, Clock: clock.Real{}, Jitter: seeded(), Logger: discard()})
	waitFor(t, "both control sockets", func() bool { return logs.get(logControlUp) >= 2 })

	appPipe(t, r.url, a.ID())
	waitFor(t, "daemon A serving its pipe", func() bool { return recA.n.Load() == 1 })
	appPipe(t, r.url, b.ID())
	waitFor(t, "daemon B serving its pipe", func() bool { return recB.n.Load() == 1 })
	time.Sleep(100 * time.Millisecond)
	if na, nb := recA.n.Load(), recB.n.Load(); na != 1 || nb != 1 {
		t.Fatalf("pipes served: A %d, B %d; want 1 each (no daemon sees the other's pipe)", na, nb)
	}
}

// A relay restart: the daemon retries with bounded jittered backoff (no attempt without
// time passing, a bounded number per minute of outage) and is back on the new relay
// within the 10 s budget of RELAY-CONFIG once it returns, on the injected clock.
func TestF03_A1_relayRestartReconnectsWithinBudgetNoStorm(t *testing.T) {
	r, logs := startRig(t)
	srv := newIdentity(t)
	fc := clock.NewFake(time.Unix(1_800_000_000, 0))
	var rec pipeRec
	runClient(t, relayclient.Config{URL: r.url, Identity: srv, Serve: rec.serve, Clock: fc, Jitter: seeded(), Logger: discard()})
	if !advanceUntil(fc, wait, func() bool { return logs.get(logControlUp) == 1 }) {
		t.Fatal("no control socket on the first relay")
	}

	var attempts atomic.Int32
	r.setHandler(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/v1/server" {
			attempts.Add(1)
		}
		http.Error(w, "relay down", http.StatusServiceUnavailable)
	}))
	r.ln.killAll()

	time.Sleep(300 * time.Millisecond) // the clock stands still: at most the immediate retry
	if n := attempts.Load(); n > 2 {
		t.Fatalf("%d control attempts with no time passing: reconnect storm", n)
	}
	advanceUntil(fc, time.Minute, func() bool { return false })
	if n := attempts.Load(); n > 30 || n < 2 {
		t.Fatalf("%d control attempts in one minute of outage, want between 2 and 30 (bounded backoff that keeps trying)", n)
	}

	logs2 := r.newRelay()
	if !advanceUntil(fc, 10*time.Second, func() bool { return logs2.get(logControlUp) == 1 }) {
		t.Fatal("the daemon did not reconnect within 10 s of the relay's return")
	}
	appPipe(t, r.url, srv.ID())
	waitFor(t, "the pipe served after the restart", func() bool { return rec.n.Load() == 1 })
}

// A relay that stops answering on the control socket is detected well inside the 45 s
// data keepalive (RELAY-CONFIG: control liveness 10 s) and the daemon reconnects.
func TestF03_A1_silentControlSocketDetectedBefore45s(t *testing.T) {
	f := newFakeRelay(t, true)
	fc := clock.NewFake(time.Unix(1_800_000_000, 0))
	var rec pipeRec
	runClient(t, relayclient.Config{URL: f.url, Identity: newIdentity(t), Serve: rec.serve, Clock: fc, Jitter: seeded(), Logger: discard()})
	f.nextControl(t, fc)
	if !advanceUntil(fc, 44*time.Second, func() bool { return f.count(func() int { return f.controls }) >= 2 }) {
		t.Fatal("a silent control socket was not replaced within 44 s on the injected clock")
	}
}

// An announced conn id the relay does not hold (unknown, or already used) is accepted at
// most once per announcement and never retried in a loop; the relay's 4404 after the round
// ends the pipe at Serve's first read; the control socket carries no data from the daemon;
// nonces and signatures stay out of the daemon's log (testkit scan).
func TestF03_A1_unknownOrUsedConnAcceptFailsNeverLoopsControlCarriesNoData(t *testing.T) {
	f := newFakeRelay(t, false)
	fc := clock.NewFake(time.Unix(1_800_000_000, 0))
	logs := f.sec.NewCapture()
	srv := newIdentity(t)
	var rec pipeRec
	runClient(t, relayclient.Config{URL: f.url, Identity: srv, Serve: rec.reading(t, srv.ID()), Clock: fc, Jitter: seeded(), Logger: logs.Logger()})
	ctl := f.nextControl(t, fc)

	const connID = "c_01J0000000000000000000000A"
	announce := func() {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		if err := ctl.Write(ctx, websocket.MessageText, []byte(`{"event":"client","conn":"`+connID+`"}`)); err != nil {
			t.Fatalf("announce: %v", err)
		}
	}
	accepts := func() int { return f.count(func() int { return f.accepts[connID] }) }

	announce()
	if !advanceUntil(fc, wait, func() bool { return accepts() >= 1 }) {
		t.Fatal("the daemon never opened the accept socket for an announced conn")
	}
	advanceUntil(fc, 30*time.Second, func() bool { return false })
	if n := accepts(); n != 1 {
		t.Fatalf("%d accepts for a conn the relay refused once, want 1 (no retry loop)", n)
	}
	announce() // the same id again: already used
	advanceUntil(fc, 30*time.Second, func() bool { return false })
	if n := accepts(); n > 2 {
		t.Fatalf("%d accepts after two announcements of one conn, want at most 2", n)
	}
	// PROTOCOL 10.1: a successful accept round has no message of its own, so the daemon cannot
	// tell a refused accept (4404 after the round) from a joined pipe until the first pipe
	// message or the close arrives; Serve therefore runs once per accept socket and ends with
	// the close. What must hold is: never more than one Serve per accept, and no retry.
	if n, a := int(rec.n.Load()), accepts(); n > a {
		t.Errorf("Serve ran %d times for %d accept sockets, want at most one per accept", n, a)
	}
	waitFor(t, "every refused pipe to end after the relay's 4404", func() bool { return rec.live.Load() == 0 })
	if n := f.count(func() int { return f.ctlData }); n != 0 {
		t.Errorf("the daemon sent %d data messages on the control socket, want 0", n)
	}
	// The control round and at least one accept round each registered a nonce and a signature.
	if n := f.count(func() int { return f.registered }); n < 4 {
		t.Fatalf("%d relay nonces and signatures registered, want at least 4", n)
	}
	logs.AssertNoSecrets(t)
}

// Stopping the daemon ends the control socket, every pipe (Serve has returned for each
// by the time Run returns) and every goroutine.
func TestF03_A1_stopEndsControlSocketPipesAndGoroutines(t *testing.T) {
	r, logs := startRig(t)
	srv := newIdentity(t)
	time.Sleep(50 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	var rec pipeRec
	stop := runClient(t, relayclient.Config{URL: r.url, Identity: srv, Serve: rec.serve, Clock: clock.Real{}, Jitter: seeded(), Logger: discard()})
	waitFor(t, "the control socket", func() bool { return logs.get(logControlUp) == 1 })
	apps := []*websocket.Conn{appPipe(t, r.url, srv.ID()), appPipe(t, r.url, srv.ID())}
	waitFor(t, "two pipes served", func() bool { return rec.live.Load() == 2 })

	_ = stop()
	if n := rec.live.Load(); n != 0 {
		t.Fatalf("%d pipes still served after Run returned, want 0", n)
	}
	waitFor(t, "the relay seeing the control socket go", func() bool { return logs.get(logControlDown) == 1 })
	for i, ws := range apps {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		if _, _, err := ws.Read(ctx); err == nil {
			t.Errorf("app pipe %d still open after the daemon stopped", i)
		}
		cancel()
		_ = ws.CloseNow()
	}
	http.DefaultTransport.(*http.Transport).CloseIdleConnections()
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > baseline {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<20)
			t.Fatalf("%d goroutines after stop, %d before start:\n%s", runtime.NumGoroutine(), baseline, buf[:runtime.Stack(buf, true)])
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ws:// only to loopback addresses; anything else that is not wss:// is refused before
// any network use; Identity and Serve are required.
func TestF03_A1_newAllowsWsOnlyForLoopback(t *testing.T) {
	srv := newIdentity(t)
	var rec pipeRec
	cfg := func(url string) relayclient.Config {
		return relayclient.Config{URL: url, Identity: srv, Serve: rec.serve, Logger: discard()}
	}
	for _, ok := range []string{"wss://relay.example.invalid", "ws://127.0.0.1:9", "ws://[::1]:9"} {
		if _, err := relayclient.New(cfg(ok)); err != nil {
			t.Errorf("New(%q): %v, want accepted", ok, err)
		}
	}
	for _, bad := range []string{"ws://relay.example.invalid", "ws://192.0.2.1:9", "http://127.0.0.1:9", "https://relay.example.invalid", "", "relay.example.invalid"} {
		if _, err := relayclient.New(cfg(bad)); err == nil {
			t.Errorf("New(%q) accepted, want refused", bad)
		}
	}
	noID := cfg("ws://127.0.0.1:9")
	noID.Identity = nil
	if _, err := relayclient.New(noID); err == nil {
		t.Error("New without Identity accepted")
	}
	noServe := cfg("ws://127.0.0.1:9")
	noServe.Serve = nil
	if _, err := relayclient.New(noServe); err == nil {
		t.Error("New without Serve accepted")
	}
}

// F-29: the client keeps the newest relay.usage of its relay, without an allowance when the
// message has none, and ignores one it cannot read.
func TestF29_clientKeepsTheNewestUsageMessage(t *testing.T) {
	f := newFakeRelay(t, false)
	fc := clock.NewFake(time.Unix(1_800_000_000, 0))
	var rec pipeRec
	c, err := relayclient.New(relayclient.Config{URL: f.url, Identity: newIdentity(t), Serve: rec.serve, Clock: fc, Jitter: seeded(), Logger: discard()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	if _, ok := c.Usage(); ok {
		t.Fatal("a usage before any message")
	}
	ctl := f.nextControl(t, fc)
	send := func(msg string) {
		wctx, stop := context.WithTimeout(context.Background(), wait)
		defer stop()
		if err := ctl.Write(wctx, websocket.MessageText, []byte(msg)); err != nil {
			t.Fatalf("send: %v", err)
		}
	}
	used := func(want int64) func() bool {
		return func() bool { u, ok := c.Usage(); return ok && u.Used == want }
	}

	send(`{"event":"usage","used":10,"allowance":500}`)
	waitFor(t, "the first message", used(10))
	if u, _ := c.Usage(); u.Allowance == nil || *u.Allowance != 500 {
		t.Errorf("allowance = %v, want 500", u.Allowance)
	}
	for _, bad := range []string{
		`{"event":"usage"}`, `{"event":"usage","used":-1}`, `{"event":"usage","used":"9"}`,
		`{"event":"usage","used":9,"allowance":-1}`, `{"event":"other","used":9}`, `not json`,
	} {
		send(bad)
	}
	send(`{"event":"usage","used":20,"later":true}`) // unknown members are additive
	waitFor(t, "the second message", used(20))
	if u, _ := c.Usage(); u.Allowance != nil {
		t.Errorf("allowance = %d, want none", *u.Allowance)
	}
}

// The real relay tells the usage once when the control socket is up.
func TestF29_clientHasTheUsageOfARealRelayOnceUp(t *testing.T) {
	r, _ := startRig(t)
	var rec pipeRec
	c, err := relayclient.New(relayclient.Config{URL: r.url, Identity: newIdentity(t), Serve: rec.serve, Jitter: seeded(), Logger: discard()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	waitFor(t, "the first usage", func() bool { _, ok := c.Usage(); return ok })
	if u, _ := c.Usage(); u.Used != 0 || u.Allowance != nil {
		t.Errorf("usage = %+v, want 0 without an allowance", u)
	}
}

// wss:// uses the standard certificate checks: a relay with an untrusted certificate never
// receives the control request.
func TestF03_A1_wssUntrustedCertificateNeverReachesRelay(t *testing.T) {
	var reached atomic.Int32
	hs := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		http.Error(w, "no", http.StatusServiceUnavailable)
	}))
	t.Cleanup(hs.Close)
	hs.Config.ErrorLog = nil
	var rec pipeRec
	runClient(t, relayclient.Config{URL: "wss" + strings.TrimPrefix(hs.URL, "https"), Identity: newIdentity(t),
		Serve: rec.serve, Clock: clock.Real{}, Jitter: seeded(), Logger: discard()})
	time.Sleep(500 * time.Millisecond)
	if n := reached.Load(); n != 0 {
		t.Fatalf("%d requests reached a relay whose certificate is not trusted", n)
	}
}
