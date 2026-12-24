package mux_test

// F-02 AC5: "given a frame for an unknown channel or a payload over the limit, when
// received, then the channel is reset (or the connection closed for channel 0) and the
// event is logged without crashing". PROTOCOL 4.4 has no vectors for its connection-state
// rows, so every row is a hand-written table here. Row 1 (WebSocket text message, message
// over 65,535 bytes, decryption failure) belongs to the live link (S17a).

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/shipafk/shipafk/internal/transport/frame"
	"github.com/shipafk/shipafk/internal/transport/mux"
)

type outcome int

const (
	ignore outcome = iota
	reset
	closeConn
)

// rowCase is one received frame and the PROTOCOL 4.4 action it must get. in receives a
// registered fixture secret to carry as payload bytes, which must never reach the log or
// an error. A reset of a channel the consumer knew is surfaced as EventEnded.
type rowCase struct {
	name  string
	side  mux.Side // zero means Server
	setup func(h *harness)
	in    func(secret []byte) []byte
	want  outcome
	ch    uint32 // the channel the RESET goes out on
	ended bool   // the reset ends a live channel: EventEnded
}

func runRows(t *testing.T, cases []rowCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			side := c.side
			if side == 0 {
				side = mux.Server
			}
			h := newHarness(t, side, allowAll{})
			if c.setup != nil {
				c.setup(h)
				h.drain()
			}
			secret := []byte(h.sec.New(t, "payload"))
			before := len(h.log.Text())
			b := c.in(secret)
			switch c.want {
			case closeConn:
				_, err := h.m.Receive(b)
				h.wantClose(err)
			case reset:
				ev := h.recv(b)
				h.wantOnlyReset(c.ch, c.name)
				want := mux.EventNone
				if c.ended {
					want = mux.EventEnded
				}
				if ev.Type != want || (c.ended && ev.Channel != c.ch) {
					t.Errorf("event type %d channel %d, want type %d channel %d", ev.Type, ev.Channel, want, c.ch)
				}
			case ignore:
				ev := h.recv(b)
				h.wantNothing(c.name)
				if ev.Type != mux.EventNone {
					t.Errorf("ignored frame surfaced event type %d", ev.Type)
				}
			}
			if len(h.log.Text()) <= before {
				t.Errorf("row not logged (PROTOCOL 4.4: every row is logged)")
			}
		})
	}
}

func fixed(b []byte) func([]byte) []byte { return func([]byte) []byte { return b } }

func with(typ byte, ch uint32) func([]byte) []byte {
	return func(s []byte) []byte { return raw(typ, ch, s) }
}

func oversize(typ byte, ch uint32) func([]byte) []byte {
	return func(s []byte) []byte { return raw(typ, ch, bytes.Repeat(s, maxPayload/len(s)+2)[:maxPayload+1]) }
}

func live1(h *harness) { h.openPeer(1) }

// ended1 ends channel 1 by a peer RESET.
func ended1(h *harness) {
	h.openPeer(1)
	if ev := h.recv(raw(tReset, 1, nil)); ev.Type != mux.EventEnded {
		h.t.Fatalf("peer RESET: event type %d, want EventEnded", ev.Type)
	}
	h.wantNothing("peer RESET is never answered")
}

func row02() []rowCase {
	return []rowCase{
		{name: "empty", in: fixed([]byte{}), want: closeConn},
		{name: "one byte", in: fixed([]byte{tData}), want: closeConn},
		{name: "four bytes", in: fixed([]byte{tData, 0, 0, 0}), want: closeConn},
		{name: "four bytes with live channels", setup: live1, in: fixed([]byte{tReset, 0, 0, 0}), want: closeConn},
	}
}

func row03() []rowCase {
	var cs []rowCase
	for _, typ := range []byte{0x00, 0x08, 0xff} {
		n := fmt.Sprintf("type 0x%02x ", typ)
		cs = append(cs,
			rowCase{name: n + "live", setup: live1, in: with(typ, 1), want: reset, ch: 1, ended: true},
			rowCase{name: n + "never opened", in: with(typ, 9), want: reset, ch: 9},
			rowCase{name: n + "ended (row 3 before row 11)", setup: ended1, in: with(typ, 1), want: reset, ch: 1},
			rowCase{name: n + "channel 0", in: with(typ, 0), want: closeConn},
		)
	}
	return cs
}

func row04() []rowCase {
	return []rowCase{
		{name: "DATA on live channel", setup: live1, in: oversize(tData, 1), want: reset, ch: 1, ended: true},
		{name: "DATA on never-opened channel", in: oversize(tData, 9), want: reset, ch: 9},
		{name: "OPEN above high-water mark (row 4 before OPEN checks)", in: oversize(tOpen, 9), want: reset, ch: 9},
		{name: "DATA on channel 0", in: oversize(tData, 0), want: closeConn},
	}
}

func row05() []rowCase {
	return []rowCase{
		{name: "WINDOW 3 bytes", setup: live1, in: fixed(raw(tWindow, 1, []byte{0, 0, 1})), want: reset, ch: 1, ended: true},
		{name: "WINDOW 5 bytes", setup: live1, in: fixed(raw(tWindow, 1, []byte{0, 0, 0, 1, 0})), want: reset, ch: 1, ended: true},
		{name: "WINDOW empty", setup: live1, in: fixed(raw(tWindow, 1, nil)), want: reset, ch: 1, ended: true},
		{name: "WINDOW carrying payload bytes", setup: live1, in: with(tWindow, 1), want: reset, ch: 1, ended: true},
		{name: "CLOSE with payload", setup: live1, in: with(tClose, 1), want: reset, ch: 1, ended: true},
		{name: "RESET with payload", setup: live1, in: with(tReset, 1), want: reset, ch: 1, ended: true},
		{name: "RESET with payload on never-opened (row 5 before row 9)", in: with(tReset, 9), want: reset, ch: 9},
		{name: "WINDOW 3 bytes on ended (row 5 before row 11)", setup: ended1, in: fixed(raw(tWindow, 1, []byte{0, 0, 1})), want: reset, ch: 1},
		{name: "PING with payload on channel 0", in: with(tPing, 0), want: closeConn},
		{name: "PONG with payload on channel 0", in: with(tPong, 0), want: closeConn},
	}
}

func row06() []rowCase {
	return []rowCase{
		{name: "OPEN on 0 (row 6 before row 8)", in: fixed(raw(tOpen, 0, openJSON("terminal", ulid))), want: closeConn},
		{name: "OPEN on 0 with secret", in: with(tOpen, 0), want: closeConn},
		{name: "WINDOW on 0", in: fixed(raw(tWindow, 0, u32(1))), want: closeConn},
		{name: "CLOSE on 0", in: fixed(raw(tClose, 0, nil)), want: closeConn},
		{name: "RESET on 0", in: fixed(raw(tReset, 0, nil)), want: closeConn},
		{name: "CLOSE on 0 with live channels", setup: live1, in: fixed(raw(tClose, 0, nil)), want: closeConn},
	}
}

func row07() []rowCase {
	return []rowCase{
		{name: "PING on live", setup: live1, in: fixed(raw(tPing, 1, nil)), want: reset, ch: 1, ended: true},
		{name: "PONG on live", setup: live1, in: fixed(raw(tPong, 1, nil)), want: reset, ch: 1, ended: true},
		{name: "PING on never opened", in: fixed(raw(tPing, 9, nil)), want: reset, ch: 9},
		{name: "PONG on own parity never opened", in: fixed(raw(tPong, 2, nil)), want: reset, ch: 2},
		{name: "PING on ended (row 7 before row 11)", setup: ended1, in: fixed(raw(tPing, 1, nil)), want: reset, ch: 1},
	}
}

func row08() []rowCase {
	open := func(ch uint32) func([]byte) []byte { return fixed(raw(tOpen, ch, openJSON("terminal", ulid))) }
	return []rowCase{
		{name: "server receives even OPEN", in: open(2), want: reset, ch: 2},
		{name: "app receives odd OPEN", side: mux.App, in: open(1), want: reset, ch: 1},
		{name: "server receives even OPEN on its own live channel", setup: func(h *harness) { h.openOwn() }, in: open(2), want: reset, ch: 2, ended: true},
		{name: "OPEN again on live channel", setup: live1, in: open(1), want: reset, ch: 1, ended: true},
		{name: "OPEN below high-water mark", setup: func(h *harness) { h.openPeer(5) }, in: open(3), want: reset, ch: 3},
		{name: "OPEN at ended id", setup: ended1, in: open(1), want: reset, ch: 1},
		{name: "OPEN below max id high-water mark", setup: func(h *harness) { h.openPeer(0xFFFFFFFF) }, in: open(0xFFFFFFFD), want: reset, ch: 0xFFFFFFFD},
		{name: "OPEN again at max id", setup: func(h *harness) { h.openPeer(0xFFFFFFFF) }, in: open(0xFFFFFFFF), want: reset, ch: 0xFFFFFFFF, ended: true},
		{name: "app: server OPEN below its high-water mark", side: mux.App, setup: func(h *harness) { h.openPeer(4) }, in: open(2), want: reset, ch: 2},
		{name: "refused OPEN still raises the high-water mark", setup: func(h *harness) {
			h.recv(raw(tOpen, 5, []byte("{")))
			h.wantOnlyReset(5, "bad OPEN")
		}, in: open(5), want: reset, ch: 5},
	}
}

func row09() []rowCase {
	return []rowCase{
		{name: "RESET on never-opened peer id", in: fixed(raw(tReset, 9, nil)), want: ignore},
		{name: "RESET on never-opened own id", in: fixed(raw(tReset, 2, nil)), want: ignore},
		{name: "RESET on never-opened max id", in: fixed(raw(tReset, 0xFFFFFFFF, nil)), want: ignore},
		{name: "app: RESET on never-opened server id", side: mux.App, in: fixed(raw(tReset, 0xFFFFFFFE, nil)), want: ignore},
	}
}

func row10() []rowCase {
	return []rowCase{
		{name: "DATA on never-opened peer id", in: with(tData, 9), want: reset, ch: 9},
		{name: "empty DATA on never-opened peer id", in: fixed(raw(tData, 9, nil)), want: reset, ch: 9},
		{name: "WINDOW on never-opened peer id", in: fixed(raw(tWindow, 9, u32(1))), want: reset, ch: 9},
		{name: "CLOSE on never-opened peer id", in: fixed(raw(tClose, 9, nil)), want: reset, ch: 9},
		{name: "DATA on never-opened own id", in: with(tData, 2), want: reset, ch: 2},
		{name: "DATA above own high-water mark", setup: func(h *harness) { h.openOwn() }, in: with(tData, 4), want: reset, ch: 4},
		{name: "DATA above peer high-water mark", setup: live1, in: with(tData, 3), want: reset, ch: 3},
		{name: "DATA on max id", in: with(tData, 0xFFFFFFFF), want: reset, ch: 0xFFFFFFFF},
		{name: "app: DATA on never-opened app id", side: mux.App, in: with(tData, 1), want: reset, ch: 1},
		{name: "app: WINDOW on never-opened server id", side: mux.App, in: fixed(raw(tWindow, 2, u32(1))), want: reset, ch: 2},
	}
}

func row11() []rowCase {
	bothClosed := func(h *harness) {
		h.openPeer(1)
		if ev := h.recv(raw(tClose, 1, nil)); ev.Type != mux.EventClosed {
			h.t.Fatalf("peer CLOSE: event type %d, want EventClosed", ev.Type)
		}
		if err := h.m.Close(1); err != nil {
			h.t.Fatalf("Close: %v", err)
		}
		if fs := h.drain(); !hasFrame(fs, frame.TypeClose, 1) {
			h.t.Fatalf("Close: no CLOSE sent, got %s", describe(fs))
		}
	}
	localReset := func(h *harness) {
		h.openPeer(1)
		if err := h.m.Reset(1); err != nil {
			h.t.Fatalf("Reset: %v", err)
		}
		h.wantOnlyReset(1, "local Reset")
	}
	refused := func(h *harness) {
		h.recv(raw(tOpen, 5, []byte("not json")))
		h.wantOnlyReset(5, "bad OPEN")
	}
	skipped := func(h *harness) { h.openPeer(5) }
	ownEnded := func(h *harness) {
		ch := h.openOwn()
		if err := h.m.Reset(ch); err != nil {
			h.t.Fatalf("Reset: %v", err)
		}
		h.wantOnlyReset(ch, "local Reset of own channel")
	}
	overrun := func(h *harness) {
		h.openPeer(1)
		h.fill(1, initialCredit)
		h.recv(raw(tData, 1, []byte{1}))
		h.wantOnlyReset(1, "DATA beyond credit")
	}
	return []rowCase{
		{name: "DATA after peer RESET", setup: ended1, in: with(tData, 1), want: ignore},
		{name: "WINDOW after peer RESET", setup: ended1, in: fixed(raw(tWindow, 1, u32(1))), want: ignore},
		{name: "CLOSE after peer RESET", setup: ended1, in: fixed(raw(tClose, 1, nil)), want: ignore},
		{name: "RESET after peer RESET", setup: ended1, in: fixed(raw(tReset, 1, nil)), want: ignore},
		{name: "DATA after both CLOSE", setup: bothClosed, in: with(tData, 1), want: ignore},
		{name: "WINDOW after both CLOSE", setup: bothClosed, in: fixed(raw(tWindow, 1, u32(maxCredit))), want: ignore},
		{name: "CLOSE after both CLOSE", setup: bothClosed, in: fixed(raw(tClose, 1, nil)), want: ignore},
		{name: "DATA after local Reset", setup: localReset, in: with(tData, 1), want: ignore},
		{name: "DATA after refused OPEN (opener may send DATA right after OPEN)", setup: refused, in: with(tData, 5), want: ignore},
		{name: "DATA on skipped id below high-water mark", setup: skipped, in: with(tData, 3), want: ignore},
		{name: "DATA on own ended channel", setup: ownEnded, in: with(tData, 2), want: ignore},
		{name: "DATA after mux reset for overrun (row 11 before row 12)", setup: overrun, in: with(tData, 1), want: ignore},
	}
}

func row12() []rowCase {
	return []rowCase{
		{name: "one byte beyond 262,144", setup: func(h *harness) { h.openPeer(1); h.fill(1, initialCredit) }, in: fixed(raw(tData, 1, []byte{0})), want: reset, ch: 1, ended: true},
		{name: "frame crossing the credit", setup: func(h *harness) { h.openPeer(1); h.fill(1, initialCredit-100) }, in: fixed(raw(tData, 1, counting(101))), want: reset, ch: 1, ended: true},
		{name: "own channel beyond credit", setup: func(h *harness) { ch := h.openOwn(); h.fill(ch, initialCredit) }, in: fixed(raw(tData, 2, []byte{0})), want: reset, ch: 2, ended: true},
		{name: "DATA after peer CLOSE", setup: func(h *harness) {
			h.openPeer(1)
			if ev := h.recv(raw(tClose, 1, nil)); ev.Type != mux.EventClosed {
				h.t.Fatalf("peer CLOSE: event type %d, want EventClosed", ev.Type)
			}
			h.wantNothing("peer CLOSE")
		}, in: with(tData, 1), want: reset, ch: 1, ended: true},
		{name: "empty DATA after peer CLOSE", setup: func(h *harness) { h.openPeer(1); h.recv(raw(tClose, 1, nil)) }, in: fixed(raw(tData, 1, nil)), want: reset, ch: 1, ended: true},
	}
}

func TestF02_A5_row02_plaintextShorterThan5Closes(t *testing.T) { runRows(t, row02()) }

func TestF02_A5_row03_typeOutsideOneToSevenResets(t *testing.T) { runRows(t, row03()) }

// A live link can never deliver a payload over 65,514 bytes: the frame would not fit one
// Noise transport message, so PROTOCOL 4.4 row 1 (message over 65,535 bytes) closes the
// connection first (S17a). Fed straight to the mux, the codec row resets the channel, or
// closes the connection on channel 0.
func TestF02_A5_overLimitResetAtCodecCloseOnLiveLink(t *testing.T) { runRows(t, row04()) }

func TestF02_A5_row05_windowNot4BytesOrPayloadOnEmptyTypeResets(t *testing.T) {
	runRows(t, row05())
}

// Every channel-0 violation closes the connection: row 6, and rows 2 to 5 whose reset
// becomes a close on channel 0. No RESET is ever sent on channel 0.
func TestF02_A5_channel0ViolationClosesConnection(t *testing.T) {
	var cs []rowCase
	for _, rows := range [][]rowCase{row02(), row03(), row04(), row05(), row06()} {
		for _, c := range rows {
			if c.want == closeConn {
				cs = append(cs, c)
			}
		}
	}
	runRows(t, cs)
}

func TestF02_A5_row07_pingPongOffChannel0Resets(t *testing.T) { runRows(t, row07()) }

func TestF02_A5_row08_openWrongParityOrNotAboveHighWaterResets(t *testing.T) {
	runRows(t, row08())
}

func TestF02_A5_neverOpenedAndEndedChannelRows(t *testing.T) {
	t.Run("row 9 RESET on never-opened ignored", func(t *testing.T) { runRows(t, row09()) })
	t.Run("row 10 non-OPEN on never-opened reset", func(t *testing.T) { runRows(t, row10()) })
	t.Run("row 11 any frame on ended ignored", func(t *testing.T) { runRows(t, row11()) })
}

func TestF02_A5_row12_dataBeyondCreditOrAfterPeerCloseResets(t *testing.T) {
	runRows(t, row12())
}

// AC5 literally: a frame for an unknown channel resets that channel, the connection
// lives on, and the reset does not burn the id: the peer may still OPEN it.
func TestF02_A5_unknownChannelReset(t *testing.T) {
	h := server(t)
	h.openPeer(1)
	for _, in := range [][]byte{
		raw(tData, 3, []byte("x")),
		raw(tWindow, 5, u32(7)),
		raw(tClose, 7, nil),
		raw(tData, 4, []byte("x")),
		raw(tData, 0xFFFFFFFF, nil),
	} {
		before := len(h.log.Text())
		ev := h.recv(in)
		if ev.Type != mux.EventNone {
			t.Errorf("unknown channel surfaced event type %d", ev.Type)
		}
		ch := chanOf(in)
		h.wantOnlyReset(ch, "frame on unknown channel")
		if len(h.log.Text()) <= before {
			t.Errorf("reset of unknown channel %d not logged", ch)
		}
	}
	// The live channel and channel 0 still work.
	if ev := h.recv(raw(tData, 1, []byte("ok"))); ev.Type != mux.EventData || string(ev.Payload) != "ok" {
		t.Fatalf("live channel after resets: event %+v", ev)
	}
	if ev := h.recv(raw(tData, 0, []byte(`{"jsonrpc":"2.0","id":1,"method":"hello"}`))); ev.Type != mux.EventControl {
		t.Fatalf("channel 0 after resets: event type %d, want EventControl", ev.Type)
	}
	h.openPeer(3) // 3 was reset as unknown above; it is still above the high-water mark
}

// PROTOCOL 4.3: the receiver refuses an OPEN with bad JSON, an unknown kind or ref, or
// one not permitted, with RESET. The open schema demands exactly kind and ref.
func TestF02_A5_openRefusedWithReset(t *testing.T) {
	type tc struct {
		name    string
		payload func(secret string) []byte
		grants  mux.Grants
	}
	j := func(s string) func(string) []byte { return func(string) []byte { return []byte(s) } }
	cases := []tc{
		{"empty payload", j(""), allowAll{}},
		{"not JSON", func(s string) []byte { return []byte(s) }, allowAll{}},
		{"truncated JSON", j(`{"kind":"terminal","ref":"` + ulid + `"`), allowAll{}},
		{"trailing data", j(`{"kind":"terminal","ref":"` + ulid + `"}{}`), allowAll{}},
		{"array", j(`["terminal","` + ulid + `"]`), allowAll{}},
		{"string", j(`"terminal"`), allowAll{}},
		{"null", j(`null`), allowAll{}},
		{"unknown kind", func(s string) []byte { return openJSON(s, ulid) }, allowAll{}},
		{"kind shell", j(`{"kind":"shell","ref":"` + ulid + `"}`), allowAll{}},
		{"kind wrong case", j(`{"kind":"Terminal","ref":"` + ulid + `"}`), allowAll{}},
		{"kind not a string", j(`{"kind":1,"ref":"` + ulid + `"}`), allowAll{}},
		{"missing ref", j(`{"kind":"terminal"}`), allowAll{}},
		{"missing kind", j(`{"ref":"` + ulid + `"}`), allowAll{}},
		{"extra member", func(s string) []byte {
			return []byte(`{"kind":"terminal","ref":"` + ulid + `","x":"` + s + `"}`)
		}, allowAll{}},
		{"ref is secret", func(s string) []byte { return openJSON("terminal", s) }, allowAll{}},
		{"ref lowercase", j(`{"kind":"terminal","ref":"01jabcdefghjkmnpqrstvwxyz0"}`), allowAll{}},
		{"ref 25 chars", j(`{"kind":"terminal","ref":"` + ulid[:25] + `"}`), allowAll{}},
		{"ref with I", j(`{"kind":"terminal","ref":"01JABCDEFGHIKMNPQRSTVWXYZ0"}`), allowAll{}},
		{"terminal ref with upload prefix", j(`{"kind":"terminal","ref":"u_` + ulid + `"}`), allowAll{}},
		{"upload ref without prefix", j(`{"kind":"upload","ref":"` + ulid + `"}`), allowAll{}},
		{"download ref with blob prefix", j(`{"kind":"download","ref":"b_` + ulid + `"}`), allowAll{}},
		{"tunnel ref with d prefix", j(`{"kind":"tunnel","ref":"d_` + ulid + `"}`), allowAll{}},
		{"blob ref with t prefix", j(`{"kind":"blob","ref":"t_` + ulid + `"}`), allowAll{}},
		{"ref not a string", j(`{"kind":"terminal","ref":7}`), allowAll{}},
		{"valid but not granted", j(`{"kind":"terminal","ref":"` + ulid + `"}`), only{"terminal 01JABCDEFGHJKMNPQRSTVWXYZ1": true}},
		{"granted for another kind", j(`{"kind":"blob","ref":"b_` + ulid + `"}`), only{"download d_" + ulid: true}},
		{"no grants configured", j(`{"kind":"terminal","ref":"` + ulid + `"}`), nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, mux.Server, c.grants)
			secret := h.sec.New(t, "open payload")
			before := len(h.log.Text())
			ev := h.recv(raw(tOpen, 1, c.payload(secret)))
			if ev.Type != mux.EventNone {
				t.Errorf("refused OPEN surfaced event type %d", ev.Type)
			}
			h.wantOnlyReset(1, "refused OPEN")
			if len(h.log.Text()) <= before {
				t.Errorf("refused OPEN not logged")
			}
			// The refused id is ended: DATA the opener sent right after OPEN is ignored.
			h.recv(raw(tData, 1, []byte(secret)))
			h.wantNothing("DATA after refused OPEN")
		})
	}
}

// PROTOCOL 4.2: a log OPEN is admitted only with a grant for its run id.
func TestF02_A5_logOpenNeedsAGrant(t *testing.T) {
	const otherRun = "7ZZZZZZZZZZZZZZZZZZZZZZZZZ"
	for _, g := range []mux.Grants{nil, only{"log " + otherRun: true}} {
		h := newHarness(t, mux.Server, g)
		if ev := h.recv(raw(tOpen, 1, openJSON("log", ulid))); ev.Type != mux.EventNone {
			t.Errorf("a log OPEN without a grant surfaced event type %d", ev.Type)
		}
		h.wantOnlyReset(1, "log OPEN without a grant")
	}
	h := newHarness(t, mux.Server, only{"log " + ulid: true})
	ev := h.recv(raw(tOpen, 1, openJSON("log", ulid)))
	if ev.Type != mux.EventOpened || ev.Channel != 1 || ev.Kind != "log" || ev.Ref != ulid {
		t.Fatalf("a granted log OPEN: event %+v", ev)
	}
	h.wantNothing("accepted log OPEN")
}

// A granted OPEN of each kind with a ref of its pattern is surfaced to the consumer, and
// the opener's DATA right after it is delivered (APPS-MUX-POLICY (d)).
func TestF02_A5_openGrantedSurfacesOpenedEvent(t *testing.T) {
	refs := map[string]string{
		"terminal": ulid,
		"upload":   "u_" + ulid,
		"download": "d_" + ulid,
		"tunnel":   "t_" + ulid,
		"blob":     "b_" + ulid,
	}
	ch := uint32(1)
	g := only{}
	for kind, ref := range refs {
		g[kind+" "+ref] = true
	}
	h := newHarness(t, mux.Server, g)
	for kind, ref := range refs {
		ev := h.recv(raw(tOpen, ch, openJSON(kind, ref)))
		if ev.Type != mux.EventOpened || ev.Channel != ch || ev.Kind != kind || ev.Ref != ref {
			t.Fatalf("OPEN %s on %d: event %+v", kind, ch, ev)
		}
		ev = h.recv(raw(tData, ch, []byte("hi")))
		if ev.Type != mux.EventData || ev.Channel != ch || string(ev.Payload) != "hi" {
			t.Fatalf("DATA after OPEN %s: event %+v", kind, ev)
		}
		h.wantNothing("accepted OPEN")
		ch += 2
	}

	// The app side admits a server (even) OPEN the same way.
	a := newHarness(t, mux.App, allowAll{})
	ev := a.recv(raw(tOpen, 2, openJSON("blob", "b_"+ulid)))
	if ev.Type != mux.EventOpened || ev.Channel != 2 || ev.Kind != "blob" {
		t.Fatalf("app: server OPEN: event %+v", ev)
	}
	a.wantNothing("app: accepted server OPEN")
}

// PROTOCOL 4.5: a WINDOW that raises the send credit above 4,294,967,295 makes the DATA
// sender reset the channel; reaching exactly 4,294,967,295 is fine.
func TestF02_A5_windowAboveMaxCreditResets(t *testing.T) {
	t.Run("over by one", func(t *testing.T) {
		h := server(t)
		h.openPeer(1)
		ev := h.recv(raw(tWindow, 1, u32(maxCredit-initialCredit+1)))
		if ev.Type != mux.EventEnded || ev.Channel != 1 {
			t.Errorf("event %+v, want EventEnded on 1", ev)
		}
		h.wantOnlyReset(1, "WINDOW above the credit limit")
	})
	t.Run("max WINDOW on initial credit", func(t *testing.T) {
		h := server(t)
		h.openPeer(1)
		h.recv(raw(tWindow, 1, u32(maxCredit)))
		h.wantOnlyReset(1, "WINDOW above the credit limit")
	})
	t.Run("exactly at the limit, then one more", func(t *testing.T) {
		h := server(t)
		h.openPeer(1)
		h.recv(raw(tWindow, 1, u32(maxCredit-initialCredit)))
		h.wantNothing("credit exactly 4,294,967,295")
		h.recv(raw(tWindow, 1, u32(1)))
		h.wantOnlyReset(1, "credit 4,294,967,296")
	})
	t.Run("spent credit makes room", func(t *testing.T) {
		h := server(t)
		h.openPeer(1)
		if err := h.m.Send(1, counting(initialCredit)); err != nil {
			t.Fatal(err)
		}
		if got := len(dataOut(t, h.drain(), 1)); got != initialCredit {
			t.Fatalf("sent %d bytes, want %d", got, initialCredit)
		}
		h.recv(raw(tWindow, 1, u32(maxCredit)))
		h.wantNothing("credit 0 plus 4,294,967,295")
	})
}

// Every row is logged without payload bytes, close errors carry none, and no frame
// sequence makes the mux panic.
func TestF02_A5_eventLoggedWithoutPayloadBytesNoPanic(t *testing.T) {
	var all []rowCase
	for _, rows := range [][]rowCase{row02(), row03(), row04(), row05(), row06(), row07(), row08(), row09(), row10(), row11(), row12()} {
		all = append(all, rows...)
	}
	runRows(t, all)

	h := server(t)
	secret := []byte(h.sec.New(t, "random payload"))
	rng := rand.New(rand.NewPCG(2, 10))
	chans := []uint32{0, 1, 2, 3, 4, 5, 7, 9, 0xFFFFFFFD, 0xFFFFFFFE, 0xFFFFFFFF}
	var accepted, closes, resets int
	for i := 0; i < 10000; i++ {
		b := randomFrame(rng, chans, secret)
		ev, err := h.m.Receive(b)
		if err != nil {
			h.sec.AssertAbsent(t, "close error", []byte(err.Error()))
			if !isClose(err) {
				t.Fatalf("step %d: error %v is not a close *frame.FrameError", i, err)
			}
			closes++
			h.m = mux.New(mux.Config{Side: mux.Server, Grants: allowAll{}, Logger: h.log.Logger()})
			continue
		}
		accepted++
		switch ev.Type {
		case mux.EventData:
			if err := h.m.Consumed(ev.Channel, len(ev.Payload)); err != nil {
				t.Fatalf("step %d: Consumed after EventData: %v", i, err)
			}
		case mux.EventOpened:
			switch rng.IntN(3) {
			case 0:
				_ = h.m.Send(ev.Channel, counting(rng.IntN(3*maxPayload)))
			case 1:
				_ = h.m.Close(ev.Channel)
			}
		}
		for _, f := range h.drain() {
			if f.Type == frame.TypeReset {
				resets++
			}
			if f.Channel == 0 && f.Type != frame.TypeData && f.Type != frame.TypePing && f.Type != frame.TypePong {
				t.Fatalf("step %d: frame type %d sent on channel 0", i, f.Type)
			}
			if len(b) == 5 && b[0] == tReset && f.Type == frame.TypeReset && f.Channel == chanOf(b) {
				t.Fatalf("step %d: RESET answered with RESET on %d", i, f.Channel)
			}
		}
	}
	if accepted == 0 || closes == 0 || resets == 0 {
		t.Fatalf("random run exercised too little: %d accepted, %d closes, %d resets", accepted, closes, resets)
	}
}

func chanOf(b []byte) uint32 { return binary.BigEndian.Uint32(b[1:5]) }

// randomFrame mixes valid and invalid frames: every type byte 0x00 to 0x08, the listed
// channels, valid and broken OPEN payloads, WINDOW values of every size and payloads
// from empty to over the limit, plus short plaintexts.
func randomFrame(rng *rand.Rand, chans []uint32, secret []byte) []byte {
	if rng.IntN(50) == 0 {
		return counting(rng.IntN(5))
	}
	typ := byte(rng.IntN(9))
	ch := chans[rng.IntN(len(chans))]
	var p []byte
	switch {
	case typ == tOpen && rng.IntN(3) > 0:
		kinds := []string{"terminal", "upload", "download", "tunnel", "blob", "log"}
		k := kinds[rng.IntN(len(kinds))]
		ref := ulid
		if k != "terminal" && k != "log" {
			ref = k[:1] + "_" + ulid
		}
		p = openJSON(k, ref)
	case typ == tWindow && rng.IntN(4) > 0:
		p = u32(rng.Uint32() >> uint(rng.IntN(32)))
	case typ == tData:
		switch rng.IntN(20) {
		case 0:
			p = bytes.Repeat(secret, maxPayload/len(secret)+2)[:maxPayload+1]
		case 1:
			p = counting(maxPayload)
		default:
			p = append(counting(rng.IntN(200)), secret...)
		}
	case rng.IntN(5) == 0:
		p = secret[:1+rng.IntN(len(secret)-1)]
	}
	return raw(typ, ch, p)
}
