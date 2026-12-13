package conn_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/pprof"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/frame"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

// S49b: the data-channel consumer hook. Every test runs a real loopback WebSocket into
// Registry.Serve; the app side is the Go reference client, or a raw frame driver where
// the test must see single frames (WINDOW, RESET).

const (
	chCredit = 262144    // initial receive credit per channel and direction (PROTOCOL 4.5)
	chSlack  = 32 * 1024 // frame, Noise, WebSocket and channel-0 overhead allowed on top
	chMiB    = 1 << 20
	chQuiet  = 300 * time.Millisecond
)

// chCount counts the bytes the server reads from and writes to its accepted sockets.
type chCount struct{ in, out atomic.Int64 }

type chListener struct {
	net.Listener
	n *chCount
}

func (l chListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return chConn{c, l.n}, nil
}

type chConn struct {
	net.Conn
	n *chCount
}

func (c chConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.n.in.Add(int64(n))
	return n, err
}

func (c chConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.n.out.Add(int64(n))
	return n, err
}

type chFixture struct {
	t        *testing.T
	ctx      context.Context
	sec      *testkit.Secrets
	log      *testkit.Capture
	serverID string
	server   noise.Keypair
	dev      *regDevice
	reg      *conn.Registry
	url      string
	served   chan error // what each Registry.Serve returned
	bytes    chCount
	ids      *id.Generator

	mu      sync.Mutex
	pending [][2]string // kind and ref granted by the next server.status call
}

// newChFixture serves every socket through one Registry whose router grants the queued
// channel refs from inside the server.status handler (conn.Grant on the handler context).
func newChFixture(t *testing.T) *chFixture {
	t.Helper()
	f := &chFixture{
		t:        t,
		sec:      testkit.NewSecrets(),
		serverID: serverID(t),
		server:   keypair(t),
		served:   make(chan error, 64),
		ids:      id.NewGenerator(time.Now),
	}
	f.log = f.sec.NewCapture()
	f.sec.Add(t, "server noise private key", string(f.server.Private))
	f.dev = &regDevice{id: devD1, member: memM1, role: rpc.RoleOwner, key: keypair(t)}
	f.sec.Add(t, "device noise private key", string(f.dev.key.Private))
	devs := &regDevices{m: map[string]*regDevice{devD1: f.dev}}
	nr, err := noise.NewResponder(noise.ResponderConfig{
		Static: f.server, ServerID: f.serverID, Devices: devs, Tokens: acceptTokens{}, Clock: clock.Real{},
	})
	if err != nil {
		t.Fatalf("noise.NewResponder: %v", err)
	}
	resp, err := conn.NewResponder(conn.ResponderConfig{Noise: nr, Clock: clock.Real{}, Logger: f.log.Logger()})
	if err != nil {
		t.Fatalf("conn.NewResponder: %v", err)
	}
	router := rpc.NewRouter(f.log.Logger())
	router.Register("server.status", func(ctx context.Context, _ *rpc.Request) (any, error) {
		f.mu.Lock()
		g := f.pending
		f.pending = nil
		f.mu.Unlock()
		for _, k := range g {
			if err := conn.Grant(ctx, k[0], k[1]); err != nil {
				return nil, err
			}
		}
		return map[string]any{}, nil
	})
	f.reg = conn.NewRegistry(f.log.Logger())
	ctx, cancel := context.WithCancel(context.Background())
	f.ctx = ctx
	hs := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sock, err := conn.Accept(w, r)
		if err != nil {
			f.served <- err
			return
		}
		f.served <- f.reg.Serve(ctx, sock, conn.LinkDirect, conn.ServeConfig{
			Responder: resp, Router: router, Callers: devs, Logger: f.log.Logger(),
		})
	}))
	hs.Listener = chListener{hs.Listener, &f.bytes}
	hs.Start()
	t.Cleanup(hs.Close)
	t.Cleanup(cancel)
	f.url = "ws" + strings.TrimPrefix(hs.URL, "http") + "/"
	return f
}

func (f *chFixture) ref() string { return f.ids.ULID() }

func (f *chFixture) handle(kind string, h conn.ChannelHandler) {
	f.t.Helper()
	if err := f.reg.HandleChannel(kind, h); err != nil {
		f.t.Fatalf("HandleChannel(%q): %v", kind, err)
	}
}

func (f *chFixture) queue(kind string, refs ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range refs {
		f.pending = append(f.pending, [2]string{kind, r})
	}
}

// dial connects the Go reference client as the paired device.
func (f *chFixture) dial() *client.Client {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, wait)
	defer cancel()
	c, err := client.Dial(ctx, client.Config{
		URL: f.url, Static: f.dev.key, ServerStatic: f.server.Public, ServerID: f.serverID,
		DeviceID: f.dev.id, AppVersion: "1.0.0", Logger: f.log.Logger(),
	})
	if err != nil {
		f.t.Fatalf("client.Dial: %v", err)
	}
	f.t.Cleanup(func() { _ = c.Close() })
	return c
}

// grant makes the server grant one OPEN of kind for each ref on c's connection.
func (f *chFixture) grant(c *client.Client, kind string, refs ...string) {
	f.t.Helper()
	f.queue(kind, refs...)
	ctx, cancel := context.WithTimeout(f.ctx, wait)
	defer cancel()
	if _, err := c.Call(ctx, "server.status", map[string]any{}, nil); err != nil {
		f.t.Fatalf("server.status (grant): %v", err)
	}
}

func (f *chFixture) open(c *client.Client, kind, ref string) *client.Channel {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, wait)
	defer cancel()
	ch, err := c.OpenChannel(ctx, kind, ref)
	if err != nil {
		f.t.Fatalf("OpenChannel(%s): %v", kind, err)
	}
	return ch
}

// raw connects the device with a frame-level driver.
func (f *chFixture) raw() *appConn {
	f.t.Helper()
	c, _, err := websocket.Dial(f.ctx, f.url, nil)
	if err != nil {
		f.t.Fatalf("dial: %v", err)
	}
	c.SetReadLimit(1 << 20)
	f.t.Cleanup(func() { _ = c.CloseNow() })
	ini, err := noise.NewInitiator(noise.InitiatorConfig{Static: f.dev.key, ServerStatic: f.server.Public, ServerID: f.serverID, DeviceID: f.dev.id, App: app})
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
	_, m2, err := c.Read(ctx)
	if err != nil {
		f.t.Fatalf("message 2: %v", err)
	}
	s, err := ini.ReadMessage2(m2)
	if err != nil {
		f.t.Fatalf("ReadMessage2: %v", err)
	}
	return &appConn{t: f.t, c: c, s: s}
}

// chFrames reads every later frame of a into the returned channel. A cancelled
// websocket read closes the socket, so timeouts are taken on this channel instead.
func chFrames(a *appConn) chan frame.Frame {
	out := make(chan frame.Frame, 1024)
	go func() {
		defer close(out)
		for {
			_, msg, err := a.c.Read(context.Background())
			if err != nil {
				return
			}
			pt, err := a.s.Open(msg)
			if err != nil {
				return
			}
			fr, err := frame.Decode(pt)
			if err != nil {
				return
			}
			out <- fr
		}
	}()
	return out
}

// chNoFrameOn fails when any frame arrives on channel ch within d.
func chNoFrameOn(t *testing.T, frames chan frame.Frame, ch uint32, d time.Duration, what string) {
	t.Helper()
	deadline := time.After(d)
	for {
		select {
		case fr, ok := <-frames:
			if !ok {
				t.Fatalf("%s: connection ended", what)
			}
			if fr.Channel == ch {
				t.Fatalf("%s: got frame type %#x on channel %d, want none", what, fr.Type, ch)
			}
		case <-deadline:
			return
		}
	}
}

func chNextOn(t *testing.T, frames chan frame.Frame, ch uint32, what string) frame.Frame {
	t.Helper()
	deadline := time.After(wait)
	for {
		select {
		case fr, ok := <-frames:
			if !ok {
				t.Fatalf("%s: connection ended", what)
			}
			if fr.Channel == ch {
				return fr
			}
		case <-deadline:
			t.Fatalf("%s: no frame on channel %d", what, ch)
		}
	}
}

func chPattern(n int, seed byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7) + seed
	}
	return b
}

// chEcho writes back every byte it reads and closes its direction after the peer's.
func chEcho(_ context.Context, ch *conn.ServerChannel) {
	buf := make([]byte, 4096)
	for {
		n, err := ch.Read(buf)
		if n > 0 {
			if _, werr := ch.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			break
		}
	}
	_ = ch.Close()
}

// chReadN reads exactly n bytes from the client channel.
func chReadN(t *testing.T, ch *client.Channel, n int) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	var out []byte
	for len(out) < n {
		p, err := ch.Read(ctx)
		if err != nil {
			t.Fatalf("client read after %d of %d bytes: %v", len(out), n, err)
		}
		out = append(out, p...)
	}
	if len(out) != n {
		t.Fatalf("client read %d bytes, want %d", len(out), n)
	}
	return out
}

// chEnd reads the client channel until it ends and returns why; data is a failure.
func chEnd(t *testing.T, ch *client.Channel, what string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	for {
		p, err := ch.Read(ctx)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("%s: channel did not end", what)
			}
			return err
		}
		if len(p) > 0 {
			t.Fatalf("%s: got %d more bytes, want the end", what, len(p))
		}
	}
}

func chWrite(t *testing.T, ch *client.Channel, p []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if err := ch.Write(ctx, p); err != nil {
		t.Fatalf("client write: %v", err)
	}
}

// chSettle waits until v stops growing for chQuiet and returns its value.
func chSettle(v *atomic.Int64) int64 {
	last, since := v.Load(), time.Now()
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		if n := v.Load(); n != last {
			last, since = n, time.Now()
			continue
		}
		if time.Since(since) >= chQuiet {
			break
		}
	}
	return last
}

func TestF02_B_handleChannelOnePerListedKind(t *testing.T) {
	reg := conn.NewRegistry(nil)
	if err := reg.HandleChannel("terminal", chEcho); err != nil {
		t.Fatalf("first terminal handler: %v", err)
	}
	if err := reg.HandleChannel("terminal", chEcho); err == nil {
		t.Error("a second handler for terminal was accepted, want an error")
	}
	if err := reg.HandleChannel("log", chEcho); err != nil {
		t.Errorf("handler for the listed kind log: %v", err)
	}
	for _, kind := range []string{"bogus", "", "Terminal"} {
		if err := reg.HandleChannel(kind, chEcho); err == nil {
			t.Errorf("handler for unlisted kind %q was accepted, want an error", kind)
		}
	}
}

func TestF02_B_echoRoundTripThroughChannelHandler(t *testing.T) {
	f := newChFixture(t)
	f.handle("terminal", chEcho)
	c := f.dial()
	ref := f.ref()
	f.grant(c, "terminal", ref)
	ch := f.open(c, "terminal", ref)
	chWrite(t, ch, []byte("hello"))
	if got := chReadN(t, ch, 5); string(got) != "hello" {
		t.Fatalf("echo %q, want %q", got, "hello")
	}
	if err := ch.Close(); err != nil {
		t.Fatalf("client Close: %v", err)
	}
	if err := chEnd(t, ch, "after both closed"); !errors.Is(err, io.EOF) {
		t.Fatalf("channel ended with %v, want io.EOF (handler closed after the peer)", err)
	}
	f.log.AssertNoSecrets(t)
}

func TestF02_B_handlerSeesKindRefAndConnectionContext(t *testing.T) {
	f := newChFixture(t)
	second := f.ref()
	type seen struct {
		kind, ref string
		linkOK    bool
		grantErr  error
	}
	got := make(chan seen, 2)
	f.handle("terminal", func(ctx context.Context, ch *conn.ServerChannel) {
		_, ok := conn.LinkOf(ctx)
		s := seen{kind: ch.Kind(), ref: ch.Ref(), linkOK: ok}
		if ch.Ref() != second {
			s.grantErr = conn.Grant(ctx, "terminal", second) // per-connection lookups work here
		}
		got <- s
		chEcho(ctx, ch)
	})
	c := f.dial()
	first := f.ref()
	f.grant(c, "terminal", first)
	f.open(c, "terminal", first)
	s := recv(t, got, "first handler")
	if s.kind != "terminal" || s.ref != first {
		t.Fatalf("handler saw kind %q ref %q, want terminal %s", s.kind, s.ref, first)
	}
	if !s.linkOK {
		t.Fatal("conn.LinkOf on the handler context: false, want the connection's link")
	}
	if s.grantErr != nil {
		t.Fatalf("conn.Grant on the handler context: %v", s.grantErr)
	}
	ch2 := f.open(c, "terminal", second) // granted by the first handler on this connection
	chWrite(t, ch2, []byte("x"))
	if b := chReadN(t, ch2, 1); string(b) != "x" {
		t.Fatalf("echo on the channel granted by a handler: %q", b)
	}
}

func TestF02_B_openWithoutGrantResetNoHandler(t *testing.T) {
	f := newChFixture(t)
	var calls atomic.Int32
	f.handle("terminal", func(ctx context.Context, ch *conn.ServerChannel) { calls.Add(1); chEcho(ctx, ch) })
	c := f.dial()
	ch := f.open(c, "terminal", f.ref())
	if err := chEnd(t, ch, "ungranted OPEN"); !errors.Is(err, client.ErrChannelReset) {
		t.Fatalf("ungranted OPEN ended with %v, want a RESET", err)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("handler ran %d times for an ungranted OPEN, want 0", n)
	}
}

func TestF02_B_secondOpenOnUsedGrantReset(t *testing.T) {
	f := newChFixture(t)
	var calls atomic.Int32
	f.handle("terminal", func(ctx context.Context, ch *conn.ServerChannel) { calls.Add(1); chEcho(ctx, ch) })
	c := f.dial()
	ref := f.ref()
	f.grant(c, "terminal", ref)
	first := f.open(c, "terminal", ref)
	chWrite(t, first, []byte("a"))
	chReadN(t, first, 1)
	again := f.open(c, "terminal", ref)
	if err := chEnd(t, again, "second OPEN of one grant"); !errors.Is(err, client.ErrChannelReset) {
		t.Fatalf("second OPEN ended with %v, want a RESET", err)
	}
	chWrite(t, first, []byte("b"))
	if b := chReadN(t, first, 1); string(b) != "b" {
		t.Fatalf("first channel after the refused OPEN echoed %q", b)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("handler ran %d times, want 1", n)
	}
}

func TestF02_B_dataArrivesInOrder(t *testing.T) {
	f := newChFixture(t)
	got := make(chan []byte, 1)
	f.handle("terminal", func(_ context.Context, ch *conn.ServerChannel) {
		b, _ := io.ReadAll(ch)
		got <- b
		_ = ch.Close()
	})
	c := f.dial()
	ref := f.ref()
	f.grant(c, "terminal", ref)
	ch := f.open(c, "terminal", ref)
	var want []byte
	for i := range 200 {
		p := fmt.Appendf(nil, "chunk-%03d|", i)
		want = append(want, p...)
		chWrite(t, ch, p)
	}
	if err := ch.Close(); err != nil {
		t.Fatal(err)
	}
	if b := recv(t, got, "handler bytes"); !bytes.Equal(b, want) {
		t.Fatalf("handler read %d bytes not equal to the %d written in order", len(b), len(want))
	}
}

func TestF02_A2_handlerWriteToSlowReaderBoundedByCredit(t *testing.T) {
	f := newChFixture(t)
	payload := chPattern(chMiB, 3)
	done := make(chan error, 1)
	f.handle("terminal", func(_ context.Context, ch *conn.ServerChannel) {
		n, err := ch.Write(payload)
		if err == nil && n != len(payload) {
			err = fmt.Errorf("short write %d", n)
		}
		done <- err
		_ = ch.Close()
	})
	c := f.dial()
	ref := f.ref()
	f.grant(c, "terminal", ref)
	base := f.bytes.out.Load()
	ch := f.open(c, "terminal", ref)
	sent := chSettle(&f.bytes.out) - base
	if sent < chCredit || sent > chCredit+chSlack {
		t.Fatalf("server wrote %d bytes to a reader that returned no credit, want the %d-byte window (+%d overhead at most)", sent, chCredit, chSlack)
	}
	select {
	case err := <-done:
		t.Fatalf("handler Write of 1 MiB returned (%v) while the peer's credit was exhausted, want it blocked", err)
	default:
	}
	if got := chReadN(t, ch, chMiB); !bytes.Equal(got, payload) {
		t.Fatal("client received the 1 MiB out of order or altered")
	}
	if err := recv(t, done, "handler Write"); err != nil {
		t.Fatalf("handler Write: %v", err)
	}
	if err := chEnd(t, ch, "after the write"); !errors.Is(err, io.EOF) {
		t.Fatalf("channel ended with %v, want io.EOF", err)
	}
}

func TestF02_A2_clientWriteToSlowHandlerStopsAtCreditWindow(t *testing.T) {
	f := newChFixture(t)
	gate := make(chan struct{})
	got := make(chan []byte, 1)
	f.handle("terminal", func(ctx context.Context, ch *conn.ServerChannel) {
		select {
		case <-gate:
		case <-ctx.Done():
			return
		}
		b, _ := io.ReadAll(ch)
		got <- b
		_ = ch.Close()
	})
	c := f.dial()
	ref := f.ref()
	f.grant(c, "terminal", ref)
	base := f.bytes.in.Load()
	ch := f.open(c, "terminal", ref)
	payload := chPattern(chMiB, 9)
	chWrite(t, ch, payload)
	if err := ch.Close(); err != nil {
		t.Fatal(err)
	}
	recvd := chSettle(&f.bytes.in) - base
	if recvd < chCredit || recvd > chCredit+chSlack {
		t.Fatalf("server received %d bytes while its handler read nothing, want the %d-byte window (+%d overhead at most)", recvd, chCredit, chSlack)
	}
	close(gate)
	if b := recv(t, got, "handler bytes"); !bytes.Equal(b, payload) {
		t.Fatalf("handler read %d bytes, want the 1 MiB in order", len(b))
	}
}

func TestF02_A2_windowOnlyAfterReadConsumed(t *testing.T) {
	f := newChFixture(t)
	step1, step2 := make(chan struct{}), make(chan struct{})
	f.handle("terminal", func(ctx context.Context, ch *conn.ServerChannel) {
		buf := make([]byte, 32768)
		for _, step := range []chan struct{}{step1, step2} {
			select {
			case <-step:
			case <-ctx.Done():
				return
			}
			if _, err := io.ReadFull(ch, buf); err != nil {
				return
			}
		}
		<-ctx.Done()
	})
	a := f.raw()
	ref := f.ref()
	f.queue("terminal", ref)
	a.mustCall("server.status", "{}")
	frames := chFrames(a)
	a.open(1, "terminal", ref)
	for i := range 4 {
		a.send(frame.Frame{Type: frame.TypeData, Channel: 1, Payload: bytes.Repeat([]byte{byte('a' + i)}, 16384)})
	}
	chNoFrameOn(t, frames, 1, chQuiet, "65536 bytes received, none read")
	close(step1)
	chNoFrameOn(t, frames, 1, chQuiet, "32768 bytes read")
	close(step2)
	w := chNextOn(t, frames, 1, "65536 bytes read")
	if w.Type != frame.TypeWindow || len(w.Payload) != 4 {
		t.Fatalf("got frame type %#x with %d payload bytes, want a WINDOW", w.Type, len(w.Payload))
	}
	if inc := binary.BigEndian.Uint32(w.Payload); inc != 65536 {
		t.Fatalf("WINDOW returned %d bytes, want the 65536 consumed", inc)
	}
}

func TestF02_B_peerCloseEOFAfterBufferedBytes(t *testing.T) {
	f := newChFixture(t)
	gate := make(chan struct{})
	type result struct {
		data     []byte
		readErr  error
		afterN   int
		afterErr error
	}
	got := make(chan result, 1)
	f.handle("terminal", func(ctx context.Context, ch *conn.ServerChannel) {
		<-gate
		var r result
		r.data, r.readErr = io.ReadAll(ch)
		r.afterN, r.afterErr = ch.Read(make([]byte, 8))
		got <- r
		_, _ = ch.Write([]byte("ok")) // the server's direction stays open after the peer's CLOSE
		_ = ch.Close()
	})
	c := f.dial()
	ref := f.ref()
	f.grant(c, "terminal", ref)
	ch := f.open(c, "terminal", ref)
	chWrite(t, ch, []byte("abc"))
	chWrite(t, ch, []byte("def"))
	if err := ch.Close(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(chQuiet) // the CLOSE is in before the handler reads
	close(gate)
	r := recv(t, got, "handler reads")
	if r.readErr != nil || string(r.data) != "abcdef" {
		t.Fatalf("ReadAll after the peer's CLOSE: %q, %v; want \"abcdef\" then io.EOF", r.data, r.readErr)
	}
	if r.afterN != 0 || !errors.Is(r.afterErr, io.EOF) {
		t.Fatalf("Read after the drain: %d, %v; want 0, io.EOF", r.afterN, r.afterErr)
	}
	if b := chReadN(t, ch, 2); string(b) != "ok" {
		t.Fatalf("half-closed channel carried %q, want \"ok\"", b)
	}
	if err := chEnd(t, ch, "after the handler closed"); !errors.Is(err, io.EOF) {
		t.Fatalf("channel ended with %v, want io.EOF", err)
	}
}

func TestF02_B_peerResetTypedErrorAndContextCancelled(t *testing.T) {
	f := newChFixture(t)
	type result struct {
		readErr, writeErr error
		cancelled         bool
	}
	got := make(chan result, 1)
	f.handle("terminal", func(ctx context.Context, ch *conn.ServerChannel) {
		var r result
		buf := make([]byte, 64)
		for {
			if _, err := ch.Read(buf); err != nil {
				r.readErr = err
				break
			}
		}
		select {
		case <-ctx.Done():
			r.cancelled = true
		case <-time.After(wait):
		}
		_, r.writeErr = ch.Write([]byte("late"))
		got <- r
	})
	a := f.raw()
	ref := f.ref()
	f.queue("terminal", ref)
	a.mustCall("server.status", "{}")
	a.open(1, "terminal", ref)
	a.send(frame.Frame{Type: frame.TypeData, Channel: 1, Payload: []byte("x")})
	a.send(frame.Frame{Type: frame.TypeReset, Channel: 1})
	r := recv(t, got, "handler after RESET")
	if !errors.Is(r.readErr, conn.ErrChannelReset) {
		t.Fatalf("Read after the peer's RESET: %v, want conn.ErrChannelReset", r.readErr)
	}
	if !r.cancelled {
		t.Fatal("handler context not cancelled after the channel was reset")
	}
	if r.writeErr == nil {
		t.Fatal("Write on a reset channel succeeded, want an error")
	}
	if out := a.mustCall("server.status", "{}"); out.Error != nil {
		t.Fatal("connection stopped serving after a channel RESET")
	}
}

func TestF02_B_manyConcurrentChannelsOneConnection(t *testing.T) {
	f := newChFixture(t)
	f.handle("terminal", chEcho)
	c := f.dial()
	const n, size = 16, 64 * 1024
	refs := make([]string, n)
	for i := range refs {
		refs[i] = f.ref()
	}
	f.grant(c, "terminal", refs...)
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i, ref := range refs {
		ch := f.open(c, "terminal", ref)
		want := chPattern(size, byte(i))
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), wait)
			defer cancel()
			if err := ch.Write(ctx, want); err != nil {
				errs <- err
				return
			}
			_ = ch.Close()
			var got []byte
			for len(got) < size {
				p, err := ch.Read(ctx)
				if err != nil {
					errs <- fmt.Errorf("channel %d: read after %d bytes: %w", i, len(got), err)
					return
				}
				got = append(got, p...)
			}
			if !bytes.Equal(got, want) {
				errs <- fmt.Errorf("channel %d: echo differs", i)
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestF02_B_connectionEndEndsEveryHandlerNoLeak(t *testing.T) {
	f := newChFixture(t)
	baseline := runtime.NumGoroutine()
	big := chPattern(chMiB, 1)
	writers := map[string]bool{}
	var refs []string
	for i := range 6 {
		r := f.ref()
		refs = append(refs, r)
		writers[r] = i%2 == 0
	}
	started := make(chan struct{}, len(refs))
	ended := make(chan string, len(refs))
	f.handle("terminal", func(ctx context.Context, ch *conn.ServerChannel) {
		started <- struct{}{}
		var err error
		if writers[ch.Ref()] {
			_, err = ch.Write(big) // blocks: the client never returns credit
		} else {
			_, err = ch.Read(make([]byte, 16)) // blocks: the client never sends
		}
		if err == nil || errors.Is(err, io.EOF) {
			ended <- fmt.Sprintf("blocked call ended with %v, want a connection error", err)
			return
		}
		select {
		case <-ctx.Done():
			ended <- ""
		case <-time.After(wait):
			ended <- "handler context not cancelled after the connection ended"
		}
	})
	c := f.dial()
	f.grant(c, "terminal", refs...)
	for _, r := range refs {
		f.open(c, "terminal", r)
	}
	for range refs {
		recv(t, started, "handler start")
	}
	time.Sleep(chQuiet) // writers have used the window and are blocked
	if err := c.Close(); err != nil {
		t.Fatalf("client Close: %v", err)
	}
	for range refs {
		if msg := recv(t, ended, "handler end"); msg != "" {
			t.Error(msg)
		}
	}
	recv(t, f.served, "Serve return")
	deadline := time.Now().Add(wait)
	for runtime.NumGoroutine() > baseline {
		if time.Now().After(deadline) {
			var b strings.Builder
			_ = pprof.Lookup("goroutine").WriteTo(&b, 1)
			t.Fatalf("%d goroutines after the connection ended, baseline %d:\n%s", runtime.NumGoroutine(), baseline, b.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestF02_A5_handlerPanicResetsOnlyItsChannel(t *testing.T) {
	f := newChFixture(t)
	bad, good := f.ref(), f.ref()
	secret := f.sec.Add(t, "payload bytes in a panic", "panic-payload-"+f.ref())
	f.handle("terminal", func(ctx context.Context, ch *conn.ServerChannel) {
		if ch.Ref() == bad {
			buf := make([]byte, 128)
			n, _ := ch.Read(buf)
			panic(string(buf[:n]))
		}
		chEcho(ctx, ch)
	})
	c := f.dial()
	f.grant(c, "terminal", bad, good)
	g := f.open(c, "terminal", good)
	b := f.open(c, "terminal", bad)
	chWrite(t, b, []byte(secret))
	if err := chEnd(t, b, "panicking handler"); !errors.Is(err, client.ErrChannelReset) {
		t.Fatalf("channel of a panicking handler ended with %v, want a RESET", err)
	}
	chWrite(t, g, []byte("still"))
	if got := chReadN(t, g, 5); string(got) != "still" {
		t.Fatalf("other channel echoed %q after the panic", got)
	}
	f.grant(c, "terminal") // channel 0 still answers
	select {
	case err := <-f.served:
		t.Fatalf("Serve returned after a handler panic: %v", err)
	default:
	}
	f.log.AssertNoSecrets(t)
}

func TestF02_B_grantedKindWithoutHandlerReset(t *testing.T) {
	f := newChFixture(t)
	f.handle("terminal", chEcho)
	c := f.dial()
	ref := f.ref()
	f.grant(c, "log", ref)
	ch := f.open(c, "log", ref)
	if err := chEnd(t, ch, "OPEN of a kind with no handler"); !errors.Is(err, client.ErrChannelReset) {
		t.Fatalf("OPEN of a granted kind with no handler ended with %v, want a RESET", err)
	}
	f.grant(c, "terminal") // the connection keeps serving
}
