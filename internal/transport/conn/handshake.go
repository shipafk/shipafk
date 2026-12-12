package conn

import (
	"context"
	"errors"
	"log/slog"

	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/transport/noise"
)

// maxHandshakes is the pre-handshake connection cap (CONFIG-KEYS).
const maxHandshakes = 64

// ErrTooManyHandshakes is returned when the pre-handshake connection cap is reached.
var ErrTooManyHandshakes = errors.New("conn: too many connections in handshake")

var errStepTimeout = errors.New("conn: no handshake message within 45 s")

// closedError is a handshake that closed without message 2 (PROTOCOL 3.3 steps 1 and
// 3, or a lookup failure). Its text is fixed: a schema failure can repeat member names.
type closedError struct{ cause error }

func (e *closedError) Error() string { return "conn: handshake closed without message 2" }
func (e *closedError) Unwrap() error { return e.cause }

func defaults(clk clock.Clock, log *slog.Logger) (clock.Clock, *slog.Logger) {
	if clk == nil {
		clk = clock.Real{}
	}
	if log == nil {
		log = slog.Default()
	}
	return clk, log
}

// stepContext returns ctx cancelled with errStepTimeout once the injected clock passes
// noise.StepTimeout; stop disarms it. Cancelling a read context closes the socket.
func stepContext(ctx context.Context, clk clock.Clock) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	t := clk.AfterFunc(noise.StepTimeout, func() { cancel(errStepTimeout) })
	return ctx, func() { t.Stop(); cancel(nil) }
}

// readStep reads the next handshake message under the step timeout.
func readStep(ctx context.Context, sock *Socket, log *slog.Logger) ([]byte, error) {
	msg, err := sock.read(ctx)
	if err == nil {
		return msg, nil
	}
	if errors.Is(context.Cause(ctx), errStepTimeout) {
		log.Info("conn: closing connection", "phase", "handshake", "reason", errStepTimeout.Error())
		return nil, errStepTimeout
	}
	logRow(log, "handshake", err)
	return nil, err
}

// ResponderConfig configures the server side of the handshake. Nil Clock means the
// real clock, nil Logger slog.Default().
type ResponderConfig struct {
	Noise  *noise.Responder
	Clock  clock.Clock
	Logger *slog.Logger
}

// Responder drives the Noise responder over sockets.
type Responder struct {
	noise *noise.Responder
	clock clock.Clock
	log   *slog.Logger
	slots chan struct{} // one per connection in the handshake
}

// NewResponder returns a Responder.
func NewResponder(cfg ResponderConfig) (*Responder, error) {
	if cfg.Noise == nil {
		return nil, errors.New("conn: responder needs a noise responder")
	}
	clk, log := defaults(cfg.Clock, cfg.Logger)
	return &Responder{noise: cfg.Noise, clock: clk, log: log, slots: make(chan struct{}, maxHandshakes)}, nil
}

// Handshake runs the responder handshake on sock. On any error the socket is closed:
// ErrTooManyHandshakes over the cap, a *noise.Reject after message 2 was sent, or a
// close without message 2. Nothing is read from sock before a slot is taken.
func (r *Responder) Handshake(ctx context.Context, sock *Socket, link Link) (*Secure, error) {
	select {
	case r.slots <- struct{}{}:
	default:
		r.log.Warn("conn: handshake refused", "reason", ErrTooManyHandshakes.Error(), "limit", maxHandshakes)
		_ = sock.Close()
		return nil, ErrTooManyHandshakes
	}
	defer func() { <-r.slots }()
	ctx, stop := stepContext(ctx, r.clock)
	defer stop()
	sc, err := r.handshake(ctx, sock, link)
	if err != nil {
		_ = sock.Close()
	}
	return sc, err
}

func (r *Responder) handshake(ctx context.Context, sock *Socket, link Link) (*Secure, error) {
	msg1, err := readStep(ctx, sock, r.log)
	if err != nil {
		return nil, err
	}
	msg2, sess, err := r.noise.Respond(ctx, msg1)
	if msg2 == nil {
		r.log.Warn("conn: closing connection", "phase", "handshake", "reason", "message 1 refused without message 2")
		return nil, &closedError{cause: err}
	}
	if werr := sock.write(ctx, msg2); werr != nil {
		return nil, werr
	}
	if err != nil { // *noise.Reject: fixed text naming the code
		r.log.Info("conn: closing connection", "phase", "handshake", "reason", err.Error())
		return nil, err
	}
	return &Secure{sock: sock, sess: sess, link: link, log: r.log}, nil
}

// InitiatorConfig configures the app side of the handshake. Nil Clock means the real
// clock, nil Logger slog.Default().
type InitiatorConfig struct {
	Noise  noise.InitiatorConfig
	Clock  clock.Clock
	Logger *slog.Logger
}

// Initiate runs the initiator handshake on sock. On any error the socket is closed; a
// handshake.reject is returned as *noise.Reject.
func Initiate(ctx context.Context, sock *Socket, link Link, cfg InitiatorConfig) (*Secure, error) {
	clk, log := defaults(cfg.Clock, cfg.Logger)
	sc, err := initiate(ctx, sock, link, cfg.Noise, clk, log)
	if err != nil {
		_ = sock.Close()
	}
	return sc, err
}

func initiate(ctx context.Context, sock *Socket, link Link, cfg noise.InitiatorConfig, clk clock.Clock, log *slog.Logger) (*Secure, error) {
	ini, err := noise.NewInitiator(cfg)
	if err != nil {
		return nil, err
	}
	msg1, err := ini.WriteMessage1()
	if err != nil {
		return nil, err
	}
	if err := sock.write(ctx, msg1); err != nil {
		return nil, err
	}
	ctx, stop := stepContext(ctx, clk)
	defer stop()
	msg2, err := readStep(ctx, sock, log)
	if err != nil {
		return nil, err
	}
	sess, err := ini.ReadMessage2(msg2)
	if err != nil { // noise initiator errors carry no message or key bytes
		log.Info("conn: closing connection", "phase", "handshake", "reason", err.Error())
		return nil, err
	}
	return &Secure{sock: sock, sess: sess, link: link, log: log}, nil
}
