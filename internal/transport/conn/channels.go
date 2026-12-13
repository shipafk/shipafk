package conn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/shipafk/shipafk/internal/transport/frame"
	"github.com/shipafk/shipafk/internal/transport/mux"
	"github.com/shipafk/shipafk/protocol"
)

var (
	// ErrChannelReset ends a ServerChannel that was reset, by the peer or by this side.
	ErrChannelReset = errors.New("conn: channel reset")
	// ErrChannelEnded ends a ServerChannel whose connection or handler has ended.
	ErrChannelEnded = errors.New("conn: channel ended")
)

// sendQueueCap bounds the bytes one channel's Write has queued in the mux that the writer
// has not yet handed out: a Write to a peer without credit blocks there.
const sendQueueCap = mux.InFlightCap

// channelKinds are the kinds of the "open" message of schema/channels.json.
var channelKinds = func() map[string]bool {
	b, err := protocol.Schemas.ReadFile("schema/channels.json")
	if err != nil {
		panic(err)
	}
	var s struct {
		Messages struct {
			Open struct {
				OneOf []struct {
					Properties struct {
						Kind struct {
							Const string `json:"const"`
						} `json:"kind"`
					} `json:"properties"`
				} `json:"oneOf"`
			} `json:"open"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(b, &s); err != nil {
		panic(err)
	}
	m := map[string]bool{}
	for _, o := range s.Messages.Open.OneOf {
		if k := o.Properties.Kind.Const; k != "" {
			m[k] = true
		}
	}
	return m
}()

// ChannelHandler serves one data channel the peer opened with a granted ref. ctx carries
// the connection like a request handler's context (Grant, LinkOf and Identity work on it)
// and is cancelled when the channel, the handler or the connection ends. A handler that
// returns without Close resets its channel.
type ChannelHandler func(ctx context.Context, ch *ServerChannel)

// HandleChannel registers the handler of one schema channel kind for every connection
// served through r. A kind takes one handler; an OPEN of a kind with none is reset.
func (r *Registry) HandleChannel(kind string, h ChannelHandler) error {
	if !channelKinds[kind] || h == nil {
		return fmt.Errorf("conn: cannot handle channel kind %q: not a schema kind or no handler", kind)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.handlers[kind]; dup {
		return fmt.Errorf("conn: channel kind %q already has a handler", kind)
	}
	if r.handlers == nil {
		r.handlers = map[string]ChannelHandler{}
	}
	r.handlers[kind] = h
	return nil
}

func (r *Registry) handler(kind string) ChannelHandler {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.handlers[kind]
}

// Identity names the connection whose handler or channel context is ctx with a
// comparable value; nil outside a served connection.
func Identity(ctx context.Context) any {
	s, ok := servedFrom(ctx)
	if !ok {
		return nil
	}
	return s
}

// ServerChannel is the server end of one data channel the peer opened. Read and Write
// may run in different goroutines; only the connection's writer puts frames on the link.
type ServerChannel struct {
	s         *served
	id        uint32
	kind, ref string
	ctx       context.Context
	cancel    context.CancelCauseFunc
	rsig      chan struct{} // wakes Read
	wsig      chan struct{} // wakes Write

	// guarded by s.mu
	buf        []byte // received, not yet read: at most the receive credit
	queued     int    // given to mux.Send, not yet handed out by Next
	peerClosed bool
	closeSent  bool
	closed     bool  // Close called
	err        error // ErrChannelReset once reset
}

func signal(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// Kind returns the kind the peer opened the channel with.
func (c *ServerChannel) Kind() string { return c.kind }

// Ref returns the granted ref the peer opened the channel with.
func (c *ServerChannel) Ref() string { return c.ref }

// Read blocks until the peer has sent bytes and returns their credit as they are read.
// It returns io.EOF after the peer's CLOSE once the buffered bytes are read,
// ErrChannelReset after a RESET and ErrChannelEnded once the connection has ended.
func (c *ServerChannel) Read(p []byte) (int, error) {
	for {
		if n, ok, err := c.tryRead(p); ok {
			return n, err
		}
		select {
		case <-c.rsig:
		case <-c.ctx.Done():
			if n, ok, err := c.tryRead(p); ok {
				return n, err
			}
			return 0, ErrChannelEnded
		}
	}
}

func (c *ServerChannel) tryRead(p []byte) (int, bool, error) {
	s := c.s
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case c.err != nil:
		return 0, true, c.err
	case len(c.buf) > 0:
		n := copy(p, c.buf)
		if c.buf = c.buf[n:]; len(c.buf) == 0 {
			c.buf = nil
		}
		_ = s.mux.Consumed(c.id, n) // fails only once the channel has ended
		s.wake()                    // a WINDOW may be due
		return n, true, nil
	case c.peerClosed:
		return 0, true, io.EOF
	}
	return 0, false, nil
}

// Write queues p for the peer, at most sendQueueCap bytes at a time, and blocks while the
// peer's credit is exhausted. It fails once the channel is closed for sending, reset or
// its connection has ended.
func (c *ServerChannel) Write(p []byte) (int, error) {
	s := c.s
	n := 0
	for n < len(p) {
		s.mu.Lock()
		err := c.err
		if err == nil && c.ctx.Err() != nil {
			err = ErrChannelEnded
		}
		if err != nil {
			s.mu.Unlock()
			return n, err
		}
		if room := sendQueueCap - c.queued; room > 0 {
			k := min(room, len(p)-n)
			if err := s.mux.Send(c.id, p[n:n+k]); err != nil {
				s.mu.Unlock()
				return n, err
			}
			c.queued += k
			n += k
			s.mu.Unlock()
			s.wake()
			continue
		}
		s.mu.Unlock()
		select {
		case <-c.wsig:
		case <-c.ctx.Done():
		}
	}
	return n, nil
}

// Close ends this side's direction after the queued bytes; the peer's direction stays open.
func (c *ServerChannel) Close() error {
	s := c.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	if err := s.mux.Close(c.id); err != nil {
		return err
	}
	c.closed = true
	s.wake()
	return nil
}

// Reset ends both directions at once and discards the queued bytes.
func (c *ServerChannel) Reset() error {
	s := c.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.mux.Reset(c.id); err != nil {
		return err
	}
	s.drop(c, ErrChannelReset)
	s.wake()
	return nil
}

// channel routes one data-channel event of the read loop: an accepted OPEN starts the
// handler of its kind (tracked by wg) or is reset when the kind has none.
func (s *served) channel(hctx context.Context, wg *sync.WaitGroup, ev mux.Event) {
	var h ChannelHandler
	if ev.Type == mux.EventOpened {
		h = s.reg.handler(ev.Kind) // outside s.mu: the registry lock is never taken under it
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ev.Type == mux.EventOpened {
		if h == nil {
			_ = s.mux.Reset(ev.Channel)
			s.wake()
			return
		}
		ctx, cancel := context.WithCancelCause(hctx)
		c := &ServerChannel{s: s, id: ev.Channel, kind: ev.Kind, ref: ev.Ref, ctx: ctx, cancel: cancel,
			rsig: make(chan struct{}, 1), wsig: make(chan struct{}, 1)}
		if s.chans == nil {
			s.chans = map[uint32]*ServerChannel{}
		}
		s.chans[c.id] = c
		wg.Go(func() { s.runHandler(h, c) })
		return
	}
	c := s.chans[ev.Channel]
	if c == nil {
		return
	}
	switch ev.Type {
	case mux.EventData: // within the receive credit, so the buffer stays bounded
		c.buf = append(c.buf, ev.Payload...)
		signal(c.rsig)
	case mux.EventClosed:
		c.peerClosed = true
		signal(c.rsig)
		if c.closeSent {
			s.drop(c, nil)
		}
	case mux.EventEnded:
		s.drop(c, ErrChannelReset)
	}
}

// runHandler runs h on c. A panic is logged by its type only and resets c.
func (s *served) runHandler(h ChannelHandler, c *ServerChannel) {
	defer c.cancel(ErrChannelEnded)
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("conn: channel handler panicked", "kind", c.kind, "channel", c.id, "error_type", fmt.Sprintf("%T", r))
			_ = c.Reset()
			return
		}
		s.mu.Lock()
		closed := c.closed
		s.mu.Unlock()
		if !closed {
			_ = c.Reset() // fails when the channel has already ended
		}
	}()
	h(c.ctx, c)
}

// handedOut updates the channel of f, a frame Next has just handed out. Called under s.mu.
func (s *served) handedOut(f frame.Frame) {
	c := s.chans[f.Channel]
	if c == nil {
		return
	}
	switch f.Type {
	case frame.TypeData:
		c.queued -= len(f.Payload)
		signal(c.wsig)
	case frame.TypeClose:
		c.closeSent = true
		if c.peerClosed {
			s.drop(c, nil)
		}
	}
}

// drop forgets c, which has ended: gracefully (err nil) or by a reset. Called under s.mu.
func (s *served) drop(c *ServerChannel, err error) {
	if s.chans[c.id] != c {
		return
	}
	delete(s.chans, c.id)
	c.err = err
	if err == nil {
		err = ErrChannelEnded
	}
	c.cancel(err)
	signal(c.rsig)
	signal(c.wsig)
}
