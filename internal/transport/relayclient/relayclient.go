// Package relayclient is the daemon side of the relay (SPEC 6.1, PROTOCOL.md section 10):
// one control socket per relay URL, the relay/1 signed-nonce round, and one accept socket
// per announced client pipe, each served by the caller's Serve function. With several
// relay instances (RELAY-MULTI) the daemon runs one independent Client per URL.
package relayclient

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/transport/conn"
	"github.com/shipafk/shipafk/internal/transport/pace"
)

// Reconnect backoff of the control socket: the n-th retry since the last stable socket waits
// min(backoffBase<<n, backoffCap), drawn uniformly from its upper half (equal jitter). A
// relay outage costs at most about 26 control attempts a minute per relay URL (4 while the
// delay ramps up, then one every 2.5 to 5 s), and a returning relay is reached within
// backoffCap plus one dial, inside the 10 s budget of RELAY-CONFIG. A socket that stayed up
// for liveness counts as stable and resets the ramp.
const (
	backoffBase = 500 * time.Millisecond
	backoffCap  = 5 * time.Second
)

// Timing of the sockets (RELAY-CONFIG).
const (
	liveness     = 10 * time.Second // a control socket silent this long is replaced; under the 45 s data keepalive
	pingEvery    = liveness / 2     // with a pong timeout of pingEvery, silence is seen within liveness
	roundTimeout = liveness         // dial plus challenge round, as the relay allows
	maxInFlight  = 16               // accept rounds at once, the relay's waiting cap per server
	maxControl   = 1024             // largest relay message before a pipe joins, as the relay reads
)

// Fixed error texts: they quote no nonce, signature, key or address, so they are safe to log.
var (
	errNonce   = errors.New("relayclient: challenge is not a 32-byte relay nonce")
	errURL     = errors.New("relayclient: relay URL must be wss://, or ws:// to a loopback address")
	errConfig  = errors.New("relayclient: Identity and Serve are required")
	errNotText = errors.New("relayclient: relay sent a binary message before the pipe joined")
	errSilent  = errors.New("relayclient: control socket silent")
	errDial    = errors.New("relayclient: relay dial failed")
)

// connID is a relay connection id (PROTOCOL.md section 1): it goes into the accept path.
var connID = regexp.MustCompile(`^c_[0-9A-HJKMNP-TV-Z]{26}$`)

// httpClient dials relays with the standard certificate checks and TLS 1.2 at least.
var httpClient = func() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	return &http.Client{Transport: t}
}()

// pacedHTTP is httpClient with every dialed socket paced (D-62) before the TLS handshake:
// the daemon serves the client pipes it accepts on these sockets. Relay sockets dialed by
// the Go client through Dial stay unpaced.
func pacedHTTP(log *slog.Logger) *http.Client {
	t := httpClient.Transport.(*http.Transport).Clone()
	dial := t.DialContext
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return pace.Wrap(c, log), nil
	}
	return &http.Client{Transport: t}
}

// CheckURL accepts wss:// URLs, and ws:// URLs whose host is a loopback IP address (tests).
func CheckURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errURL
	}
	switch u.Scheme {
	case "wss":
		return nil
	case "ws":
		if ip := net.ParseIP(u.Hostname()); ip != nil && ip.IsLoopback() {
			return nil
		}
	}
	return errURL
}

// Dial opens a WebSocket to a relay URL that passes CheckURL. A failure is errDial or
// errURL, with the cause kept for errors.Is and errors.As but not in the text.
func Dial(ctx context.Context, raw string) (*websocket.Conn, error) {
	return dial(ctx, raw, httpClient)
}

func dial(ctx context.Context, raw string, hc *http.Client) (*websocket.Conn, error) {
	if err := CheckURL(raw); err != nil {
		return nil, err
	}
	ws, _, err := websocket.Dial(ctx, raw, &websocket.DialOptions{HTTPClient: hc})
	if err != nil {
		return nil, dialError{err}
	}
	ws.SetReadLimit(maxControl)
	return ws, nil
}

type dialError struct{ err error }

func (dialError) Error() string   { return errDial.Error() }
func (e dialError) Unwrap() error { return e.err }

// Config configures the daemon's connection to one relay URL.
type Config struct {
	// URL is the relay base URL: wss://, or ws:// to a loopback address (tests only).
	URL string
	// Identity is the server identity; it signs relay/1 rounds and nothing else.
	Identity *identity.Server
	// Serve runs one accepted client pipe (production: Registry.Serve with conn.LinkRelay)
	// and returns when the pipe ends or ctx is done.
	Serve func(ctx context.Context, sock *conn.Socket) error
	// Clock drives backoff and control-socket liveness; nil means clock.Real.
	Clock clock.Clock
	// Jitter is the backoff jitter source; nil means a randomly seeded one.
	Jitter *rand.Rand
	// Logger; nil means slog.Default().
	Logger *slog.Logger
}

// Client keeps one control socket to Config.URL and accepts the pipes announced on it.
type Client struct {
	base   string
	srv    *identity.Server
	serve  func(context.Context, *conn.Socket) error
	clk    clock.Clock
	jitter *rand.Rand
	log    *slog.Logger
	http   *http.Client  // pacedHTTP: control and accept sockets
	slots  chan struct{} // accept rounds in flight
	redial chan struct{} // holds the request of Redial

	mu    sync.Mutex
	usage *Usage    // the newest relay.usage; nil before the first one
	up    time.Time // since when the control socket is up; zero while it is not
}

// Up says since when the relay can reach this server; false while it cannot.
func (c *Client) Up() (since time.Time, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.up, !c.up.IsZero()
}

func (c *Client) setUp(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.up = at
}

// Usage is the relay traffic of the current month as the relay last told it (PROTOCOL.md
// section 10.2). A nil Allowance means there is no limit.
type Usage struct {
	Used      int64
	Allowance *int64
}

// Usage returns the newest relay.usage of this relay; false before the first one.
func (c *Client) Usage() (Usage, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.usage == nil {
		return Usage{}, false
	}
	u := *c.usage
	if u.Allowance != nil {
		a := *u.Allowance
		u.Allowance = &a
	}
	return u, true
}

// keepUsage stores a relay.usage message; one without a count, or with a negative number,
// is ignored.
func (c *Client) keepUsage(used, allowance *int64) {
	if used == nil || *used < 0 || allowance != nil && *allowance < 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.usage = &Usage{Used: *used, Allowance: allowance}
}

// New validates cfg. It opens no connection.
func New(cfg Config) (*Client, error) {
	if err := CheckURL(cfg.URL); err != nil {
		return nil, err
	}
	if cfg.Identity == nil || cfg.Serve == nil {
		return nil, errConfig
	}
	c := &Client{base: strings.TrimRight(cfg.URL, "/"), srv: cfg.Identity, serve: cfg.Serve,
		clk: cfg.Clock, jitter: cfg.Jitter, log: cfg.Logger, slots: make(chan struct{}, maxInFlight),
		redial: make(chan struct{}, 1)}
	if c.clk == nil {
		c.clk = clock.Real{}
	}
	if c.jitter == nil {
		c.jitter = rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	}
	if c.log == nil {
		c.log = slog.Default()
	}
	c.http = pacedHTTP(c.log)
	return c, nil
}

// Redial gives up the control socket, or the try to open one, and opens another soon. It is
// for a machine that was frozen: its sockets are dead, and nothing has told them.
func (c *Client) Redial() {
	select {
	case c.redial <- struct{}{}:
	default: // one is asked for already
	}
}

// controlOrRedial is control, ended early by Redial.
func (c *Client) controlOrRedial(ctx context.Context, pipes *sync.WaitGroup) (time.Duration, error) {
	ctx, cancel := context.WithCancel(ctx)
	asked := make(chan struct{})
	go func() {
		defer close(asked)
		select {
		case <-c.redial:
			cancel()
		case <-ctx.Done():
		}
	}()
	defer func() { cancel(); <-asked }()
	return c.control(ctx, pipes)
}

// Run keeps the control socket up, reconnecting with bounded jittered backoff, until ctx
// ends. When it returns, the control socket, every pipe and every goroutine have ended.
func (c *Client) Run(ctx context.Context) error {
	var pipes sync.WaitGroup
	defer pipes.Wait()
	retries := 0
	for {
		up, err := c.controlOrRedial(ctx, &pipes)
		if ctx.Err() != nil {
			return nil
		}
		if up >= liveness {
			retries = 0
		}
		wait := c.backoff(retries)
		retries++
		c.log.Info("relay: control socket lost", "reason", reason(err), "retry_in", wait)
		t := c.clk.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-c.redial:
			t.Stop()
		case <-t.C():
		}
	}
}

func (c *Client) backoff(n int) time.Duration {
	d := backoffCap
	if n < 8 {
		d = min(backoffBase<<n, backoffCap)
	}
	return d/2 + time.Duration(c.jitter.Int64N(int64(d/2)+1))
}

// control runs one control socket: the round, then announcements until it ends. It reports
// how long the socket stayed authenticated. The daemon writes nothing on it after the round.
// The pipes accepted through it end with it (RELAY-CONFIG: pipes die with their control
// socket), even when a dead relay instance leaves their connections open and silent.
func (c *Client) control(ctx context.Context, pipes *sync.WaitGroup) (time.Duration, error) {
	ws, err := c.round(ctx, c.base+"/v1/server")
	if err != nil {
		return 0, err
	}
	since := c.clk.Now()
	c.log.Info("relay: control socket up")
	c.setUp(since)
	defer c.setUp(time.Time{})
	sctx, cancel := context.WithCancel(ctx)
	alive := make(chan struct{})
	go func() {
		defer close(alive)
		if c.keepalive(sctx, ws) != nil {
			_ = ws.CloseNow()
		}
	}()
	defer func() { cancel(); <-alive; _ = ws.CloseNow() }()
	for {
		typ, msg, err := ws.Read(sctx)
		if err != nil {
			return c.clk.Now().Sub(since), err
		}
		if typ != websocket.MessageText {
			return c.clk.Now().Sub(since), errNotText
		}
		var ev struct {
			Event     string `json:"event"`
			Conn      string `json:"conn"`
			Used      *int64 `json:"used"`
			Allowance *int64 `json:"allowance"`
		}
		err = json.Unmarshal(msg, &ev)
		if err == nil && ev.Event == "usage" {
			c.keepUsage(ev.Used, ev.Allowance)
			continue
		}
		if err != nil || ev.Event != "client" || !connID.MatchString(ev.Conn) {
			continue // unknown members and events are additive (PROTOCOL.md section 7)
		}
		select {
		case c.slots <- struct{}{}:
			pipes.Add(1)
			go func() { defer pipes.Done(); c.accept(sctx, ev.Conn) }() // ends with this control socket
		default:
			c.log.Warn("relay: too many accepts in flight, announcement dropped")
		}
	}
}

// keepalive pings every pingEvery and fails when a pong does not come back within pingEvery.
func (c *Client) keepalive(ctx context.Context, ws *websocket.Conn) error {
	tick := c.clk.NewTicker(pingEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C():
		}
		pctx, stop := c.deadline(ctx, pingEvery)
		err := ws.Ping(pctx)
		stop()
		if err != nil {
			return errSilent
		}
	}
}

// accept opens the server side of one announced pipe and serves it until the pipe or ctx
// ends, then closes its socket. A refused or failed round is logged once and never
// retried; a pipe the relay refuses after the round (4404: unknown or used conn) ends at
// the first read of Serve.
func (c *Client) accept(ctx context.Context, id string) {
	ws, err := c.round(ctx, c.base+"/v1/server/accept/"+id)
	<-c.slots
	if err != nil {
		c.log.Info("relay: accept failed", "reason", reason(err))
		return
	}
	sock := conn.NewSocket(ws)
	_ = c.serve(ctx, sock)
	_ = sock.Close()
}

// round dials u and answers the relay.challenge (PROTOCOL.md 10.1) within roundTimeout.
func (c *Client) round(ctx context.Context, u string) (*websocket.Conn, error) {
	rctx, stop := c.deadline(ctx, roundTimeout)
	defer stop()
	ws, err := dial(rctx, u, c.http)
	if err != nil {
		return nil, err
	}
	err = func() error {
		typ, msg, err := ws.Read(rctx)
		if err != nil {
			return err
		}
		if typ != websocket.MessageText {
			return errNotText
		}
		reply, err := AuthReply(c.srv, msg)
		if err != nil {
			return err
		}
		return ws.Write(rctx, websocket.MessageText, reply)
	}()
	if err != nil {
		_ = ws.CloseNow()
		return nil, err
	}
	return ws, nil
}

// deadline is a context that ends after d on the injected clock.
func (c *Client) deadline(ctx context.Context, d time.Duration) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	t := c.clk.AfterFunc(d, cancel)
	return ctx, func() { t.Stop(); cancel() }
}

// reason is a loggable cause: a close code, or one of the fixed errors of this package.
func reason(err error) string {
	if code := websocket.CloseStatus(err); code != -1 {
		return "relay closed with " + code.String()
	}
	for _, known := range []error{errNonce, errNotText, errDial, context.DeadlineExceeded, context.Canceled} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return "connection lost"
}

// AuthReply answers one relay.challenge message (the JSON object the relay sent) with the
// relay.auth message: server_id, pubkey and the Ed25519 signature over "relay/1", 0x00 and
// the 32 nonce bytes. Any other nonce is refused and nothing is signed.
func AuthReply(srv *identity.Server, challenge []byte) ([]byte, error) {
	var ch struct {
		Nonce string `json:"nonce"`
	}
	if json.Unmarshal(challenge, &ch) != nil {
		return nil, errNonce
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(ch.Nonce)
	if err != nil || len(raw) != 32 {
		return nil, errNonce
	}
	nonce := [32]byte(raw)
	return json.Marshal(map[string]string{
		"server_id": srv.ID(),
		"pubkey":    base64.StdEncoding.EncodeToString(srv.SignPublic()),
		"sig":       base64.StdEncoding.EncodeToString(srv.SignRelayNonce(&nonce)),
	})
}
