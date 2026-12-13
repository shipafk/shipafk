package relayclient_test

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/noise"
	"github.com/shipafk/shipafk/internal/transport/relay"
	"github.com/shipafk/shipafk/internal/transport/relayclient"
)

const wait = 10 * time.Second

// The relay's own log messages (internal/transport/relay, S42) the tests count to see a
// control socket come up or go down without opening app pipes (which are rate limited).
const (
	logControlUp   = "relay: control socket up"
	logControlDown = "relay: control socket down"
)

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

func seeded() *mrand.Rand { return mrand.New(mrand.NewPCG(1, 2)) }

func newIdentity(t *testing.T) *identity.Server {
	t.Helper()
	s, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// logCount counts log records by message.
type logCount struct {
	mu sync.Mutex
	n  map[string]int
}

func newLogCount() *logCount { return &logCount{n: map[string]int{}} }

func (l *logCount) Enabled(context.Context, slog.Level) bool { return true }
func (l *logCount) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *logCount) WithGroup(string) slog.Handler            { return l }
func (l *logCount) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.n[r.Message]++
	return nil
}

func (l *logCount) get(msg string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.n[msg]
}

// trackLn remembers every accepted connection so a test can cut them all, hijacked
// WebSockets included, as a relay process dying would.
type trackLn struct {
	net.Listener
	mu    sync.Mutex
	conns []net.Conn
}

func (l *trackLn) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.mu.Lock()
		l.conns = append(l.conns, c)
		l.mu.Unlock()
	}
	return c, err
}

func (l *trackLn) killAll() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, c := range l.conns {
		_ = c.Close()
	}
	l.conns = nil
}

type box struct{ h http.Handler }

// rig is a loopback relay whose handler a test can swap: the real relay, an outage, or a
// fresh relay instance (a restart).
type rig struct {
	t   *testing.T
	hs  *httptest.Server
	ln  *trackLn
	cur atomic.Value // box
	url string       // ws://127.0.0.1:port
}

func startRig(t *testing.T) (*rig, *logCount) {
	t.Helper()
	r := &rig{t: t}
	r.hs = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.cur.Load().(box).h.ServeHTTP(w, req)
	}))
	r.ln = &trackLn{Listener: r.hs.Listener}
	r.hs.Listener = r.ln
	logs := r.newRelay()
	r.hs.Start()
	t.Cleanup(func() { r.ln.killAll(); r.hs.Close() })
	r.url = "ws" + strings.TrimPrefix(r.hs.URL, "http")
	return r, logs
}

// newRelay installs a fresh relay instance (no state carried over) and returns its log.
func (r *rig) newRelay() *logCount {
	logs := newLogCount()
	r.cur.Store(box{relay.New(relay.Config{Logger: slog.New(logs)})})
	return logs
}

func (r *rig) setHandler(h http.Handler) { r.cur.Store(box{h}) }

// pipeRec is a Serve function that records the pipes it got and holds each until its
// context ends.
type pipeRec struct {
	n    atomic.Int32
	live atomic.Int32
}

func (p *pipeRec) serve(ctx context.Context, sock *conn.Socket) error {
	p.n.Add(1)
	p.live.Add(1)
	defer p.live.Add(-1)
	<-ctx.Done()
	_ = sock.Close()
	return ctx.Err()
}

// reading returns a Serve that reads the pipe the way the daemon's does (the Noise
// responder's first read), recording it in p, so a pipe the relay closes after the round
// ends at that read instead of at the end of Run.
func (p *pipeRec) reading(t *testing.T, serverID string) func(context.Context, *conn.Socket) error {
	t.Helper()
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	nr, err := noise.NewResponder(noise.ResponderConfig{
		Static: noise.Keypair{Private: k.Bytes(), Public: k.PublicKey().Bytes()}, ServerID: serverID,
		Devices: noDevices{}, Tokens: noTokens{}, Clock: clock.Real{},
	})
	if err != nil {
		t.Fatalf("noise.NewResponder: %v", err)
	}
	r, err := conn.NewResponder(conn.ResponderConfig{Noise: nr, Clock: clock.Real{}, Logger: discard()})
	if err != nil {
		t.Fatalf("conn.NewResponder: %v", err)
	}
	return func(ctx context.Context, sock *conn.Socket) error {
		p.n.Add(1)
		p.live.Add(1)
		defer p.live.Add(-1)
		_, err := r.Handshake(ctx, sock, conn.LinkRelay)
		return err
	}
}

type noDevices struct{}

func (noDevices) LookupNoiseKey(context.Context, []byte) (noise.Device, bool, error) {
	return noise.Device{}, false, nil
}

type noTokens struct{}

func (noTokens) Redeem(context.Context, string) (noise.RejectCode, error) {
	return noise.CodePairTokenInvalid, nil
}

// runClient starts relayclient.Run; the returned stop ends it and waits for Run to return.
func runClient(t *testing.T, cfg relayclient.Config) (stop func() error) {
	t.Helper()
	c, err := relayclient.New(cfg)
	if err != nil {
		t.Fatalf("relayclient.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	var once sync.Once
	var runErr error
	stop = func() error {
		once.Do(func() {
			cancel()
			select {
			case runErr = <-done:
			case <-time.After(wait):
				t.Errorf("Run did not return within %v after its context ended", wait)
			}
		})
		return runErr
	}
	t.Cleanup(func() { _ = stop() })
	return stop
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// advanceUntil moves fc forward in 100 ms steps, giving the code under test a moment of
// real time after each, until cond holds or budget of fake time has passed.
func advanceUntil(fc *clock.Fake, budget time.Duration, cond func() bool) bool {
	time.Sleep(20 * time.Millisecond)
	if cond() {
		return true
	}
	for passed := time.Duration(0); passed < budget; passed += 100 * time.Millisecond {
		fc.Advance(100 * time.Millisecond)
		time.Sleep(3 * time.Millisecond)
		if cond() {
			return true
		}
	}
	time.Sleep(20 * time.Millisecond)
	return cond()
}

func readText(ctx context.Context, ws *websocket.Conn) (map[string]any, error) {
	_, msg, err := ws.Read(ctx)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(msg, &m); err != nil {
		return nil, err
	}
	return m, nil
}

// appPipe opens GET /v1/client/{sid} as an app and expects waiting, then connected.
func appPipe(t *testing.T, base, sid string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, base+"/v1/client/"+sid, nil)
	if err != nil {
		t.Fatalf("app dial: %v", err)
	}
	t.Cleanup(func() { _ = ws.CloseNow() })
	for _, want := range []string{"waiting", "connected"} {
		m, err := readText(ctx, ws)
		if err != nil {
			t.Fatalf("app pipe: want status %s, got close %d (%v)", want, websocket.CloseStatus(err), err)
		}
		if m["status"] != want {
			t.Fatalf("app pipe: status %v, want %s", m["status"], want)
		}
	}
	return ws
}

// fakeRelay is a scripted relay for what the real one never does: announcing a conn id
// it does not hold, or going silent on the control socket. It runs the PROTOCOL.md 10.1
// round itself and records what the daemon sent.
type fakeRelay struct {
	t      *testing.T
	url    string
	silent bool

	sec *testkit.Secrets // every nonce sent and signature received, for the log scan

	mu         sync.Mutex
	controls   int            // /v1/server requests
	accepts    map[string]int // /v1/server/accept/{conn} requests by conn
	ctlData    int            // data messages received on an authenticated control socket
	registered int            // nonces and signatures registered in sec
	ctl        chan *websocket.Conn
}

func newFakeRelay(t *testing.T, silent bool) *fakeRelay {
	t.Helper()
	f := &fakeRelay{t: t, silent: silent, sec: testkit.NewSecrets(), accepts: map[string]int{}, ctl: make(chan *websocket.Conn, 16)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/server", f.serveControl)
	mux.HandleFunc("GET /v1/server/accept/{conn}", f.serveAccept)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	f.url = "ws" + strings.TrimPrefix(hs.URL, "http")
	return f
}

func (f *fakeRelay) count(fn func() int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fn()
}

func (f *fakeRelay) auth(ctx context.Context, ws *websocket.Conn) bool {
	nonce := make([]byte, 32)
	_, _ = rand.Read(nonce)
	f.sec.Add(f.t, "relay nonce", string(nonce))
	f.mu.Lock()
	f.registered++
	f.mu.Unlock()
	msg, _ := json.Marshal(map[string]string{"nonce": b64(nonce)})
	if ws.Write(ctx, websocket.MessageText, msg) != nil {
		return false
	}
	_, reply, err := ws.Read(ctx)
	if err != nil {
		return false
	}
	var a struct {
		ServerID string `json:"server_id"`
		Pubkey   string `json:"pubkey"`
		Sig      string `json:"sig"`
	}
	if json.Unmarshal(reply, &a) != nil {
		return false
	}
	pub, _ := base64.StdEncoding.DecodeString(a.Pubkey)
	sig, _ := base64.StdEncoding.DecodeString(a.Sig)
	if len(sig) == ed25519.SignatureSize {
		f.sec.Add(f.t, "relay signature", string(sig))
		f.mu.Lock()
		f.registered++
		f.mu.Unlock()
	}
	return len(pub) == ed25519.PublicKeySize && identity.ServerID(pub) == a.ServerID &&
		ed25519.Verify(pub, append([]byte("relay/1\x00"), nonce...), sig)
}

func (f *fakeRelay) serveControl(w http.ResponseWriter, r *http.Request) {
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	f.mu.Lock()
	f.controls++
	f.mu.Unlock()
	ctx := f.t.Context()
	if !f.auth(ctx, ws) {
		_ = ws.Close(websocket.StatusPolicyViolation, "authentication failed")
		return
	}
	f.ctl <- ws
	if f.silent { // no ping, no read, so no pong either
		<-ctx.Done()
		return
	}
	for {
		if _, _, err := ws.Read(ctx); err != nil {
			return
		}
		f.mu.Lock()
		f.ctlData++
		f.mu.Unlock()
	}
}

func (f *fakeRelay) serveAccept(w http.ResponseWriter, r *http.Request) {
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	f.mu.Lock()
	f.accepts[r.PathValue("conn")]++
	f.mu.Unlock()
	if f.auth(f.t.Context(), ws) {
		_ = ws.Close(websocket.StatusCode(4404), "no such client") // what the real relay answers for an unknown conn
	}
}

// nextControl returns the next authenticated control socket, advancing fc if the daemon
// waits on it first.
func (f *fakeRelay) nextControl(t *testing.T, fc *clock.Fake) *websocket.Conn {
	t.Helper()
	var ws *websocket.Conn
	ok := advanceUntil(fc, wait, func() bool {
		select {
		case ws = <-f.ctl:
			return true
		default:
			return false
		}
	})
	if !ok {
		t.Fatal("the daemon never authenticated a control socket")
	}
	return ws
}
