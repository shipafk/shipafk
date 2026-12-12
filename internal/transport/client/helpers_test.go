package client_test

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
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
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/frame"
	"github.com/shipafk/shipafk/internal/transport/mux"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

const (
	wait   = 5 * time.Second
	devID  = "01J9ZX3K8Q4V7M2N5B6C1D0E8F"
	termID = "01J9ZX3K8Q4V7M2N5B6C1D0E9G"
	sessID = "01J9ZX3K8Q4V7M2N5B6C1D0EAH"
)

func keypair(t *testing.T) noise.Keypair {
	t.Helper()
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("X25519 key: %v", err)
	}
	return noise.Keypair{Private: k.Bytes(), Public: k.PublicKey().Bytes()}
}

// pairToken returns a fresh token in the handshake.init pattern (ULID "." base32).
func pairToken(t *testing.T) string {
	t.Helper()
	const alpha = "abcdefghijklmnopqrstuvwxyz234567"
	b := make([]byte, 26)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("rand: %v", err)
	}
	for i := range b {
		b[i] = alpha[int(b[i])%len(alpha)]
	}
	return devID + "." + string(b)
}

// stubServer is a real loopback WebSocket server running the committed Noise responder
// and the mux, with a synthetic session.event seq stream, a stub terminal.attach whose
// channel replays fixed bytes, and session.events backfill after a seq.
type stubServer struct {
	t        *testing.T
	key      noise.Keypair
	serverID string
	device   noise.Keypair
	resp     *conn.Responder
	url      string
	addr     string
	ctx      context.Context
	replay   []byte

	mu       sync.Mutex
	conns    map[*srvConn]bool
	head     int64
	attaches int // terminal.attach with replay:true
	redeemed map[string]bool
	redeems  int
	requests []json.RawMessage

	emu      sync.Mutex // orders emits across connections
	holdSeen chan struct{}
	release  chan struct{}
	wg       sync.WaitGroup
}

func (s *stubServer) LookupNoiseKey(_ context.Context, pub []byte) (noise.Device, bool, error) {
	if string(pub) == string(s.device.Public) {
		return noise.Device{ID: devID}, true, nil
	}
	return noise.Device{}, false, nil
}

func (s *stubServer) Redeem(_ context.Context, token string) (noise.RejectCode, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.redeems++
	if s.redeemed[token] {
		return noise.CodePairTokenInvalid, nil
	}
	s.redeemed[token] = true
	return "", nil
}

func newStubServer(t *testing.T) *stubServer {
	t.Helper()
	id, err := identity.Generate()
	if err != nil {
		t.Fatalf("identity: %v", err)
	}
	s := &stubServer{
		t: t, key: keypair(t), serverID: id.ID(), device: keypair(t),
		replay:   []byte("replayed terminal output\r\n$ "),
		conns:    map[*srvConn]bool{},
		redeemed: map[string]bool{},
		holdSeen: make(chan struct{}, 16),
		release:  make(chan struct{}),
	}
	nr, err := noise.NewResponder(noise.ResponderConfig{
		Static: s.key, ServerID: s.serverID, Devices: s, Tokens: s, Clock: clock.Real{},
	})
	if err != nil {
		t.Fatalf("noise.NewResponder: %v", err)
	}
	s.resp, err = conn.NewResponder(conn.ResponderConfig{Noise: nr, Clock: clock.Real{}})
	if err != nil {
		t.Fatalf("conn.NewResponder: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.ctx = ctx
	hs := httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(func() {
		cancel()
		hs.Close()
		s.wg.Wait()
	})
	s.addr = strings.TrimPrefix(hs.URL, "http://")
	s.url = "ws://" + s.addr + "/v1/client"
	return s
}

func (s *stubServer) serve(w http.ResponseWriter, r *http.Request) {
	s.wg.Add(1)
	defer s.wg.Done()
	sock, err := conn.Accept(w, r)
	if err != nil {
		return
	}
	sc, err := s.resp.Handshake(s.ctx, sock, conn.LinkDirect)
	if err != nil {
		return
	}
	g := conn.NewGrants()
	c := &srvConn{s: s, sc: sc, grants: g, pairing: sc.Session().DeviceID == "",
		mux: mux.New(mux.Config{Side: mux.Server, Grants: g})}
	s.mu.Lock()
	s.conns[c] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
		_ = sc.Close()
	}()
	c.run(s.ctx)
}

// live is the number of server-side connections whose socket is still open.
func (s *stubServer) live() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

func (s *stubServer) headSeq() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.head
}

func eventJSON(seq int64) json.RawMessage {
	b, _ := json.Marshal(map[string]any{
		"session_id": sessID, "seq": seq, "ts": 1765000000000 + seq, "kind": "text",
		"payload": map[string]any{"text": "event"},
	})
	return b
}

// emit appends the next seq and pushes it as session.event to every live device
// connection, including old ones whose app side has gone (their bytes are lost).
func (s *stubServer) emit() int64 {
	s.emu.Lock()
	defer s.emu.Unlock()
	s.mu.Lock()
	s.head++
	seq := s.head
	var to []*srvConn
	for c := range s.conns {
		if !c.pairing {
			to = append(to, c)
		}
	}
	s.mu.Unlock()
	msg, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "session.event", "params": eventJSON(seq)})
	for _, c := range to {
		c.send(0, msg)
	}
	return seq
}

type srvConn struct {
	s       *stubServer
	sc      *conn.Secure
	grants  *conn.Grants
	pairing bool
	wmu     sync.Mutex // guards mux and socket writes
	mux     *mux.Mux
}

func (c *srvConn) flushLocked(ctx context.Context) {
	for {
		f, ok := c.mux.Next()
		if !ok {
			return
		}
		pt, err := frame.Encode(f)
		if err != nil {
			return
		}
		if c.sc.WriteFrame(ctx, pt) != nil {
			return
		}
		c.mux.Sent(f)
	}
}

func (c *srvConn) send(ch uint32, p []byte) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.mux.Send(ch, p) == nil {
		c.flushLocked(c.s.ctx)
	}
}

func (c *srvConn) run(ctx context.Context) {
	var hwg sync.WaitGroup
	defer hwg.Wait()
	for {
		pt, err := c.sc.ReadFrame(ctx)
		if err != nil {
			return
		}
		c.wmu.Lock()
		ev, err := c.mux.Receive(pt)
		c.flushLocked(ctx)
		c.wmu.Unlock()
		if err != nil {
			return
		}
		switch ev.Type {
		case mux.EventControl:
			msg := ev.Payload
			hwg.Go(func() { c.handle(ctx, msg) })
		case mux.EventOpened:
			if ev.Kind == "terminal" {
				c.send(ev.Channel, c.s.replay)
			}
		case mux.EventData:
			c.wmu.Lock()
			_ = c.mux.Consumed(ev.Channel, len(ev.Payload))
			c.flushLocked(ctx)
			c.wmu.Unlock()
		}
	}
}

type request struct {
	ID     *int64          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Proof  json.RawMessage `json:"proof"`
}

func (c *srvConn) handle(ctx context.Context, msg []byte) {
	var req request
	if json.Unmarshal(msg, &req) != nil || req.ID == nil {
		return
	}
	c.s.mu.Lock()
	c.s.requests = append(c.s.requests, append(json.RawMessage(nil), msg...))
	c.s.mu.Unlock()
	var result any
	switch req.Method {
	case "echo":
		result = req.Params
	case "hold":
		c.s.holdSeen <- struct{}{}
		select {
		case <-c.s.release:
		case <-ctx.Done():
			return
		}
		result = map[string]bool{"held": true}
	case "pair.whoami":
		result = map[string]bool{"pairing": c.pairing}
	case "terminal.attach":
		var p struct {
			TerminalID string `json:"terminal_id"`
			Replay     bool   `json:"replay"`
		}
		_ = json.Unmarshal(req.Params, &p)
		c.grants.Add("terminal", p.TerminalID)
		c.s.mu.Lock()
		if p.Replay && p.TerminalID == termID {
			c.s.attaches++
		}
		c.s.mu.Unlock()
		result = map[string]int{"replay_bytes": len(c.s.replay)}
	case "session.events":
		var p struct {
			AfterSeq int64 `json:"after_seq"`
		}
		_ = json.Unmarshal(req.Params, &p)
		c.s.emit() // a live event the backfill also carries: the app must dedupe
		c.s.mu.Lock()
		head := c.s.head
		c.s.mu.Unlock()
		evs := []json.RawMessage{}
		for q := p.AfterSeq + 1; q <= head; q++ {
			evs = append(evs, eventJSON(q))
		}
		result = map[string]any{"events": evs, "last_seq": head}
	default:
		out, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": *req.ID, "error": map[string]any{
			"code": -32601, "message": "You cannot do this.", "data": map[string]string{"code": "permission_denied"}}})
		c.send(0, out)
		return
	}
	out, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": *req.ID, "result": result})
	c.send(0, out)
}

// proxy forwards loopback TCP to the server. dropAll cuts every app-side connection
// while the server side lingers open, as after a network change.
type proxy struct {
	ln       net.Listener
	upstream string
	mu       sync.Mutex
	app      []net.Conn
	srv      []net.Conn
	wg       sync.WaitGroup
}

func newProxy(t *testing.T, upstream string) *proxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	p := &proxy{ln: ln, upstream: upstream}
	p.wg.Go(p.accept)
	t.Cleanup(p.close)
	return p
}

func (p *proxy) url() string { return "ws://" + p.ln.Addr().String() + "/v1/client" }

func (p *proxy) accept() {
	for {
		a, err := p.ln.Accept()
		if err != nil {
			return
		}
		s, err := net.Dial("tcp", p.upstream)
		if err != nil {
			_ = a.Close()
			continue
		}
		p.mu.Lock()
		p.app, p.srv = append(p.app, a), append(p.srv, s)
		p.mu.Unlock()
		p.wg.Go(func() { _, _ = io.Copy(s, a) })
		p.wg.Go(func() {
			_, _ = io.Copy(a, s)
			_, _ = io.Copy(io.Discard, s) // the app side is gone: the server side lingers
		})
	}
}

func (p *proxy) dropAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, a := range p.app {
		_ = a.Close()
	}
	p.app = nil
}

func (p *proxy) close() {
	_ = p.ln.Close()
	p.mu.Lock()
	for _, c := range append(p.app, p.srv...) {
		_ = c.Close()
	}
	p.mu.Unlock()
	p.wg.Wait()
}

// netDialer is the test Dialer: it fails while the network is down and counts attempts.
type netDialer struct {
	down  atomic.Bool
	calls atomic.Int32
	ok    atomic.Int32
}

func (d *netDialer) Dial(ctx context.Context, url string) (*conn.Socket, conn.Link, error) {
	d.calls.Add(1)
	if d.down.Load() {
		return nil, 0, errors.New("network down")
	}
	s, err := conn.Dial(ctx, url, nil)
	if err != nil {
		return nil, 0, err
	}
	d.ok.Add(1)
	return s, conn.LinkDirect, nil
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func recv[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(wait):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

// newRawServer serves fn on a bare WebSocket (no responder) and returns its ws URL.
func newRawServer(t *testing.T, fn func(c *websocket.Conn)) string {
	t.Helper()
	var wg sync.WaitGroup
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wg.Add(1)
		defer wg.Done()
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		fn(c)
	}))
	t.Cleanup(func() {
		hs.Close()
		wg.Wait()
	})
	return "ws://" + strings.TrimPrefix(hs.URL, "http://") + "/v1/client"
}
