// Package client is the Go reference client of the protocol: it dials a server, runs
// the Noise IK initiator handshake (device or pair_token variant), the channel mux and
// JSON-RPC calls on channel 0, and redials with backoff after a drop. Tests, doctor and
// the end-to-end tests use it. It identifies as platform "macos" in handshake.init: the
// schema's platform enum has no other desktop value.
//
// Nothing here logs params, payloads, keys or tokens: logs carry fixed text and error
// types only.
package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

// platform is the handshake.init app.platform of the Go client.
const platform = "macos"

// defaultCallTimeout bounds a Call when Config.CallTimeout is 0.
const defaultCallTimeout = 60 * time.Second

// Redial backoff: the first attempt after a drop is immediate, then the wait doubles from
// backoffMin up to backoffMax. The cap keeps network return to reconnect under the 3 s
// p95 of F-02 AC3.
const (
	backoffMin = 250 * time.Millisecond
	backoffMax = 2 * time.Second
)

// The errors of the client. Fixed text: safe to log.
var (
	// ErrTimeout is returned by Call when the per-call timeout passes on Config.Clock.
	ErrTimeout = errors.New("client: call timed out")
	// ErrPairTokenSpent is returned by Redial on a pair-token client: a consumed
	// pair token is never presented again.
	ErrPairTokenSpent = errors.New("client: pair token already used")
	// ErrClosed is returned after Close.
	ErrClosed = errors.New("client: closed")
	// ErrNotConnected is returned while there is no live connection, and to calls and
	// channels of a connection that ended.
	ErrNotConnected = errors.New("client: not connected")
	// ErrChannelReset is returned by Channel.Read once the channel was reset.
	ErrChannelReset = errors.New("client: channel reset")

	errParams = errors.New("client: params are not valid JSON")
	errProof  = errors.New("client: proof is not valid JSON")
)

// Dialer opens the WebSocket of one connection attempt: the seam for a relay dial or
// an endpoint policy. The default dials Config.URL directly.
type Dialer interface {
	Dial(ctx context.Context, url string) (*conn.Socket, conn.Link, error)
}

// direct dials the URL itself.
type direct struct{}

func (direct) Dial(ctx context.Context, url string) (*conn.Socket, conn.Link, error) {
	s, err := conn.Dial(ctx, url, nil)
	return s, conn.LinkDirect, err
}

// Config configures a Client. Exactly one of DeviceID and PairToken is set.
type Config struct {
	URL          string
	Static       noise.Keypair
	ServerStatic []byte
	ServerID     string
	DeviceID     string
	PairToken    string
	AppVersion   string
	Dialer       Dialer        // nil: direct WebSocket dial of URL
	Clock        clock.Clock   // nil: clock.Real
	Logger       *slog.Logger  // nil: slog.Default()
	CallTimeout  time.Duration // 0: the package default
	// OnConnect runs after every accepted handshake (first Dial and each redial) with
	// the connection already serving Call and OpenChannel; an error fails the attempt.
	// It must not call Redial or Close.
	OnConnect func(ctx context.Context, c *Client) error
}

// Notification is one server notification on channel 0.
type Notification struct {
	Method string
	Params json.RawMessage
}

// CallError is a JSON-RPC error answer.
type CallError struct {
	Code     int
	DataCode string
	Message  string
}

func (e *CallError) Error() string { return "client: call failed: " + e.DataCode }

// Client is a connection to one server that redials after a drop. A pair-token client
// never redials: its token is spent by the first handshake.
type Client struct {
	cfg     Config
	dialer  Dialer
	clk     clock.Clock
	log     *slog.Logger
	timeout time.Duration
	ids     atomic.Int64

	ctx    context.Context // ends at Close
	cancel context.CancelFunc
	wg     sync.WaitGroup // every goroutine of the client and its connections
	dialMu sync.Mutex     // one connection attempt at a time

	mu     sync.Mutex
	cur    *wire // nil while not connected
	closed bool

	notes chan Notification // closed by Close
	nmu   sync.Mutex
	queue []Notification // received, not yet handed to notes
	nwake chan struct{}
}

// Dial connects once: dial, handshake and Config.OnConnect. A rejected handshake
// returns its *noise.Reject. Cancelling ctx after Dial returns does not end the client.
func Dial(ctx context.Context, cfg Config) (*Client, error) {
	c := &Client{cfg: cfg, dialer: cfg.Dialer, clk: cfg.Clock, log: cfg.Logger, timeout: cfg.CallTimeout,
		notes: make(chan Notification), nwake: make(chan struct{}, 1)}
	if c.dialer == nil {
		c.dialer = direct{}
	}
	if c.clk == nil {
		c.clk = clock.Real{}
	}
	if c.log == nil {
		c.log = slog.Default()
	}
	if c.timeout <= 0 {
		c.timeout = defaultCallTimeout
	}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.wg.Go(c.pump)
	c.dialMu.Lock()
	err := c.connect(ctx)
	c.dialMu.Unlock()
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// connect makes one attempt. The caller holds dialMu.
func (c *Client) connect(ctx context.Context) error {
	sock, link, err := c.dialer.Dial(ctx, c.cfg.URL)
	if err != nil {
		return err
	}
	sc, err := conn.Initiate(ctx, sock, link, conn.InitiatorConfig{
		Noise: noise.InitiatorConfig{
			Static: c.cfg.Static, ServerStatic: c.cfg.ServerStatic, ServerID: c.cfg.ServerID,
			DeviceID: c.cfg.DeviceID, PairToken: c.cfg.PairToken,
			App: noise.App{Platform: platform, Version: c.cfg.AppVersion, Protocol: noise.ProtocolVersion},
		},
		Clock: c.clk, Logger: c.log,
	})
	if err != nil {
		return err
	}
	w, err := c.attach(sc)
	if err != nil {
		return err
	}
	if c.cfg.OnConnect != nil {
		if err := c.cfg.OnConnect(ctx, c); err != nil {
			c.detach(w, err)
			return err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if w.ctx.Err() != nil { // dropped during OnConnect: lost() left it to this attempt
		if c.cur == w {
			c.cur = nil
		}
		return ErrNotConnected
	}
	w.ready = true
	return nil
}

// attach makes sc the current connection and starts its goroutines.
func (c *Client) attach(sc *conn.Secure) (*wire, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		_ = sc.Close()
		return nil, ErrClosed
	}
	w := newWire(c, sc)
	c.cur = w
	w.start()
	return w, nil
}

// detach ends w and clears it as the current connection.
func (c *Client) detach(w *wire, cause error) {
	c.mu.Lock()
	if c.cur == w {
		c.cur = nil
	}
	c.mu.Unlock()
	w.end(cause)
}

// lost runs once the reader of w has ended. A connection that was established starts
// the redial loop, except on a pair-token client or after Close.
func (c *Client) lost(w *wire, cause error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cur != w {
		return
	}
	c.cur = nil
	if c.closed || !w.ready {
		return
	}
	c.log.Info("client: connection lost", "error_type", fmt.Sprintf("%T", cause))
	if c.cfg.PairToken != "" {
		return
	}
	c.wg.Go(func() {
		if err := c.redial(c.ctx, false); err != nil && !errors.Is(err, ErrClosed) && c.ctx.Err() == nil {
			c.log.Warn("client: redial stopped", "error_type", fmt.Sprintf("%T", err))
		}
	})
}

// Redial closes the current connection, if any, and connects again, retrying with
// backoff on Config.Clock until it succeeds, ctx ends, the client is closed or the
// server rejects the handshake. A pair-token client returns ErrPairTokenSpent at once.
func (c *Client) Redial(ctx context.Context) error {
	return c.redial(ctx, true)
}

// redial is the backoff loop. fresh replaces a live connection; otherwise a connection
// made meanwhile by another Redial ends the loop.
func (c *Client) redial(ctx context.Context, fresh bool) error {
	if c.cfg.PairToken != "" {
		return ErrPairTokenSpent
	}
	var delay time.Duration
	for {
		if delay > 0 {
			t := c.clk.NewTimer(delay)
			select {
			case <-t.C():
			case <-ctx.Done():
				t.Stop()
				return ctx.Err()
			case <-c.ctx.Done():
				t.Stop()
				return ErrClosed
			}
			delay = min(2*delay, backoffMax)
		} else {
			delay = backoffMin
		}
		c.dialMu.Lock()
		c.mu.Lock()
		closed, cur := c.closed, c.cur
		c.mu.Unlock()
		if closed {
			c.dialMu.Unlock()
			return ErrClosed
		}
		if cur != nil {
			if !fresh {
				c.dialMu.Unlock()
				return nil
			}
			c.detach(cur, ErrNotConnected)
		}
		fresh = false
		err := c.connect(ctx)
		c.dialMu.Unlock()
		var rej *noise.Reject
		switch {
		case err == nil:
			return nil
		case errors.As(err, &rej), errors.Is(err, ErrClosed):
			return err
		}
		c.log.Info("client: connection attempt failed", "error_type", fmt.Sprintf("%T", err))
	}
}

// Close ends the client: the connection, the redial loop and the Notifications channel.
// It waits for every goroutine of the client.
func (c *Client) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	w := c.cur
	c.cur = nil
	c.mu.Unlock()
	c.cancel()
	if w != nil {
		w.end(ErrClosed)
	}
	c.wg.Wait()
	return nil
}

func (c *Client) current() (*wire, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.closed:
		return nil, ErrClosed
	case c.cur == nil:
		return nil, ErrNotConnected
	}
	return c.cur, nil
}

// Call sends one JSON-RPC request and waits for its answer, at most Config.CallTimeout
// on Config.Clock. A json.RawMessage params goes on the wire byte for byte (a proof signs
// that text); proof, when not nil, is the member beside params. An error answer is a
// *CallError.
func (c *Client) Call(ctx context.Context, method string, params any, proof json.RawMessage) (json.RawMessage, error) {
	w, err := c.current()
	if err != nil {
		return nil, err
	}
	id := c.ids.Add(1)
	msg, err := request(id, method, params, proof)
	if err != nil {
		return nil, err
	}
	t := c.clk.NewTimer(c.timeout)
	defer t.Stop()
	answer := make(chan reply, 1)
	if err := w.call(id, msg, answer); err != nil {
		return nil, err
	}
	select {
	case r := <-answer:
		return r.result, r.err
	case <-t.C():
		w.forget(id)
		return nil, ErrTimeout
	case <-ctx.Done():
		w.forget(id)
		return nil, ctx.Err()
	case <-w.ctx.Done():
		select {
		case r := <-answer:
			return r.result, r.err
		default:
			return nil, ErrNotConnected
		}
	}
}

// request encodes a JSON-RPC request by hand: json.Marshal would compact RawMessage
// params and change the bytes a proof signs.
func request(id int64, method string, params any, proof json.RawMessage) ([]byte, error) {
	p, ok := params.(json.RawMessage)
	if !ok {
		var err error
		if p, err = json.Marshal(params); err != nil {
			return nil, errParams
		}
	}
	if !json.Valid(p) {
		return nil, errParams
	}
	if proof != nil && !json.Valid(proof) {
		return nil, errProof
	}
	m, err := json.Marshal(method)
	if err != nil {
		return nil, err
	}
	b := append([]byte(`{"jsonrpc":"2.0","id":`), strconv.FormatInt(id, 10)...)
	b = append(append(append(b, `,"method":`...), m...), `,"params":`...)
	b = append(b, p...)
	if proof != nil {
		b = append(append(b, `,"proof":`...), proof...)
	}
	return append(b, '}'), nil
}

// Notifications returns the server notifications of every connection in arrival order.
// It is closed by Close.
func (c *Client) Notifications() <-chan Notification { return c.notes }

// notify queues n for the Notifications channel; the reader never waits on a consumer.
// ponytail: unbounded queue; a consumer that never reads grows it until Close.
func (c *Client) notify(n Notification) {
	c.nmu.Lock()
	c.queue = append(c.queue, n)
	c.nmu.Unlock()
	select {
	case c.nwake <- struct{}{}:
	default:
	}
}

// pump hands queued notifications to the Notifications channel in order until Close.
func (c *Client) pump() {
	defer close(c.notes)
	for {
		c.nmu.Lock()
		q := c.queue
		c.queue = nil
		c.nmu.Unlock()
		for _, n := range q {
			select {
			case c.notes <- n:
			case <-c.ctx.Done():
				return
			}
		}
		select {
		case <-c.nwake:
		case <-c.ctx.Done():
			return
		}
	}
}

// OpenChannel opens a data channel of kind for ref on the current connection; kind and
// ref must pass the open.payload schema, and the server admits only a ref an earlier
// call result announced.
func (c *Client) OpenChannel(ctx context.Context, kind, ref string) (*Channel, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w, err := c.current()
	if err != nil {
		return nil, err
	}
	return w.open(kind, ref)
}
