package conn_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/frame"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

// The registry is the daemon's event sender.
var _ rpc.Notifier = (*conn.Registry)(nil)

const (
	projP1 = "01J9ZX3K8Q4V7M2N5B6C1D0EA1"
	projP2 = "01J9ZX3K8Q4V7M2N5B6C1D0EA2"
	memM1  = "01J9ZX3K8Q4V7M2N5B6C1D0EB1"
	memM2  = "01J9ZX3K8Q4V7M2N5B6C1D0EB2"
	memM3  = "01J9ZX3K8Q4V7M2N5B6C1D0EB3"
	devD1  = "01J9ZX3K8Q4V7M2N5B6C1D0EC1"
	devD2  = "01J9ZX3K8Q4V7M2N5B6C1D0EC2"
	devD3  = "01J9ZX3K8Q4V7M2N5B6C1D0EC3"
	devNew = "01J9ZX3K8Q4V7M2N5B6C1D0EC4"
	apprID = "01J9ZX3K8Q4V7M2N5B6C1D0ED1"
	sessID = "3f2b8c1e-4d5a-4b6c-8d7e-9f0a1b2c3d4e"
)

// regDevice is one device row; its caller reads it live, so a revocation applies at once.
type regDevice struct {
	id, member string
	role       rpc.Role
	projects   []string
	key        noise.Keypair // zero for a device created by pair.complete
	revoked    atomic.Bool
}

type regCaller struct{ d *regDevice }

func (c regCaller) Pairing() bool    { return false }
func (c regCaller) Role() rpc.Role   { return c.d.role }
func (c regCaller) Revoked() bool    { return c.d.revoked.Load() }
func (c regCaller) MemberID() string { return c.d.member }
func (c regCaller) DeviceID() string { return c.d.id }
func (c regCaller) HasProjectAccess(p string) bool {
	for _, q := range c.d.projects {
		if q == p {
			return true
		}
	}
	return false
}

// regDevices is both the Noise device lookup and the Callers of the fixture.
type regDevices struct {
	mu sync.Mutex
	m  map[string]*regDevice
}

func (r *regDevices) LookupNoiseKey(_ context.Context, pub []byte) (noise.Device, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, d := range r.m {
		if d.key.Public != nil && bytes.Equal(d.key.Public, pub) {
			return noise.Device{ID: d.id, Revoked: d.revoked.Load()}, true, nil
		}
	}
	return noise.Device{}, false, nil
}

func (r *regDevices) Caller(_ context.Context, id string) (rpc.Caller, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.m[id]
	if !ok {
		return nil, errors.New("unknown device")
	}
	return regCaller{d}, nil
}

type regFixture struct {
	t        *testing.T
	ctx      context.Context
	sec      *testkit.Secrets
	log      *testkit.Capture
	serverID string
	server   noise.Keypair
	devs     *regDevices
	router   *rpc.Router
	reg      *conn.Registry
	url      string

	mu      sync.Mutex
	results map[string]chan error
	cancels map[string]context.CancelFunc
}

// newRegFixture serves every accepted socket through one Registry, with a real router
// whose server.status answers the connection's link and whose pair.complete promotes
// the pairing connection to devNew.
func newRegFixture(t *testing.T) *regFixture {
	t.Helper()
	clk := clock.NewFake(time.Unix(1765000000, 0))
	f := &regFixture{
		t:        t,
		sec:      testkit.NewSecrets(),
		serverID: serverID(t),
		server:   keypair(t),
		devs:     &regDevices{m: map[string]*regDevice{}},
		results:  map[string]chan error{},
		cancels:  map[string]context.CancelFunc{},
	}
	f.log = f.sec.NewCapture()
	f.sec.Add(t, "server noise private key", string(f.server.Private))
	f.sec.Add(t, "pair token", pairToken)
	nr, err := noise.NewResponder(noise.ResponderConfig{
		Static: f.server, ServerID: f.serverID, Devices: f.devs, Tokens: acceptTokens{}, Clock: clk,
	})
	if err != nil {
		t.Fatalf("noise.NewResponder: %v", err)
	}
	resp, err := conn.NewResponder(conn.ResponderConfig{Noise: nr, Clock: clk, Logger: f.log.Logger()})
	if err != nil {
		t.Fatalf("conn.NewResponder: %v", err)
	}
	f.router = rpc.NewRouter(f.log.Logger())
	f.router.Register("server.status", func(ctx context.Context, _ *rpc.Request) (any, error) {
		l, ok := conn.LinkOf(ctx)
		return map[string]any{"link": int(l), "ok": ok}, nil
	})
	f.router.Register("pair.complete", func(ctx context.Context, _ *rpc.Request) (any, error) {
		if err := conn.Promote(ctx, devNew); err != nil {
			return nil, err
		}
		return map[string]any{}, nil
	})
	f.reg = conn.NewRegistry(f.log.Logger())
	ctx, cancel := context.WithCancel(context.Background())
	f.ctx = ctx
	t.Cleanup(cancel)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		link := conn.LinkDirect
		if r.URL.Query().Get("link") == "relay" {
			link = conn.LinkRelay
		}
		res := f.result(id)
		sock, err := conn.Accept(w, r)
		if err != nil {
			res <- err
			return
		}
		sctx, scancel := context.WithCancel(f.ctx)
		defer scancel()
		f.mu.Lock()
		f.cancels[id] = scancel
		f.mu.Unlock()
		res <- f.reg.Serve(sctx, sock, link, conn.ServeConfig{
			Responder: resp, Router: f.router, Callers: f.devs, Logger: f.log.Logger(),
		})
	}))
	t.Cleanup(srv.Close)
	f.url = "ws" + strings.TrimPrefix(srv.URL, "http") + "/?id="
	return f
}

func (f *regFixture) result(id string) chan error {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch, ok := f.results[id]
	if !ok {
		ch = make(chan error, 1)
		f.results[id] = ch
	}
	return ch
}

func (f *regFixture) cancel(id string) {
	f.mu.Lock()
	c := f.cancels[id]
	f.mu.Unlock()
	if c == nil {
		f.t.Fatalf("no served connection %q", id)
	}
	c()
}

// device adds a device row with its own Noise key.
func (f *regFixture) device(id, member string, role rpc.Role, projects ...string) *regDevice {
	f.t.Helper()
	d := &regDevice{id: id, member: member, role: role, projects: projects}
	if id != devNew {
		d.key = keypair(f.t)
		f.sec.Add(f.t, "device noise private key "+id, string(d.key.Private))
	}
	f.devs.mu.Lock()
	f.devs.m[id] = d
	f.devs.mu.Unlock()
	return d
}

func (f *regFixture) dial(id, link string) *websocket.Conn {
	f.t.Helper()
	c, _, err := websocket.Dial(f.ctx, f.url+id+"&link="+link, nil)
	if err != nil {
		f.t.Fatalf("dial %s: %v", id, err)
	}
	c.SetReadLimit(1 << 20)
	f.t.Cleanup(func() { _ = c.CloseNow() })
	return c
}

func (f *regFixture) handshake(id, link string, cfg noise.InitiatorConfig) *appConn {
	f.t.Helper()
	c := f.dial(id, link)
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
		f.t.Fatalf("connection %s: message 2 type %v, err %v (want the handshake accepted)", id, typ, err)
	}
	s, err := ini.ReadMessage2(m2)
	if err != nil {
		f.t.Fatalf("ReadMessage2: %v", err)
	}
	return &appConn{t: f.t, c: c, s: s}
}

// connect opens connection id of device d over link ("relay" or "direct").
func (f *regFixture) connect(id, link string, d *regDevice) *appConn {
	f.t.Helper()
	return f.handshake(id, link, noise.InitiatorConfig{Static: d.key, ServerStatic: f.server.Public, ServerID: f.serverID, DeviceID: d.id, App: app})
}

// waitLen waits until the registry holds n connections.
func (f *regFixture) waitLen(n int, what string) {
	f.t.Helper()
	deadline := time.Now().Add(wait)
	for f.reg.Len() != n {
		if time.Now().After(deadline) {
			f.t.Fatalf("%s: registry holds %d connections, want %d", what, f.reg.Len(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// served waits for Serve of connection id to return and checks the registry size.
func (f *regFixture) served(id string, n int, what string) {
	f.t.Helper()
	recv(f.t, f.result(id), what+": Serve to return")
	if got := f.reg.Len(); got != n {
		f.t.Errorf("%s: registry holds %d connections after Serve returned, want %d", what, got, n)
	}
}

// rpcMsg is one channel-0 JSON-RPC message: an answer or a notification.
type rpcMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int64          `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
}

// label names an event by its method and the tag the test put in its params.
func (m rpcMsg) label() string {
	var p map[string]any
	_ = json.Unmarshal(m.Params, &p)
	for _, k := range []string{"cwd", "version", "display_name", "by"} {
		if v, ok := p[k].(string); ok {
			return m.Method + ":" + v
		}
	}
	return m.Method + ":?"
}

// readMsg reads the next channel-0 DATA message without failing the test, for goroutines.
func readMsg(ctx context.Context, a *appConn) (rpcMsg, error) {
	for {
		typ, raw, err := a.c.Read(ctx)
		if err != nil {
			return rpcMsg{}, err
		}
		if typ != websocket.MessageBinary {
			return rpcMsg{}, fmt.Errorf("got a %v message", typ)
		}
		pt, err := a.s.Open(raw)
		if err != nil {
			return rpcMsg{}, err
		}
		fr, err := frame.Decode(pt)
		if err != nil {
			return rpcMsg{}, err
		}
		if fr.Type != frame.TypeData || fr.Channel != 0 {
			continue
		}
		var m rpcMsg
		if err := json.Unmarshal(fr.Payload, &m); err != nil {
			return rpcMsg{}, err
		}
		return m, nil
	}
}

// event reads the next notification; an answer or anything else fails.
func (a *appConn) event(what string) rpcMsg {
	a.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	m, err := readMsg(ctx, a)
	if err != nil {
		a.t.Fatalf("%s: read notification: %v", what, err)
	}
	if m.ID != nil || m.Method == "" || m.JSONRPC != "2.0" {
		a.t.Fatalf("%s: got %+v, want a JSON-RPC 2.0 notification (method, no id) on channel 0", what, m)
	}
	return m
}

// expectEvents reads exactly the notifications want, in order.
func (a *appConn) expectEvents(what string, want ...string) {
	a.t.Helper()
	for i, w := range want {
		if got := a.event(what).label(); got != w {
			a.t.Fatalf("%s: notification %d is %q, want %q (whole sequence %q)", what, i, got, w, want)
		}
	}
}

// quiet sends one request and fails if any notification arrives before its answer.
func (a *appConn) quiet(what string) rpcMsg {
	a.t.Helper()
	a.id++
	a.send(frame.Frame{Type: frame.TypeData, Channel: 0, Payload: fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%d,"method":"server.status","params":{}}`, a.id)})
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	m, err := readMsg(ctx, a)
	if err != nil {
		a.t.Fatalf("%s: read answer: %v", what, err)
	}
	if m.ID == nil || *m.ID != a.id {
		a.t.Fatalf("%s: got notification %q before the answer, want no event on this connection", what, m.label())
	}
	return m
}

// Event senders. Params are schema-valid; the tag identifies each event on arrival.
func (f *regFixture) approval(tag, command string, to rpc.Audience) {
	f.reg.Notify(f.ctx, "approval.requested", map[string]any{
		"approval_id": apprID, "session_id": sessID, "tool": "Bash",
		"input": map[string]any{"command": command}, "suggestions": []any{}, "cwd": tag,
	}, to)
}

func (f *regFixture) notice(tag string, to rpc.Audience) {
	f.reg.Notify(f.ctx, "server.notice", map[string]any{"notice": "update_available", "version": tag}, to)
}

func (f *regFixture) member(tag, member string, to rpc.Audience) {
	f.reg.Notify(f.ctx, "member.updated", map[string]any{
		"member_id": member, "display_name": tag, "role": "viewer", "project_ids": []any{}, "removed": false,
	}, to)
}

func (f *regFixture) revoked(tag string, d *regDevice) {
	f.reg.Notify(f.ctx, "device.revoked", map[string]any{"device_id": d.id, "member_id": d.member, "by": tag},
		rpc.Audience{Kind: rpc.AudienceDeviceAndAdmins, DeviceID: d.id})
}

func project(id string) rpc.Audience { return rpc.Audience{Kind: rpc.AudienceProject, ProjectID: id} }

// F-06 AC5 (registry half; S33 closes it): CloseDevice closes every connection of the
// device at once and only those.
func TestF06_A5_registryCloseDeviceClosesEveryConnectionOfDevice(t *testing.T) {
	f := newRegFixture(t)
	d1 := f.device(devD1, memM1, rpc.RoleMember, projP1)
	d2 := f.device(devD2, memM2, rpc.RoleMember, projP1)
	a := f.connect("a", "relay", d1)
	b := f.connect("b", "direct", d1)
	c := f.connect("c", "direct", d1)
	other := f.connect("other", "direct", d2)
	f.waitLen(4, "three connections of one device and one of another")
	f.reg.CloseDevice(devD1)
	for _, x := range []struct {
		id string
		a  *appConn
	}{{"a", a}, {"b", b}, {"c", c}} {
		expectClosed(t, x.a.c, "connection "+x.id+" after CloseDevice")
		recv(t, f.result(x.id), "Serve of "+x.id+" to return")
	}
	if n := f.reg.Len(); n != 1 {
		t.Errorf("registry holds %d connections after CloseDevice, want 1 (the other device)", n)
	}
	f.approval("after-close", "ls", project(projP1))
	other.expectEvents("other device after CloseDevice", "approval.requested:after-close")
	other.quiet("other device still serves")
	f.reg.CloseDevice(devD1) // a second close of a device with no connection is harmless
	f.reg.CloseDevice("01J9ZX3K8Q4V7M2N5B6C1D0EZZ")
	if n := f.reg.Len(); n != 1 {
		t.Errorf("registry holds %d connections, want 1", n)
	}
	f.log.AssertNoSecrets(t)
}

// A revoked device receives its own device.revoked and nothing else, before and after.
func TestF06_B_revokedDeviceReceivesNoFurtherEvent(t *testing.T) {
	f := newRegFixture(t)
	owner := f.device(devD1, memM1, rpc.RoleOwner)
	gone := f.device(devD2, memM2, rpc.RoleAdmin, projP1)
	o := f.connect("o", "direct", owner)
	g := f.connect("g", "direct", gone)
	f.waitLen(2, "two connections")
	f.approval("before", "ls", project(projP1))
	g.expectEvents("admin before revocation", "approval.requested:before")
	gone.revoked.Store(true)
	f.approval("p1", "ls", project(projP1))
	f.notice("admins", rpc.Audience{Kind: rpc.AudienceAdmins})
	f.member("own-member", memM2, rpc.Audience{Kind: rpc.AudienceMemberAndAdmins, MemberID: memM2})
	f.revoked("revoke", gone)
	f.member("own-member-only", memM2, rpc.Audience{Kind: rpc.AudienceMember, MemberID: memM2})
	f.approval("p1-again", "ls", project(projP1))
	f.revoked("sentinel", gone)
	g.expectEvents("revoked device", "device.revoked:revoke", "device.revoked:sentinel")
	o.expectEvents("owner", "approval.requested:before", "approval.requested:p1", "server.notice:admins",
		"member.updated:own-member", "device.revoked:revoke", "approval.requested:p1-again", "device.revoked:sentinel")
	f.reg.CloseDevice(devD2) // removed: closed, and no event reaches it again
	expectClosed(t, g.c, "revoked device after CloseDevice")
	f.served("g", 1, "revoked device closed")
	f.log.AssertNoSecrets(t)
}

// A connection switched by Promote is registered under its new device id: before the
// promotion it receives no event, afterwards it receives the new device's events and
// CloseDevice of the new id closes it.
func TestF06_B_promotedConnectionRegisteredUnderNewDevice(t *testing.T) {
	f := newRegFixture(t)
	owner := f.device(devD1, memM1, rpc.RoleOwner)
	f.device(devNew, memM2, rpc.RoleOwner, projP1)
	o := f.connect("o", "direct", owner)
	f.waitLen(1, "owner connection")
	newKey := keypair(t)
	f.sec.Add(t, "new device noise private key", string(newKey.Private))
	p := f.handshake("p", "relay", noise.InitiatorConfig{Static: newKey, ServerStatic: f.server.Public, ServerID: f.serverID, PairToken: pairToken, App: app})
	f.approval("pre", "ls", project(projP1))
	f.notice("pre", rpc.Audience{Kind: rpc.AudienceAdmins})
	f.member("pre", memM2, rpc.Audience{Kind: rpc.AudienceMemberAndAdmins, MemberID: memM2})
	o.expectEvents("owner", "approval.requested:pre", "server.notice:pre", "member.updated:pre")
	p.quiet("pairing connection before pair.complete")
	p.mustCall("pair.complete", fmt.Sprintf(`{"device_name":"Phone","platform":"ios","sign_pubkey":%q,"proof_pubkey":%q,"display_name":"Ada"}`, spki(t), spki(t)))
	f.member("post", memM2, rpc.Audience{Kind: rpc.AudienceMember, MemberID: memM2})
	p.expectEvents("promoted connection", "member.updated:post")
	f.reg.CloseDevice(devNew)
	expectClosed(t, p.c, "promoted connection after CloseDevice of its new device id")
	f.served("p", 1, "promoted connection closed")
	o.quiet("owner still serves")
	f.log.AssertNoSecrets(t)
}

// Every close path unregisters the connection before Serve returns; a rejected
// handshake is never registered.
func TestF06_B_registryCleanupOnEveryClosePath(t *testing.T) {
	f := newRegFixture(t)
	d := f.device(devD1, memM1, rpc.RoleOwner)
	peer := f.connect("peer", "direct", d)
	f.connect("cancel", "direct", d)
	proto := f.connect("proto", "relay", d)
	f.connect("closed", "direct", d)
	f.waitLen(4, "four connections")
	_ = peer.c.CloseNow()
	f.served("peer", 3, "peer closed")
	f.cancel("cancel")
	f.served("cancel", 2, "Serve context cancelled")
	proto.sendRaw([]byte{byte(frame.TypeClose), 0, 0, 0, 0}) // CLOSE on channel 0: protocol error
	f.served("proto", 1, "protocol error")
	f.reg.CloseDevice(devD1)
	f.served("closed", 0, "CloseDevice")
	stranger := keypair(t)
	f.sec.Add(t, "unknown device noise private key", string(stranger.Private))
	c := f.dial("unknown", "direct")
	ini, err := noise.NewInitiator(noise.InitiatorConfig{Static: stranger, ServerStatic: f.server.Public, ServerID: f.serverID, DeviceID: devD3, App: app})
	if err != nil {
		t.Fatalf("NewInitiator: %v", err)
	}
	m1, err := ini.WriteMessage1()
	if err != nil {
		t.Fatalf("WriteMessage1: %v", err)
	}
	write(t, c, websocket.MessageBinary, m1)
	if err := recv(t, f.result("unknown"), "Serve of a rejected handshake"); err == nil {
		t.Error("Serve of an unknown device returned nil, want the reject")
	}
	if n := f.reg.Len(); n != 0 {
		t.Errorf("registry holds %d connections after a rejected handshake, want 0", n)
	}
	f.notice("nobody", rpc.Audience{Kind: rpc.AudienceAdmins}) // no connection left: harmless
	f.log.AssertNoSecrets(t)
}

// connects records the device ids OnConnect reports. The function reads Len, which would
// deadlock if the registry called it under its lock.
func (f *regFixture) connects() chan string {
	ch := make(chan string, 16)
	f.reg.OnConnect(func(id string) {
		_ = f.reg.Len()
		ch <- id
	})
	return ch
}

func noConnect(t *testing.T, ch chan string, what string) {
	t.Helper()
	select {
	case id := <-ch:
		t.Errorf("%s: OnConnect called for %q, want no call", what, id)
	default:
	}
}

// OnConnect runs for every connection of a paired device and for a promoted one, never
// for a pairing connection.
func TestF29_B_registryOnConnectForPairedAndPromotedNotPairing(t *testing.T) {
	f := newRegFixture(t)
	ch := f.connects()
	owner := f.device(devD1, memM1, rpc.RoleOwner)
	f.device(devNew, memM2, rpc.RoleOwner)
	f.connect("o", "direct", owner)
	if id := recv(t, ch, "OnConnect of a paired device"); id != devD1 {
		t.Errorf("OnConnect got %q, want %q", id, devD1)
	}
	newKey := keypair(t)
	f.sec.Add(t, "new device noise private key", string(newKey.Private))
	p := f.handshake("p", "relay", noise.InitiatorConfig{Static: newKey, ServerStatic: f.server.Public, ServerID: f.serverID, PairToken: pairToken, App: app})
	p.quiet("pairing connection") // answered, so the connection is past registration
	noConnect(t, ch, "pairing connection")
	p.mustCall("pair.complete", fmt.Sprintf(`{"device_name":"Phone","platform":"ios","sign_pubkey":%q,"proof_pubkey":%q,"display_name":"Ada"}`, spki(t), spki(t)))
	if id := recv(t, ch, "OnConnect of the promoted connection"); id != devNew {
		t.Errorf("OnConnect got %q, want %q", id, devNew)
	}
	noConnect(t, ch, "after the promotion")
	f.log.AssertNoSecrets(t)
}

// A device revoked between pair.complete's commit and the promotion is closed and never
// reported.
func TestF29_B_registryOnConnectNeverForRevokedDevice(t *testing.T) {
	f := newRegFixture(t)
	ch := f.connects()
	gone := f.device(devNew, memM2, rpc.RoleOwner)
	gone.revoked.Store(true)
	newKey := keypair(t)
	f.sec.Add(t, "new device noise private key", string(newKey.Private))
	p := f.handshake("p", "relay", noise.InitiatorConfig{Static: newKey, ServerStatic: f.server.Public, ServerID: f.serverID, PairToken: pairToken, App: app})
	p.send(frame.Frame{Type: frame.TypeData, Channel: 0, Payload: fmt.Appendf(nil, `{"jsonrpc":"2.0","id":1,"method":"pair.complete","params":{"device_name":"Phone","platform":"ios","sign_pubkey":%q,"proof_pubkey":%q,"display_name":"Ada"}}`, spki(t), spki(t))})
	f.served("p", 0, "revoked device closed at promotion")
	noConnect(t, ch, "revoked device")
	f.log.AssertNoSecrets(t)
}

// The link accessor answers each connection's own link, for server.status.
func TestF06_B_linkTypeAccessorPerConnection(t *testing.T) {
	if _, ok := conn.LinkOf(context.Background()); ok {
		t.Error("LinkOf outside a served connection's handler context succeeded")
	}
	f := newRegFixture(t)
	d := f.device(devD1, memM1, rpc.RoleOwner)
	r := f.connect("r", "relay", d)
	x := f.connect("x", "direct", d)
	for _, c := range []struct {
		name string
		a    *appConn
		want conn.Link
	}{{"relay", r, conn.LinkRelay}, {"direct", x, conn.LinkDirect}, {"relay again", r, conn.LinkRelay}} {
		res := c.a.mustCall("server.status", `{}`)
		var got struct {
			Link int  `json:"link"`
			OK   bool `json:"ok"`
		}
		if err := json.Unmarshal(res.Result, &got); err != nil {
			t.Fatalf("%s: server.status result: %v", c.name, err)
		}
		if !got.OK || conn.Link(got.Link) != c.want {
			t.Errorf("%s connection: LinkOf = %d, %v; want %d, true", c.name, got.Link, got.OK, c.want)
		}
	}
}

// Notify, CloseDevice, peer closes and context cancels racing each other: no data race
// (the quick loop runs -race), no panic, no deadlock, and the registry ends empty.
func TestF06_B_closeWhileSendingRaceFreeUnderRace(t *testing.T) {
	f := newRegFixture(t)
	d1 := f.device(devD1, memM1, rpc.RoleOwner)
	d2 := f.device(devD2, memM2, rpc.RoleMember, projP1)
	ids := []string{"a1", "a2", "a3", "b1", "b2", "b3"}
	conns := map[string]*appConn{}
	for _, id := range ids {
		d := d1
		if id[0] == 'b' {
			d = d2
		}
		conns[id] = f.connect(id, "direct", d)
	}
	f.waitLen(len(ids), "six connections")
	var drain sync.WaitGroup
	dctx, dcancel := context.WithTimeout(context.Background(), 3*wait)
	defer dcancel()
	for _, a := range conns {
		drain.Go(func() {
			for {
				if _, err := readMsg(dctx, a); err != nil {
					return
				}
			}
		})
	}
	var senders sync.WaitGroup
	for i := range 4 {
		senders.Go(func() {
			for j := range 200 {
				switch j % 3 {
				case 0:
					f.approval(fmt.Sprintf("%d-%d", i, j), "ls", project(projP1))
				case 1:
					f.notice(fmt.Sprintf("%d-%d", i, j), rpc.Audience{Kind: rpc.AudienceAdmins})
				default:
					f.member(fmt.Sprintf("%d-%d", i, j), memM2, rpc.Audience{Kind: rpc.AudienceMemberAndAdmins, MemberID: memM2})
				}
			}
		})
	}
	senders.Go(func() { f.reg.CloseDevice(devD1) })
	senders.Go(func() { _ = conns["b1"].c.CloseNow() })
	senders.Go(func() { f.cancel("b2") })
	senders.Go(func() { d2.revoked.Store(true) })
	done := make(chan struct{})
	go func() { senders.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(wait):
		t.Fatal("Notify or CloseDevice blocked while connections were closing")
	}
	f.reg.CloseDevice(devD2)
	for _, id := range ids {
		recv(t, f.result(id), "Serve of "+id+" to return")
	}
	drain.Wait()
	if n := f.reg.Len(); n != 0 {
		t.Errorf("registry holds %d connections after every connection closed, want 0", n)
	}
	f.notice("after", rpc.Audience{Kind: rpc.AudienceAdmins})
	f.log.AssertNoSecrets(t)
}
