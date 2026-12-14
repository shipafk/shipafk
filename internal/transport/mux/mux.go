// Package mux is the channel multiplexer of PROTOCOL 4.3 to 4.5: channel ids, parity and
// high-water marks, OPEN validation, the stateful frame-error rows of 4.4 and credit
// accounting, send scheduling and the 4.6 keepalive. It is sans-IO: Receive takes one
// decrypted frame plaintext, Next hands out the frames to put on the link, Sent reports
// one has left the socket, Tick runs the keepalive.
//
// Only live channels have state. An id at or below its parity's high-water mark that is
// not live has ended (closed, reset or refused), so ended channels cost nothing.
package mux

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"math"
	"time"

	"github.com/shipafk/shipafk/internal/jsonschema"
	"github.com/shipafk/shipafk/internal/transport/frame"
	"github.com/shipafk/shipafk/protocol"
)

const (
	initialCredit = 262144 // per data channel and direction (PROTOCOL 4.5)
	windowStep    = 65536  // unreturned bytes that trigger a WINDOW (APPS-MUX-POLICY (a))
	pingAfter     = 20 * time.Second
	deadAfter     = 45 * time.Second
)

// InFlightCap bounds the DATA payload bytes Next has handed out that the link has not yet
// reported Sent, connection-wide: the sender-side cap below the socket of the ECHO
// decision. It also caps one DATA frame, so a terminal frame waits behind at most one
// bulk frame of this size.
const InFlightCap = 16384

// ControlQueueCap bounds the channel-0 DATA payload bytes queued and not yet handed out.
const ControlQueueCap = 1 << 20

// schemas validates OPEN payloads against the "open" message of schema/channels.json.
var schemas = func() *jsonschema.Set {
	sub, err := fs.Sub(protocol.Schemas, "schema")
	if err != nil {
		panic(err)
	}
	s, err := jsonschema.Load(sub)
	if err != nil {
		panic(err)
	}
	return s
}()

// Side says which channel ids this end opens (PROTOCOL 4.3).
type Side uint8

const (
	Server Side = 1 // opens even ids
	App    Side = 2 // opens odd ids
)

// Grants admits a peer OPEN of kind for ref: each ref is announced by an earlier RPC
// result (PROTOCOL 4.2). An implementation may make a grant single use.
type Grants interface {
	Allow(kind, ref string) bool
}

// Config configures a Mux. A nil Grants admits no OPEN; a nil Logger discards. Pacer turns
// on the adaptive outstanding-DATA cap (pacer.go); the daemon's server side sets it.
type Config struct {
	Side   Side
	Grants Grants
	Logger *slog.Logger
	Pacer  bool
}

// EventType says what Receive surfaced to the consumer.
type EventType uint8

const (
	EventNone    EventType = iota // nothing for the consumer
	EventControl                  // DATA on channel 0: Payload is one JSON-RPC message
	EventOpened                   // the peer opened Channel: Kind and Ref are set
	EventData                     // DATA on a data channel
	EventClosed                   // the peer sent CLOSE on Channel
	EventEnded                    // Channel ended by a RESET, received or sent by the mux
)

// Event is what one received frame means to the consumer. Payload aliases the plaintext
// passed to Receive.
type Event struct {
	Type    EventType
	Channel uint32
	Kind    string
	Ref     string
	Payload []byte
}

// channel is the state of one live data channel.
type channel struct {
	ctl        []frame.Frame // WINDOWs: never credit-gated
	pending    []byte        // DATA waiting for credit
	sendCredit uint64        // what the peer lets this side send
	recvCredit int           // what this side still lets the peer send
	unconsumed int           // received, not yet Consumed
	unreturned int           // Consumed, not yet returned by a WINDOW
	out        int           // DATA sent, not yet returned by a WINDOW (outstanding)
	terminal   bool          // kind "terminal": interactive, never held back by the pacer
	closing    bool          // Close called: CLOSE follows pending
	closeSent  bool          // this side's direction is closed
	peerClosed bool          // the peer's direction is closed
}

// Mux is the channel state of one connection. It is not safe for concurrent use.
type Mux struct {
	side    Side
	grants  Grants
	log     *slog.Logger
	ownHWM  uint32 // highest id this side opened, 0 for none
	peerHWM uint32 // highest id the peer opened, 0 for none
	chans   map[uint32]*channel
	out     []frame.Frame // channel-0 frames, own OPENs and RESETs: sent first, in order
	outData int           // channel-0 DATA payload bytes in out
	pongs   int           // PONGs owed: each goes out ahead of everything
	cursor  uint32        // data channel served last: round-robin resumes above it
	flight  int           // DATA payload bytes handed out and not yet Sent
	heard   time.Time     // last frame received
	ping    time.Time     // next PING is due at this time without a received frame
	pending int           // outstanding bytes over all channels (pacer.go)
	p       *pacer        // nil when Config.Pacer is off
	paced   bool          // the pacer held DATA back since its state was last logged
}

// New returns the mux of one connection. Its keepalive silence starts now.
func New(cfg Config) *Mux {
	l := cfg.Logger
	if l == nil {
		l = slog.New(slog.DiscardHandler)
	}
	m := &Mux{side: cfg.Side, grants: cfg.Grants, log: l, chans: map[uint32]*channel{}}
	if cfg.Pacer {
		m.p = newPacer()
	}
	m.heard = time.Now()
	m.ping = m.heard.Add(pingAfter)
	return m
}

// openedBy returns the side whose OPEN ids have the parity of ch.
func openedBy(ch uint32) Side {
	if ch%2 == 1 {
		return App
	}
	return Server
}

// row logs a PROTOCOL 4.4 row: header fields only, never payload bytes.
func (m *Mux) row(level slog.Level, action, reason string, typ byte, ch uint32) {
	m.log.Log(context.Background(), level, "mux: frame "+action, "reason", reason, "type", int(typ), "channel", ch)
}

// reset sends RESET on ch and drops its state; a live channel ends with EventEnded.
func (m *Mux) reset(ch uint32, reason string, typ byte) Event {
	m.row(slog.LevelWarn, "reset", reason, typ, ch)
	m.out = append(m.out, frame.Frame{Type: frame.TypeReset, Channel: ch})
	if _, live := m.chans[ch]; live {
		m.drop(ch)
		return Event{Type: EventEnded, Channel: ch}
	}
	return Event{}
}

// Receive applies one frame plaintext. A non-nil error means the connection must be
// closed; it is then a *frame.FrameError with ActionClose.
func (m *Mux) Receive(plaintext []byte) (Event, error) {
	m.heard = time.Now()
	m.ping = m.heard.Add(pingAfter)
	var typ byte
	if len(plaintext) > 0 {
		typ = plaintext[0]
	}
	f, err := frame.Decode(plaintext)
	if err != nil {
		var fe *frame.FrameError
		if !errors.As(err, &fe) {
			fe = &frame.FrameError{Action: frame.ActionClose, Reason: "undecodable frame"}
		}
		if fe.Action == frame.ActionClose {
			m.row(slog.LevelWarn, "close", fe.Reason, typ, fe.Channel)
			return Event{}, fe
		}
		return m.reset(fe.Channel, fe.Reason, typ), nil
	}
	ch := f.Channel
	if ch == 0 { // the codec admits only DATA, PING and PONG here
		switch f.Type {
		case frame.TypeData:
			return Event{Type: EventControl, Payload: f.Payload}, nil
		case frame.TypePing:
			m.pongs++
		case frame.TypePong:
			if m.p != nil {
				m.p.ponged(m.heard, m.credit())
			}
		}
		return Event{}, nil
	}

	peerParity := openedBy(ch) != m.side
	hwm := m.ownHWM
	if peerParity {
		hwm = m.peerHWM
	}
	if f.Type == frame.TypeOpen {
		if !peerParity || ch <= hwm {
			return m.reset(ch, "OPEN with wrong parity or not above the high-water mark", typ), nil
		}
		return m.open(ch, f.Payload, typ), nil
	}
	c, live := m.chans[ch]
	switch {
	case ch > hwm && f.Type == frame.TypeReset:
		m.row(slog.LevelInfo, "ignored", "RESET on a channel never opened", typ, ch)
		return Event{}, nil
	case ch > hwm:
		return m.reset(ch, "frame on a channel never opened", typ), nil
	case !live:
		m.row(slog.LevelInfo, "ignored", "frame on an ended channel", typ, ch)
		return Event{}, nil
	}

	switch f.Type {
	case frame.TypeData:
		if c.peerClosed {
			return m.reset(ch, "DATA after the peer's CLOSE", typ), nil
		}
		if len(f.Payload) > c.recvCredit {
			return m.reset(ch, "DATA beyond the granted credit", typ), nil
		}
		c.recvCredit -= len(f.Payload)
		c.unconsumed += len(f.Payload)
		return Event{Type: EventData, Channel: ch, Payload: f.Payload}, nil
	case frame.TypeWindow:
		v := uint64(binary.BigEndian.Uint32(f.Payload))
		if c.closeSent || v == 0 {
			return Event{}, nil
		}
		m.release(c, int(min(v, uint64(c.out))))
		if c.sendCredit+v > math.MaxUint32 {
			return m.reset(ch, "WINDOW raises the credit above 4294967295", typ), nil
		}
		c.sendCredit += v
		return Event{}, nil
	case frame.TypeClose:
		if c.peerClosed {
			return Event{}, nil
		}
		c.peerClosed = true
		if c.closeSent {
			m.drop(ch)
		}
		return Event{Type: EventClosed, Channel: ch}, nil
	default: // RESET: ends both directions, never answered
		m.drop(ch)
		return Event{Type: EventEnded, Channel: ch}, nil
	}
}

type openMsg struct {
	Kind string `json:"kind"`
	Ref  string `json:"ref"`
}

// open handles a peer OPEN on ch, a peer id above the high-water mark. The id is spent
// whether the OPEN is granted or refused.
func (m *Mux) open(ch uint32, payload []byte, typ byte) Event {
	m.peerHWM = ch
	var o openMsg
	if schemas.Validate("open.payload", payload) != nil || json.Unmarshal(payload, &o) != nil {
		return m.reset(ch, "OPEN payload invalid", typ)
	}
	if o.Kind == "log" {
		return m.reset(ch, "log OPEN refused", typ)
	}
	if m.grants == nil || !m.grants.Allow(o.Kind, o.Ref) {
		return m.reset(ch, "OPEN not granted", typ)
	}
	m.chans[ch] = &channel{sendCredit: initialCredit, recvCredit: initialCredit, terminal: o.Kind == "terminal"}
	return Event{Type: EventOpened, Channel: ch, Kind: o.Kind, Ref: o.Ref}
}

// Open allocates this side's next channel id and queues its OPEN. OPENs share the
// in-order out queue, so they reach the link in increasing id order (PROTOCOL 4.3) and
// ahead of every other frame of their channel.
func (m *Mux) Open(kind, ref string) (uint32, error) {
	p, err := json.Marshal(openMsg{Kind: kind, Ref: ref})
	if err != nil {
		return 0, err
	}
	if schemas.Validate("open.payload", p) != nil {
		return 0, errors.New("mux: OPEN kind or ref invalid")
	}
	next := uint64(m.ownHWM) + 2
	if m.ownHWM == 0 {
		next = 2
		if m.side == App {
			next = 1
		}
	}
	if next > math.MaxUint32 {
		return 0, errors.New("mux: channel ids exhausted")
	}
	ch := uint32(next)
	m.ownHWM = ch
	m.out = append(m.out, frame.Frame{Type: frame.TypeOpen, Channel: ch, Payload: p})
	m.chans[ch] = &channel{sendCredit: initialCredit, recvCredit: initialCredit, terminal: kind == "terminal"}
	return ch, nil
}

// live returns the state of data channel ch, or an error when it is channel 0 or not live.
func (m *Mux) live(ch uint32) (*channel, error) {
	if ch == 0 {
		return nil, errors.New("mux: channel 0 is not a data channel")
	}
	c, ok := m.chans[ch]
	if !ok {
		return nil, errors.New("mux: channel not open")
	}
	return c, nil
}

// Send queues p as DATA on ch; only DATA is credit-gated. On channel 0 p is one control
// message and must fit one frame, and the channel-0 queue holds at most ControlQueueCap
// payload bytes.
func (m *Mux) Send(ch uint32, p []byte) error {
	if ch == 0 {
		if len(p) > frame.MaxPayload {
			return errors.New("mux: control message over one frame")
		}
		if m.outData+len(p) > ControlQueueCap {
			return errors.New("mux: control queue full")
		}
		m.outData += len(p)
		m.out = append(m.out, frame.Frame{Type: frame.TypeData, Payload: append([]byte(nil), p...)})
		return nil
	}
	c, err := m.live(ch)
	if err != nil {
		return err
	}
	if c.closing {
		return errors.New("mux: channel closed for sending")
	}
	c.pending = append(c.pending, p...)
	return nil
}

// Consumed records that the consumer has used n received bytes of ch. A WINDOW returning
// every unreturned byte is queued once at least 65,536 are unreturned; the peer may use
// that credit once Next has handed the WINDOW out.
func (m *Mux) Consumed(ch uint32, n int) error {
	c, err := m.live(ch)
	if err != nil {
		return err
	}
	if n < 0 || n > c.unconsumed {
		return errors.New("mux: consumed count out of range")
	}
	c.unconsumed -= n
	c.unreturned += n
	if c.unreturned >= windowStep && !c.peerClosed {
		c.ctl = append(c.ctl, frame.Frame{Type: frame.TypeWindow, Channel: ch, Payload: binary.BigEndian.AppendUint32(nil, uint32(c.unreturned))})
		c.unreturned = 0
	}
	return nil
}

// Close ends this side's direction of ch after its queued DATA.
func (m *Mux) Close(ch uint32) error {
	c, err := m.live(ch)
	if err != nil {
		return err
	}
	if c.closing {
		return errors.New("mux: channel already closed")
	}
	c.closing = true
	return nil
}

// Reset ends ch at once and discards its queued DATA.
func (m *Mux) Reset(ch uint32) error {
	if _, err := m.live(ch); err != nil {
		return err
	}
	m.drop(ch)
	m.out = append(m.out, frame.Frame{Type: frame.TypeReset, Channel: ch})
	return nil
}

// Next returns the next frame to put on the link, false when none is sendable.
// Owed PONGs go first, then channel-0 frames, own OPENs and RESETs in queue order, then
// the data channels round-robin in id order, one frame per turn (PROTOCOL 4.5). Per
// channel, WINDOW precedes DATA, which is cut to the credit and to the room left under
// InFlightCap, and CLOSE follows the last DATA. WINDOWs are never gated by credit or cap.
func (m *Mux) Next() (frame.Frame, bool) {
	if m.pongs > 0 {
		m.pongs--
		return frame.Frame{Type: frame.TypePong}, true
	}
	if m.p != nil && m.p.probeDue(time.Now(), m.pending) {
		m.p.probed(time.Now())
		return frame.Frame{Type: frame.TypePing}, true
	}
	if len(m.out) > 0 {
		f := m.out[0]
		m.out[0] = frame.Frame{}
		m.out = m.out[1:]
		if len(m.out) == 0 {
			m.out = nil
		}
		if f.Type == frame.TypeData {
			m.outData -= len(f.Payload)
		}
		if f.Type == frame.TypePing && m.p != nil {
			m.p.pinged(time.Now())
		}
		return f, true
	}
	ch, c := m.pick()
	if c == nil {
		return frame.Frame{}, false
	}
	m.cursor = ch
	switch {
	case len(c.ctl) > 0:
		f := c.ctl[0]
		c.ctl = c.ctl[1:]
		if len(c.ctl) == 0 {
			c.ctl = nil
		}
		c.recvCredit += int(binary.BigEndian.Uint32(f.Payload)) // the grant has left
		return f, true
	case m.canData(c):
		n := min(len(c.pending), frame.MaxPayload, InFlightCap-m.flight, int(min(c.sendCredit, math.MaxInt32)), m.capRoom(c))
		f := frame.Frame{Type: frame.TypeData, Channel: ch, Payload: c.pending[:n:n]}
		c.pending = c.pending[n:]
		if len(c.pending) == 0 {
			c.pending = nil
		}
		c.sendCredit -= uint64(n)
		m.flight += n
		c.out += n
		m.pending += n
		if m.p != nil {
			m.p.sinceProbe += n
		}
		return f, true
	default: // CLOSE
		c.closeSent = true
		m.ended(c) // no WINDOW is read after this side's CLOSE
		if c.peerClosed {
			m.drop(ch)
		}
		return frame.Frame{Type: frame.TypeClose, Channel: ch}, true
	}
}

func (m *Mux) canData(c *channel) bool {
	return len(c.pending) > 0 && c.sendCredit > 0 && m.flight < InFlightCap && m.capRoom(c) > 0
}

// capRoom is how many DATA bytes the pacer lets c send now. Below the limit it does not
// cut. A terminal channel is interactive and never held back (its credit still bounds it),
// so an echo never waits for a bulk channel's returns. At or above the limit any other
// channel whose own outstanding bytes are under windowStep may still fill up to
// windowStep, so every channel can make the peer owe it a WINDOW, which the peer sends only
// once 65,536 bytes are unreturned. Only DATA is gated: WINDOW, CLOSE, RESET and channel-0
// frames never consult it.
func (m *Mux) capRoom(c *channel) int {
	if m.p == nil || c.terminal || m.pending < m.p.limit {
		return math.MaxInt
	}
	m.paced = true
	m.p.capped = true
	return max(windowStep-c.out, 0)
}

// credit is the credit window of the live channels, the ceiling of the pacer's limit.
func (m *Mux) credit() int { return initialCredit * max(len(m.chans), 1) }

// release accounts n outstanding bytes of c as returned.
func (m *Mux) release(c *channel, n int) {
	c.out -= n
	m.pending -= n
	if m.p == nil {
		return
	}
	m.p.returned(time.Now(), n, m.pending, m.credit())
}

// ended runs when a channel's sending ends: once the pacer has held DATA back since the
// last report it logs its state, numbers only.
func (m *Mux) ended(c *channel) {
	m.pending -= c.out // released, not delivered: no rate sample
	c.out = 0
	if m.p != nil && m.paced {
		m.paced = false
		m.log.Info("mux: pacer", "limit", m.p.limit, "min_rtt", m.p.minRTT, "rate_max_bps", int64(8*m.p.rateMax))
	}
}

// drop ends channel ch: its outstanding bytes are released.
func (m *Mux) drop(ch uint32) {
	if c := m.chans[ch]; c != nil {
		m.ended(c)
	}
	delete(m.chans, ch)
}

// pick returns the live channel with a sendable frame whose id follows the cursor in
// cyclic id order, nil when none has one.
// ponytail: linear scan of the live channels per frame; keep a sorted id ring if channel
// counts grow large.
func (m *Mux) pick() (uint32, *channel) {
	var after, first uint32
	for ch, c := range m.chans {
		closeDue := c.closing && !c.closeSent && len(c.pending) == 0
		if len(c.ctl) == 0 && !m.canData(c) && !closeDue {
			continue
		}
		if ch > m.cursor && (after == 0 || ch < after) {
			after = ch
		}
		if first == 0 || ch < first {
			first = ch
		}
	}
	if after == 0 {
		after = first
	}
	if after == 0 {
		return 0, nil
	}
	return after, m.chans[after]
}

// Sent reports that frame f, handed out by Next, has left the socket: its DATA bytes no
// longer count against InFlightCap, even when its channel has ended since.
func (m *Mux) Sent(f frame.Frame) {
	if f.Type == frame.TypeData && f.Channel != 0 {
		m.flight -= len(f.Payload)
	}
}

// Tick runs the PROTOCOL 4.6 keepalive at time.Now(): PING once 20 s pass without a
// received frame and after each further 20 s. A non-nil error, after 45 s without a
// received frame, means the connection must be closed. Frames sent do not count.
func (m *Mux) Tick() error {
	now := time.Now()
	if now.Sub(m.heard) >= deadAfter {
		return errors.New("mux: no frame received for 45 s")
	}
	if !now.Before(m.ping) {
		m.out = append(m.out, frame.Frame{Type: frame.TypePing})
		m.ping = m.ping.Add(pingAfter)
	}
	return nil
}
