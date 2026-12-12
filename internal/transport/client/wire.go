package client

import (
	"context"
	"encoding/json"
	"io"
	"strconv"
	"sync"
	"time"

	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/frame"
	"github.com/shipafk/shipafk/internal/transport/mux"
)

// tickEvery is how often the mux keepalive runs (PING after 20 s, close after 45 s).
const tickEvery = time.Second

type reply struct {
	result json.RawMessage
	err    error
}

// wire is one accepted connection. mu guards mux, which is not safe for concurrent use,
// and the pending calls and open channels.
type wire struct {
	c      *Client
	sc     *conn.Secure
	ctx    context.Context
	cancel context.CancelCauseFunc
	kick   chan struct{} // wakes the writer
	ready  bool          // OnConnect passed; guarded by c.mu

	mu    sync.Mutex
	mux   *mux.Mux
	calls map[int64]chan reply
	chans map[uint32]*Channel // nil once the connection has ended
}

func newWire(c *Client, sc *conn.Secure) *wire {
	w := &wire{c: c, sc: sc, kick: make(chan struct{}, 1), calls: map[int64]chan reply{}, chans: map[uint32]*Channel{},
		mux: mux.New(mux.Config{Side: mux.App, Logger: c.log})} // nil Grants: the server opens no channel here
	w.ctx, w.cancel = context.WithCancelCause(c.ctx)
	return w
}

// start runs the writer, the keepalive and the reader. The caller holds c.mu with the
// client open, so the goroutines join c.wg before Close can wait on it.
func (w *wire) start() {
	w.c.wg.Go(func() { w.end(w.write()) })
	w.c.wg.Go(func() { w.end(w.keepalive()) })
	w.c.wg.Go(func() {
		err := w.read()
		w.end(err)
		w.mu.Lock()
		chans := w.chans
		w.chans = nil
		w.mu.Unlock()
		for _, ch := range chans {
			ch.finish(ErrNotConnected)
		}
		w.c.lost(w, err)
	})
}

// end closes the connection; the first cause wins.
func (w *wire) end(cause error) {
	w.cancel(cause)
	_ = w.sc.Close()
}

func (w *wire) wake() {
	select {
	case w.kick <- struct{}{}:
	default:
	}
}

// read applies each received frame to the mux and dispatches what it means.
func (w *wire) read() error {
	for {
		pt, err := w.sc.ReadFrame(w.ctx)
		if err != nil {
			return err
		}
		w.mu.Lock()
		ev, err := w.mux.Receive(pt) // logs frame errors with header fields only
		ch := w.chans[ev.Channel]
		if ev.Type == mux.EventClosed || ev.Type == mux.EventEnded {
			delete(w.chans, ev.Channel)
		}
		w.mu.Unlock()
		w.wake() // PONGs, RESETs and WINDOWs may be due
		if err != nil {
			return err
		}
		switch ev.Type {
		case mux.EventControl:
			w.control(ev.Payload)
		case mux.EventData:
			if ch != nil {
				ch.push(ev.Payload)
			}
		case mux.EventClosed:
			if ch != nil {
				ch.finish(io.EOF)
			}
		case mux.EventEnded:
			if ch != nil {
				ch.finish(ErrChannelReset)
			}
		}
	}
}

// message is a channel-0 message from the server: an answer or a notification.
type message struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			Code string `json:"code"`
		} `json:"data"`
	} `json:"error"`
}

// control hands an answer to its call and a notification to the queue. An answer to no
// pending call (a call that timed out, or a null id) is dropped.
func (w *wire) control(msg []byte) {
	var m message
	if json.Unmarshal(msg, &m) != nil {
		w.c.log.Warn("client: dropped a malformed control message")
		return
	}
	if len(m.ID) == 0 {
		if m.Method != "" {
			w.c.notify(Notification{Method: m.Method, Params: m.Params})
		}
		return
	}
	id, err := strconv.ParseInt(string(m.ID), 10, 64)
	if err != nil {
		return
	}
	w.mu.Lock()
	answer := w.calls[id]
	delete(w.calls, id)
	w.mu.Unlock()
	if answer == nil {
		return
	}
	if m.Error != nil {
		answer <- reply{err: &CallError{Code: m.Error.Code, DataCode: m.Error.Data.Code, Message: m.Error.Message}}
		return
	}
	answer <- reply{result: m.Result}
}

// call registers answer for id and queues msg on channel 0.
func (w *wire) call(id int64, msg []byte, answer chan reply) error {
	w.mu.Lock()
	if w.chans == nil || w.ctx.Err() != nil {
		w.mu.Unlock()
		return ErrNotConnected
	}
	if err := w.mux.Send(0, msg); err != nil {
		w.mu.Unlock()
		return err
	}
	w.calls[id] = answer
	w.mu.Unlock()
	w.wake()
	return nil
}

func (w *wire) forget(id int64) {
	w.mu.Lock()
	delete(w.calls, id)
	w.mu.Unlock()
}

// write puts the mux's frames on the socket and reports each as Sent once written.
func (w *wire) write() error {
	for {
		select {
		case <-w.ctx.Done():
			return context.Cause(w.ctx)
		case <-w.kick:
		}
		for {
			w.mu.Lock()
			f, ok := w.mux.Next()
			w.mu.Unlock()
			if !ok {
				break
			}
			pt, err := frame.Encode(f)
			if err != nil {
				return err
			}
			if err := w.sc.WriteFrame(w.ctx, pt); err != nil {
				return err
			}
			w.mu.Lock()
			w.mux.Sent(f)
			w.mu.Unlock()
		}
	}
}

// keepalive runs the mux keepalive (PROTOCOL 4.6) on the client's clock until the
// connection ends.
func (w *wire) keepalive() error {
	t := w.c.clk.NewTicker(tickEvery)
	defer t.Stop()
	for {
		select {
		case <-w.ctx.Done():
			return context.Cause(w.ctx)
		case <-t.C():
		}
		w.mu.Lock()
		err := w.mux.Tick()
		w.mu.Unlock()
		if err != nil {
			w.c.log.Warn("client: closing connection", "reason", err.Error())
			return err
		}
		w.wake()
	}
}

func (w *wire) open(kind, ref string) (*Channel, error) {
	w.mu.Lock()
	if w.chans == nil || w.ctx.Err() != nil {
		w.mu.Unlock()
		return nil, ErrNotConnected
	}
	id, err := w.mux.Open(kind, ref)
	if err != nil {
		w.mu.Unlock()
		return nil, err
	}
	ch := &Channel{w: w, id: id, wake: make(chan struct{}, 1)}
	w.chans[id] = ch
	w.mu.Unlock()
	w.wake()
	return ch, nil
}

// Channel is one data channel opened by the client.
type Channel struct {
	w    *wire
	id   uint32
	wake chan struct{}

	mu  sync.Mutex
	buf [][]byte // received, not yet read
	end error    // set once nothing more arrives
}

func (ch *Channel) signal() {
	select {
	case ch.wake <- struct{}{}:
	default:
	}
}

func (ch *Channel) push(p []byte) {
	ch.mu.Lock()
	ch.buf = append(ch.buf, p)
	ch.mu.Unlock()
	ch.signal()
}

func (ch *Channel) finish(err error) {
	ch.mu.Lock()
	if ch.end == nil {
		ch.end = err
	}
	ch.mu.Unlock()
	ch.signal()
}

// Read returns the next DATA payload and returns its credit to the server. After the
// last payload it returns io.EOF when the server closed the channel, ErrChannelReset
// after a reset and ErrNotConnected when the connection ended.
func (ch *Channel) Read(ctx context.Context) ([]byte, error) {
	for {
		ch.mu.Lock()
		if len(ch.buf) > 0 {
			p := ch.buf[0]
			ch.buf = ch.buf[1:]
			ch.mu.Unlock()
			ch.w.mu.Lock()
			_ = ch.w.mux.Consumed(ch.id, len(p)) // fails only once the channel has ended
			ch.w.mu.Unlock()
			ch.w.wake()
			return p, nil
		}
		end := ch.end
		ch.mu.Unlock()
		if end != nil {
			return nil, end
		}
		select {
		case <-ch.wake:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Write queues p as DATA on the channel; the mux sends it as credit allows.
func (ch *Channel) Write(ctx context.Context, p []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ch.w.mu.Lock()
	err := ch.w.mux.Send(ch.id, p)
	ch.w.mu.Unlock()
	ch.w.wake()
	return err
}

// Close ends the client's direction of the channel after its queued DATA.
func (ch *Channel) Close() error {
	ch.w.mu.Lock()
	err := ch.w.mux.Close(ch.id)
	ch.w.mu.Unlock()
	ch.w.wake()
	return err
}
