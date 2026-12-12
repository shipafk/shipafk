package mux_test

// PROTOCOL 4.6 keepalive on synctest fake time: PING after 20 s without a received frame,
// again after each further 20 s, PONG at once, close after 45 s without a received frame.
// The mux starts its silence clock at New; frames it sends do not count. WebSocket
// control frames never reach the mux, so they cannot count (the glue's job).

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/shipafk/shipafk/internal/transport/frame"
)

const eps = time.Nanosecond

func (h *harness) tick(at string) {
	h.t.Helper()
	if err := h.m.Tick(); err != nil {
		h.t.Fatalf("Tick at %s: %v, want no close", at, err)
	}
}

func (h *harness) wantPing(why string) {
	h.t.Helper()
	fs := h.drain()
	if len(fs) != 1 || fs[0].Type != frame.TypePing || fs[0].Channel != 0 || len(fs[0].Payload) != 0 {
		h.t.Fatalf("%s: want exactly one PING on channel 0, got %s", why, describe(fs))
	}
}

func (h *harness) wantKeepaliveClose(at string) {
	h.t.Helper()
	err := h.m.Tick()
	if err == nil {
		h.t.Fatalf("Tick at %s: nil, want the error that closes the connection", at)
	}
	h.sec.AssertAbsent(h.t, "keepalive close error", []byte(err.Error()))
}

func TestF02_B_keepalivePing20sCloseAt45s(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := server(t)
		time.Sleep(20*time.Second - eps)
		h.tick("20 s - 1 ns")
		h.wantNothing("just under 20 s of silence")
		time.Sleep(eps)
		h.tick("20 s")
		h.wantPing("20 s of silence")
		h.tick("20 s again")
		h.wantNothing("second Tick at 20 s")
		time.Sleep(20*time.Second - eps)
		h.tick("40 s - 1 ns")
		h.wantNothing("just under 40 s of silence")
		time.Sleep(eps)
		h.tick("40 s")
		h.wantPing("40 s of silence")
		time.Sleep(5*time.Second - eps)
		h.tick("45 s - 1 ns")
		h.wantNothing("just under 45 s of silence")
		time.Sleep(eps)
		h.wantKeepaliveClose("45 s")
	})
}

func TestF02_B_keepaliveReceivedFrameRestartsSilence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := server(t)
		time.Sleep(15 * time.Second)
		h.recv(raw(tPong, 0, nil)) // any received frame counts
		time.Sleep(10 * time.Second)
		h.send(0, []byte(`{}`)) // frames sent do not count
		if fs := h.drain(); len(fs) != 1 || !isData(fs[0], 0) {
			t.Fatalf("want the control message, got %s", describe(fs))
		}
		time.Sleep(10*time.Second - eps)
		h.tick("35 s - 1 ns")
		h.wantNothing("just under 20 s after the last received frame")
		time.Sleep(eps)
		h.tick("35 s")
		h.wantPing("20 s after the last received frame")
		time.Sleep(25*time.Second - eps)
		h.tick("60 s - 1 ns")
		h.wantPing("40 s after the last received frame")
		time.Sleep(eps)
		h.wantKeepaliveClose("45 s after the last received frame")
	})
}

func TestF02_B_pingAnsweredWithPongAtOnceAheadOfData(t *testing.T) {
	h := server(t)
	h.openPeer(1)
	h.send(1, counting(100000))
	h.recv(raw(tPing, 0, nil))
	f, ok := h.m.Next()
	if !ok || f.Type != frame.TypePong || f.Channel != 0 || len(f.Payload) != 0 {
		t.Fatalf("after PING: first frame %s ok=%v, want PONG on channel 0 ahead of queued DATA", describe([]frame.Frame{f}), ok)
	}
	h.m.Sent(f)
	if fs := h.drain(); hasFrame(fs, frame.TypePong, 0) {
		t.Fatalf("one PING answered by more than one PONG: %s", describe(fs))
	}
	h.recv(raw(tPong, 0, nil))
	h.wantNothing("PONG received")
}
