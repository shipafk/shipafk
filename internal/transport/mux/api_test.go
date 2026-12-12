package mux_test

// The local half of PROTOCOL 4.3 to 4.5 and SPEC 8.2: what this side may queue on
// channel 0, per-parity high-water marks, guarded Consumed arithmetic and channel state
// that ends with the channel. Keepalive (PONG) and send order are S16's.

import (
	"log/slog"
	"runtime"
	"testing"

	"github.com/shipafk/shipafk/internal/transport/frame"
	"github.com/shipafk/shipafk/internal/transport/mux"
)

// Channel 0 carries one JSON-RPC message per DATA frame and is not flow-controlled; a
// control message is at most one frame (SPEC 8.2, PROTOCOL 5).
func TestF02_B_channel0SendOneFrameNotCreditGated(t *testing.T) {
	h := server(t)
	for i := 0; i < 5; i++ {
		h.send(0, counting(maxPayload))
	}
	fs := h.drain()
	if len(fs) != 5 {
		t.Fatalf("5 control messages of 65,514 bytes: got %s", describe(fs))
	}
	for _, f := range fs {
		if f.Type != frame.TypeData || f.Channel != 0 || len(f.Payload) != maxPayload {
			t.Fatalf("control message frames: got %s", describe(fs))
		}
	}
	if err := h.m.Send(0, counting(maxPayload+1)); err == nil {
		t.Errorf("control message of 65,515 bytes: want an error")
	}
	h.wantNothing("oversized control message")
}

// Channel 0 is open for the whole connection: this side never closes or resets it, so a
// local Close or Reset of 0 is refused and nothing goes on the wire; Consumed on 0 never
// produces a WINDOW (PROTOCOL 4.3, 4.4 row 6).
func TestF02_A5_channel0LocalCloseResetRefused(t *testing.T) {
	h := server(t)
	if err := h.m.Close(0); err == nil {
		t.Errorf("Close(0): want an error")
	}
	if err := h.m.Reset(0); err == nil {
		t.Errorf("Reset(0): want an error")
	}
	h.recv(raw(tData, 0, counting(maxPayload)))
	_ = h.m.Consumed(0, maxPayload)
	h.wantNothing("Close, Reset and Consumed on channel 0")
	if ev := h.recv(raw(tData, 0, []byte(`{"jsonrpc":"2.0","id":1,"method":"hello"}`))); ev.Type != mux.EventControl {
		t.Fatalf("channel 0 after refused Close and Reset: event type %d, want EventControl", ev.Type)
	}
}

// Empty PING and PONG on channel 0 are valid: no close, no RESET, nothing for the
// consumer. Whether a PONG answers the PING is S16's keepalive and not asserted here.
func TestF02_A5_validPingPongOnChannel0Accepted(t *testing.T) {
	h := server(t)
	h.openPeer(1)
	for _, typ := range []byte{tPing, tPong} {
		ev := h.recv(raw(typ, 0, nil))
		if ev.Type != mux.EventNone {
			t.Errorf("type %d on channel 0: event type %d, want EventNone", typ, ev.Type)
		}
		for _, f := range h.drain() {
			if f.Type != frame.TypePong || f.Channel != 0 {
				t.Fatalf("type %d on channel 0: unexpected %s", typ, describe([]frame.Frame{f}))
			}
		}
	}
	h.fill(1, 10) // the data channel is untouched
}

// Each side has its own high-water mark (PROTOCOL 4.3): ids this side opened do not
// raise the bar for the peer's OPENs, and the reverse.
func TestF02_A5_highWaterMarksPerParity(t *testing.T) {
	s := server(t)
	for i := 0; i < 3; i++ {
		s.openOwn()
	}
	s.openPeer(1)
	s.openPeer(0xFFFFFFFF)
	if ch := s.openOwn(); ch != 8 {
		t.Fatalf("server id after peer OPEN 0xFFFFFFFF = %d, want 8", ch)
	}

	a := newHarness(t, mux.App, allowAll{})
	a.openOwn()
	a.openOwn()
	a.openPeer(2)
	a.openPeer(0xFFFFFFFE)
	if ch := a.openOwn(); ch != 5 {
		t.Fatalf("app id after server OPEN 0xFFFFFFFE = %d, want 5", ch)
	}
}

// This side only opens what the open schema admits (PROTOCOL 4.2): a bad kind or a ref
// off its kind's pattern is refused locally and nothing goes on the wire.
func TestF02_B_openRejectsInvalidKindOrRef(t *testing.T) {
	h := server(t)
	for _, c := range [][2]string{
		{"shell", ulid},
		{"", ulid},
		{"terminal", ""},
		{"terminal", "u_" + ulid},
		{"upload", ulid},
		{"download", "b_" + ulid},
		{"tunnel", "t_" + ulid[:25]},
		{"blob", "b_01jabcdefghjkmnpqrstvwxyz0"},
	} {
		if ch, err := h.m.Open(c[0], c[1]); err == nil {
			t.Errorf("Open(%q, %q) = %d, want an error", c[0], c[1], ch)
		}
	}
	h.wantNothing("refused Open")
	if ch := h.openOwn(); ch != 2 {
		t.Fatalf("first valid Open after refusals = %d, want 2", ch)
	}
}

// Consumed is guarded arithmetic: a negative count, a never-opened channel or more bytes
// than were received and not yet consumed is an error that changes nothing; a WINDOW
// never grants more than was received.
func TestF02_B_consumedGuarded(t *testing.T) {
	h := server(t)
	if err := h.m.Consumed(9, 1); err == nil {
		t.Errorf("Consumed on never-opened 9: want an error")
	}
	h.openPeer(1)
	if err := h.m.Consumed(1, -1); err == nil {
		t.Errorf("Consumed(1, -1): want an error")
	}
	h.consumed(1, 0)
	h.fill(1, 100)
	if err := h.m.Consumed(1, 101); err == nil {
		t.Errorf("Consumed 101 of 100 received bytes: want an error")
	}
	if err := h.m.Consumed(1, windowStep); err == nil {
		t.Errorf("Consumed 65,536 of 100 received bytes: want an error")
	}
	h.wantNothing("refused Consumed")
	h.consumed(1, 100)
	h.fill(1, windowStep-100)
	h.consumed(1, windowStep-100)
	h.wantWindow(1, "030000000100010000")

	// After the channel ends, Consumed queues nothing.
	h.fill(1, windowStep)
	h.recv(raw(tReset, 1, nil))
	_ = h.m.Consumed(1, windowStep)
	h.wantNothing("Consumed after peer RESET")
}

// An ended channel leaves no per-channel state: ids at or below the high-water mark and
// not live are 'ended' without a table entry, so open and end cycles do not grow memory.
func TestF02_B_endedChannelsLeaveNoState(t *testing.T) {
	m := mux.New(mux.Config{Side: mux.Server, Grants: allowAll{}, Logger: slog.New(slog.DiscardHandler)})
	next := func() []frame.Frame {
		var fs []frame.Frame
		for f, ok := m.Next(); ok; f, ok = m.Next() {
			fs = append(fs, f)
		}
		return fs
	}
	recv := func(b []byte) mux.Event {
		ev, err := m.Receive(b)
		if err != nil {
			t.Fatalf("Receive: %v", err)
		}
		return ev
	}
	open := raw(tOpen, 0, openJSON("terminal", ulid))
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	const n = 60000
	for i := uint32(0); i < n; i++ {
		ch := 2*i + 1
		o := append([]byte(nil), open...)
		o[1], o[2], o[3], o[4] = byte(ch>>24), byte(ch>>16), byte(ch>>8), byte(ch)
		if ev := recv(o); ev.Type != mux.EventOpened {
			t.Fatalf("OPEN %d: event type %d", ch, ev.Type)
		}
		recv(raw(tData, ch, []byte("x")))
		switch i % 3 {
		case 0: // peer RESET
			recv(raw(tReset, ch, nil))
		case 1: // both sides CLOSE
			recv(raw(tClose, ch, nil))
			if err := m.Close(ch); err != nil {
				t.Fatal(err)
			}
		case 2: // local Reset
			if err := m.Reset(ch); err != nil {
				t.Fatal(err)
			}
		}
		own, err := m.Open("blob", "b_"+ulid)
		if err != nil {
			t.Fatal(err)
		}
		next()
		if err := m.Reset(own); err != nil {
			t.Fatal(err)
		}
		next()
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	if grew := int64(after.HeapAlloc) - int64(before.HeapAlloc); grew > 1<<20 {
		t.Errorf("live heap grew %d bytes over %d ended channel pairs", grew, n)
	}
	runtime.KeepAlive(m)
}
