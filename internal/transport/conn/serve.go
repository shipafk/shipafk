package conn

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/transport/frame"
	"github.com/shipafk/shipafk/internal/transport/mux"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

// maxRequests bounds the requests of one connection inside handlers at once. The reader
// waits for a free slot, so a flooding peer is slowed down by its own socket.
const maxRequests = 16

// tickEvery is how often the mux keepalive runs (PING after 20 s, close after 45 s).
const tickEvery = time.Second

var (
	errServeConfig  = errors.New("conn: Serve needs a responder, a router and callers")
	errCallerLookup = errors.New("conn: caller lookup failed")
	errNotPairing   = errors.New("conn: not a pairing connection")
	errBlocked      = errors.New("conn: the server takes no new connections")
)

// Callers resolves the caller of an accepted device connection. The router reads the
// returned Caller on every request, so a role change or a revocation applies at once.
type Callers interface {
	Caller(ctx context.Context, deviceID string) (rpc.Caller, error)
}

// ServeConfig configures Serve. Responder is shared by every connection of the daemon
// (the pre-handshake cap is per Responder). A nil Logger means slog.Default().
type ServeConfig struct {
	Responder *Responder
	Router    *rpc.Router
	Callers   Callers
	Logger    *slog.Logger
}

// pairing is the principal of a connection that presented a pair_token: the router
// admits only pairing methods for it.
type pairing struct{}

func (pairing) Pairing() bool  { return true }
func (pairing) Role() rpc.Role { return 0 }
func (pairing) Revoked() bool  { return false }

// PairingKey returns the remote static Noise key of the pairing connection whose handler
// context is ctx, the key pair.complete stores as the new device's (PROTOCOL 3.7). False
// on a device connection, a promoted one, or outside a handler context.
func PairingKey(ctx context.Context) ([]byte, bool) {
	s, ok := servedFrom(ctx)
	if !ok || !s.pairing() {
		return nil, false
	}
	return bytes.Clone(s.sc.Session().RemoteStatic), true
}

// PairInvite returns the invite id of the pair token the pairing connection whose handler
// context is ctx redeemed in its handshake (the non-secret part before the dot), so
// pair.complete can bind the role, member and projects of that very invite. False on a
// device connection, a promoted one, or outside a handler context.
func PairInvite(ctx context.Context) (string, bool) {
	s, ok := servedFrom(ctx)
	if !ok || !s.pairing() {
		return "", false
	}
	id := s.sc.Session().PairInviteID
	return id, id != ""
}

// AppOf returns the app (platform, version, protocol) the peer announced in its handshake,
// on a pairing connection and on a device connection alike; false outside a handler context.
func AppOf(ctx context.Context) (noise.App, bool) {
	s, ok := servedFrom(ctx)
	if !ok {
		return noise.App{}, false
	}
	return s.sc.Session().App, true
}

// Promote turns the pairing connection whose handler context is ctx into the connection
// of deviceID, once pair.complete has stored that device: Callers resolves it and every
// request read afterwards runs as it (PROTOCOL 3.7). A connection is promoted at most once.
func Promote(ctx context.Context, deviceID string) error {
	s, ok := servedFrom(ctx)
	if !ok {
		return errNoConnection
	}
	if !s.pairing() {
		return errNotPairing
	}
	if deviceID == "" {
		return errCallerLookup
	}
	c, err := s.callers.Caller(ctx, deviceID)
	if err != nil || c == nil || c.DeviceID() != deviceID {
		return errCallerLookup
	}
	s.pmu.Lock()
	if _, ok := s.principal.(pairing); !ok {
		s.pmu.Unlock()
		return errNotPairing
	}
	s.principal = c
	s.pmu.Unlock()
	// closeIfRevoked: revoked between pair.complete's commit and now.
	if s.reg != nil && !s.reg.closeIfRevoked(s, c) {
		s.reg.connected(c.DeviceID())
	}
	return nil
}

// Serve runs one connection on an upgraded socket until it ends: handshake, secure
// transport, mux and the channel-0 JSON-RPC pump into the router. Cancelling ctx closes
// the connection. A rejected handshake returns its *noise.Reject. Nothing reaches the
// router before the handshake is accepted.
func Serve(ctx context.Context, sock *Socket, link Link, cfg ServeConfig) error {
	return serve(ctx, sock, link, cfg, nil)
}

// serve is Serve; a non-nil reg holds the connection from the accepted handshake until
// it has ended, so Serve never returns with the connection still registered.
func serve(ctx context.Context, sock *Socket, link Link, cfg ServeConfig, reg *Registry) error {
	if cfg.Responder == nil || cfg.Router == nil || cfg.Callers == nil {
		_ = sock.Close()
		return errServeConfig
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	sc, err := cfg.Responder.Handshake(ctx, sock, link)
	if err != nil { // logged by the Responder with fixed text
		return err
	}
	var p rpc.Principal = pairing{}
	if id := sc.Session().DeviceID; id != "" {
		c, err := cfg.Callers.Caller(ctx, id)
		if err != nil || c == nil {
			log.Error("conn: closing connection", "phase", "accept", "reason", errCallerLookup.Error(), "error_type", fmt.Sprintf("%T", err))
			_ = sc.Close()
			return errCallerLookup
		}
		p = c
	}
	g := NewGrants()
	s := &served{
		sc:        sc,
		router:    cfg.Router,
		callers:   cfg.Callers,
		principal: p,
		grants:    g,
		reg:       reg,
		log:       log,
		mux:       mux.New(mux.Config{Side: mux.Server, Grants: g, Logger: log, Pacer: true}), // D-63
		kick:      make(chan struct{}, 1),
		slots:     make(chan struct{}, maxRequests),
	}
	ctx, s.cancel = context.WithCancelCause(ctx)
	s.done = ctx.Done()
	defer s.cancel(nil)
	if reg != nil {
		if !reg.add(s) {
			_ = sc.Close()
			return errBlocked
		}
		defer reg.remove(s)
		// Accepted before the device was revoked, registered after its connections closed.
		if reg.closeIfRevoked(s, p) {
			return errDeviceClosed
		}
		if c, ok := p.(rpc.Caller); ok { // a pairing connection is no Caller
			reg.connected(c.DeviceID())
		}
	}
	return s.run(ctx)
}

// served is one accepted connection. mu guards mux, which is not safe for concurrent use;
// pmu guards principal, which Promote replaces once.
type served struct {
	sc      *Secure
	router  *rpc.Router
	callers Callers
	grants  *Grants
	reg     *Registry // channel handlers; nil serves no data channel
	log     *slog.Logger
	cancel  context.CancelCauseFunc
	done    <-chan struct{} // closed once the connection has ended

	pmu       sync.Mutex
	principal rpc.Principal

	mu      sync.Mutex
	mux     *mux.Mux
	chans   map[uint32]*ServerChannel // live data channels with a running handler
	kick    chan struct{}             // wakes the writer
	slots   chan struct{}             // one per request inside a handler
	drained chan struct{}             // set by flush; closed when the writer next finds nothing sendable
}

// run pumps the connection until the reader, the writer, the keepalive or a reply ends
// it, then waits for every goroutine, handlers included, and returns the first cause.
// ctx is the connection's own context, cancelled by s.cancel.
func (s *served) run(ctx context.Context) error {
	var wg sync.WaitGroup
	wg.Go(func() { s.end(s.write(ctx)) })
	wg.Go(func() { s.end(s.keepalive(ctx)) })
	s.end(s.read(ctx, &wg))
	wg.Wait()
	return context.Cause(ctx)
}

// end closes the connection; the first cause wins.
func (s *served) end(err error) {
	s.cancel(err)
	_ = s.sc.Close()
}

func (s *served) current() rpc.Principal {
	s.pmu.Lock()
	defer s.pmu.Unlock()
	return s.principal
}

func (s *served) pairing() bool {
	_, ok := s.current().(pairing)
	return ok
}

func (s *served) wake() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// read applies each received frame to the mux and hands every channel-0 message, one
// per DATA frame, to the router in its own goroutine, at most maxRequests at once. Each
// request runs as the principal current when it was read. Data-channel events go to
// their channel (channels.go).
func (s *served) read(ctx context.Context, wg *sync.WaitGroup) error {
	hctx := context.WithValue(ctx, connKey{}, s)
	for {
		pt, err := s.sc.ReadFrame(ctx)
		if err != nil {
			return err
		}
		s.mu.Lock()
		ev, err := s.mux.Receive(pt) // logs its frame errors, never payload bytes
		s.mu.Unlock()
		s.wake() // RESETs, PONGs and credit may have become sendable
		if err != nil {
			return err
		}
		if ev.Type != mux.EventControl {
			s.channel(hctx, wg, ev)
			continue
		}
		select {
		case s.slots <- struct{}{}:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
		msg, p := ev.Payload, s.current()
		wg.Go(func() {
			defer func() { <-s.slots }()
			if out := s.router.Serve(hctx, p, msg); out != nil {
				s.reply(out)
			}
		})
	}
}

// reply queues one answer on channel 0. The router keeps answers within one frame, so
// the only failure is a full control queue: a peer that stopped reading is closed.
func (s *served) reply(out []byte) {
	s.mu.Lock()
	err := s.mux.Send(0, out)
	s.mu.Unlock()
	if err != nil {
		s.log.Warn("conn: closing connection", "phase", "rpc", "reason", err.Error())
		s.end(err)
		return
	}
	s.wake()
}

// write puts the mux's frames on the socket and reports each as Sent once its write
// has returned, so the in-flight cap counts only frames still on their way. Finding
// nothing sendable means every frame handed out before has been written: a waiting
// flush is released then.
func (s *served) write(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-s.kick:
		}
		for {
			s.mu.Lock()
			f, ok := s.mux.Next()
			if ok {
				s.handedOut(f)
			} else if s.drained != nil {
				close(s.drained)
				s.drained = nil
			}
			s.mu.Unlock()
			if !ok {
				break
			}
			pt, err := frame.Encode(f)
			if err != nil {
				return err
			}
			if err := s.sc.WriteFrame(ctx, pt); err != nil {
				return err
			}
			s.mu.Lock()
			s.mux.Sent(f)
			s.mu.Unlock()
		}
	}
}

// keepalive runs the mux keepalive (PROTOCOL 4.6) until the connection ends.
func (s *served) keepalive(ctx context.Context) error {
	t := time.NewTicker(tickEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-t.C:
		}
		s.mu.Lock()
		err := s.mux.Tick()
		s.mu.Unlock()
		if err != nil {
			s.log.Warn("conn: closing connection", "phase", "transport", "reason", err.Error())
			return err
		}
		s.wake()
	}
}
