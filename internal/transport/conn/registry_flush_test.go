package conn_test

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

// writeGate stalls the writes of every accepted server socket while stalled; a stalled
// write returns once the gate opens again or the socket is closed.
type writeGate struct {
	mu   sync.Mutex
	stop chan struct{} // nil while writes pass
}

func (g *writeGate) stall() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stop == nil {
		g.stop = make(chan struct{})
	}
}

func (g *writeGate) open() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stop != nil {
		close(g.stop)
		g.stop = nil
	}
}

func (g *writeGate) wait() chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.stop
}

type gateListener struct {
	net.Listener
	g *writeGate
}

func (l gateListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &gateConn{Conn: c, g: l.g, closed: make(chan struct{})}, nil
}

type gateConn struct {
	net.Conn
	g      *writeGate
	once   sync.Once
	closed chan struct{}
}

func (c *gateConn) Write(p []byte) (int, error) {
	if stop := c.g.wait(); stop != nil {
		select {
		case <-stop:
		case <-c.closed:
			return 0, net.ErrClosed
		}
	}
	return c.Conn.Write(p)
}

func (c *gateConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// holdCallers is the fixture's Callers with one switch: the next lookup of a held device
// id blocks until the test releases it, after the handshake was accepted and before the
// connection is registered.
type holdCallers struct {
	inner conn.Callers
	mu    sync.Mutex
	holds map[string]hold
}

type hold struct{ entered, release chan struct{} }

func (h *holdCallers) holdNext(id string) hold {
	h.mu.Lock()
	defer h.mu.Unlock()
	x := hold{entered: make(chan struct{}), release: make(chan struct{})}
	h.holds[id] = x
	return x
}

func (h *holdCallers) Caller(ctx context.Context, id string) (rpc.Caller, error) {
	h.mu.Lock()
	x, ok := h.holds[id]
	delete(h.holds, id)
	h.mu.Unlock()
	if ok {
		close(x.entered)
		select {
		case <-x.release:
		case <-ctx.Done():
		}
	}
	return h.inner.Caller(ctx, id)
}

// gateFixture adds to a regFixture a second server on the same Registry and router whose
// sockets pass a writeGate and whose Callers can hold a lookup.
type gateFixture struct {
	*regFixture
	gate    *writeGate
	callers *holdCallers
	gurl    string
}

func newGateFixture(t *testing.T) *gateFixture {
	t.Helper()
	f := newRegFixture(t)
	g := &gateFixture{regFixture: f, gate: &writeGate{}, callers: &holdCallers{inner: f.devs, holds: map[string]hold{}}}
	clk := clock.NewFake(time.Unix(1765000000, 0))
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
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		res := f.result(r.URL.Query().Get("id"))
		sock, err := conn.Accept(w, r)
		if err != nil {
			res <- err
			return
		}
		res <- f.reg.Serve(f.ctx, sock, conn.LinkDirect, conn.ServeConfig{
			Responder: resp, Router: f.router, Callers: g.callers, Logger: f.log.Logger(),
		})
	}))
	srv.Listener = gateListener{Listener: srv.Listener, g: g.gate}
	srv.Start()
	t.Cleanup(srv.Close)
	t.Cleanup(g.gate.open)
	g.gurl = "ws" + strings.TrimPrefix(srv.URL, "http") + "/?id="
	return g
}

// connectGated opens connection id of device d through the gated server; it returns once
// the handshake is accepted.
func (g *gateFixture) connectGated(id string, d *regDevice) *appConn {
	g.t.Helper()
	c, _, err := websocket.Dial(g.ctx, g.gurl+id, nil)
	if err != nil {
		g.t.Fatalf("dial %s: %v", id, err)
	}
	c.SetReadLimit(1 << 20)
	g.t.Cleanup(func() { _ = c.CloseNow() })
	ini, err := noise.NewInitiator(noise.InitiatorConfig{Static: d.key, ServerStatic: g.server.Public, ServerID: g.serverID, DeviceID: d.id, App: app})
	if err != nil {
		g.t.Fatalf("NewInitiator: %v", err)
	}
	m1, err := ini.WriteMessage1()
	if err != nil {
		g.t.Fatalf("WriteMessage1: %v", err)
	}
	write(g.t, c, websocket.MessageBinary, m1)
	ctx, cancel := context.WithTimeout(g.ctx, wait)
	defer cancel()
	typ, m2, err := c.Read(ctx)
	if err != nil || typ != websocket.MessageBinary {
		g.t.Fatalf("connection %s: message 2 type %v, err %v (want the handshake accepted)", id, typ, err)
	}
	s, err := ini.ReadMessage2(m2)
	if err != nil {
		g.t.Fatalf("ReadMessage2: %v", err)
	}
	return &appConn{t: g.t, c: c, s: s}
}

// drain reads every channel-0 message of a until its connection closes and sends their
// labels; "still open" is appended when it did not close within wait.
func drain(a *appConn) chan []string {
	out := make(chan []string, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		var got []string
		for {
			m, err := readMsg(ctx, a)
			if err != nil {
				if ctx.Err() != nil {
					got = append(got, "still open")
				}
				out <- got
				return
			}
			got = append(got, m.label())
		}
	}()
	return out
}

// F-06 AC5 (S33b): every frame queued for the device before CloseDeviceAfterFlush is
// written before its sockets close, on every connection of the device, in queue order,
// and the call returns as soon as they are flushed, not after the timeout.
func TestF06_A5_closeDeviceAfterFlushDeliversQueuedEventsBeforeClose(t *testing.T) {
	f := newRegFixture(t)
	other := f.device(devD3, memM3, rpc.RoleMember, projP2)
	o := f.connect("other", "direct", other)
	pad := f.sec.New(t, "queued event payload") + strings.Repeat("y", 4<<10)
	const events = 40
	for i := range 20 {
		d := f.device(fmt.Sprintf("01J9ZX3K8Q4V7M2N5B6C1D0F%02d", i), memM1, rpc.RoleMember, projP1)
		a := f.connect(fmt.Sprintf("a%d", i), "relay", d)
		b := f.connect(fmt.Sprintf("b%d", i), "direct", d)
		f.waitLen(3, "two connections of the device and the other device")
		ga, gb := drain(a), drain(b)
		want := make([]string, 0, events+1)
		for k := range events {
			f.approval(fmt.Sprint(k), pad, project(projP1))
			want = append(want, fmt.Sprintf("approval.requested:%d", k))
		}
		f.revoked("last", d)
		want = append(want, "device.revoked:last")

		start := time.Now()
		f.reg.CloseDeviceAfterFlush(f.ctx, d.id, 2*time.Second)
		el := time.Since(start)
		if n := f.reg.Len(); n != 1 {
			t.Fatalf("round %d: registry holds %d connections after CloseDeviceAfterFlush returned, want 1 (the other device)", i, n)
		}
		for name, ch := range map[string]chan []string{"relay connection": ga, "direct connection": gb} {
			got := recv(t, ch, "messages of the "+name)
			if !slices.Equal(got, want) {
				t.Fatalf("round %d, %s: received %d messages %q..., want the %d queued events in order and then the close",
					i, name, len(got), got[max(0, len(got)-2):], len(want))
			}
		}
		recv(t, f.result(fmt.Sprintf("a%d", i)), "Serve of the relay connection to return")
		recv(t, f.result(fmt.Sprintf("b%d", i)), "Serve of the direct connection to return")
		if el >= time.Second {
			t.Errorf("round %d: CloseDeviceAfterFlush took %v for flushed connections, want it to return once flushed, well before the 2 s timeout", i, el)
		}
	}
	o.quiet("the other device still serves")
	f.log.AssertNoSecrets(t)
}

// F-06 AC5 (S33b): a connection whose socket accepts no more bytes is closed anyway once
// the timeout has passed, and unregistered.
func TestF06_A5_closeDeviceAfterFlushTimeoutClosesStalledConnection(t *testing.T) {
	g := newGateFixture(t)
	d := g.device(devD1, memM1, rpc.RoleMember, projP1)
	c := g.connectGated("stalled", d)
	g.waitLen(1, "the gated connection")
	g.revoked("ready", d)
	c.expectEvents("before the stall", "device.revoked:ready")

	g.gate.stall()
	g.revoked("stuck", d)
	const timeout = 300 * time.Millisecond
	start := time.Now()
	done := make(chan struct{})
	go func() {
		g.reg.CloseDeviceAfterFlush(g.ctx, d.id, timeout)
		close(done)
	}()
	recv(t, done, "CloseDeviceAfterFlush to return on a stalled socket")
	el := time.Since(start)
	if el < timeout*3/4 {
		t.Errorf("CloseDeviceAfterFlush returned after %v with a frame still unwritten, want it to wait up to the %v timeout", el, timeout)
	}
	if el > 2*time.Second {
		t.Errorf("CloseDeviceAfterFlush returned after %v, want it bounded by the %v timeout", el, timeout)
	}
	if n := g.reg.Len(); n != 0 {
		t.Errorf("registry holds %d connections after the timeout, want 0", n)
	}
	recv(t, g.result("stalled"), "Serve of the stalled connection to return")
	g.gate.open()
	expectClosed(t, c.c, "stalled connection after the flush timeout")
	g.log.AssertNoSecrets(t)
}

// F-06 AC5 (S33b): a connection whose handshake was accepted before the revocation but
// which registers only after the device's connections were closed is closed too; a late
// connection of another device is not.
func TestF06_A5_lateRegistrationAfterCloseDeviceIsClosed(t *testing.T) {
	for _, tc := range []struct {
		name  string
		close func(g *gateFixture, id string)
	}{
		{"CloseDevice", func(g *gateFixture, id string) { g.reg.CloseDevice(id) }},
		{"CloseDeviceAfterFlush", func(g *gateFixture, id string) { g.reg.CloseDeviceAfterFlush(g.ctx, id, 2*time.Second) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newGateFixture(t)
			d := g.device(devD1, memM1, rpc.RoleMember, projP1)
			keep := g.device(devD2, memM2, rpc.RoleMember, projP1)
			hd, hk := g.callers.holdNext(d.id), g.callers.holdNext(keep.id)
			late := g.connectGated("late", d)
			kept := g.connectGated("kept", keep)
			recv(t, hd.entered, "the late connection's caller lookup")
			recv(t, hk.entered, "the other device's caller lookup")
			if n := g.reg.Len(); n != 0 {
				t.Fatalf("registry holds %d connections while their lookups are held, want 0", n)
			}

			d.revoked.Store(true) // revoked_at stored, then the device's connections closed
			tc.close(g, d.id)
			close(hd.release)
			close(hk.release)

			expectClosed(t, late.c, "connection that registered after the device was closed")
			recv(t, g.result("late"), "Serve of the late connection to return")
			g.waitLen(1, "only the other device's late connection")
			kept.quiet("the other device's late connection still serves")
			g.log.AssertNoSecrets(t)
		})
	}
}
