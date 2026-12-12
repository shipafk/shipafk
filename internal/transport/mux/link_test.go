package mux_test

// A test-only pump that runs two muxes over a pair of emulated links (internal/testkit/
// linkemu) on synctest fake time. The writer hands Next's frames to the outgoing link,
// which never blocks (like a large socket buffer), and reports Sent once the link has
// serialised a frame; the reader feeds the incoming link into Receive. So the only bound
// on bytes queued below the socket is the mux's own in-flight cap.

import (
	"log/slog"
	"sync"
	"testing"

	"github.com/shipafk/shipafk/internal/testkit/linkemu"
	"github.com/shipafk/shipafk/internal/transport/frame"
	"github.com/shipafk/shipafk/internal/transport/mux"
)

// wireOverhead is the 16-byte Noise tag plus the WebSocket header and mask of one
// message, so the emulated link carries what a real one would.
const wireOverhead = 24

type endpoint struct {
	t       *testing.T
	mu      sync.Mutex
	m       *mux.Mux
	out, in *linkemu.Link
	wake    chan struct{}
	stop    chan struct{}
	on      func(mux.Event) // runs with mu held
}

func (e *endpoint) poke() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// do runs f on the mux with mu held, then wakes the writer.
func (e *endpoint) do(f func(m *mux.Mux)) {
	e.mu.Lock()
	f(e.m)
	e.mu.Unlock()
	e.poke()
}

func (e *endpoint) stopped() bool {
	select {
	case <-e.stop:
		return true
	default:
		return false
	}
}

func (e *endpoint) writeLoop() {
	for !e.stopped() {
		e.mu.Lock()
		f, ok := e.m.Next()
		e.mu.Unlock()
		if !ok {
			select {
			case <-e.wake:
			case <-e.stop:
			}
			continue
		}
		b, err := frame.Encode(f)
		if err != nil {
			e.t.Errorf("Next handed out a frame the codec refuses: %v", err)
			return
		}
		done := e.out.Write(append(b, make([]byte, wireOverhead)...))
		go func() {
			select {
			case <-done:
				e.do(func(m *mux.Mux) { m.Sent(f) })
			case <-e.stop:
			}
		}()
	}
}

func (e *endpoint) readLoop() {
	for {
		b, err := e.in.Read()
		if err != nil {
			if !e.stopped() {
				e.t.Errorf("link read: %v", err)
			}
			return
		}
		if len(b) < wireOverhead+frame.HeaderLen {
			e.t.Errorf("link delivered %d bytes, shorter than one frame", len(b))
			return
		}
		e.mu.Lock()
		ev, err := e.m.Receive(b[:len(b)-wireOverhead])
		if err == nil {
			e.on(ev)
		}
		e.mu.Unlock()
		if err != nil {
			e.t.Errorf("Receive closed the connection: %v", err)
			return
		}
		e.poke()
	}
}

// pair is an app and a server mux joined by two links with the same Config.
type pair struct {
	app, srv *endpoint
	links    []*linkemu.Link
	stop     chan struct{}
}

func newPair(t *testing.T, cfg linkemu.Config) *pair {
	stop := make(chan struct{})
	a2s, s2a := linkemu.New(cfg), linkemu.New(cfg)
	ep := func(side mux.Side, out, in *linkemu.Link) *endpoint {
		return &endpoint{
			t:    t,
			m:    mux.New(mux.Config{Side: side, Grants: allowAll{}, Logger: slog.New(slog.DiscardHandler)}),
			out:  out,
			in:   in,
			wake: make(chan struct{}, 1),
			stop: stop,
			on:   func(mux.Event) {},
		}
	}
	return &pair{app: ep(mux.App, a2s, s2a), srv: ep(mux.Server, s2a, a2s), links: []*linkemu.Link{a2s, s2a}, stop: stop}
}

func (p *pair) start() {
	for _, e := range []*endpoint{p.app, p.srv} {
		go e.writeLoop()
		go e.readLoop()
	}
}

// close stops every pump goroutine; deferred, so it also runs after t.Fatal.
func (p *pair) close() {
	close(p.stop)
	for _, l := range p.links {
		l.Close()
	}
}
