package conn_test

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/jsonschema"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/frame"
	"github.com/shipafk/shipafk/internal/transport/mux"
	"github.com/shipafk/shipafk/internal/transport/noise"
	"github.com/shipafk/shipafk/protocol"
)

const (
	memberID  = "01J9ZX3K8Q4V7M2N5B6C1D0E8G"
	termRef   = "01J9ZX3K8Q4V7M2N5B6C1D0E8H"
	otherRef  = "01J9ZX3K8Q4V7M2N5B6C1D0E8J"
	pairToken = "01J9ZX3K8Q4V7M2N5B6C1D0E8K.abcdefghijklmnopqrstuvwxyz"
)

// The grant table is what the mux consults on a peer OPEN.
var _ mux.Grants = (*conn.Grants)(nil)

type acceptTokens struct{}

func (acceptTokens) Redeem(_ context.Context, token string) (noise.RejectCode, error) {
	if token == pairToken {
		return "", nil
	}
	return noise.CodePairTokenInvalid, nil
}

type fakeCaller struct{ device string }

func (c *fakeCaller) Pairing() bool                { return false }
func (c *fakeCaller) Role() rpc.Role               { return rpc.RoleOwner }
func (c *fakeCaller) Revoked() bool                { return false }
func (c *fakeCaller) MemberID() string             { return memberID }
func (c *fakeCaller) DeviceID() string             { return c.device }
func (c *fakeCaller) HasProjectAccess(string) bool { return false }

// fakeCallers counts lookups: a rejected or pairing connection must make none.
type fakeCallers struct{ n atomic.Int32 }

func (c *fakeCallers) Caller(_ context.Context, deviceID string) (rpc.Caller, error) {
	c.n.Add(1)
	return &fakeCaller{device: deviceID}, nil
}

type fakeInfo struct {
	serverID string
	n        atomic.Int32
	seen     chan string // device id of each caller
}

func (i *fakeInfo) HelloInfo(_ context.Context, c rpc.Caller) (conn.HelloInfo, error) {
	i.n.Add(1)
	select {
	case i.seen <- c.DeviceID():
	default:
	}
	return conn.HelloInfo{
		Server:       conn.HelloServer{ID: i.serverID, Name: "Test server", Version: "0.1.0", OS: "linux"},
		Member:       conn.HelloMember{ID: memberID, Role: rpc.RoleOwner, DisplayName: "Ada"},
		Capabilities: []string{"terminal"},
	}, nil
}

type serveOpts struct {
	revoked bool        // the paired device row is revoked
	status  rpc.Handler // server.status behaviour; nil answers {}
}

type serveFixture struct {
	t        *testing.T
	ctx      context.Context
	clk      *clock.Fake
	sec      *testkit.Secrets
	log      *testkit.Capture
	serverID string
	server   noise.Keypair
	device   noise.Keypair
	resp     *conn.Responder
	router   *rpc.Router
	callers  *fakeCallers
	info     *fakeInfo
	calls    atomic.Int32 // server.status and pair.complete handler calls
	pairing  chan bool    // Principal.Pairing() seen by pair.complete
	url      string

	mu      sync.Mutex
	results map[string]chan error
	cancels map[string]context.CancelFunc
}

// newServeFixture starts a loopback HTTP server whose handler upgrades the request and
// hands the socket to conn.Serve with one shared Responder, a real router with counting
// handlers and hello registered through conn.RegisterHello.
func newServeFixture(t *testing.T, o serveOpts) *serveFixture {
	t.Helper()
	f := &serveFixture{
		t:        t,
		clk:      clock.NewFake(time.Unix(1765000000, 0)),
		sec:      testkit.NewSecrets(),
		serverID: serverID(t),
		server:   keypair(t),
		device:   keypair(t),
		callers:  &fakeCallers{},
		pairing:  make(chan bool, 4),
		results:  map[string]chan error{},
		cancels:  map[string]context.CancelFunc{},
	}
	f.info = &fakeInfo{serverID: f.serverID, seen: make(chan string, 4)}
	f.log = f.sec.NewCapture()
	f.sec.Add(t, "server noise private key", string(f.server.Private))
	f.sec.Add(t, "device noise private key", string(f.device.Private))
	f.sec.Add(t, "pair token", pairToken)
	nr, err := noise.NewResponder(noise.ResponderConfig{
		Static:   f.server,
		ServerID: f.serverID,
		Devices:  devices{string(f.device.Public): {ID: devID, Revoked: o.revoked}},
		Tokens:   acceptTokens{},
		Clock:    f.clk,
	})
	if err != nil {
		t.Fatalf("noise.NewResponder: %v", err)
	}
	f.resp, err = conn.NewResponder(conn.ResponderConfig{Noise: nr, Clock: f.clk, Logger: f.log.Logger()})
	if err != nil {
		t.Fatalf("conn.NewResponder: %v", err)
	}
	f.router = rpc.NewRouter(f.log.Logger())
	conn.RegisterHello(f.router, f.info, f.clk)
	f.router.Register("server.status", func(ctx context.Context, req *rpc.Request) (any, error) {
		f.calls.Add(1)
		if o.status != nil {
			return o.status(ctx, req)
		}
		return map[string]any{}, nil
	})
	f.router.Register("pair.complete", func(_ context.Context, req *rpc.Request) (any, error) {
		f.calls.Add(1)
		f.pairing <- req.Principal.Pairing()
		return map[string]any{}, nil
	})
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	f.ctx = ctx
	t.Cleanup(cancel)
	f.url = "ws" + strings.TrimPrefix(srv.URL, "http") + "/?id="
	return f
}

func (f *serveFixture) result(id string) chan error {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch, ok := f.results[id]
	if !ok {
		ch = make(chan error, 1)
		f.results[id] = ch
	}
	return ch
}

func (f *serveFixture) cancel(id string) {
	f.mu.Lock()
	c := f.cancels[id]
	f.mu.Unlock()
	if c == nil {
		f.t.Fatalf("no served connection %q", id)
	}
	c()
}

func (f *serveFixture) serve(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	res := f.result(id)
	sock, err := conn.Accept(w, r)
	if err != nil {
		res <- err
		return
	}
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	f.mu.Lock()
	f.cancels[id] = cancel
	f.mu.Unlock()
	res <- conn.Serve(ctx, sock, conn.LinkDirect, conn.ServeConfig{
		Responder: f.resp, Router: f.router, Callers: f.callers, Logger: f.log.Logger(),
	})
}

func (f *serveFixture) dial(id string) *websocket.Conn {
	f.t.Helper()
	c, _, err := websocket.Dial(f.ctx, f.url+id, nil)
	if err != nil {
		f.t.Fatalf("dial %s: %v", id, err)
	}
	c.SetReadLimit(1 << 20)
	f.t.Cleanup(func() { _ = c.CloseNow() })
	return c
}

func (f *serveFixture) deviceConfig(static noise.Keypair) noise.InitiatorConfig {
	return noise.InitiatorConfig{Static: static, ServerStatic: f.server.Public, ServerID: f.serverID, DeviceID: devID, App: app}
}

// message2 sends message 1 of cfg on c and returns the initiator and message 2.
func (f *serveFixture) message2(c *websocket.Conn, cfg noise.InitiatorConfig) (*noise.Initiator, []byte) {
	f.t.Helper()
	ini, err := noise.NewInitiator(cfg)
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
		f.t.Fatalf("message 2: type %v, err %v (want a binary handshake message 2)", typ, err)
	}
	return ini, m2
}

// appConn is the app side of an accepted connection, driven frame by frame.
type appConn struct {
	t  *testing.T
	c  *websocket.Conn
	s  *noise.Session
	id int64
}

func (f *serveFixture) connect(id string, cfg noise.InitiatorConfig) *appConn {
	f.t.Helper()
	c := f.dial(id)
	ini, m2 := f.message2(c, cfg)
	s, err := ini.ReadMessage2(m2)
	if err != nil {
		f.t.Fatalf("ReadMessage2: %v", err)
	}
	return &appConn{t: f.t, c: c, s: s}
}

func (f *serveFixture) deviceConn(id string) *appConn {
	f.t.Helper()
	return f.connect(id, f.deviceConfig(f.device))
}

// sendRaw seals one frame plaintext as it is, valid or not.
func (a *appConn) sendRaw(pt []byte) {
	a.t.Helper()
	msg, err := a.s.Seal(pt)
	if err != nil {
		a.t.Fatalf("Seal: %v", err)
	}
	write(a.t, a.c, websocket.MessageBinary, msg)
}

func (a *appConn) send(fr frame.Frame) {
	a.t.Helper()
	pt, err := frame.Encode(fr)
	if err != nil {
		a.t.Fatalf("frame.Encode: %v", err)
	}
	a.sendRaw(pt)
}

func (a *appConn) next() frame.Frame {
	a.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	typ, msg, err := a.c.Read(ctx)
	if err != nil || typ != websocket.MessageBinary {
		a.t.Fatalf("read frame: type %v, err %v", typ, err)
	}
	pt, err := a.s.Open(msg)
	if err != nil {
		a.t.Fatalf("Open: %v", err)
	}
	fr, err := frame.Decode(pt)
	if err != nil {
		a.t.Fatalf("frame.Decode: %v", err)
	}
	return fr
}

type answer struct {
	ID     *int64          `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code int `json:"code"`
		Data struct {
			Code string `json:"code"`
		} `json:"data"`
	} `json:"error"`
	size int // payload bytes of the DATA frame
}

func (r answer) errCode() string {
	if r.Error == nil {
		return ""
	}
	return r.Error.Data.Code
}

// call sends one request on channel 0 and returns its answer, skipping other frames.
func (a *appConn) call(method, params string) answer {
	a.t.Helper()
	a.id++
	a.send(frame.Frame{Type: frame.TypeData, Channel: 0, Payload: fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`, a.id, method, params)})
	for {
		fr := a.next()
		if fr.Type != frame.TypeData || fr.Channel != 0 {
			continue
		}
		var r answer
		if err := json.Unmarshal(fr.Payload, &r); err != nil {
			a.t.Fatalf("%s: answer is not JSON: %v", method, err)
		}
		if r.ID == nil || *r.ID != a.id {
			a.t.Fatalf("%s: answer id %v, want %d", method, r.ID, a.id)
		}
		r.size = len(fr.Payload)
		return r
	}
}

func (a *appConn) mustCall(method, params string) answer {
	a.t.Helper()
	r := a.call(method, params)
	if r.Error != nil {
		a.t.Fatalf("%s answered error %d %q, want a result", method, r.Error.Code, r.errCode())
	}
	return r
}

func (a *appConn) open(ch uint32, kind, ref string) {
	a.t.Helper()
	a.send(frame.Frame{Type: frame.TypeOpen, Channel: ch, Payload: fmt.Appendf(nil, `{"kind":%q,"ref":%q}`, kind, ref)})
}

// expectReset reads frames until a RESET on ch; frames on other channels are skipped.
func (a *appConn) expectReset(ch uint32, what string) {
	a.t.Helper()
	for {
		fr := a.next()
		if fr.Channel != ch {
			continue
		}
		if fr.Type != frame.TypeReset {
			a.t.Fatalf("%s: got frame type %#x on channel %d, want RESET", what, fr.Type, ch)
		}
		return
	}
}

func spki(t *testing.T) string {
	t.Helper()
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(k.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(der)
}

// expectRejectedNoRPC runs F-02 AC4 for a device key the lookup refuses with want.
func expectRejectedNoRPC(t *testing.T, f *serveFixture, static noise.Keypair, want noise.RejectCode) {
	t.Helper()
	c := f.dial("rejected")
	ini, m2 := f.message2(c, f.deviceConfig(static))
	var rej *noise.Reject
	if _, err := ini.ReadMessage2(m2); !errors.As(err, &rej) || rej.Code != want {
		t.Fatalf("message 2: %v, want handshake.reject ok:false %s", err, want)
	}
	expectClosed(t, c, "after handshake.reject")
	if err := recv(t, f.result("rejected"), "Serve"); !errors.As(err, &rej) || rej.Code != want {
		t.Fatalf("Serve: %v, want *noise.Reject %s", err, want)
	}
	if n := f.calls.Load() + f.info.n.Load(); n != 0 {
		t.Errorf("%d handler calls after a rejected handshake, want 0", n)
	}
	if n := f.callers.n.Load(); n != 0 {
		t.Errorf("%d caller lookups after a rejected handshake, want 0", n)
	}
	f.log.AssertNoSecrets(t)
}

func TestF02_A4_unpairedDeviceRejectedNoRPC(t *testing.T) {
	f := newServeFixture(t, serveOpts{})
	stranger := keypair(t)
	f.sec.Add(t, "stranger noise private key", string(stranger.Private))
	expectRejectedNoRPC(t, f, stranger, noise.CodeDeviceUnknown)
}

func TestF02_A4_revokedDeviceRejectedNoRPC(t *testing.T) {
	f := newServeFixture(t, serveOpts{revoked: true})
	expectRejectedNoRPC(t, f, f.device, noise.CodeDeviceRevoked)
}

// The positive control of AC4: the same fixture serves an accepted device connection.
// A server clock 6 minutes away from any app clock still answers (PROTOCOL 6.4: skew is
// reported through server_time and never blocks).
func TestF02_B_helloReturnsServerTimeAndInfo(t *testing.T) {
	f := newServeFixture(t, serveOpts{})
	f.clk.Advance(6 * time.Minute)
	a := f.deviceConn("d")
	r := a.mustCall("hello", `{}`)
	sub, err := fs.Sub(protocol.Schemas, "schema")
	if err != nil {
		t.Fatal(err)
	}
	set, err := jsonschema.Load(sub)
	if err != nil {
		t.Fatal(err)
	}
	if err := set.Validate("hello.result", r.Result); err != nil {
		t.Errorf("hello result does not match the hello.result schema: %v", err)
	}
	var res struct {
		Server struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Version string `json:"version"`
			OS      string `json:"os"`
			Hosted  bool   `json:"hosted"`
		} `json:"server"`
		Member struct {
			ID          string `json:"id"`
			Role        string `json:"role"`
			DisplayName string `json:"display_name"`
		} `json:"member"`
		Capabilities []string `json:"capabilities"`
		ServerTime   int64    `json:"server_time"`
	}
	if err := json.Unmarshal(r.Result, &res); err != nil {
		t.Fatalf("hello result: %v", err)
	}
	if want := f.clk.Now().UnixMilli(); res.ServerTime != want {
		t.Errorf("server_time %d, want %d (Unix ms of the injected clock)", res.ServerTime, want)
	}
	if res.Server.ID != f.serverID || res.Server.Name != "Test server" || res.Server.Version != "0.1.0" || res.Server.OS != "linux" || res.Server.Hosted {
		t.Errorf("server %+v, want the ServerInfo values", res.Server)
	}
	if res.Member.ID != memberID || res.Member.Role != "owner" || res.Member.DisplayName != "Ada" {
		t.Errorf("member %+v, want the ServerInfo values", res.Member)
	}
	if !slices.Equal(res.Capabilities, []string{"terminal"}) {
		t.Errorf("capabilities %v, want [terminal]", res.Capabilities)
	}
	if got := recv(t, f.info.seen, "ServerInfo caller"); got != devID {
		t.Errorf("ServerInfo saw caller device %q, want %q", got, devID)
	}
	if f.callers.n.Load() == 0 {
		t.Error("the device connection never looked up its caller")
	}
	f.log.AssertNoSecrets(t)
}

func TestF02_B_pairingConnectionReachesOnlyPairComplete(t *testing.T) {
	f := newServeFixture(t, serveOpts{})
	newKey := keypair(t)
	f.sec.Add(t, "new device noise private key", string(newKey.Private))
	a := f.connect("p", noise.InitiatorConfig{Static: newKey, ServerStatic: f.server.Public, ServerID: f.serverID, PairToken: pairToken, App: app})
	for _, m := range []string{"hello", "server.status"} {
		if got := a.call(m, `{}`).errCode(); got != "unauthenticated" {
			t.Errorf("%s on a pairing connection: data.code %q, want unauthenticated", m, got)
		}
	}
	if n := f.calls.Load() + f.info.n.Load(); n != 0 {
		t.Fatalf("%d handler calls for non-pairing methods on a pairing connection, want 0", n)
	}
	a.mustCall("pair.complete", fmt.Sprintf(`{"device_name":"Phone","platform":"ios","sign_pubkey":%q,"proof_pubkey":%q,"display_name":"Ada"}`, spki(t), spki(t)))
	if !recv(t, f.pairing, "pair.complete handler") {
		t.Error("pair.complete handler saw a principal that is not pairing")
	}
	if n := f.calls.Load(); n != 1 {
		t.Errorf("%d handler calls, want only pair.complete", n)
	}
	if n := f.callers.n.Load(); n != 0 {
		t.Errorf("%d caller lookups on a pairing connection, want 0", n)
	}
	f.log.AssertNoSecrets(t)
}

// PROTOCOL 3.7: pair.complete reads the handshake's remote static key and, once it has
// stored the device, the same connection continues as that device's connection.
func TestF02_B_pairCompletePromotesConnectionToDevice(t *testing.T) {
	const newDevID = "01J9ZX3K8Q4V7M2N5B6C1D0E8M"
	if _, ok := conn.PairingKey(context.Background()); ok {
		t.Error("PairingKey outside a served connection's handler context succeeded")
	}
	if conn.Promote(context.Background(), newDevID) == nil {
		t.Error("Promote outside a served connection's handler context succeeded")
	}
	type seen struct {
		key           []byte
		keyOK         bool
		empty, promo  error
		again         error
		pairingBefore bool
	}
	got := make(chan seen, 1)
	deviceSide := make(chan seen, 1)
	f := newServeFixture(t, serveOpts{status: func(ctx context.Context, _ *rpc.Request) (any, error) {
		_, ok := conn.PairingKey(ctx)
		deviceSide <- seen{keyOK: ok, promo: conn.Promote(ctx, newDevID)}
		return map[string]any{}, nil
	}})
	f.router.Register("pair.complete", func(ctx context.Context, req *rpc.Request) (any, error) {
		f.calls.Add(1)
		var s seen
		s.pairingBefore = req.Principal.Pairing()
		s.key, s.keyOK = conn.PairingKey(ctx)
		s.empty = conn.Promote(ctx, "")
		s.promo = conn.Promote(ctx, newDevID)
		s.again = conn.Promote(ctx, newDevID)
		got <- s
		return map[string]any{}, nil
	})
	newKey := keypair(t)
	f.sec.Add(t, "new device noise private key", string(newKey.Private))
	a := f.connect("p", noise.InitiatorConfig{Static: newKey, ServerStatic: f.server.Public, ServerID: f.serverID, PairToken: pairToken, App: app})
	if code := a.call("hello", `{}`).errCode(); code != "unauthenticated" {
		t.Fatalf("hello before pair.complete: data.code %q, want unauthenticated", code)
	}
	a.mustCall("pair.complete", fmt.Sprintf(`{"device_name":"Phone","platform":"ios","sign_pubkey":%q,"proof_pubkey":%q,"display_name":"Ada"}`, spki(t), spki(t)))
	s := recv(t, got, "pair.complete handler")
	if !s.pairingBefore {
		t.Error("pair.complete ran with a principal that is not pairing")
	}
	if !s.keyOK || string(s.key) != string(newKey.Public) {
		t.Error("PairingKey in pair.complete is not the handshake's remote static key")
	}
	if s.empty == nil {
		t.Error("Promote to an empty device id succeeded")
	}
	if s.promo != nil {
		t.Fatalf("Promote in pair.complete: %v", s.promo)
	}
	if s.again == nil {
		t.Error("a second Promote of the same connection succeeded")
	}
	r := a.mustCall("hello", `{}`)
	if len(r.Result) == 0 {
		t.Fatal("hello after pair.complete answered no result")
	}
	if id := recv(t, f.info.seen, "ServerInfo caller"); id != newDevID {
		t.Errorf("hello after pair.complete ran as device %q, want %q", id, newDevID)
	}
	if code := a.call("pair.complete", fmt.Sprintf(`{"device_name":"Phone","platform":"ios","sign_pubkey":%q,"proof_pubkey":%q}`, spki(t), spki(t))).errCode(); code != "permission_denied" {
		t.Errorf("pair.complete on the promoted connection: data.code %q, want permission_denied", code)
	}
	a.mustCall("server.status", `{}`)
	if d := recv(t, deviceSide, "server.status handler"); d.keyOK || d.promo == nil {
		t.Errorf("on a device connection PairingKey ok=%v and Promote err=%v, want false and an error", d.keyOK, d.promo)
	}
	if n := f.callers.n.Load(); n != 1 {
		t.Errorf("%d caller lookups, want exactly the one of the promotion", n)
	}
	f.log.AssertNoSecrets(t)
}

func TestF02_B_ungrantedOrRefusedOpenGetsReset(t *testing.T) {
	t.Run("table", func(t *testing.T) {
		g := conn.NewGrants()
		g.Add("terminal", termRef)
		if g.Allow("log", termRef) || g.Allow("terminal", otherRef) || g.Allow("blob", "b_"+termRef) {
			t.Error("a grant admitted another kind or ref")
		}
		if !g.Allow("terminal", termRef) {
			t.Fatal("the granted OPEN was refused")
		}
		if g.Allow("terminal", termRef) {
			t.Error("a grant admitted a second OPEN: grants are single use")
		}
	})
	t.Run("outsideHandler", func(t *testing.T) {
		if conn.Grant(context.Background(), "terminal", termRef) == nil {
			t.Error("Grant outside a served connection's handler context succeeded")
		}
	})
	t.Run("live", func(t *testing.T) {
		granted := make(chan error, 1)
		f := newServeFixture(t, serveOpts{status: func(ctx context.Context, _ *rpc.Request) (any, error) {
			granted <- conn.Grant(ctx, "terminal", termRef)
			return map[string]any{}, nil
		}})
		a := f.deviceConn("a")
		a.open(1, "terminal", termRef)
		a.expectReset(1, "OPEN before the ref was announced")
		a.mustCall("server.status", `{}`)
		if err := recv(t, granted, "Grant"); err != nil {
			t.Fatalf("Grant in a handler context: %v", err)
		}
		a.open(3, "terminal", otherRef)
		a.expectReset(3, "OPEN of a ref never announced")
		b := f.deviceConn("b")
		b.open(1, "terminal", termRef)
		b.expectReset(1, "OPEN of a ref announced on another connection")
		a.open(5, "terminal", termRef) // uses the grant
		a.open(7, "terminal", termRef)
		a.expectReset(7, "second OPEN of a single-use grant")
		f.log.AssertNoSecrets(t)
	})
}

func TestF02_B_oversizeHandlerResultAnswerPerRPCUNHANDLED(t *testing.T) {
	var body atomic.Value
	f := newServeFixture(t, serveOpts{status: func(context.Context, *rpc.Request) (any, error) {
		return map[string]string{"b": body.Load().(string)}, nil
	}})
	a := f.deviceConn("o")
	// The largest answer that fits one frame (65,514 payload bytes) arrives whole.
	overhead := len(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"b":""}}`, a.id+1))
	body.Store(strings.Repeat("a", 65514-overhead))
	if r := a.mustCall("server.status", `{}`); r.size != 65514 {
		t.Errorf("largest answer arrived as %d bytes, want 65514", r.size)
	}
	before := len(f.log.Text())
	body.Store(f.sec.New(t, "oversize result") + strings.Repeat("a", 70000))
	r := a.call("server.status", `{}`)
	if r.Error == nil || r.Error.Code != -32000 || r.errCode() != "internal" {
		t.Fatalf("oversize result answered %+v, want -32000 internal", r.Error)
	}
	if len(f.log.Text()) <= before {
		t.Error("oversize result not logged")
	}
	f.log.AssertNoSecrets(t)
	body.Store("small")
	a.mustCall("server.status", `{}`) // the connection still serves
}

func TestF02_B_secondConnectionForOneDeviceAllowed(t *testing.T) {
	f := newServeFixture(t, serveOpts{})
	a := f.deviceConn("one")
	b := f.deviceConn("two")
	b.mustCall("server.status", `{}`)
	a.mustCall("server.status", `{}`)
}

// S19 and S33 close a connection from outside (revocation): cancelling Serve's context.
func TestF02_B_cancelServeContextClosesConnection(t *testing.T) {
	f := newServeFixture(t, serveOpts{})
	a := f.deviceConn("c")
	a.mustCall("server.status", `{}`)
	f.cancel("c")
	expectClosed(t, a.c, "after the Serve context was cancelled")
	recv(t, f.result("c"), "Serve to return")
}

func TestF02_B_peerCloseEndsServe(t *testing.T) {
	f := newServeFixture(t, serveOpts{})
	a := f.deviceConn("gone")
	a.mustCall("server.status", `{}`)
	_ = a.c.CloseNow()
	recv(t, f.result("gone"), "Serve to return after the peer closed")
}

// F-02 AC5 through the glue: the mux row is applied and logged with the connection's
// logger, never with payload bytes.
func TestF02_A5_liveUnknownChannelResetAndLoggedThroughServe(t *testing.T) {
	f := newServeFixture(t, serveOpts{})
	a := f.deviceConn("u")
	before := len(f.log.Text())
	a.send(frame.Frame{Type: frame.TypeData, Channel: 7, Payload: []byte(f.sec.New(t, "data on an unknown channel"))})
	a.expectReset(7, "DATA on a never-opened channel")
	if len(f.log.Text()) <= before {
		t.Error("frame error on an unknown channel not logged")
	}
	a.mustCall("server.status", `{}`) // the connection still serves
	f.log.AssertNoSecrets(t)
}

func TestF02_A5_liveChannel0ControlFrameClosesThroughServe(t *testing.T) {
	f := newServeFixture(t, serveOpts{})
	a := f.deviceConn("z")
	before := len(f.log.Text())
	a.sendRaw([]byte{byte(frame.TypeClose), 0, 0, 0, 0}) // CLOSE on channel 0
	expectClosed(t, a.c, "after CLOSE on channel 0")
	recv(t, f.result("z"), "Serve to return")
	if len(f.log.Text()) <= before {
		t.Error("channel-0 frame error not logged")
	}
	f.log.AssertNoSecrets(t)
}

// S31: a pair.complete handler learns which invite its own connection redeemed and which
// app the peer announced; on a device connection there is no invite and the app is known.
func TestF06_B_connExposesPairInviteIDAndAppInfo(t *testing.T) {
	const newDevID = "01J9ZX3K8Q4V7M2N5B6C1D0E8M"
	if _, ok := conn.PairInvite(context.Background()); ok {
		t.Error("PairInvite outside a served connection's handler context succeeded")
	}
	if _, ok := conn.AppOf(context.Background()); ok {
		t.Error("AppOf outside a served connection's handler context succeeded")
	}
	type seen struct {
		invite   string
		inviteOK bool
		app      noise.App
		appOK    bool
	}
	pairSide := make(chan seen, 1)
	deviceSide := make(chan seen, 1)
	f := newServeFixture(t, serveOpts{status: func(ctx context.Context, _ *rpc.Request) (any, error) {
		var s seen
		s.invite, s.inviteOK = conn.PairInvite(ctx)
		s.app, s.appOK = conn.AppOf(ctx)
		deviceSide <- s
		return map[string]any{}, nil
	}})
	f.router.Register("pair.complete", func(ctx context.Context, _ *rpc.Request) (any, error) {
		var s seen
		s.invite, s.inviteOK = conn.PairInvite(ctx)
		s.app, s.appOK = conn.AppOf(ctx)
		pairSide <- s
		_ = conn.Promote(ctx, newDevID)
		return map[string]any{}, nil
	})
	newKey := keypair(t)
	f.sec.Add(t, "new device noise private key", string(newKey.Private))
	a := f.connect("p", noise.InitiatorConfig{Static: newKey, ServerStatic: f.server.Public, ServerID: f.serverID, PairToken: pairToken, App: app})
	a.mustCall("pair.complete", fmt.Sprintf(`{"device_name":"Phone","platform":"ios","sign_pubkey":%q,"proof_pubkey":%q,"display_name":"Ada"}`, spki(t), spki(t)))
	p := recv(t, pairSide, "pair.complete handler")
	if want := pairToken[:strings.IndexByte(pairToken, '.')]; !p.inviteOK || p.invite != want {
		t.Errorf("PairInvite on the pairing connection = %q (ok %v), want %q", p.invite, p.inviteOK, want)
	}
	if !p.appOK || p.app.Platform != app.Platform || p.app.Version != app.Version {
		t.Errorf("AppOf on the pairing connection = %+v (ok %v), want %+v", p.app, p.appOK, app)
	}
	a.mustCall("server.status", `{}`)
	d := recv(t, deviceSide, "server.status handler")
	if d.inviteOK {
		t.Errorf("PairInvite on a promoted device connection = %q, want false", d.invite)
	}
	if !d.appOK || d.app.Platform != app.Platform || d.app.Version != app.Version {
		t.Errorf("AppOf on the device connection = %+v (ok %v), want %+v", d.app, d.appOK, app)
	}
}
