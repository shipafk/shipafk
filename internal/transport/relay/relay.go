// Package relay is the blind WebSocket relay between apps and daemons (SPEC 6.1, F-03,
// PROTOCOL.md section 10). It authenticates a daemon's control socket by an Ed25519
// challenge over the server_id's signing key, announces waiting apps on it and joins each
// app to the daemon's accept socket. After that it copies binary messages it cannot read.
// It keeps no state beyond the open sockets and, in memory, the rate limits and monthly
// byte counts of F-03 (limits.go).
package relay

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/id"
	"github.com/shipafk/shipafk/internal/identity"
)

const (
	maxMessage     = 65535            // largest pipe message (PROTOCOL.md section 5)
	maxAuthMessage = 1024             // relay.auth is under 200 bytes; nothing larger is read before a pipe joins
	maxPending     = 16               // waiting clients per server (RELAY-CONFIG)
	waitingTimeout = 30 * time.Second // a waiting client the daemon does not accept gets 4404 (RELAY-CONFIG)
	liveness       = 10 * time.Second // a control socket silent this long is dropped (RELAY-CONFIG)
	nonceSize      = 32

	statusOffline = websocket.StatusCode(4404) // PROTOCOL.md 10.2
)

// signPrefix starts the signed bytes of a relay round: "relay/1" and 0x00 (PROTOCOL.md 10.1).
var signPrefix = []byte("relay/1\x00")

// Config configures a relay Server. A nil Clock means clock.Real; a nil Logger means
// slog.Default().
type Config struct {
	Clock  clock.Clock
	Logger *slog.Logger
	Limits Limits
}

// Server is the relay's HTTP handler. One mutex guards all routing state; it is held only
// for map updates, never across network I/O.
type Server struct {
	clk clock.Clock
	log *slog.Logger
	ids *id.Generator
	mux *http.ServeMux

	lim      Limits
	usage    Usage
	attempts *limiter // client attempts by address and server_id

	mu       sync.Mutex
	controls map[string]*control // the current control socket per server_id
	waiting  map[string]*pipe    // clients no daemon has accepted yet, by conn id
}

// control is one authenticated control socket.
type control struct {
	serverID string
	ws       *websocket.Conn
	pipes    map[*pipe]struct{} // waiting and joined pipes announced on this socket
	pending  int                // how many of pipes are still waiting
	pace     bucket             // the throttle shared by all pipes of the server
	wake     chan struct{}      // makes tellUsage look before its next tick
}

// reporting is a Usage that reports to the control plane (report.go): it is told when a
// server connects, and tells when an answer changed a server's numbers.
type reporting interface {
	connected(serverID string)
	onAnswer(func(serverID string))
}

// pipe is one app connection, joined to a daemon accept socket once accepted. Fields other
// than order are guarded by Server.mu.
type pipe struct {
	conn   string
	ctl    *control
	app    *websocket.Conn
	daemon *websocket.Conn // nil while waiting
	timer  clock.Timer
	ended  bool
	done   chan struct{} // closed by end
	order  sync.Mutex    // held while waiting is sent, so connected cannot overtake it
}

// New returns a relay Server.
func New(cfg Config) *Server {
	s := &Server{
		clk:      cfg.Clock,
		log:      cfg.Logger,
		lim:      cfg.Limits,
		usage:    cfg.Limits.Usage,
		attempts: newLimiter(),
		controls: map[string]*control{},
		waiting:  map[string]*pipe{},
	}
	if s.clk == nil {
		s.clk = clock.Real{}
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	if s.usage == nil {
		s.usage = newMemUsage()
	}
	if r, ok := s.usage.(reporting); ok {
		r.onAnswer(func(sid string) {
			s.mu.Lock()
			c := s.controls[sid]
			s.mu.Unlock()
			if c != nil {
				c.wakeUp()
			}
		})
	}
	s.ids = id.NewGenerator(s.clk.Now)
	s.mux = http.NewServeMux()
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	s.mux.HandleFunc("GET /v1/server", s.serveControl)
	s.mux.HandleFunc("GET /v1/server/accept/{conn}", s.serveAccept)
	s.mux.HandleFunc("GET /v1/client/{server_id}", s.serveClient)
	return s
}

// ServeHTTP serves the relay endpoints (SPEC 6.1).
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

// serveControl runs GET /v1/server: the challenge round, then the socket stays registered
// for its server_id until it closes, is replaced or stops answering pings.
func (s *Server) serveControl(w http.ResponseWriter, r *http.Request) {
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(maxAuthMessage)
	sid, ok := s.authenticate(ws, "control")
	if !ok {
		return
	}
	c := &control{serverID: sid, ws: ws, pipes: map[*pipe]struct{}{}, wake: make(chan struct{}, 1)}
	s.mu.Lock()
	old := s.controls[sid]
	s.controls[sid] = c
	s.mu.Unlock()
	fp := identity.Fingerprint(sid)
	if old != nil {
		s.log.Info("relay: control socket replaced", "server", fp)
		go func() { _ = old.ws.Close(websocket.StatusNormalClosure, "replaced") }()
	}
	s.log.Info("relay: control socket up", "server", fp)

	stop := make(chan struct{})
	tick := s.clk.NewTicker(liveness / 2)
	go s.keepalive(ws, tick, stop)
	if r, ok := s.usage.(reporting); ok {
		r.connected(sid)
	}
	usageTick := s.clk.NewTicker(liveness / 2)
	told := make(chan struct{})
	go func() {
		defer close(told)
		s.tellUsage(c, usageTick, stop)
	}()
	for { // the daemon sends nothing here; reading answers pings and sees the close
		if _, _, err := ws.Read(context.Background()); err != nil {
			break
		}
	}
	close(stop)
	_ = ws.CloseNow()
	<-told

	s.mu.Lock()
	if s.controls[sid] == c {
		delete(s.controls, sid)
	}
	pipes := make([]*pipe, 0, len(c.pipes))
	for p := range c.pipes {
		pipes = append(pipes, p)
	}
	s.mu.Unlock()
	for _, p := range pipes { // pipes die with their control socket (RELAY-CONFIG)
		go s.end(p, statusOffline, "server offline", false)
	}
	s.log.Info("relay: control socket down", "server", fp, "pipes", len(pipes))
}

// keepalive pings the control socket every liveness/2 and drops it when a pong does not
// come back within liveness/2, so a dead daemon is gone within liveness.
func (s *Server) keepalive(ws *websocket.Conn, tick clock.Ticker, stop <-chan struct{}) {
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tick.C():
		}
		ctx, cancel := context.WithTimeout(context.Background(), liveness/2)
		err := ws.Ping(ctx)
		cancel()
		if err != nil {
			_ = ws.CloseNow()
			return
		}
	}
}

// serveAccept runs GET /v1/server/accept/{conn}: the same round, then the socket joins the
// waiting client conn if that client waits for the authenticated server; else 4404.
func (s *Server) serveAccept(w http.ResponseWriter, r *http.Request) {
	conn := r.PathValue("conn")
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(maxAuthMessage)
	sid, ok := s.authenticate(ws, "accept")
	if !ok {
		return
	}
	s.mu.Lock()
	p := s.waiting[conn]
	if p == nil || p.ctl.serverID != sid {
		s.mu.Unlock()
		_ = ws.Close(statusOffline, "no such client")
		return
	}
	delete(s.waiting, conn)
	p.ctl.pending--
	p.daemon = ws
	p.timer.Stop()
	s.mu.Unlock()

	ws.SetReadLimit(maxMessage)
	p.order.Lock()
	connected := map[string]any{"status": "connected"}
	if s.overAllowance(sid) { // the app learns it is throttled only here (PROTOCOL.md 10.2)
		connected["throttled"] = true
	}
	err = writeJSON(p.app, connected)
	p.order.Unlock()
	if err != nil {
		s.end(p, websocket.StatusGoingAway, "peer closed", false)
		return
	}
	s.forward(p, ws)
}

// serveClient runs GET /v1/client/{server_id}: 4404 at once without a control socket,
// else announce, waiting, and wait for the daemon's accept or the waiting timeout.
func (s *Server) serveClient(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("server_id")
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(maxMessage)
	addr := s.clientAddr(r)
	if s.refuse(ws, !s.attempts.take(attemptKey(addr, sid), s.clk.Now()), "client", addr, sid) {
		return
	}

	s.mu.Lock()
	c := s.controls[sid]
	if c == nil {
		s.mu.Unlock()
		_ = ws.Close(statusOffline, "server offline")
		return
	}
	if c.pending >= maxPending {
		s.mu.Unlock()
		_ = ws.Close(websocket.StatusTryAgainLater, "too many waiting clients")
		return
	}
	p := &pipe{conn: s.ids.Prefixed(id.PrefixConn), ctl: c, app: ws, done: make(chan struct{})}
	p.order.Lock()
	c.pipes[p] = struct{}{}
	c.pending++
	s.waiting[p.conn] = p
	p.timer = s.clk.AfterFunc(waitingTimeout, func() { s.end(p, statusOffline, "waiting timeout", true) })
	s.mu.Unlock()

	err = writeJSON(c.ws, map[string]string{"event": "client", "conn": p.conn})
	if err == nil {
		err = writeJSON(ws, map[string]string{"status": "waiting"})
	}
	p.order.Unlock()
	if err != nil {
		s.end(p, statusOffline, "server offline", false)
		return
	}
	s.forward(p, ws)
}

// forward copies binary messages from src to the other end of p until either end goes.
// A text message, or data from the app before a daemon accepted, ends the pipe.
func (s *Server) forward(p *pipe, src *websocket.Conn) {
	for {
		typ, data, err := src.Read(context.Background())
		if err != nil { // peer gone, over 65,535 bytes (the library closed it with 1009) or ended
			s.end(p, websocket.StatusGoingAway, "peer closed", false)
			return
		}
		if typ != websocket.MessageBinary {
			s.end(p, websocket.StatusUnsupportedData, "text message", false)
			return
		}
		s.mu.Lock()
		dst := p.daemon
		if src == p.daemon {
			dst = p.app
		}
		s.mu.Unlock()
		if dst == nil {
			s.end(p, websocket.StatusPolicyViolation, "data before connected", false)
			return
		}
		if !s.account(p, len(data)) { // counts the message and, over the allowance, paces it
			return
		}
		if err := dst.Write(context.Background(), websocket.MessageBinary, data); err != nil {
			s.end(p, websocket.StatusGoingAway, "peer closed", false)
			return
		}
	}
}

// end closes p once, both sockets with code. With ifWaiting it does nothing once a daemon
// has accepted (the waiting timer racing an accept).
func (s *Server) end(p *pipe, code websocket.StatusCode, reason string, ifWaiting bool) {
	s.mu.Lock()
	if p.ended || ifWaiting && p.daemon != nil {
		s.mu.Unlock()
		return
	}
	p.ended = true
	close(p.done)
	if p.daemon == nil {
		delete(s.waiting, p.conn)
		p.ctl.pending--
	}
	delete(p.ctl.pipes, p)
	p.timer.Stop()
	daemon := p.daemon
	s.mu.Unlock()

	s.log.Debug("relay: pipe closed", "server", identity.Fingerprint(p.ctl.serverID), "reason", reason)
	_ = p.app.Close(code, reason)
	if daemon != nil {
		_ = daemon.Close(code, reason)
	}
}

// authenticate runs one relay round (PROTOCOL.md 10.1) and returns the proven server_id.
// Any failure closes ws with 1008. The reply must arrive within liveness.
func (s *Server) authenticate(ws *websocket.Conn, endpoint string) (string, bool) {
	nonce := make([]byte, nonceSize)
	_, _ = rand.Read(nonce) // crypto/rand never fails (Go 1.24+)
	ctx, cancel := context.WithTimeout(context.Background(), liveness)
	defer cancel()
	sid, err := func() (string, error) {
		if err := ws.Write(ctx, websocket.MessageText, mustJSON(map[string]string{"nonce": b64(nonce)})); err != nil {
			return "", err
		}
		typ, msg, err := ws.Read(ctx)
		if err != nil {
			return "", err
		}
		if typ != websocket.MessageText {
			return "", errNotText
		}
		return verifyAuth(msg, nonce)
	}()
	if err != nil {
		s.log.Info("relay: authentication failed", "endpoint", endpoint, "reason", reasonOf(err))
		_ = ws.Close(websocket.StatusPolicyViolation, "authentication failed")
		return "", false
	}
	return sid, true
}

// The authentication failures. Fixed strings: safe to log.
var (
	errNotText   = errors.New("reply is not a text message")
	errMalformed = errors.New("reply is not a relay.auth object")
	errKey       = errors.New("server_id does not match pubkey")
	errSig       = errors.New("signature does not verify")
)

// reasonOf keeps library errors (which may quote peer input) out of the log.
func reasonOf(err error) string {
	for _, e := range []error{errNotText, errMalformed, errKey, errSig} {
		if errors.Is(err, e) {
			return e.Error()
		}
	}
	return "socket closed or timed out"
}

// verifyAuth checks a relay.auth reply against the nonce sent: pubkey is 32 bytes,
// server_id derives from it (PROTOCOL.md 2.2) and sig verifies over relay/1, 0x00, nonce.
func verifyAuth(msg, nonce []byte) (string, error) {
	var a struct {
		ServerID string `json:"server_id"`
		Pubkey   string `json:"pubkey"`
		Sig      string `json:"sig"`
	}
	dec := json.NewDecoder(bytes.NewReader(msg))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil || dec.More() {
		return "", errMalformed
	}
	pub, ok1 := unb64(a.Pubkey)
	sig, ok2 := unb64(a.Sig)
	if !ok1 || !ok2 || len(pub) != ed25519.PublicKeySize || len(sig) != ed25519.SignatureSize {
		return "", errMalformed
	}
	if identity.ServerID(pub) != a.ServerID {
		return "", errKey
	}
	if !ed25519.Verify(pub, append(append([]byte{}, signPrefix...), nonce...), sig) {
		return "", errSig
	}
	return a.ServerID, nil
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// unb64 accepts only canonical padded Base64 (PROTOCOL.md section 1): no whitespace,
// which the standard decoder would skip, and no stray padding bits.
func unb64(s string) ([]byte, bool) {
	b, err := base64.StdEncoding.DecodeString(s)
	return b, err == nil && b64(b) == s
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v) // a map of strings always marshals
	return b
}

// writeJSON sends one relay message, giving up after liveness.
func writeJSON(ws *websocket.Conn, v any) error {
	ctx, cancel := context.WithTimeout(context.Background(), liveness)
	defer cancel()
	return ws.Write(ctx, websocket.MessageText, mustJSON(v))
}

// refuse closes ws with 4429 when limited and reports it. Nothing is sent before the close.
func (s *Server) refuse(ws *websocket.Conn, limited bool, endpoint string, addr netip.Addr, serverID string) bool {
	if !limited {
		return false
	}
	s.log.Debug("relay: rate limited", "endpoint", endpoint, "net", netOf(addr), "server", identity.Fingerprint(serverID))
	_ = ws.Close(statusRateLimited, "rate limited")
	return true
}

// account counts a message of n bytes of p's server and, when the server was already over
// its allowance, waits until the server's throttle rate admits it. The message that crosses
// the allowance passes at full speed. It reports false when p ended while waiting.
func (s *Server) account(p *pipe, n int) bool {
	now := s.clk.Now()
	sid := p.ctl.serverID
	total := s.usage.Add(sid, now, int64(n))
	allowance := s.allowance(sid)
	if !s.lim.enforced(allowance) {
		return true
	}
	if total > allowance {
		p.ctl.wakeUp() // the daemon learns of a crossing at once
	}
	before := total - int64(n)
	if before <= allowance {
		if total > allowance {
			s.log.Info("relay: server over its allowance, throttling", "server", identity.Fingerprint(sid))
		}
		return true
	}
	wait := p.ctl.pace.reserve(now, n, int64(s.lim.ThrottleKbps)*125)
	if wait <= 0 {
		return true
	}
	t := s.clk.NewTimer(wait)
	defer t.Stop()
	select {
	case <-t.C():
		return true
	case <-p.done:
		return false
	}
}
