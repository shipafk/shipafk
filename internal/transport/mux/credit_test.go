package mux_test

// PROTOCOL 4.3 and 4.5 lifecycle and credit accounting, with the APPS-MUX-POLICY rules
// the Go mux shares with the apps: (a) consumption is an explicit Consumed call and a
// WINDOW granting exactly the unreturned amount is queued once at least 65,536 bytes are
// unreturned, with no drain trigger; (c) RESET goes out at once and the channel's queued
// DATA is discarded; (e) WINDOW, RESET and CLOSE are never credit-gated, CLOSE follows
// the channel's DATA. Send order across channels is S16's and is not asserted here.

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"runtime"
	"testing"

	"github.com/shipafk/shipafk/internal/transport/frame"
	"github.com/shipafk/shipafk/internal/transport/mux"
)

func (h *harness) consumed(ch uint32, n int) {
	h.t.Helper()
	if err := h.m.Consumed(ch, n); err != nil {
		h.t.Fatalf("Consumed(%d, %d): %v", ch, n, err)
	}
}

func (h *harness) send(ch uint32, p []byte) {
	h.t.Helper()
	if err := h.m.Send(ch, p); err != nil {
		h.t.Fatalf("Send(%d, %d bytes): %v", ch, len(p), err)
	}
}

// wantWindow expects exactly one frame: WINDOW on ch whose wire bytes are wantHex.
func (h *harness) wantWindow(ch uint32, wantHex string) {
	h.t.Helper()
	fs := h.drain()
	if len(fs) != 1 || fs[0].Type != frame.TypeWindow || fs[0].Channel != ch {
		h.t.Fatalf("want one WINDOW on %d, got %s", ch, describe(fs))
	}
	b, err := frame.Encode(fs[0])
	if err != nil {
		h.t.Fatal(err)
	}
	if got := hex.EncodeToString(b); got != wantHex {
		h.t.Fatalf("WINDOW bytes %s, want %s", got, wantHex)
	}
}

func TestF02_B_consumedReturnsWindowOnce65536Unreturned(t *testing.T) {
	h := server(t)
	h.openPeer(3)
	h.fill(3, windowStep-1)
	h.consumed(3, windowStep-1)
	h.wantNothing("65,535 unreturned bytes")
	h.fill(3, 1)
	h.consumed(3, 1)
	h.wantWindow(3, "030000000300010000") // PROTOCOL 4.2 example

	// Exactly the unreturned amount: 65,535 then 65,537 more give one WINDOW of 131,072.
	h.fill(3, 2*windowStep)
	h.consumed(3, windowStep-1)
	h.wantNothing("65,535 unreturned bytes after a WINDOW")
	h.consumed(3, windowStep+1)
	h.wantWindow(3, "030000000300020000")

	// The whole window consumed in one call (frames.json WINDOW bytes on channel 1). A new
	// connection: peer OPEN ids strictly increase (PROTOCOL 4.3, row 8), so 1 cannot follow 3.
	h = server(t)
	h.openPeer(1)
	h.fill(1, initialCredit)
	h.consumed(1, initialCredit)
	h.wantWindow(1, "030000000100040000")
}

// No 'when the consumer drains' trigger: received DATA never produces a WINDOW by itself,
// even with the credit exhausted.
func TestF02_B_noWindowWithoutConsumed(t *testing.T) {
	h := server(t)
	h.openPeer(1)
	h.fill(1, initialCredit)
	h.wantNothing("received DATA without Consumed")
}

func TestF02_B_windowRestoresReceiveCreditByExactGrant(t *testing.T) {
	h := server(t)
	h.openPeer(1)
	h.fill(1, initialCredit)
	h.consumed(1, windowStep)
	h.wantWindow(1, "030000000100010000")
	h.fill(1, windowStep)
	ev := h.recv(raw(tData, 1, []byte{0}))
	if ev.Type != mux.EventEnded {
		t.Errorf("DATA beyond the restored credit: event type %d, want EventEnded", ev.Type)
	}
	h.wantOnlyReset(1, "DATA beyond the restored credit")
}

func TestF02_B_sendNeverExceedsCreditResumesOnWindow(t *testing.T) {
	h := server(t)
	h.openPeer(1)
	data := counting(initialCredit + 1000)
	h.send(1, data)
	if got := dataOut(t, h.drain(), 1); !bytes.Equal(got, data[:initialCredit]) {
		t.Fatalf("sent %d bytes before any WINDOW, want the first %d", len(got), initialCredit)
	}
	h.wantNothing("credit exhausted")
	h.recv(raw(tWindow, 1, u32(300)))
	if got := dataOut(t, h.drain(), 1); !bytes.Equal(got, data[initialCredit:initialCredit+300]) {
		t.Fatalf("after WINDOW 300 sent %d bytes, want exactly 300", len(got))
	}
	h.wantNothing("credit exhausted again")
	h.recv(raw(tWindow, 1, u32(5000)))
	if got := dataOut(t, h.drain(), 1); !bytes.Equal(got, data[initialCredit+300:]) {
		t.Fatalf("after WINDOW 5000 sent %d bytes, want the last 700", len(got))
	}
	h.wantNothing("queue empty")
}

func TestF02_B_creditPerChannelPerDirection(t *testing.T) {
	h := server(t)
	h.openPeer(1)
	h.openPeer(3)
	h.send(1, counting(initialCredit+10))
	h.send(3, counting(initialCredit))
	fs := h.drain()
	if n1, n3 := len(dataOut(t, fs, 1)), len(dataOut(t, fs, 3)); n1 != initialCredit || n3 != initialCredit {
		t.Fatalf("sent %d on 1 and %d on 3, want %d each: a blocked channel must not block another", n1, n3, initialCredit)
	}
	// The receive direction of 1 has its own 262,144 although our send credit on 1 is 0.
	h.fill(1, initialCredit)
	// A channel this side opened starts with 262,144 too.
	ch := h.openOwn()
	h.send(ch, counting(initialCredit))
	if n := len(dataOut(t, h.drain(), ch)); n != initialCredit {
		t.Fatalf("sent %d on own channel, want %d", n, initialCredit)
	}
}

func TestF02_B_controlFramesNeverCreditGated(t *testing.T) {
	h := server(t)
	h.openPeer(1)
	h.send(1, counting(initialCredit+10))
	h.drain()
	// WINDOW leaves although the channel's own DATA waits for credit.
	h.fill(1, windowStep)
	h.consumed(1, windowStep)
	h.wantWindow(1, "030000000100010000")

	// CLOSE needs no credit: zero credit, nothing queued, CLOSE goes out.
	h.openPeer(3)
	h.send(3, counting(initialCredit))
	h.drain()
	if err := h.m.Close(3); err != nil {
		t.Fatal(err)
	}
	if fs := h.drain(); len(fs) != 1 || fs[0].Type != frame.TypeClose || fs[0].Channel != 3 {
		t.Fatalf("CLOSE with zero credit: got %s", describe(fs))
	}
}

func TestF02_B_closeOrderedAfterChannelData(t *testing.T) {
	h := server(t)
	h.openPeer(1)
	h.send(1, counting(initialCredit+10))
	if err := h.m.Close(1); err != nil {
		t.Fatal(err)
	}
	if fs := onChannel(h.drain(), 1); hasFrame(fs, frame.TypeClose, 1) {
		t.Fatalf("CLOSE sent ahead of queued DATA: %s", describe(fs))
	}
	h.recv(raw(tWindow, 1, u32(10)))
	fs := onChannel(h.drain(), 1)
	if len(fs) < 2 || fs[len(fs)-1].Type != frame.TypeClose || len(dataOut(t, fs, 1)) != 10 {
		t.Fatalf("after WINDOW 10: want the last 10 DATA bytes then CLOSE, got %s", describe(fs))
	}

	h.openPeer(3)
	h.send(3, []byte("bye"))
	if err := h.m.Close(3); err != nil {
		t.Fatal(err)
	}
	fs = onChannel(h.drain(), 3)
	if len(fs) != 2 || fs[0].Type != frame.TypeData || fs[1].Type != frame.TypeClose {
		t.Fatalf("Send then Close: want DATA then CLOSE, got %s", describe(fs))
	}
}

func TestF02_B_resetAtOnceDiscardsQueuedData(t *testing.T) {
	h := server(t)

	// DATA waiting for credit.
	h.openPeer(1)
	h.send(1, counting(initialCredit+10))
	h.drain()
	if err := h.m.Reset(1); err != nil {
		t.Fatal(err)
	}
	h.wantOnlyReset(1, "Reset with DATA waiting for credit")
	h.recv(raw(tWindow, 1, u32(100)))
	h.wantNothing("WINDOW after Reset releases no discarded DATA")

	// DATA queued with credit but not yet handed out.
	h.openPeer(3)
	h.send(3, counting(100))
	if err := h.m.Reset(3); err != nil {
		t.Fatal(err)
	}
	h.wantOnlyReset(3, "Reset with DATA not yet handed out")

	// A reset the mux sends for a frame error discards queued DATA too.
	h.openPeer(5)
	h.send(5, counting(initialCredit+10))
	h.drain()
	h.fill(5, initialCredit)
	h.recv(raw(tData, 5, []byte{0}))
	h.wantOnlyReset(5, "mux reset for DATA beyond credit")
	h.recv(raw(tWindow, 5, u32(10)))
	h.wantNothing("WINDOW after mux reset")
}

// PROTOCOL 4.3: RESET ends both directions at once and is never answered; the channel's
// queued DATA goes with it.
func TestF02_B_resetNeverAnswered(t *testing.T) {
	h := server(t)
	h.openPeer(1)
	h.send(1, counting(initialCredit+10))
	h.drain()
	ev := h.recv(raw(tReset, 1, nil))
	if ev.Type != mux.EventEnded || ev.Channel != 1 {
		t.Fatalf("peer RESET: event %+v, want EventEnded on 1", ev)
	}
	h.wantNothing("peer RESET")
	h.recv(raw(tWindow, 1, u32(10)))
	h.wantNothing("WINDOW after peer RESET")
	if err := h.m.Send(1, []byte("x")); err == nil {
		t.Errorf("Send after peer RESET: want an error")
	}
}

func TestF02_B_windowZeroNoopClosedDirectionIgnored(t *testing.T) {
	h := server(t)
	h.openPeer(1)
	h.send(1, counting(initialCredit+10))
	h.drain()
	if ev := h.recv(raw(tWindow, 1, u32(0))); ev.Type != mux.EventNone {
		t.Errorf("WINDOW 0: event type %d", ev.Type)
	}
	h.wantNothing("WINDOW 0 is a no-op")

	// Our direction of 3 is closed: a WINDOW for it is ignored, even one that would push
	// the credit above 4,294,967,295; the peer's direction still works.
	h.openPeer(3)
	if err := h.m.Close(3); err != nil {
		t.Fatal(err)
	}
	h.drain()
	h.recv(raw(tWindow, 3, u32(maxCredit)))
	h.wantNothing("WINDOW for a closed direction")
	if ev := h.recv(raw(tData, 3, []byte("x"))); ev.Type != mux.EventData {
		t.Fatalf("peer DATA after our CLOSE: event type %d, want EventData", ev.Type)
	}
}

// PROTOCOL 4.3: CLOSE ends only the sender's direction; the channel ends when both sides
// have sent CLOSE.
func TestF02_B_closeIsHalfClose(t *testing.T) {
	h := server(t)
	h.openPeer(1)
	if ev := h.recv(raw(tClose, 1, nil)); ev.Type != mux.EventClosed || ev.Channel != 1 {
		t.Fatalf("peer CLOSE: event %+v, want EventClosed on 1", ev)
	}
	h.wantNothing("peer CLOSE is not answered")
	h.send(1, []byte("still open"))
	if got := dataOut(t, h.drain(), 1); string(got) != "still open" {
		t.Fatalf("our direction after peer CLOSE: sent %d bytes", len(got))
	}
	h.recv(raw(tWindow, 1, u32(5))) // the CLOSE sender may still send WINDOW
	h.wantNothing("WINDOW after the peer's CLOSE")
	if err := h.m.Close(1); err != nil {
		t.Fatal(err)
	}
	if fs := h.drain(); len(fs) != 1 || fs[0].Type != frame.TypeClose {
		t.Fatalf("Close: got %s", describe(fs))
	}

	// This side closes first: the peer's DATA and CLOSE still arrive, then the channel ends.
	h.openPeer(3)
	if err := h.m.Close(3); err != nil {
		t.Fatal(err)
	}
	h.drain()
	if ev := h.recv(raw(tData, 3, []byte("late"))); ev.Type != mux.EventData {
		t.Fatalf("peer DATA after our CLOSE: event type %d", ev.Type)
	}
	if ev := h.recv(raw(tClose, 3, nil)); ev.Type != mux.EventClosed {
		t.Fatalf("peer CLOSE after ours: event type %d", ev.Type)
	}
	h.recv(raw(tData, 3, []byte("x")))
	h.wantNothing("DATA on a channel both sides closed")
}

func TestF02_B_openOwnParityIncreasingNeverReused(t *testing.T) {
	s := server(t)
	if a, b := s.openOwn(), s.openOwn(); a != 2 || b != 4 {
		t.Fatalf("server ids %d, %d; want 2, 4", a, b)
	}
	if err := s.m.Reset(4); err != nil {
		t.Fatal(err)
	}
	s.drain()
	if c := s.openOwn(); c != 6 {
		t.Fatalf("server id after Reset(4) = %d, want 6", c)
	}

	a := newHarness(t, mux.App, allowAll{})
	ch, err := a.m.Open("upload", "u_"+ulid)
	if err != nil {
		t.Fatal(err)
	}
	a.send(ch, []byte("x"))
	fs := onChannel(a.drain(), ch)
	if ch != 1 || len(fs) != 2 || fs[0].Type != frame.TypeOpen || fs[1].Type != frame.TypeData {
		t.Fatalf("app Open = %d, frames %s; want 1 with OPEN before DATA", ch, describe(fs))
	}
	var got map[string]any
	if err := json.Unmarshal(fs[0].Payload, &got); err != nil || len(got) != 2 || got["kind"] != "upload" || got["ref"] != "u_"+ulid {
		t.Fatalf("OPEN payload is not exactly {kind, ref}: %v", err)
	}
	if b, c := a.openOwn(), a.openOwn(); b != 3 || c != 5 {
		t.Fatalf("app ids %d, %d; want 3, 5", b, c)
	}
}

func TestF02_B_sendOnUnknownEndedOrClosedChannelFails(t *testing.T) {
	h := server(t)
	for _, ch := range []uint32{1, 2, 0xFFFFFFFF} {
		if err := h.m.Send(ch, []byte("x")); err == nil {
			t.Errorf("Send on never-opened %d: want an error", ch)
		}
	}
	h.openPeer(1)
	if err := h.m.Close(1); err != nil {
		t.Fatal(err)
	}
	h.drain()
	if err := h.m.Send(1, []byte("x")); err == nil {
		t.Errorf("Send after our CLOSE: want an error")
	}
	h.openPeer(3)
	if err := h.m.Reset(3); err != nil {
		t.Fatal(err)
	}
	h.drain()
	if err := h.m.Send(3, []byte("x")); err == nil {
		t.Errorf("Send after Reset: want an error")
	}
	h.wantNothing("refused sends queue nothing")
}

func TestF02_B_channel0NotFlowControlled(t *testing.T) {
	h := server(t)
	for i := 0; i < 5; i++ {
		ev := h.recv(raw(tData, 0, counting(maxPayload)))
		if ev.Type != mux.EventControl || ev.Channel != 0 || len(ev.Payload) != maxPayload {
			t.Fatalf("control message %d: event type %d channel %d len %d", i, ev.Type, ev.Channel, len(ev.Payload))
		}
	}
	h.wantNothing("channel 0 past 262,144 bytes")
}

// A flood of refused OPENs leaves no per-channel state behind (the high-water mark makes
// every refused id 'ended' without a table entry) and starts no goroutine.
func TestF02_B_openFloodKeepsStateBounded(t *testing.T) {
	m := mux.New(mux.Config{Side: mux.Server, Grants: allowAll{}, Logger: slog.New(slog.DiscardHandler)})
	g0 := runtime.NumGoroutine()
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	const n = 200000
	for i := uint32(0); i < n; i++ {
		ch := 2*i + 1
		if _, err := m.Receive(raw(tOpen, ch, []byte("x"))); err != nil {
			t.Fatalf("OPEN %d: %v", ch, err)
		}
		f, ok := m.Next()
		if !ok || f.Type != frame.TypeReset || f.Channel != ch {
			t.Fatalf("OPEN %d: want RESET, got ok=%v type %d channel %d", ch, ok, f.Type, f.Channel)
		}
		if _, ok := m.Next(); ok {
			t.Fatalf("OPEN %d: more than one frame", ch)
		}
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	if grew := int64(after.HeapAlloc) - int64(before.HeapAlloc); grew > 1<<20 {
		t.Errorf("live heap grew %d bytes over %d refused OPENs", grew, n)
	}
	if g := runtime.NumGoroutine(); g > g0 {
		t.Errorf("goroutines %d -> %d", g0, g)
	}
	runtime.KeepAlive(m)
}
